package render

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/models"
)

const (
	spinnerInterval    = 177 * time.Millisecond
	badgeWidth         = 2          // visual columns of leading badge ("  " or "$ ")
	maxRewriteBufBytes = 256 * 1024 // skip in-place rewrite above 256 KiB
)

type outputKind int

const (
	outputNone outputKind = iota
	outputText
	outputSummary
	outputReasoning
	outputFnCall
	outputFnArgs
	outputErr
)

// EventPrinter renders a stream of models.Event items to a terminal Printer,
// re-rendering completed Markdown and bash/lua code blocks in place, managing
// an elapsed-time spinner, and accumulating token usage across turns.
//
// Callers must invoke FinishCurrentOutput once an event stream ends so any
// buffered output is finalized and the spinner goroutine is stopped.
// EventPrinter is safe for concurrent use.
type EventPrinter struct {
	mu      sync.Mutex
	printer *Printer

	currentOutput outputKind

	rewriteBuf      strings.Builder
	rewriteOverflow bool
	toolCallName    string

	totalTokens models.TokenUsage
	spinStop    chan struct{}
	spinDone    chan struct{}
}

// NewEventPrinter returns an EventPrinter writing to p.
func NewEventPrinter(p *Printer) *EventPrinter {
	return &EventPrinter{printer: p}
}

func (ep *EventPrinter) spin() {
	if !ep.printer.IsTTY() || ep.spinStop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	ep.spinStop, ep.spinDone = stop, done
	start := time.Now()
	go func() {
		defer close(done)
		ticker := time.NewTicker(spinnerInterval)
		defer ticker.Stop()
		printElapsed := func(suffix string) {
			ep.printer.Print(clearLine, colorYellow,
				fmt.Sprintf("\r[Elapsed: %s]", time.Since(start).Truncate(time.Millisecond)),
				Reset, suffix)
		}
		for {
			select {
			case <-stop:
				printElapsed("\n")
				return
			case <-ticker.C:
				printElapsed("")
			}
		}
	}()
}

func (ep *EventPrinter) stopSpinner() {
	if ep.spinStop != nil {
		close(ep.spinStop)
		<-ep.spinDone
		ep.spinStop, ep.spinDone = nil, nil
	}
}

func badge(bgColor string) string {
	return bgColor + " " + Reset + " "
}

func (ep *EventPrinter) appendRewrite(s string) {
	if !ep.printer.IsTTY() || ep.rewriteOverflow {
		return
	}
	if ep.rewriteBuf.Len()+len(s) <= maxRewriteBufBytes {
		ep.rewriteBuf.WriteString(s)
		return
	}
	ep.rewriteBuf.Reset()
	ep.rewriteOverflow = true
}

func (ep *EventPrinter) takeRewrite() string {
	text := ep.rewriteBuf.String()
	ep.rewriteBuf.Reset()
	ep.rewriteOverflow = false
	return text
}

func (ep *EventPrinter) enterOutput(next outputKind, header ...string) {
	prev := ep.currentOutput
	if prev == next && next != outputFnCall {
		return
	}
	ep.currentOutput = next
	switch prev {
	case outputFnCall:
		if next != outputFnArgs {
			ep.toolCallName = ""
			ep.printer.Print(Reset, "\n")
		}
	case outputText, outputSummary:
		if text := ep.takeRewrite(); text == "" || !ep.rewriteTTY(rewriteSpec{
			rawText:     text,
			markdown:    text,
			prefix:      badge(bgWhite),
			prefixWidth: badgeWidth,
			errLabel:    "markdown",
		}) {
			ep.printer.Print("\n")
		}
	case outputFnArgs:
		if !ep.rewriteFnArgs() {
			ep.printer.Print(Reset, "\n")
		}
	case outputReasoning, outputErr:
		ep.printer.Print(Reset, "\n")
	}
	if len(header) > 0 {
		ep.printer.Print(header...)
	}
}

func (ep *EventPrinter) printMarkdownStream(kind outputKind, text string) {
	ep.enterOutput(kind, badge(bgWhite))
	safe := sanitizeTerminal(text)
	ep.appendRewrite(safe)
	ep.printer.Print(safe)
}

func formatTokens(u models.TokenUsage) string {
	return fmt.Sprintf("in: %d (cached: %d) out: %d (reasoning: %d)",
		u.InputTokens, u.InputTokensCached, u.OutputTokens, u.OutputTokensReasoning)
}

// Print renders a single streaming event to the underlying printer.
func (ep *EventPrinter) Print(event models.Event) {
	ep.mu.Lock()
	defer ep.mu.Unlock()

	if _, isSpin := event.(*models.Spin); !isSpin {
		ep.stopSpinner()
	}

	switch e := event.(type) {
	case *models.OutputText:
		ep.printMarkdownStream(outputText, e.Text)
	case *models.Summary:
		ep.printMarkdownStream(outputSummary, e.Text)
	case *models.OutputReasoning:
		ep.enterOutput(outputReasoning, badge(bgBrightBlack), colorBrightBlack)
		ep.printer.Print(sanitizeTerminal(e.Reasoning))
	case *models.OutputFnCall:
		ep.enterOutput(outputFnCall, colorBlue, "$ ", colorGreen, sanitizeTerminal(e.Name))
		ep.toolCallName = e.Name
	case *models.OutputFnArgs:
		ep.enterOutput(outputFnArgs, colorCyan)
		if ep.toolCallName == models.BashToolName || ep.toolCallName == models.LuaToolName {
			ep.appendRewrite(e.Args)
		}
		ep.printer.Print(sanitizeTerminal(e.Args))
	case *models.OutputErr:
		ep.enterOutput(outputErr, badge(bgRed), ColorRed)
		ep.printer.Print(sanitizeTerminal(e.Err))
	case *models.Spin:
		ep.enterOutput(outputNone)
		ep.spin()
	case *models.Log:
		ep.enterOutput(outputNone)
		bg, fg := bgYellow, colorYellow
		if e.Warn {
			bg, fg = bgRed, ColorRed
		}
		ep.printer.Print(badge(bg), fg, sanitizeTerminal(e.Text), Reset, "\n")
	case *models.TokenUsage:
		ep.enterOutput(outputNone)
		ep.totalTokens.Add(*e)
		ep.printer.Print(badge(bgYellow), colorYellow,
			"tokens "+formatTokens(*e)+" | total "+formatTokens(ep.totalTokens),
			Reset, "\n",
		)
	case *models.ToolCalls:
		ep.enterOutput(outputNone)
		for _, toolCall := range e.Items {
			ep.handleToolCallResult(toolCall)
		}
		ep.spin()
	}
}

// FinishCurrentOutput stops any active spinner and finalizes any in-progress
// output block (such as re-rendering buffered Markdown or closing ANSI styles).
func (ep *EventPrinter) FinishCurrentOutput() {
	ep.mu.Lock()
	defer ep.mu.Unlock()

	ep.stopSpinner()
	ep.enterOutput(outputNone)
}

type rewriteSpec struct {
	rawText     string
	markdown    string
	prefix      string
	prefixWidth int // visual columns of inline prefix on line 1 (0 if prefix ends with \n)
	extraCols   int // visual columns of raw header preceding rawText on line 1 (beyond badgeWidth)
	trimLeft    bool
	errLabel    string
}

func (ep *EventPrinter) rewriteTTY(spec rewriteSpec) bool {
	termWidth, leftOffset := ep.printer.Width(), ep.printer.IndentWidth()
	rendered, err := renderMarkdown(termWidth-leftOffset-spec.prefixWidth, spec.markdown, spec.trimLeft)
	if err != nil {
		slog.Error("failed to render output", "kind", spec.errLabel, "err", err)
		return false
	}
	lines := countTextLines(spec.rawText, termWidth, leftOffset, badgeWidth+leftOffset+spec.extraCols)
	clear := strings.Repeat(clearLine+up1Line, lines) + clearLine + "\r"
	ep.printer.Print(clear, spec.prefix, rendered, Reset, "\n")
	return true
}

func countTextLines(text string, termWidth, leftOffset, initialCol int) int {
	lines := 0
	col := initialCol
	normalize := func() {
		if termWidth > 0 && col > termWidth {
			lines += (col - 1) / termWidth
			col = ((col - 1) % termWidth) + 1
		}
	}
	normalize()
	for state, rest := xansi.NormalState, text; len(rest) > 0; {
		seq, w, size, nextState := xansi.DecodeSequence(rest, state, nil)
		state = nextState
		rest = rest[max(size, 1):]
		switch seq {
		case "\n":
			lines++
			fallthrough
		case "\r":
			col = leftOffset
			normalize()
		case "\t":
			col = ((col / 8) + 1) * 8
			if termWidth > 0 {
				col = min(col, termWidth)
			}
		default:
			if w == 0 {
				continue
			}
			if termWidth > 0 && col+w > termWidth {
				lines++
				col = w
			} else {
				col += w
			}
		}
	}
	return lines
}

func unmarshalJSON[T any](raw, label string) (T, bool) {
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		slog.Error("invalid JSON", "kind", label, "err", err)
		return v, false
	}
	return v, true
}

func formatCommandOutput(exitCode int, stderr, stdout string, result any) string {
	var sb strings.Builder
	if exitCode != 0 {
		fmt.Fprintf(&sb, "%s %v %s", bgRed, exitCode, Reset)
	}
	if stderr != "" {
		fmt.Fprintf(&sb, "%s %s %s", ColorRed, sanitizeTerminal(stderr), Reset)
	}
	if stdout != "" {
		if exitCode != 0 && stderr == "" {
			sb.WriteByte(' ')
		}
		sb.WriteString(sanitizeTerminal(stdout))
	}
	if result != nil {
		if bs, err := json.Marshal(result, json.Deterministic(true)); err == nil {
			if stdout != "" || stderr != "" {
				sb.WriteByte('\n')
			}
			sb.WriteString(sanitizeTerminal(string(bs)))
		}
	}
	return sb.String()
}

func (ep *EventPrinter) handleToolCallResult(toolCall *models.ToolCall) {
	printResult := func(s string) {
		ep.printer.Print(colorGreen, "< ", Reset, strings.TrimRightFunc(s, unicode.IsSpace), "\n")
	}
	switch toolCall.Name {
	case models.BashToolName:
		if out, ok := unmarshalJSON[models.BashOutput](toolCall.Result, "bash output"); ok {
			printResult(formatCommandOutput(out.ExitCode, out.Stderr, out.Stdout, nil))
			return
		}
	case models.LuaToolName:
		if out, ok := unmarshalJSON[models.LuaOutput](toolCall.Result, "lua output"); ok {
			printResult(formatCommandOutput(0, out.Stderr, out.Stdout, out.Result))
			return
		}
	case models.AgentToolName:
		if out, ok := unmarshalJSON[models.AgentOutput](toolCall.Result, "agent output"); ok {
			// Subagent output was already streamed interactively via SubagentObserver;
			// only roll its token usage into the parent total.
			ep.totalTokens.Add(out.Tokens)
			return
		}
	}
	printResult(sanitizeTerminal(toolCall.Result))
}

func (ep *EventPrinter) rewriteFnArgs() bool {
	rawArgs := ep.takeRewrite()
	toolName := ep.toolCallName
	ep.toolCallName = ""
	if rawArgs == "" {
		return false
	}
	var code, header string
	var prefixWidth int
	switch toolName {
	case models.BashToolName:
		in, ok := unmarshalJSON[models.BashInput](rawArgs, "bash input")
		if !ok {
			return false
		}
		code, header, prefixWidth = in.Command, colorBlue+"$ "+Reset, badgeWidth
	case models.LuaToolName:
		in, ok := unmarshalJSON[models.LuaInput](rawArgs, "lua input")
		if !ok {
			return false
		}
		code, header = in.Script, ColorPurple+"$ "+sanitizeTerminal(in.Name)+Reset+"\n"
	default:
		return false
	}
	return ep.rewriteTTY(rewriteSpec{
		rawText:     sanitizeTerminal(rawArgs),
		markdown:    fencedCodeBlock(toolName, sanitizeTerminal(code)),
		prefix:      header,
		prefixWidth: prefixWidth,
		extraCols:   len(toolName),
		trimLeft:    true,
		errLabel:    toolName + " code block",
	})
}
