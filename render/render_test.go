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
