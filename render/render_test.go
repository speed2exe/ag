package render

import (
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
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
	out, err := RenderText(80, "- first item\n- second item")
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
