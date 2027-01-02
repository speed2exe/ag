package render

import (
	"bytes"
	"cmp"
	"io"
	"strings"
	"sync"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/models"
)

func TestCountTextLines(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		termWidth  int
		leftOffset int
		initialCol int
		want       int
	}{
		{"exact width does not wrap early", "12345678", 10, 0, 2, 0},
		{"one past width wraps", "123456789", 10, 0, 2, 1},
		{"exact width then newline", "12345678\nab", 10, 0, 2, 1},
		{"wide CJK wrap preserves rune width", "你好世界", 5, 0, 0, 1},
		{"ANSI escapes have zero display width", "\x1b[31m12345678\x1b[0m", 10, 0, 2, 0},
		{"carriage return resets column", "12345678\r12345678", 10, 0, 0, 0},
		{"tab advances to next 8-column stop", "a\t123", 10, 0, 0, 1},
		{"initialCol past termWidth normalizes wraps", "ab", 10, 0, 12, 1},
		{"initialCol past termWidth then wraps again", "123456789", 10, 0, 12, 2},
		{"leftOffset past termWidth normalizes after newline", "a\nb", 5, 7, 0, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := countTextLines(tc.text, tc.termWidth, tc.leftOffset, tc.initialCol); got != tc.want {
				t.Fatalf("countTextLines = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFencedCodeBlockEscapesBackticks(t *testing.T) {
	got := fencedCodeBlock("bash", "echo ```hello```")
	if !strings.HasPrefix(got, "````bash\n") || !strings.HasSuffix(got, "\n````") {
		t.Fatalf("unexpected fence output: %q", got)
	}
}

func TestRenderTextBulletListNotWrappedAsYAML(t *testing.T) {
	out, err := renderMarkdown(80, "- first item\n- second item", false)
	if err != nil {
		t.Fatalf("renderMarkdown error: %v", err)
	}
	plain := xansi.Strip(out)
	if !strings.Contains(plain, "first item") || !strings.Contains(plain, "second item") || !strings.Contains(plain, "•") {
		t.Fatalf("expected bullet list rendering (not YAML code block), got %q", plain)
	}
}

func TestRenderCodeBlockLexErrorsHaveNoBackground(t *testing.T) {
	out, err := renderMarkdown(80, fencedCodeBlock("json", "{\"a\": @@ ... }"), false)
	if err != nil {
		t.Fatalf("renderMarkdown error: %v", err)
	}
	if !strings.Contains(xansi.Strip(out), "@@") {
		t.Fatalf("expected unparseable tokens to be kept, got %q", out)
	}
	if strings.Contains(out, "\x1b[48;") || strings.Contains(out, "\x1b[41m") {
		t.Fatalf("expected no background color on unparseable tokens, got %q", out)
	}
}

func TestTrimANSISpace(t *testing.T) {
	tests := []struct {
		in       string
		trimLeft bool
		want     string
	}{
		{"\x1b[31m  hello  \x1b[0m", false, "\x1b[31m  hello\x1b[0m"},
		{"\x1b[31m  hello  \x1b[0m", true, "\x1b[31mhello\x1b[0m"},
		{"\x1b[31m   \x1b[0m", true, ""},
		{"plain", true, "plain"},
		{"\x1b[31mhi\x1b[32m there  \x1b[0m", false, "\x1b[31mhi\x1b[32m there\x1b[0m"},
		{"\x1b[31m  hi\x1b[32m there  \x1b[0m", true, "\x1b[31mhi\x1b[32m there\x1b[0m"},
		{"\x1b[31mhello\x1b[0m\x1b[38;2;248;248;242m \x1b[0m\x1b[38;2;248;248;242m \x1b[0m", false, "\x1b[31mhello\x1b[0m"},
	}
	for _, tc := range tests {
		if got := trimANSISpace(tc.in, tc.trimLeft); got != tc.want {
			t.Fatalf("trimANSISpace(%q, %v) = %q, want %q", tc.in, tc.trimLeft, got, tc.want)
		}
	}
}

func TestEventPrinterConsecutiveFnCallsAndAgentError(t *testing.T) {
	var buf bytes.Buffer
	ep := NewEventPrinter(NewPrinter(&buf))
	ep.Print(&models.OutputFnCall{CallId: "1", Name: "compact"})
	ep.Print(&models.OutputFnCall{CallId: "2", Name: "bash"})
	ep.Print(&models.ToolCalls{Items: []*models.ToolCall{
		{CallId: "3", Name: models.AgentToolName, Result: "failed to call tool agent: tool foo not found"},
	}})
	ep.FinishCurrentOutput()

	plain := xansi.Strip(buf.String())
	if !strings.Contains(plain, "$ compact\n$ bash\n") {
		t.Fatalf("expected separate lines for consecutive fn calls, got %q", plain)
	}
	if !strings.Contains(plain, "tool foo not found") {
		t.Fatalf("expected non-JSON agent error to be printed, got %q", plain)
	}
}

func TestEventPrinterSanitizesTerminalEscapes(t *testing.T) {
	var buf bytes.Buffer
	ep := NewEventPrinter(NewPrinter(&buf))
	ep.Print(&models.OutputText{Text: "hello \x1b]52;c;Zm9v\x07\x1b[2Jworld"})
	ep.Print(&models.Summary{Text: "sum \x1b]52;c;YmF6\x07line"})
	ep.Print(&models.Log{Text: "warn \x1b]52;c;YmFy\x07msg", Warn: true})
	ep.FinishCurrentOutput()

	out := buf.String()
	if strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x1b[2J") {
		t.Fatalf("untrusted terminal escape leaked into output: %q", out)
	}
	plain := xansi.Strip(out)
	if !strings.Contains(plain, "hello") || !strings.Contains(plain, "world") || !strings.Contains(plain, "sum line") || !strings.Contains(plain, "warn msg") {
		t.Fatalf("expected sanitized text content, got %q", plain)
	}
}

func TestEventPrinterConcurrentPrintAndFinish(t *testing.T) {
	ep := NewEventPrinter(NewPrinter(io.Discard))

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			ep.Print(&models.OutputFnCall{Name: "agent"})
			ep.Print(&models.OutputFnArgs{Args: `{"prompt":"hi"}`})
		}
	})
	wg.Go(func() {
		for range 50 {
			ep.FinishCurrentOutput()
		}
	})
	wg.Wait()
	ep.FinishCurrentOutput()
}

func TestSanitizeANSI(t *testing.T) {
	// Note: "М" (U+041C = 0xd0 0x9c) and "东" (U+4E1C = 0xe4 0xb8 0x9c) contain 0x9c
	// continuation bytes that must not terminate OSC/DCS skipping early.
	tests := []struct {
		name     string
		in       string
		want     string // expected for sanitizeTerminal (and sanitizeANSI(_, true) if wantKeep == "")
		wantKeep string // expected for sanitizeANSI(_, true) when SGR is preserved
	}{
		{"leading CR", "\rhello", "hello", ""},
		{"bare BEL", "\a", "", ""},
		{"embedded BEL", "\ahello\aworld", "helloworld", ""},
		{"keeps newline and tab", "ok\n\tline", "ok\n\tline", ""},
		{"preserves valid SGR sequences", "\x1b[1;38;2;255;0;0mhello\x1b[38:2:0:255:0m world\x1b[0m\x1b[m", "hello world", "\x1b[1;38;2;255;0;0mhello\x1b[38:2:0:255:0m world\x1b[0m\x1b[m"},
		{"strips SGR in terminal mode", "\x1b[31mred\x1b[0m", "red", "\x1b[31mred\x1b[0m"},
		{"strips OSC terminated by BEL and ST", "a\x1b]52;c;Zm9v\x07b\x1b]0;title\x1b\\c", "abc", ""},
		{"strips DCS APC PM SOS", "a\x1bP1$r\x1b\\b\x1b_Ga=T\x1b\\c\x1b^pm\x1b\\d\x1bXsos\x1b\\e", "abcde", ""},
		{"strips non-SGR CSI and private-prefix SGR", "a\x1b[2Jb\x1b[?1049hc\x1b[>4md", "abcd", ""},
		{"strips 2-byte ESC and bare trailing ESC", "a\x1bcb\x1b(Bc\x1b", "abc", ""},
		{"strips C0 and C1 controls but keeps newline and tab", "a\rb\x07c\x7fd\u009b2Je\u009d52;c;Zm9v\u009cf\n\tg", "abcdef\n\tg", ""},
		{"unterminated OSC before SGR preserves SGR", "hi\x1b]52;c;Zm9v\x1b[0m", "hi", "hi\x1b[0m"},
		{"UTF-8 C1 CSI", "a\u009b2Jb", "ab", ""},
		{"UTF-8 C1 OSC", "a\u009d52;c;Zm9v\u009cb", "ab", ""},
		{"UTF-8 C1 DCS", "a\u0090payload\u009cb", "ab", ""},
		{"raw 8-bit C1 CSI", "a\x9b2Jb", "ab", ""},
		{"raw 8-bit C1 OSC", "a\x9d0;title\x9cb", "ab", ""},
		{"raw 8-bit C1 control", "a\x85b", "ab", ""},
		{"OSC with Cyrillic and CJK 0x9c bytes", "a\x1b]0;М东hidden\x07b", "ab", ""},
		{"DCS with Cyrillic and CJK 0x9c bytes", "a\x1bPМ东hidden\x1b\\b", "ab", ""},
		{"C1 OSC with Cyrillic and CJK 0x9c bytes", "a\u009d0;М东hidden\u009cb", "ab", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeTerminal(tc.in); got != tc.want {
				t.Fatalf("sanitizeTerminal(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantKeep := cmp.Or(tc.wantKeep, tc.want)
			if got := sanitizeANSI(tc.in, true); got != wantKeep {
				t.Fatalf("sanitizeANSI(%q, true) = %q, want %q", tc.in, got, wantKeep)
			}
		})
	}
}

func TestRenderTextStripsHTMLEntityEscapesPreservesSGR(t *testing.T) {
	payloads := []struct {
		name      string
		in        string
		wantPlain string
	}{
		{"plain markdown HTML-entity OSC", "hello &#27;]52;c;Zm9v&#7; world", "hello"},
		{"plain markdown HTML-entity CSI", "hello &#27;[2J world", "hello"},
		{"double-encoded HTML OSC", "<p>&amp;#27;]52;c;Zm9v&amp;#7;hi</p>", "hi"},
		{"JSON-escaped OSC", `"\u001b]52;c;Zm9v\u0007hello"`, "hello"},
		{"HTML paragraph entity OSC", `<p>&#27;]52;c;Zm9v&#7;hello</p>`, "hello"},
	}
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderMarkdown(80, tc.in, false)
			if err != nil {
				t.Fatalf("renderMarkdown(%q) error: %v", tc.in, err)
			}
			if strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x07") {
				t.Fatalf("renderMarkdown(%q) leaked escape sequence: %q", tc.in, out)
			}
			if plain := xansi.Strip(out); !strings.Contains(plain, tc.wantPlain) {
				t.Fatalf("plain output %q missing expected %q", plain, tc.wantPlain)
			}
		})
	}

	t.Run("preserves normal Markdown SGR formatting", func(t *testing.T) {
		out, err := renderMarkdown(80, "**bold** and `code`", false)
		if err != nil {
			t.Fatalf("renderMarkdown error: %v", err)
		}
		if !strings.Contains(out, "\x1b[") || !strings.Contains(out, "m") {
			t.Fatalf("expected SGR formatting in rendered Markdown, got %q", out)
		}
		if plain := xansi.Strip(out); !strings.Contains(plain, "bold") || !strings.Contains(plain, "code") {
			t.Fatalf("unexpected plain output: %q", plain)
		}
	})
}

func TestRenderMarkdownLeadingBlankTrimAndCommandFormatting(t *testing.T) {
	t.Run("strips leading blank lines in markdown mode", func(t *testing.T) {
		out, err := renderMarkdown(80, "# Title\n\nBody", false)
		if err != nil {
			t.Fatalf("renderMarkdown: %v", err)
		}
		plain := xansi.Strip(out)
		if strings.HasPrefix(plain, "\n") {
			t.Fatalf("expected leading blank lines stripped, got %q", plain)
		}
	})

	t.Run("formatCommandOutput separators", func(t *testing.T) {
		got := xansi.Strip(formatCommandOutput(2, "", "hello", nil))
		if got != " 2  hello" {
			t.Fatalf("exit+stdout = %q, want %q", got, " 2  hello")
		}
		got = xansi.Strip(formatCommandOutput(0, "warn", "", map[string]int{"a": 1}))
		if got != " warn \n{\"a\":1}" {
			t.Fatalf("stderr+result = %q, want %q", got, " warn \n{\"a\":1}")
		}
	})

	t.Run("OutputText and Summary do not coalesce", func(t *testing.T) {
		var buf bytes.Buffer
		ep := NewEventPrinter(NewPrinter(&buf))
		ep.Print(&models.OutputText{Text: "answer"})
		ep.Print(&models.Summary{Text: "summary"})
		ep.FinishCurrentOutput()
		plain := xansi.Strip(buf.String())
		if !strings.Contains(plain, "answer\n") || !strings.Contains(plain, "summary\n") {
			t.Fatalf("expected separated OutputText and Summary lines, got %q", plain)
		}
	})
}

func TestSubagentObserverConcurrentRace(t *testing.T) {
	var buf bytes.Buffer
	ep := NewEventPrinter(NewPrinter(&buf))
	obs := ep.SubagentObserver()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			onEvent, finish := obs()
			onEvent(&models.OutputText{Text: "working"})
			finish("ctx")
		})
	}
	wg.Wait()
	if !strings.Contains(xansi.Strip(buf.String()), "working") {
		t.Fatalf("expected subagent output in buffer, got %q", buf.String())
	}
}

func TestRewriteFnArgsPreservesLuaIndentAndStderrTrim(t *testing.T) {
	t.Run("Lua line 1 indentation preserved", func(t *testing.T) {
		var buf bytes.Buffer
		ep := NewEventPrinter(NewPrinter(&buf))
		ep.toolCallName = models.LuaToolName
		ep.rewriteBuf.WriteString(`{"name":"demo.lua","script":"  local x = 1\n  return x"}`)
		if !ep.rewriteFnArgs() {
			t.Fatal("rewriteFnArgs returned false")
		}
		plain := xansi.Strip(buf.String())
		if !strings.Contains(plain, "\n  local x = 1\n") {
			t.Fatalf("expected line-1 indentation preserved, got %q", plain)
		}
	})

	t.Run("empty command skips rewrite", func(t *testing.T) {
		var buf bytes.Buffer
		ep := NewEventPrinter(NewPrinter(&buf))
		ep.toolCallName = models.BashToolName
		ep.rewriteBuf.WriteString(`{"command":"   "}`)
		if ep.rewriteFnArgs() {
			t.Fatalf("expected rewriteFnArgs to return false for whitespace command, wrote %q", buf.String())
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no output when rewrite skipped, wrote %q", buf.String())
		}
	})

	t.Run("formatCommandOutput trims stderr trailing newline", func(t *testing.T) {
		got := formatCommandOutput(1, "boom\n", "", nil)
		if strings.Contains(got, "boom\n") {
			t.Fatalf("expected trailing newline trimmed inside stderr badge, got %q", got)
		}
		if plain := xansi.Strip(got); plain != " 1  boom " {
			t.Fatalf("plain = %q, want %q", plain, " 1  boom ")
		}
	})
}

func TestEventPrinterUnwiredAgentOutputFallback(t *testing.T) {
	var buf bytes.Buffer
	ep := NewEventPrinter(NewPrinter(&buf))
	ep.Print(&models.ToolCalls{Items: []*models.ToolCall{
		{CallId: "1", Name: models.AgentToolName, Result: `{"last_response_text":"subagent answer","total_input_tokens":10}`},
		{CallId: "2", Name: models.AgentToolName, Result: `{"error":"subagent boom"}`},
	}})
	ep.FinishCurrentOutput()

	plain := xansi.Strip(buf.String())
	if !strings.Contains(plain, "subagent answer") || !strings.Contains(plain, "subagent boom") {
		t.Fatalf("expected fallback AgentOutput rendering without SubagentObserver, got %q", plain)
	}
}
