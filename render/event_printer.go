package render

import (
	"fmt"
	"strings"
	"sync"
	"time"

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

	rewriteBuf   boundedBuffer
	toolCallName string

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

func (ep *EventPrinter) printBadge(bgColor string, trailing ...string) {
	ep.printer.Print(append([]string{bgColor, " ", printer.Reset, " "}, trailing...)...)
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
			ep.printBadge(printer.BgWhite)
		}
		safe := sanitizeTerminal(e.Text)
		if ep.printer.IsTTY() {
			ep.rewriteBuf.append(safe)
		}
		ep.printer.Print(safe)
	case *models.OutputReasoning:
		if ep.enterOutput(outputReasoning) {
			ep.printBadge(printer.BgBrightBlack, printer.ColorBrightBlack)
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
		safe := sanitizeTerminal(e.Args)
		if ep.printer.IsTTY() && (ep.toolCallName == models.BashToolName || ep.toolCallName == models.LuaToolName) {
			ep.rewriteBuf.append(e.Args)
		}
		ep.printer.Print(safe)
	case *models.OutputErr:
		if ep.enterOutput(outputErr) {
			ep.printBadge(printer.BgRed, printer.ColorRed)
		}
		ep.printer.Print(sanitizeTerminal(e.Err))
	case *models.Spin:
		ep.enterOutput(outputNone)
		ep.spin()
	case *models.Log:
		ep.enterOutput(outputNone)
		safe := sanitizeTerminal(e.Text)
		if e.Kind == models.LogWarn {
			ep.printBadge(printer.BgRed, printer.ColorRed, safe, printer.Reset, "\n")
		} else {
			ep.printBadge(printer.BgYellow, printer.ColorYellow, safe, printer.Reset, "\n")
		}
	case *models.TokenUsage:
		ep.enterOutput(outputNone)
		ep.accumulatePrint(e)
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

func (ep *EventPrinter) accumulatePrint(usage *models.TokenUsage) {
	ep.totalTokens.Add(*usage)
	ep.printBadge(printer.BgYellow, printer.ColorYellow,
		fmt.Sprintf("tokens in: %d (cached: %d) out: %d (reasoning: %d) | total in: %d (cached: %d) out: %d (reasoning: %d)",
			usage.InputTokens, usage.InputTokensCached, usage.OutputTokens, usage.OutputTokensReasoning,
			ep.totalTokens.InputTokens, ep.totalTokens.InputTokensCached, ep.totalTokens.OutputTokens, ep.totalTokens.OutputTokensReasoning),
		printer.Reset, "\n",
	)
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
		text, overflow := ep.rewriteBuf.take()
		if ep.printer.IsTTY() && !overflow && ep.rewriteTTY(
			text, badgeWidth+ep.printer.IndentWidth(),
			func(w int) (string, error) { return renderText(w, text) },
			"markdown", printer.BgWhite, " ", printer.Reset, " ",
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
	initialCol int,
	renderFn func(width int) (string, error),
	errLabel string,
	prefix ...string,
) bool {
	termWidth, leftOffset := ep.printer.Width(), ep.printer.IndentWidth()
	rendered, err := renderFn(termWidth - leftOffset)
	if err != nil {
		log.Errorf("failed to render %s: %v", errLabel, err)
		return false
	}
	lines := countTextLines(rawText, termWidth, leftOffset, initialCol)
	args := make([]string, 0, len(prefix)+4)
	args = append(args, strings.Repeat(printer.ClearLine+printer.Up1Line, lines)+printer.ClearLine+"\r")
	args = append(args, prefix...)
	args = append(args, rendered, printer.Reset, "\n")
	ep.printer.Print(args...)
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
