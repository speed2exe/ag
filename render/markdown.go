// Package render formats streaming agent events, Markdown, HTML, JSON, YAML,
// and fenced code blocks for ANSI terminal output.
package render

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	xansi "github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

const maxRenderDepth = 4

// RenderCodeBlock syntax-highlights code as a fenced Markdown block in lang
// wrapped to termWidth columns, with surrounding whitespace trimmed while
// keeping ANSI escape codes intact.
func RenderCodeBlock(lang string, termWidth int, code string) (string, error) {
	rendered, err := renderTextDepth(max(0, termWidth), fencedCodeBlock(lang, code), 0, true)
	if err != nil {
		return "", fmt.Errorf("failed to render code block: %w", err)
	}
	return rendered, nil
}

// RenderText renders Markdown, JSON, YAML, or HTML text for an ANSI terminal
// wrapped to termWidth columns. Text already starting with an ANSI escape
// sequence is returned as-is.
func RenderText(termWidth int, s string) (string, error) {
	return renderTextDepth(max(0, termWidth), s, 0, false)
}

func fencedCodeBlock(lang, body string) string {
	maxRun, run := 0, 0
	for i := range len(body) {
		if body[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, maxRun+1))
	return fence + lang + "\n" + body + "\n" + fence
}

func renderTextDepth(termWidth int, s string, depth int, trimLeft bool) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return "", nil
	}
	if depth < maxRenderDepth {
		switch s[0] {
		case '-':
			if strings.HasPrefix(s, "---\n") || strings.HasPrefix(s, "---\r\n") {
				return renderTextDepth(termWidth, fencedCodeBlock("yaml", s), depth+1, trimLeft)
			}
		case '"':
			var un string
			if err := json.Unmarshal([]byte(s), &un); err == nil {
				return renderTextDepth(termWidth, un, depth+1, trimLeft)
			}
		case '{':
			if jsontext.Value(s).IsValid() {
				return renderTextDepth(termWidth, fencedCodeBlock("json", s), depth+1, trimLeft)
			}
		case '<': // likely HTML
			if md, err := htmltomarkdown.ConvertString(s); err == nil && md != s {
				return renderTextDepth(termWidth, md, depth+1, trimLeft)
			}
		case '\033':
			return s, nil // already contains ANSI escape codes
		}
	}

	renderer, err := newGlamourRenderer(termWidth)
	if err != nil {
		return "", fmt.Errorf("failed to initialize markdown renderer: %w", err)
	}
	rendered, err := renderer.Render(s)
	if err != nil {
		return "", fmt.Errorf("failed to render markdown: %w", err)
	}

	// Trim trailing spaces from each line and drop empty boundary lines in one pass.
	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		lines[i] = trimANSISpace(line, false, true)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if trimLeft {
		for len(lines) > 0 && lines[0] == "" {
			lines = lines[1:]
		}
		if len(lines) > 0 {
			lines[0] = trimANSISpace(lines[0], true, false)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// GetTerminalWidth returns the detected terminal width in columns, checking
// stdin/stdout/stderr TTYs and falling back to $COLUMNS (or 0 if unknown).
func GetTerminalWidth() int {
	for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		fd := int(f.Fd())
		if term.IsTerminal(fd) {
			if w, _, err := term.GetSize(fd); err == nil && w > 0 {
				return w
			}
		}
	}
	if w, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && w > 0 {
		return w
	}
	return 0
}

// trimANSISpace trims whitespace from the requested sides of s while keeping
// surrounding ANSI escape sequences intact.
func trimANSISpace(s string, left, right bool) string {
	var leadingANSI, trailingANSI strings.Builder
	firstStart, lastEnd := -1, -1
	offset := 0
	for state, rest := xansi.NormalState, s; len(rest) > 0; {
		seq, _, size, nextState := xansi.DecodeSequence(rest, state, nil)
		if size <= 0 {
			size = 1
			seq = rest[:1]
		}
		isANSI := len(seq) > 0 && (seq[0] == '\x1b' || seq[0] >= 0x80 && seq[0] <= 0x9f) && xansi.Strip(seq) == ""
		if isANSI {
			if firstStart == -1 {
				leadingANSI.WriteString(seq)
			} else {
				trailingANSI.WriteString(seq)
			}
		} else if strings.TrimSpace(seq) != "" {
			if firstStart == -1 {
				firstStart = offset
			}
			lastEnd = offset + size
			trailingANSI.Reset()
		}
		state = nextState
		offset += size
		rest = rest[size:]
	}
	if firstStart == -1 {
		return ""
	}
	start := 0
	if left {
		start = firstStart
	}
	end := len(s)
	if right {
		end = lastEnd
	}
	if start == 0 && end == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	if left && leadingANSI.Len() > 0 {
		b.WriteString(leadingANSI.String())
	}
	b.WriteString(s[start:end])
	if right && trailingANSI.Len() > 0 {
		b.WriteString(trailingANSI.String())
	}
	return b.String()
}

var glamourStyle = sync.OnceValue(func() ansi.StyleConfig {
	style := styles.DraculaStyleConfig

	for _, s := range []*ansi.StyleBlock{
		&style.Document,
		&style.BlockQuote,
		&style.Paragraph,
		&style.Heading,
		&style.H1,
		&style.H2,
		&style.H3,
		&style.H4,
		&style.H5,
		&style.H6,
		&style.Code,
		&style.CodeBlock.StyleBlock,
		&style.Table.StyleBlock,
		&style.DefinitionList,
		&style.HTMLBlock,
		&style.HTMLSpan,
	} {
		s.Margin = new(uint)
		s.Indent = new(uint)
		s.IndentToken = new(string)
	}

	for _, s := range []*ansi.StylePrimitive{
		&style.Document.StylePrimitive,
		&style.BlockQuote.StylePrimitive,
		&style.Paragraph.StylePrimitive,
		&style.List.StylePrimitive,
		&style.Heading.StylePrimitive,
		&style.H1.StylePrimitive,
		&style.H2.StylePrimitive,
		&style.H3.StylePrimitive,
		&style.H4.StylePrimitive,
		&style.H5.StylePrimitive,
		&style.H6.StylePrimitive,
		&style.Text,
		&style.Strikethrough,
		&style.Emph,
		&style.Strong,
		&style.HorizontalRule,
		&style.Link,
		&style.LinkText,
		&style.Image,
		&style.ImageText,
		&style.Code.StylePrimitive,
		&style.CodeBlock.StylePrimitive,
		&style.Table.StylePrimitive,
		&style.HTMLBlock.StylePrimitive,
		&style.HTMLSpan.StylePrimitive,
	} {
		s.Prefix = ""
		s.Suffix = ""
		s.BlockPrefix = ""
		s.BlockSuffix = ""
	}
	return style
})

func newGlamourRenderer(termWidth int) (*glamour.TermRenderer, error) {
	return glamour.NewTermRenderer(
		glamour.WithStyles(glamourStyle()),
		glamour.WithWordWrap(termWidth),
	)
}
