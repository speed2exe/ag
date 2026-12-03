package render

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mattn/go-runewidth"
	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
)

const (
	spinnerInterval = 177 * time.Millisecond
	indentSpaces    = 2 // visual columns per printer.Printer indent level
	badgeWidth      = 2 // visual columns of leading badge ("  " or "$ ")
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

func classifyOutput(event models.Event) outputKind {
	switch event.(type) {
	case *models.OutputText:
		return outputText
	case *models.OutputReasoning:
		return outputReasoning
	case *models.OutputFnCall:
		return outputFnCall
	case *models.OutputFnArgs:
		return outputFnArgs
	case *models.OutputErr:
		return outputErr
	default:
		return outputNone
	}
}

// EventPrinter renders a stream of models.Event items to a terminal Printer,
// re-rendering completed Markdown and bash/lua code blocks in place, managing
// an elapsed-time spinner, and accumulating token usage across turns.
//
// Callers must invoke FinishCurrentOutput once an event stream ends so any
// buffered output is finalized and the spinner goroutine is stopped.
// EventPrinter is not safe for concurrent Print calls from multiple goroutines.
type EventPrinter struct {
	printer *printer.Printer

	currentOutput outputKind

	textBuf         strings.Builder
	toolCallName    string
	toolCallArgsBuf strings.Builder

	// Cumulative token counts across all TokenUsage events and completed subagents.
	TotalInputTokens           int
	TotalInputTokensCached     int
	TotalOutputTokens          int
	TotalOutputTokensReasoning int

	stopSpin chan struct{}
	spinWG   sync.WaitGroup
}

// NewEventPrinter returns an EventPrinter writing to p.
func NewEventPrinter(p *printer.Printer) *EventPrinter {
	return &EventPrinter{printer: p}
}

func (ep *EventPrinter) spin() {
	if ep.stopSpin != nil {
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
	args := make([]string, 0, 4+len(trailing))
	args = append(args, bgColor, " ", printer.Reset, " ")
	args = append(args, trailing...)
	ep.printer.Print(args...)
}

// Print renders a single streaming event to the underlying printer.
func (ep *EventPrinter) Print(event models.Event) {
	ep.stopSpinner()

	prev := ep.currentOutput
	ep.currentOutput = classifyOutput(event)

	isNew := prev != ep.currentOutput || ep.currentOutput == outputFnCall
	if isNew {
		ep.finishOutput(prev, ep.currentOutput)
	}

	switch e := event.(type) {
	case *models.OutputText:
		if isNew {
			ep.printBadge(printer.BgWhite)
		}
		ep.textBuf.WriteString(e.Text)
		ep.printer.Print(e.Text)
	case *models.OutputReasoning:
		if isNew {
			ep.printBadge(printer.BgBrightBlack, printer.ColorBrightBlack)
		}
		ep.printer.Print(e.Reasoning)
	case *models.OutputFnCall:
		ep.toolCallName = e.Name
		ep.printer.Print(printer.ColorBlue, "$ ", printer.ColorGreen, e.Name)
	case *models.OutputFnArgs:
		if isNew {
			ep.printer.Print(printer.ColorCyan)
		}
		if ep.toolCallName == consts.BashToolName || ep.toolCallName == consts.LuaToolName {
			ep.toolCallArgsBuf.WriteString(e.Args)
		}
		ep.printer.Print(e.Args)
	case *models.OutputErr:
		if isNew {
			ep.printBadge(printer.BgRed, printer.ColorRed)
		}
		ep.printer.Print(e.Err)
	case *models.Spin:
		ep.spin()
	case *models.Log:
		ep.printBadge(printer.BgYellow, printer.ColorYellow, e.Text, printer.Reset, "\n")
	case *models.TokenUsage:
		ep.accumulatePrint(e)
	case *models.ToolCalls:
		for _, toolCall := range e.Items {
			ep.printToolCallResult(toolCall)
		}
		ep.spin()
	}
}

func (ep *EventPrinter) accumulatePrint(usage *models.TokenUsage) {
	ep.TotalInputTokens += usage.InputTokens
	ep.TotalInputTokensCached += usage.InputTokensCached
	ep.TotalOutputTokens += usage.OutputTokens
	ep.TotalOutputTokensReasoning += usage.OutputTokensReasoning

	ep.printBadge(printer.BgYellow, printer.ColorYellow,
		fmt.Sprintf("tokens in: %d (cached: %d) out: %d (reasoning: %d) | total in: %d (cached: %d) out: %d (reasoning: %d)\n",
			usage.InputTokens, usage.InputTokensCached, usage.OutputTokens, usage.OutputTokensReasoning,
			ep.TotalInputTokens, ep.TotalInputTokensCached, ep.TotalOutputTokens, ep.TotalOutputTokensReasoning),
		printer.Reset,
	)
}

// FinishCurrentOutput stops any active spinner and finalizes any in-progress
// output block (such as re-rendering buffered Markdown or closing ANSI styles).
func (ep *EventPrinter) FinishCurrentOutput() {
	ep.stopSpinner()
	prev := ep.currentOutput
	ep.currentOutput = outputNone
	ep.finishOutput(prev, outputNone)
}

func unmarshalJSON[T any](raw, label string) (T, bool) {
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		log.Errorf("invalid %s JSON: %v", label, err)
		return v, false
	}
	return v, true
}

func (ep *EventPrinter) printToolResult(resultStr string) {
	ep.printer.Print(printer.ColorGreen, "< ", printer.Reset, strings.TrimRightFunc(resultStr, unicode.IsSpace), "\n")
}

func (ep *EventPrinter) printToolCallResult(toolCall *models.ToolCall) {
	switch toolCall.Name {
	case consts.LuaToolName:
		luaOutput, ok := unmarshalJSON[models.LuaOutput](toolCall.Result, "lua output")
		if !ok {
			ep.printToolResult(toolCall.Result)
			return
		}
		var sb strings.Builder
		if luaOutput.Stderr != "" {
			fmt.Fprintf(&sb, "%s %s %s", printer.ColorRed, luaOutput.Stderr, printer.Reset)
		}
		sb.WriteString(luaOutput.Stdout)
		if luaOutput.Result != nil {
			if luaOutput.Stdout != "" {
				sb.WriteByte('\n')
			}
			if result, err := json.Marshal(luaOutput.Result); err != nil {
				log.Errorf("failed to marshal Lua result: %v", err)
			} else {
				sb.Write(result)
			}
		}
		ep.printToolResult(sb.String())

	case consts.BashToolName:
		bashOutput, ok := unmarshalJSON[models.BashOutput](toolCall.Result, "bash_command output")
		if !ok {
			ep.printToolResult(toolCall.Result)
			return
		}
		var sb strings.Builder
		if bashOutput.ExitCode != 0 {
			fmt.Fprintf(&sb, "%s %v %s", printer.BgRed, bashOutput.ExitCode, printer.Reset)
		}
		if bashOutput.Stderr != "" {
			fmt.Fprintf(&sb, "%s %s %s", printer.ColorRed, bashOutput.Stderr, printer.Reset)
		}
		sb.WriteString(bashOutput.Stdout)
		ep.printToolResult(sb.String())

	case consts.AgentToolName:
		agentOutput, ok := unmarshalJSON[models.AgentOutput](toolCall.Result, "agent output")
		if !ok {
			ep.printToolResult(toolCall.Result)
			return
		}
		ep.TotalInputTokens += agentOutput.TotalInputTokens
		ep.TotalInputTokensCached += agentOutput.TotalInputTokensCached
		ep.TotalOutputTokens += agentOutput.TotalOutputTokens
		ep.TotalOutputTokensReasoning += agentOutput.TotalOutputTokensReasoning

	default:
		ep.printToolResult(toolCall.Result)
	}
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
		text := ep.textBuf.String()
		ep.textBuf.Reset()
		termWidth := GetTerminalWidth()
		leftOffset := ep.printer.GetIndent() * indentSpaces
		if rendered, err := RenderText(termWidth-leftOffset, text); err != nil {
			log.Errorf("failed to render markdown: %v", err)
		} else {
			ep.printer.Print(clearLines(countTextLines(text, termWidth, leftOffset, badgeWidth+leftOffset)))
			ep.printBadge(printer.BgWhite, rendered)
		}
		ep.printer.Print("\n")
	case outputFnArgs:
		ep.finishFnArgs()
	case outputReasoning, outputErr:
		ep.printer.Print(printer.Reset, "\n")
	default:
		panic(fmt.Sprintf("unsupported output kind: %v", prev))
	}
}

func (ep *EventPrinter) finishFnArgs() {
	rawArgs := ep.toolCallArgsBuf.String()
	ep.toolCallArgsBuf.Reset()
	toolName := ep.toolCallName
	ep.toolCallName = ""

	switch toolName {
	case consts.BashToolName:
		input, ok := unmarshalJSON[models.BashInput](rawArgs, "bash_command input")
		if !ok {
			ep.printer.Print(printer.Reset, "\n")
			return
		}
		ep.renderCodeArgs("bash", consts.BashToolName, rawArgs, input.Command,
			printer.ColorBlue, "$ ", printer.Reset)

	case consts.LuaToolName:
		input, ok := unmarshalJSON[models.LuaInput](rawArgs, "lua input")
		if !ok {
			ep.printer.Print(printer.Reset, "\n")
			return
		}
		ep.renderCodeArgs("lua", consts.LuaToolName, rawArgs, input.Script,
			printer.ColorPurple, "$ ", input.Name, printer.Reset, "\n")

	default:
		ep.printer.Print(printer.Reset, "\n")
	}
}

func (ep *EventPrinter) renderCodeArgs(lang, toolName, rawArgs, code string, header ...string) {
	termWidth := GetTerminalWidth()
	leftOffset := ep.printer.GetIndent() * indentSpaces
	rendered, err := RenderCodeBlock(lang, termWidth-leftOffset, code)
	if err != nil {
		log.Errorf("failed to render %s code block: %v", lang, err)
		ep.printer.Print(printer.Reset, "\n")
		return
	}
	lines := countTextLines(rawArgs, termWidth, leftOffset, badgeWidth+leftOffset+runewidth.StringWidth(toolName))
	parts := make([]string, 0, len(header)+3)
	parts = append(parts, clearLines(lines))
	parts = append(parts, header...)
	parts = append(parts, rendered, "\n")
	ep.printer.Print(parts...)
}

func clearLines(count int) string {
	return strings.Repeat(printer.ClearLine+printer.Up1Line, count) + printer.ClearLine + "\r"
}

func countTextLines(text string, termWidth, leftOffset, initialCol int) int {
	lines := 0
	col := initialCol
	for _, r := range text {
		if r == '\n' {
			lines++
			col = leftOffset
			continue
		}
		w := runewidth.RuneWidth(r)
		if termWidth > 0 && col+w > termWidth {
			lines++
			col = w
		} else {
			col += w
		}
	}
	return lines
}
