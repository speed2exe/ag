package render

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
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
		{name: "exact width does not wrap early", text: "12345678", termWidth: 10, leftOffset: 0, initialCol: 2, want: 0},
		{name: "one past width wraps", text: "123456789", termWidth: 10, leftOffset: 0, initialCol: 2, want: 1},
		{name: "exact width then newline", text: "12345678\nab", termWidth: 10, leftOffset: 0, initialCol: 2, want: 1},
		{name: "wide CJK wrap preserves rune width", text: "你好世界", termWidth: 5, leftOffset: 0, initialCol: 0, want: 1},
		{name: "ANSI escapes have zero display width", text: "\x1b[31m12345678\x1b[0m", termWidth: 10, leftOffset: 0, initialCol: 2, want: 0},
		{name: "carriage return resets column", text: "12345678\r12345678", termWidth: 10, leftOffset: 0, initialCol: 0, want: 0},
		{name: "tab advances to next 8-column stop", text: "a\t123", termWidth: 10, leftOffset: 0, initialCol: 0, want: 1},
		{name: "initialCol past termWidth normalizes wraps", text: "ab", termWidth: 10, leftOffset: 0, initialCol: 12, want: 1},
		{name: "initialCol past termWidth then wraps again", text: "123456789", termWidth: 10, leftOffset: 0, initialCol: 12, want: 2},
		{name: "leftOffset past termWidth normalizes after newline", text: "a\nb", termWidth: 5, leftOffset: 7, initialCol: 0, want: 2},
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
	out, err := renderText(80, "- first item\n- second item")
	if err != nil {
		t.Fatalf("RenderText error: %v", err)
	}
	plain := xansi.Strip(out)
	if !strings.Contains(plain, "first item") || !strings.Contains(plain, "second item") {
		t.Fatalf("unexpected rendered bullet list: %q", plain)
	}
	// Glamour renders Markdown bullet lists using "•", whereas a YAML code block keeps "- ".
	if !strings.Contains(plain, "•") {
		t.Fatalf("expected bullet list rendering (not YAML code block), got %q", plain)
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestTrimANSISpace(t *testing.T) {
	tests := []struct {
		in          string
		left, right bool
		want        string
	}{
		{"\x1b[31m  hello  \x1b[0m", false, true, "\x1b[31m  hello\x1b[0m"},
		{"\x1b[31m  hello  \x1b[0m", true, false, "\x1b[31mhello  \x1b[0m"},
		{"\x1b[31m  hello  \x1b[0m", true, true, "\x1b[31mhello\x1b[0m"},
		{"\x1b[31m   \x1b[0m", true, true, ""},
		{"plain", true, true, "plain"},
	}
	for _, tc := range tests {
		if got := trimANSISpace(tc.in, tc.left, tc.right); got != tc.want {
			t.Fatalf("trimANSISpace(%q, %v, %v) = %q, want %q", tc.in, tc.left, tc.right, got, tc.want)
		}
	}
}

func TestEventPrinterConsecutiveFnCallsAndAgentError(t *testing.T) {
	var buf syncBuf
	p := printer.New(&buf)
	ep := NewEventPrinter(p)
	ep.Print(&models.OutputFnCall{CallId: "1", Name: "compact"})
	ep.Print(&models.OutputFnCall{CallId: "2", Name: "bash"})
	ep.Print(&models.ToolCalls{Items: []*models.ToolCall{
		{CallId: "3", Name: models.AgentToolName, Result: "failed to call tool agent: tool foo not found"},
	}})
	ep.FinishCurrentOutput()
	p.Flush()

	plain := xansi.Strip(buf.String())
	if !strings.Contains(plain, "$ compact\n$ bash\n") {
		t.Fatalf("expected separate lines for consecutive fn calls, got %q", plain)
	}
	if !strings.Contains(plain, "tool foo not found") {
		t.Fatalf("expected non-JSON agent error to be printed, got %q", plain)
	}
}

func TestEventPrinterSanitizesTerminalEscapes(t *testing.T) {
	var buf syncBuf
	p := printer.New(&buf)
	ep := NewEventPrinter(p)
	ep.Print(&models.OutputText{Text: "hello \x1b]52;c;Zm9v\x07\x1b[2Jworld"})
	ep.Print(&models.Log{Text: "warn \x1b]52;c;YmFy\x07msg", Kind: models.LogWarn})
	ep.FinishCurrentOutput()
	p.Flush()

	out := buf.String()
	if strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x1b[2J") {
		t.Fatalf("untrusted terminal escape leaked into output: %q", out)
	}
	plain := xansi.Strip(out)
	if !strings.Contains(plain, "hello") || !strings.Contains(plain, "world") || !strings.Contains(plain, "warn msg") {
		t.Fatalf("expected sanitized text content, got %q", plain)
	}
}

func TestEventPrinterConcurrentPrintAndFinish(t *testing.T) {
	var buf syncBuf
	p := printer.New(&buf)
	ep := NewEventPrinter(p)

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
	p.Flush()
}

func TestSanitizeTerminalLeadingControlAndDecodedEscapes(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"\rhello", "hello"},
		{"\a", ""},
		{"\ahello\aworld", "helloworld"},
		{"ok\n\tline", "ok\n\tline"},
	}
	for _, tc := range cases {
		if got := sanitizeTerminal(tc.in); got != tc.want {
			t.Errorf("sanitizeTerminal(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Decoded JSON string / HTML entity escapes must not leak raw OSC/CSI sequences.
	for _, payload := range []string{
		`"\u001b]52;c;Zm9v\u0007hello"`,
		`<p>&#27;]52;c;Zm9v&#7;hello</p>`,
	} {
		out, _ := renderText(80, payload)
		if strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x07") {
			t.Fatalf("renderText(%q) leaked escape sequence: %q", payload, out)
		}
	}
}

func TestSanitizeRenderedANSI(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "preserves valid SGR sequences",
			in:   "\x1b[1;38;2;255;0;0mhello\x1b[38:2:0:255:0m world\x1b[0m\x1b[m",
			want: "\x1b[1;38;2;255;0;0mhello\x1b[38:2:0:255:0m world\x1b[0m\x1b[m",
		},
		{
			name: "strips OSC terminated by BEL and ST",
			in:   "a\x1b]52;c;Zm9v\x07b\x1b]0;title\x1b\\c",
			want: "abc",
		},
		{
			name: "strips DCS APC PM SOS",
			in:   "a\x1bP1$r\x1b\\b\x1b_Ga=T\x1b\\c\x1b^pm\x1b\\d\x1bXsos\x1b\\e",
			want: "abcde",
		},
		{
			name: "strips non-SGR CSI and private-prefix SGR",
			in:   "a\x1b[2Jb\x1b[?1049hc\x1b[>4md",
			want: "abcd",
		},
		{
			name: "strips 2-byte ESC and bare trailing ESC",
			in:   "a\x1bcb\x1b(Bc\x1b",
			want: "abc",
		},
		{
			name: "strips C0 and C1 controls but keeps newline and tab",
			in:   "a\rb\x07c\x7fd\u009b2Je\u009d52;c;Zm9v\u009cf\n\tg",
			want: "abcdef\n\tg",
		},
		{
			name: "unterminated OSC before SGR preserves SGR",
			in:   "hi\x1b]52;c;Zm9v\x1b[0m",
			want: "hi\x1b[0m",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeRenderedANSI(tc.in); got != tc.want {
				t.Fatalf("sanitizeRenderedANSI(%q) = %q, want %q", tc.in, got, tc.want)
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
		{
			name:      "plain markdown HTML-entity OSC",
			in:        "hello &#27;]52;c;Zm9v&#7; world",
			wantPlain: "hello",
		},
		{
			name:      "plain markdown HTML-entity CSI",
			in:        "hello &#27;[2J world",
			wantPlain: "hello",
		},
		{
			name:      "double-encoded HTML OSC",
			in:        "<p>&amp;#27;]52;c;Zm9v&amp;#7;hi</p>",
			wantPlain: "hi",
		},
	}
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderText(80, tc.in)
			if err != nil {
				t.Fatalf("renderText(%q) error: %v", tc.in, err)
			}
			if strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x07") {
				t.Fatalf("renderText(%q) leaked escape sequence: %q", tc.in, out)
			}
			plain := xansi.Strip(out)
			if !strings.Contains(plain, tc.wantPlain) {
				t.Fatalf("plain output %q missing expected %q", plain, tc.wantPlain)
			}
		})
	}

	t.Run("preserves normal Markdown SGR formatting", func(t *testing.T) {
		out, err := renderText(80, "**bold** and `code`")
		if err != nil {
			t.Fatalf("renderText error: %v", err)
		}
		if !strings.Contains(out, "\x1b[") || !strings.Contains(out, "m") {
			t.Fatalf("expected SGR formatting in rendered Markdown, got %q", out)
		}
		plain := xansi.Strip(out)
		if !strings.Contains(plain, "bold") || !strings.Contains(plain, "code") {
			t.Fatalf("unexpected plain output: %q", plain)
		}
	})
}

func TestSanitizeRenderedANSIRawC1ST(t *testing.T) {
	// Raw 8-bit C1 OSC (0x9d) terminated by raw 8-bit C1 ST (0x9c) must not swallow trailing text.
	in := "a" + string([]byte{0x9d}) + "0;title" + string([]byte{0x9c}) + "b"
	if got := sanitizeRenderedANSI(in); got != "ab" {
		t.Fatalf("sanitizeRenderedANSI(%q) = %q, want %q", in, got, "ab")
	}
}

func TestSanitizeTerminalC1Sequences(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"UTF-8 C1 CSI", "a\u009b2Jb", "ab"},
		{"UTF-8 C1 OSC", "a\u009d52;c;Zm9v\u009cb", "ab"},
		{"UTF-8 C1 DCS", "a\u0090payload\u009cb", "ab"},
		{"raw 8-bit C1 CSI", "a" + string([]byte{0x9b}) + "2Jb", "ab"},
		{"raw 8-bit C1 OSC", "a" + string([]byte{0x9d}) + "0;title" + string([]byte{0x9c}) + "b", "ab"},
		{"raw 8-bit C1 control", "a" + string([]byte{0x85}) + "b", "ab"},
		{"strips SGR too", "\x1b[31mred\x1b[0m", "red"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeTerminal(tc.in); got != tc.want {
				t.Fatalf("sanitizeTerminal(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeUTF8Continuation0x9CInStringEscape(t *testing.T) {
	// "М" (U+041C = 0xd0 0x9c) and "东" (U+4E1C = 0xe4 0xb8 0x9c) contain 0x9c
	// continuation bytes that must not terminate OSC/DCS skipping early.
	cases := []struct {
		name, in, want string
	}{
		{"OSC with Cyrillic and CJK 0x9c bytes", "a\x1b]0;М东hidden\x07b", "ab"},
		{"DCS with Cyrillic and CJK 0x9c bytes", "a\x1bPМ东hidden\x1b\\b", "ab"},
		{"C1 OSC with Cyrillic and CJK 0x9c bytes", "a\u009d0;М东hidden\u009cb", "ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeRenderedANSI(tc.in); got != tc.want {
				t.Fatalf("sanitizeRenderedANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got := sanitizeTerminal(tc.in); got != tc.want {
				t.Fatalf("sanitizeTerminal(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
