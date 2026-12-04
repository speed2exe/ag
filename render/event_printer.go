package render

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
)

const (
	spinnerInterval    = 177 * time.Millisecond
	badgeWidth         = 2          // visual columns of leading badge ("  " or "$ ")
	maxRewriteBufBytes = 256 * 1024 // skip in-place rewrite above 256 KiB
)

// sanitizeTerminal strips ANSI/OSC/CSI/DCS escape sequences and dangerous C0/C1
// control characters from untrusted LLM/tool text while preserving newlines,
// tabs, and printable runes.
func sanitizeTerminal(s string) string {
	s = xansi.Strip(s)
	var b strings.Builder
	modified := false
	for i, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if !modified {
				modified = true
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			continue
		}
		if modified {
			b.WriteRune(r)
		}
	}
	if modified {
		return b.String()
	}
	return s
}

// sanitizeRenderedANSI strips non-SGR escape sequences (OSC, DCS, APC, PM, SOS,
// non-SGR CSI, 2-byte/nF ESC sequences, bare ESC, and C1 escape sequences) and
// C0/C1 control characters (except '\n' and '\t') from rendered ANSI output,
// while preserving valid SGR CSI sequences (\x1b[[0-9;:]*m).
func sanitizeRenderedANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\x1b' {
			if i+1 >= len(s) {
				i++
				continue
			}
			switch s[i+1] {
			case '[':
				// CSI: preserve only valid SGR (\x1b[[0-9;:]*m).
				j := i + 2
				sgrParams := true
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					if !((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
						sgrParams = false
					}
					j++
				}
				hasIntermediates := false
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					hasIntermediates = true
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					finalByte := s[j]
					j++
					if sgrParams && !hasIntermediates && finalByte == 'm' {
						b.WriteString(s[i:j])
					}
				}
				i = j
			case ']':
				// OSC: terminated by BEL (\x07), ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				i = skipStringEscape(s, i+2, true)
			case 'P', 'X', '^', '_':
				// DCS, SOS, PM, APC: terminated by ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				i = skipStringEscape(s, i+2, false)
			default:
				// 2-byte / nF ESC sequence (intermediate 0x20..0x2f + final 0x30..0x7e) or bare ESC.
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					j++
				}
				i = j
			}
			continue
		}
		if c < 0x20 {
			if c == '\n' || c == '\t' {
				b.WriteByte(c)
			}
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		if c < 0x80 {
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r = rune(c)
		}
		if r >= 0x80 && r <= 0x9f {
			switch r {
			case 0x9b: // C1 CSI
				j := i + size
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					j++
				}
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					j++
				}
				i = j
			case 0x9d: // C1 OSC
				i = skipStringEscape(s, i+size, true)
			case 0x90, 0x98, 0x9e, 0x9f: // C1 DCS, SOS, PM, APC
				i = skipStringEscape(s, i+size, false)
			default:
				i += size
			}
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func skipStringEscape(s string, i int, allowBEL bool) int {
	for i < len(s) {
		c := s[i]
		if allowBEL && c == '\x07' {
			return i + 1
		}
		if c == 0x18 || c == 0x1a { // CAN, SUB
			return i + 1
		}
		if c == '\x1b' {
			if i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			return i
		}
		if c == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c { // UTF-8 C1 ST (U+009C)
			return i + 2
		}
		i++
	}
	return len(s)
}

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

	textBuf              strings.Builder
	textBufOverflow      bool
	toolCallName         string
	toolCallArgsBuf      strings.Builder
	toolCallArgsOverflow bool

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
	ep.printer.Print(slices.Concat([]string{bgColor, " ", printer.Reset, " "}, trailing)...)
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
		if ep.printer.IsTTY() && !ep.textBufOverflow {
			if ep.textBuf.Len()+len(safe) <= maxRewriteBufBytes {
				ep.textBuf.WriteString(safe)
			} else {
				ep.textBuf.Reset()
				ep.textBufOverflow = true
			}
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
		if ep.printer.IsTTY() && !ep.toolCallArgsOverflow && (ep.toolCallName == models.BashToolName || ep.toolCallName == models.LuaToolName) {
			if ep.toolCallArgsBuf.Len()+len(e.Args) <= maxRewriteBufBytes {
				ep.toolCallArgsBuf.WriteString(e.Args)
			} else {
				ep.toolCallArgsBuf.Reset()
				ep.toolCallArgsOverflow = true
			}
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
		fmt.Sprintf("tokens in: %d (cached: %d) out: %d (reasoning: %d) | total in: %d (cached: %d) out: %d (reasoning: %d)\n",
			usage.InputTokens, usage.InputTokensCached, usage.OutputTokens, usage.OutputTokensReasoning,
			ep.totalTokens.InputTokens, ep.totalTokens.InputTokensCached, ep.totalTokens.OutputTokens, ep.totalTokens.OutputTokensReasoning),
		printer.Reset,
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
		overflow := ep.textBufOverflow
		ep.textBuf.Reset()
		ep.textBufOverflow = false
		if !ep.printer.IsTTY() || overflow {
			ep.printer.Print("\n")
			return
		}
		termWidth, leftOffset := terminalWidth(), ep.printer.IndentWidth()
		if rendered, err := renderText(termWidth-leftOffset, text); err != nil {
			log.Errorf("failed to render markdown: %v", err)
			ep.printer.Print("\n")
		} else {
			ep.replaceOutput(text, termWidth, leftOffset, badgeWidth+leftOffset,
				printer.BgWhite, " ", printer.Reset, " ", rendered, printer.Reset)
		}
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
	overflow := ep.toolCallArgsOverflow
	ep.toolCallArgsBuf.Reset()
	ep.toolCallArgsOverflow = false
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
	termWidth, leftOffset := terminalWidth(), ep.printer.IndentWidth()
	rendered, err := renderCodeBlock(lang, termWidth-leftOffset, code)
	if err != nil {
		log.Errorf("failed to render %s code block: %v", lang, err)
		return false
	}
	ep.replaceOutput(rawArgs, termWidth, leftOffset, badgeWidth+leftOffset+runewidth.StringWidth(toolName),
		slices.Concat(header, []string{rendered})...)
	return true
}

func (ep *EventPrinter) replaceOutput(rawText string, termWidth, leftOffset, initialCol int, parts ...string) {
	lines := countTextLines(rawText, termWidth, leftOffset, initialCol)
	ep.printer.Print(slices.Concat([]string{clearLines(lines)}, parts, []string{"\n"})...)
}

func clearLines(count int) string {
	return strings.Repeat(printer.ClearLine+printer.Up1Line, count) + printer.ClearLine + "\r"
}

func countTextLines(text string, termWidth, leftOffset, initialCol int) int {
	lines := 0
	col := initialCol
	for _, r := range xansi.Strip(text) {
		switch r {
		case '\n':
			lines++
			col = leftOffset
			continue
		case '\r':
			col = leftOffset
			continue
		case '\t':
			nextStop := ((col / 8) + 1) * 8
			if termWidth > 0 && nextStop > termWidth {
				col = termWidth
			} else {
				col = nextStop
			}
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
