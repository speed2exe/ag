package render

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"slices"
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

	hasObserver bool
	totalTokens models.TokenUsage
	spinStop    chan struct{}
	spinWG      sync.WaitGroup
}

// NewEventPrinter returns an EventPrinter writing to p.
func NewEventPrinter(p *Printer) *EventPrinter {
	return &EventPrinter{printer: p}
}

// SubagentObserver returns a callback compatible with app.TurnObserver that
// coordinates indented terminal rendering for nested subagent runs sharing this
// EventPrinter's Printer.
func (ep *EventPrinter) SubagentObserver() func() (func(models.Event), func(string)) {
	ep.mu.Lock()
	ep.hasObserver = true
	ep.mu.Unlock()
	var mu sync.Mutex
	stack := []*EventPrinter{ep}
	return func() (func(models.Event), func(string)) {
		mu.Lock()
		stack[len(stack)-1].FinishCurrentOutput()
		ep.printer.indent()
		child := NewEventPrinter(ep.printer)
		child.hasObserver = true
		stack = append(stack, child)
		mu.Unlock()

		done := false
		return child.Print, func(ctxID string) {
			mu.Lock()
			defer mu.Unlock()
			if done {
				return
			}
			done = true
			child.FinishCurrentOutput()
			ep.printer.ContextID(ctxID)
			ep.printer.unIndent()
			if idx := slices.Index(stack, child); idx != -1 {
				stack = slices.Delete(stack, idx, idx+1)
			}
		}
	}
}

func (ep *EventPrinter) spin() {
	if !ep.printer.IsTTY() || ep.spinStop != nil {
		return
	}
	stop := make(chan struct{})
	ep.spinStop = stop
	start := time.Now()
	ep.spinWG.Go(func() {
		ticker := time.NewTicker(spinnerInterval)
		defer ticker.Stop()
		printElapsed := func(suffix string) {
			ep.printer.Print("\r", clearLine, colorYellow,
				"[Elapsed: ", time.Since(start).Truncate(time.Millisecond).String(), "]",
				reset, suffix)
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
	})
}

func (ep *EventPrinter) stopSpinner() {
	if ep.spinStop != nil {
		close(ep.spinStop)
		ep.spinWG.Wait()
		ep.spinStop = nil
	}
}

func badge(bgColor string) string {
	return bgColor + " " + reset + " "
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
			ep.printer.Print(reset, "\n")
		}
	case outputText, outputSummary:
		if text := ep.takeRewrite(); text == "" || !ep.rewriteTTY(rewriteSpec{
			rawText:       text,
			markdown:      text,
			prefix:        badge(bgWhite),
			prefixWidth:   badgeWidth,
			rawPrefixCols: badgeWidth,
			errLabel:      "markdown",
		}) {
			ep.printer.Print("\n")
		}
	case outputFnArgs:
		if !ep.rewriteFnArgs() {
			ep.printer.Print(reset, "\n")
		}
	case outputReasoning, outputErr:
		ep.printer.Print(reset, "\n")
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
		ep.enterOutput(outputErr, badge(bgRed), colorRed)
		ep.printer.Print(sanitizeTerminal(e.Err))
	case *models.Spin:
		ep.enterOutput(outputNone)
		ep.spin()
	case *models.Log:
		ep.enterOutput(outputNone)
		bg, fg := bgYellow, colorYellow
		if e.Warn {
			bg, fg = bgRed, colorRed
		}
		ep.printer.Print(badge(bg), fg, sanitizeTerminal(e.Text), reset, "\n")
	case *models.TokenUsage:
		ep.enterOutput(outputNone)
		ep.totalTokens.Add(*e)
		ep.printer.Print(badge(bgYellow), colorYellow,
			"tokens "+formatTokens(*e)+" | total "+formatTokens(ep.totalTokens),
			reset, "\n",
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
	rawText       string
	markdown      string
	prefix        string
	prefixWidth   int // visual columns of inline prefix on line 1 (0 if prefix ends with \n)
	rawPrefixCols int // visual columns of raw header preceding rawText on line 1
	trimLeft      bool
	errLabel      string
}

func (ep *EventPrinter) rewriteTTY(spec rewriteSpec) bool {
	termWidth, termHeight := ep.printer.size()
	leftOffset := ep.printer.indentWidth()
	lines := countTextLines(spec.rawText, termWidth, leftOffset, leftOffset+spec.rawPrefixCols)
	if termHeight > 0 && lines >= termHeight {
		return false
	}
	rendered, err := renderMarkdown(termWidth-leftOffset-spec.prefixWidth, spec.markdown, spec.trimLeft)
	if err != nil {
		slog.Error("failed to render output", "kind", spec.errLabel, "err", err)
		return false
	}
	clear := strings.Repeat(clearLine+up1Line, lines) + clearLine + "\r"
	if rendered == "" {
		ep.printer.Print(clear)
		return true
	}
	ep.printer.Print(clear, spec.prefix, rendered, reset, "\n")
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

func unmarshalJSON[T any](raw string) (T, error) {
	var v T
	err := json.Unmarshal([]byte(raw), &v)
	return v, err
}

func formatCommandOutput(exitCode int, stderr, stdout string, result any) string {
	var sb strings.Builder
	if exitCode != 0 {
		fmt.Fprintf(&sb, "%s %v %s", bgRed, exitCode, reset)
	}
	if stderr = strings.TrimRightFunc(sanitizeTerminal(stderr), unicode.IsSpace); stderr != "" {
		fmt.Fprintf(&sb, "%s %s %s", colorRed, stderr, reset)
	}
	if stdout != "" {
		if exitCode != 0 && stderr == "" {
			sb.WriteByte(' ')
		}
		sb.WriteString(sanitizeTerminal(stdout))
	}
	if result != nil {
		if bs, err := json.Marshal(result, json.Deterministic(true)); err == nil {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(sanitizeTerminal(string(bs)))
		}
	}
	return sb.String()
}

func (ep *EventPrinter) handleToolCallResult(toolCall *models.ToolCall) {
	printResult := func(s string) {
		ep.printer.Print(colorGreen, "< ", reset, strings.TrimRightFunc(s, unicode.IsSpace), "\n")
	}
	switch toolCall.Name {
	case models.BashToolName:
		if out, err := unmarshalJSON[models.BashOutput](toolCall.Result); err == nil {
			printResult(formatCommandOutput(out.ExitCode, out.Stderr, out.Stdout, nil))
			return
		}
	case models.LuaToolName:
		if out, err := unmarshalJSON[models.LuaOutput](toolCall.Result); err == nil {
			printResult(formatCommandOutput(0, out.Stderr, out.Stdout, out.Result))
			return
		}
	case models.AgentToolName:
		if out, err := unmarshalJSON[models.AgentOutput](toolCall.Result); err == nil {
			ep.totalTokens.Add(out.Tokens)
			if !ep.hasObserver {
				if out.Error != "" {
					printResult(sanitizeTerminal(out.Error))
				} else if out.LastResponseText != "" {
					printResult(sanitizeTerminal(out.LastResponseText))
				}
			}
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
		in, err := unmarshalJSON[models.BashInput](rawArgs)
		if err != nil {
			slog.Error("invalid JSON", "kind", "bash input", "err", err)
			return false
		}
		code, header, prefixWidth = in.Command, colorBlue+"$ "+reset, badgeWidth
	case models.LuaToolName:
		in, err := unmarshalJSON[models.LuaInput](rawArgs)
		if err != nil {
			slog.Error("invalid JSON", "kind", "lua input", "err", err)
			return false
		}
		code, header = in.Script, colorPurple+"$ "+sanitizeTerminal(in.Name)+reset+"\n"
	default:
		return false
	}
	if strings.TrimSpace(code) == "" {
		return false
	}
	return ep.rewriteTTY(rewriteSpec{
		rawText:       sanitizeTerminal(rawArgs),
		markdown:      fencedCodeBlock(toolName, sanitizeTerminal(code)),
		prefix:        header,
		prefixWidth:   prefixWidth,
		rawPrefixCols: badgeWidth + len(toolName),
		trimLeft:      prefixWidth > 0,
		errLabel:      toolName + " code block",
	})
}
