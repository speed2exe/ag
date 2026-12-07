package render

import (
	"fmt"
	"sync"
	"time"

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

	textBuf         boundedBuffer
	toolCallName    string
	toolCallArgsBuf boundedBuffer

	totalTokens models.TokenUsage

	stopSpin chan struct{}
	spinWG   sync.WaitGroup
}

// NewEventPrinter returns an EventPrinter writing to p.
func NewEventPrinter(p *printer.Printer) *EventPrinter {
	return &EventPrinter{printer: p}
}

func (ep *EventPrinter) effectiveTerminalWidth() int {
	if w := ep.printer.Width(); w > 0 {
		return w
	}
	return terminalWidth()
}

func (ep *EventPrinter) spin() {
	if !ep.printer.IsTTY() || ep.stopSpin != nil {
		return
	}

	ep.printer.Flush()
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
				ep.printer.Flush()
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
	if len(trailing) == 0 {
		ep.printer.Print(bgColor, " ", printer.Reset, " ")
		return
	}
	args := make([]string, 0, 4+len(trailing))
	args = append(args, bgColor, " ", printer.Reset, " ")
	args = append(args, trailing...)
	ep.printer.Print(args...)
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
			ep.textBuf.append(safe, maxRewriteBufBytes)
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
			ep.toolCallArgsBuf.append(e.Args, maxRewriteBufBytes)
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
		text, overflow := ep.textBuf.take()
		if !ep.printer.IsTTY() || overflow {
			ep.printer.Print("\n")
			return
		}
		termWidth, leftOffset := ep.effectiveTerminalWidth(), ep.printer.IndentWidth()
		if rendered, err := renderText(termWidth-leftOffset, text); err != nil {
			log.Errorf("failed to render markdown: %v", err)
			ep.printer.Print("\n")
		} else {
			ep.replaceOutput(text, termWidth, leftOffset, badgeWidth+leftOffset,
				rendered, printer.BgWhite, " ", printer.Reset, " ")
		}
	case outputFnArgs:
		ep.finishFnArgs()
	case outputReasoning, outputErr:
		ep.printer.Print(printer.Reset, "\n")
	default:
		panic(fmt.Sprintf("unsupported output kind: %v", prev))
	}
}
