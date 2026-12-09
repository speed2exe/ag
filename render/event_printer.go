package render

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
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
	printer *printer.Printer

	currentOutput outputKind

	rewriteBuf      strings.Builder
	rewriteOverflow bool
	toolCallName    string

	totalTokens models.TokenUsage

	stopSpin chan struct{}
	spinWG   sync.WaitGroup
}

// NewEventPrinter returns an EventPrinter writing to p.
func NewEventPrinter(p *printer.Printer) *EventPrinter {
	return &EventPrinter{printer: p}
}

func (ep *EventPrinter) spin() {
	if !ep.printer.IsTTY() || ep.stopSpin != nil {
		return
	}

	stop := make(chan struct{})
	ep.stopSpin = stop

	start := time.Now()
	ep.spinWG.Go(func() {
		ticker := time.NewTicker(spinnerInterval)
		defer ticker.Stop()
		elapsed := func() string {
			return fmt.Sprintf("\r[Elapsed: %s]", time.Since(start).Truncate(time.Millisecond))
		}
		for {
			select {
			case <-stop:
				ep.printer.Print(printer.ClearLine, printer.ColorYellow, elapsed(), printer.Reset, "\n")
				return
			case <-ticker.C:
				ep.printer.Print(printer.ClearLine, printer.ColorYellow, elapsed(), printer.Reset)
			}
		}
	})
}

// stopSpinner signals the spinner goroutine to stop and waits for it to
// finish. Safe to call multiple times; only the first call has any effect.
func (ep *EventPrinter) stopSpinner() {
	if ep.stopSpin == nil {
		return
	}
	close(ep.stopSpin)
	ep.spinWG.Wait()
	ep.stopSpin = nil
}

func badge(bgColor string) string {
	return bgColor + " " + printer.Reset + " "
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

func (ep *EventPrinter) takeRewrite() (string, bool) {
	text, ok := ep.rewriteBuf.String(), ep.printer.IsTTY() && !ep.rewriteOverflow
	ep.rewriteBuf.Reset()
	ep.rewriteOverflow = false
	return text, ok
}

func (ep *EventPrinter) enterOutput(next outputKind) bool {
	prev := ep.currentOutput
	isNew := prev != next || next == outputFnCall
	ep.currentOutput = next
	if isNew {
		ep.finishOutput(prev, next)
	}
	return isNew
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
		if ep.enterOutput(outputText) {
			ep.printer.Print(badge(printer.BgWhite))
		}
		safe := sanitizeTerminal(e.Text)
		ep.appendRewrite(safe)
		ep.printer.Print(safe)
	case *models.OutputReasoning:
		if ep.enterOutput(outputReasoning) {
			ep.printer.Print(badge(printer.BgBrightBlack), printer.ColorBrightBlack)
		}
		ep.printer.Print(sanitizeTerminal(e.Reasoning))
	case *models.OutputFnCall:
		ep.enterOutput(outputFnCall)
		ep.toolCallName = e.Name
		ep.printer.Print(printer.ColorBlue, "$ ", printer.ColorGreen, sanitizeTerminal(e.Name))
	case *models.OutputFnArgs:
		if ep.enterOutput(outputFnArgs) {
			ep.printer.Print(printer.ColorCyan)
		}
		if ep.toolCallName == models.BashToolName || ep.toolCallName == models.LuaToolName {
			ep.appendRewrite(e.Args)
		}
		ep.printer.Print(sanitizeTerminal(e.Args))
	case *models.OutputErr:
		if ep.enterOutput(outputErr) {
			ep.printer.Print(badge(printer.BgRed), printer.ColorRed)
		}
		ep.printer.Print(sanitizeTerminal(e.Err))
	case *models.Spin:
		ep.enterOutput(outputNone)
		ep.spin()
	case *models.Log:
		ep.enterOutput(outputNone)
		bg, fg := printer.BgYellow, printer.ColorYellow
		if e.Kind == models.LogWarn {
			bg, fg = printer.BgRed, printer.ColorRed
		}
		ep.printer.Print(badge(bg), fg, sanitizeTerminal(e.Text), printer.Reset, "\n")
	case *models.TokenUsage:
		ep.enterOutput(outputNone)
		ep.totalTokens.Add(*e)
		ep.printer.Print(badge(printer.BgYellow), printer.ColorYellow,
			fmt.Sprintf("tokens in: %d (cached: %d) out: %d (reasoning: %d) | total in: %d (cached: %d) out: %d (reasoning: %d)",
				e.InputTokens, e.InputTokensCached, e.OutputTokens, e.OutputTokensReasoning,
				ep.totalTokens.InputTokens, ep.totalTokens.InputTokensCached, ep.totalTokens.OutputTokens, ep.totalTokens.OutputTokensReasoning),
			printer.Reset, "\n",
		)
	case *models.ToolCalls:
		ep.enterOutput(outputNone)
		for _, toolCall := range e.Items {
			ep.handleToolCallResult(toolCall)
		}
		ep.spin()
	default:
		ep.enterOutput(outputNone)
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

func (ep *EventPrinter) finishOutput(prev, next outputKind) {
	switch prev {
	case outputNone:
	case outputFnCall:
		if next != outputFnArgs {
			ep.toolCallName = ""
			ep.printer.Print(printer.Reset, "\n")
		}
	case outputText:
		if text, ok := ep.takeRewrite(); ok && ep.rewriteTTY(
			text, 0,
			func(w int) (string, error) { return renderText(w, text) },
			"markdown", badge(printer.BgWhite),
		) {
			return
		}
		ep.printer.Print("\n")
	case outputFnArgs:
		ep.finishFnArgs()
	case outputReasoning, outputErr:
		ep.printer.Print(printer.Reset, "\n")
	}
}

func (ep *EventPrinter) rewriteTTY(
	rawText string,
	extraCols int,
	renderFn func(width int) (string, error),
	errLabel string,
	prefix string,
) bool {
	termWidth, leftOffset := ep.printer.Width(), ep.printer.IndentWidth()
	rendered, err := renderFn(termWidth - leftOffset)
	if err != nil {
		log.Errorf("failed to render %s: %v", errLabel, err)
		return false
	}
	lines := countTextLines(rawText, termWidth, leftOffset, badgeWidth+leftOffset+extraCols)
	clear := strings.Repeat(printer.ClearLine+printer.Up1Line, lines) + printer.ClearLine + "\r"
	ep.printer.Print(clear, prefix, rendered, printer.Reset, "\n")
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
		case "\n", "\r":
			if seq == "\n" {
				lines++
			}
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
		log.Errorf("invalid %s JSON: %v", label, err)
		return v, false
	}
	return v, true
}

func formatCommandOutput(exitCode int, stderr, stdout string, result any) string {
	var sb strings.Builder
	if exitCode != 0 {
		fmt.Fprintf(&sb, "%s %v %s", printer.BgRed, exitCode, printer.Reset)
	}
	if stderr != "" {
		fmt.Fprintf(&sb, "%s %s %s", printer.ColorRed, sanitizeTerminal(stderr), printer.Reset)
	}
	sb.WriteString(sanitizeTerminal(stdout))
	if result != nil {
		if stdout != "" {
			sb.WriteByte('\n')
		}
		if encoded, err := json.Marshal(result, json.Deterministic(true)); err != nil {
			log.Errorf("failed to marshal Lua result: %v", err)
		} else {
			sb.WriteString(sanitizeTerminal(string(encoded)))
		}
	}
	return sb.String()
}

func (ep *EventPrinter) handleToolCallResult(toolCall *models.ToolCall) {
	formatted, ok := "", false
	switch toolCall.Name {
	case models.LuaToolName:
		if out, parsed := unmarshalJSON[models.LuaOutput](toolCall.Result, "lua output"); parsed {
			formatted, ok = formatCommandOutput(0, out.Stderr, out.Stdout, out.Result), true
		}
	case models.BashToolName:
		if out, parsed := unmarshalJSON[models.BashOutput](toolCall.Result, "bash_command output"); parsed {
			formatted, ok = formatCommandOutput(out.ExitCode, out.Stderr, out.Stdout, nil), true
		}
	case models.AgentToolName:
		if out, parsed := unmarshalJSON[models.AgentOutput](toolCall.Result, "agent output"); parsed {
			// Subagent output was already streamed interactively via SubagentObserver;
			// only roll its token usage into the parent total.
			ep.totalTokens.Add(out.Tokens)
			return
		}
	}
	if !ok {
		formatted = sanitizeTerminal(toolCall.Result)
	}
	ep.printer.Print(printer.ColorGreen, "< ", printer.Reset, strings.TrimRightFunc(formatted, unicode.IsSpace), "\n")
}

func (ep *EventPrinter) finishFnArgs() {
	rawArgs, ok := ep.takeRewrite()
	toolName := ep.toolCallName
	ep.toolCallName = ""

	if ok {
		var code, header string
		switch toolName {
		case models.BashToolName:
			if input, parsed := unmarshalJSON[models.BashInput](rawArgs, "bash_command input"); parsed {
				code, header = input.Command, printer.ColorBlue+"$ "+printer.Reset
			}
		case models.LuaToolName:
			if input, parsed := unmarshalJSON[models.LuaInput](rawArgs, "lua input"); parsed {
				code, header = input.Script, printer.ColorPurple+"$ "+sanitizeTerminal(input.Name)+printer.Reset+"\n"
			}
		}
		if header != "" && ep.rewriteTTY(
			sanitizeTerminal(rawArgs),
			len(toolName),
			func(w int) (string, error) {
				return renderMarkdown(w, fencedCodeBlock(toolName, sanitizeTerminal(code)), true)
			},
			toolName+" code block",
			header,
		) {
			return
		}
	}
	ep.printer.Print(printer.Reset, "\n")
}
