package render

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"unicode"

	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
)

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
	rawArgs, overflow := ep.takeRewrite()
	toolName := ep.toolCallName
	ep.toolCallName = ""

	if ep.printer.IsTTY() && !overflow {
		var code, header string
		switch toolName {
		case models.BashToolName:
			if input, ok := unmarshalJSON[models.BashInput](rawArgs, "bash_command input"); ok {
				code, header = input.Command, printer.ColorBlue+"$ "+printer.Reset
			}
		case models.LuaToolName:
			if input, ok := unmarshalJSON[models.LuaInput](rawArgs, "lua input"); ok {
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
