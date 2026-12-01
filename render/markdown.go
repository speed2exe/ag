// Package render formats streaming agent events, Markdown, HTML, JSON, YAML,
// and fenced code blocks for ANSI terminal output.
package render

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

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
	rendered, err := RenderText(termWidth, fmt.Sprintf("```%s\n%s\n```", lang, code))
	if err != nil {
		return "", fmt.Errorf("failed to render code block: %w", err)
	}
	return trimANSISpace(rendered, true, true), nil
}

// RenderText renders Markdown, JSON, YAML, or HTML text for an ANSI terminal
// wrapped to termWidth columns. Text already starting with an ANSI escape
// sequence is returned as-is.
func RenderText(termWidth int, s string) (string, error) {
	return renderTextDepth(max(0, termWidth), s, 0)
}

func renderTextDepth(termWidth int, s string, depth int) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return "", nil
	}
	if depth < maxRenderDepth {
		switch s[0] {
		case '-': // YAML block
			return renderTextDepth(termWidth, fmt.Sprintf("```yaml\n%s\n```", s), depth+1)
		case '"':
			var un string
			if err := json.Unmarshal([]byte(s), &un); err == nil {
				return renderTextDepth(termWidth, un, depth+1)
			}
		case '{':
			return renderTextDepth(termWidth, fmt.Sprintf("```json\n%s\n```", s), depth+1)
		case '<': // likely HTML
			if md, err := htmltomarkdown.ConvertString(s); err == nil && md != s {
				return renderTextDepth(termWidth, md, depth+1)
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

	// Trim trailing spaces from each line to avoid extra terminal padding.
	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		lines[i] = trimANSISpace(line, false, true)
	}
	return trimANSISpace(strings.Join(lines, "\n"), false, true), nil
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
	type token struct {
		value string
		ansi  bool
	}
	var tokens []token
	first, last := -1, -1
	for state, rest := xansi.NormalState, s; len(rest) > 0; {
		seq, _, size, nextState := xansi.DecodeSequence(rest, state, nil)
		if size <= 0 {
			size = 1
			seq = rest[:1]
		}
		isANSI := len(seq) > 0 && (seq[0] == '\x1b' || seq[0] >= 0x80 && seq[0] <= 0x9f) && xansi.Strip(seq) == ""
		if !isANSI && strings.TrimSpace(seq) != "" {
			if first == -1 {
				first = len(tokens)
			}
			last = len(tokens)
		}
		tokens = append(tokens, token{value: seq, ansi: isANSI})
		state = nextState
		rest = rest[size:]
	}
	if first == -1 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, tok := range tokens {
		if tok.ansi {
			b.WriteString(tok.value)
			continue
		}
		if (left && i < first) || (right && i > last) {
			continue
		}
		v := tok.value
		if left && i == first {
			v = strings.TrimLeftFunc(v, unicode.IsSpace)
		}
		if right && i == last {
			v = strings.TrimRightFunc(v, unicode.IsSpace)
		}
		b.WriteString(v)
	}
	return b.String()
}

func newGlamourRenderer(termWidth int) (*glamour.TermRenderer, error) {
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

	return glamour.NewTermRenderer(
		glamour.WithStyles(style),
		glamour.WithWordWrap(termWidth),
	)
}
