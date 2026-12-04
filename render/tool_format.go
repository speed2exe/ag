package render

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/mattn/go-runewidth"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
)

// boundedBuffer accumulates streaming text up to maxBytes for in-place
// terminal re-rendering, discarding buffered content if the limit is exceeded.
type boundedBuffer struct {
	buf      strings.Builder
	overflow bool
}

func (b *boundedBuffer) append(s string, maxBytes int) {
	if b.overflow {
		return
	}
	if b.buf.Len()+len(s) <= maxBytes {
		b.buf.WriteString(s)
		return
	}
	b.buf.Reset()
	b.overflow = true
}

func (b *boundedBuffer) take() (string, bool) {
	text := b.buf.String()
	overflow := b.overflow
	b.buf.Reset()
	b.overflow = false
	return text, overflow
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
	switch toolCall.Name {
	case models.LuaToolName:
		if out, ok := unmarshalJSON[models.LuaOutput](toolCall.Result, "lua output"); ok {
			ep.printToolResult(formatCommandOutput(0, out.Stderr, out.Stdout, out.Result))
			return
		}
	case models.BashToolName:
		if out, ok := unmarshalJSON[models.BashOutput](toolCall.Result, "bash_command output"); ok {
			ep.printToolResult(formatCommandOutput(out.ExitCode, out.Stderr, out.Stdout, nil))
			return
		}
	case models.AgentToolName:
		if out, ok := unmarshalJSON[models.AgentOutput](toolCall.Result, "agent output"); ok {
			// Subagent output was already streamed interactively via SubagentObserver;
			// only roll its token usage into the parent total.
			ep.totalTokens.Add(models.TokenUsage{
				InputTokens:           out.TotalInputTokens,
				InputTokensCached:     out.TotalInputTokensCached,
				OutputTokens:          out.TotalOutputTokens,
				OutputTokensReasoning: out.TotalOutputTokensReasoning,
			})
			return
		}
	}
	ep.printToolResult(sanitizeTerminal(toolCall.Result))
}

func (ep *EventPrinter) finishFnArgs() {
	rawArgs, overflow := ep.toolCallArgsBuf.take()
	toolName := ep.toolCallName
	ep.toolCallName = ""

	if !ep.printer.IsTTY() || overflow {
		ep.printer.Print(printer.Reset, "\n")
		return
	}

	var rendered bool
	printedArgs := sanitizeTerminal(rawArgs)
	switch toolName {
	case models.BashToolName:
		if input, ok := unmarshalJSON[models.BashInput](rawArgs, "bash_command input"); ok {
			rendered = ep.renderCodeArgs("bash", models.BashToolName, printedArgs, sanitizeTerminal(input.Command),
				printer.ColorBlue, "$ ", printer.Reset)
		}
	case models.LuaToolName:
		if input, ok := unmarshalJSON[models.LuaInput](rawArgs, "lua input"); ok {
			rendered = ep.renderCodeArgs("lua", models.LuaToolName, printedArgs, sanitizeTerminal(input.Script),
				printer.ColorPurple, "$ ", sanitizeTerminal(input.Name), printer.Reset, "\n")
		}
	}
	if !rendered {
		ep.printer.Print(printer.Reset, "\n")
	}
}

func (ep *EventPrinter) renderCodeArgs(lang, toolName, rawArgs, code string, header ...string) bool {
	termWidth, leftOffset := ep.effectiveTerminalWidth(), ep.printer.IndentWidth()
	rendered, err := renderCodeBlock(lang, termWidth-leftOffset, code)
	if err != nil {
		log.Errorf("failed to render %s code block: %v", lang, err)
		return false
	}
	ep.replaceOutput(rawArgs, termWidth, leftOffset, badgeWidth+leftOffset+runewidth.StringWidth(toolName),
		slices.Concat(header, []string{rendered, printer.Reset})...)
	return true
}
