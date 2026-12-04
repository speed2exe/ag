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

const (
	maxRenderDepth     = 4
	maxCachedRenderers = 16
)

var (
	rendererMu   sync.Mutex
	glamourCache = make(map[int]*glamour.TermRenderer)
)

// renderCodeBlock syntax-highlights code as a fenced Markdown block in lang
// wrapped to termWidth columns, with surrounding whitespace trimmed while
// keeping ANSI escape codes intact.
func renderCodeBlock(lang string, termWidth int, code string) (string, error) {
	rendered, err := renderMarkdown(max(0, termWidth), fencedCodeBlock(lang, code), true)
	if err != nil {
		return "", fmt.Errorf("failed to render code block: %w", err)
	}
	return rendered, nil
}

// renderText renders Markdown, JSON, YAML, or HTML text for an ANSI terminal
// wrapped to termWidth columns.
func renderText(termWidth int, s string) (string, error) {
	width := max(0, termWidth)
	for depth := 0; ; depth++ {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", nil
		}
		if depth == maxRenderDepth {
			break
		}
		switch s[0] {
		case '-':
			if strings.HasPrefix(s, "---\n") || strings.HasPrefix(s, "---\r\n") {
				return renderMarkdown(width, fencedCodeBlock("yaml", s), false)
			}
		case '"':
			var un string
			if err := json.Unmarshal([]byte(s), &un); err == nil {
				s = sanitizeTerminal(un)
				continue
			}
		case '{':
			if jsontext.Value(s).IsValid() {
				return renderMarkdown(width, fencedCodeBlock("json", s), false)
			}
		case '<': // likely HTML
			if md, err := htmltomarkdown.ConvertString(s); err == nil && md != s {
				s = sanitizeTerminal(md)
				continue
			}
		}
		break
	}
	return renderMarkdown(width, s, false)
}

func fencedCodeBlock(lang, body string) string {
	maxRun, run := 0, 0
	for i := range len(body) {
		if body[i] == '`' {
			run++
			maxRun = max(maxRun, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, maxRun+1))
	return fence + lang + "\n" + body + "\n" + fence
}

func renderMarkdown(termWidth int, s string, trimLeft bool) (string, error) {
	rendered, err := func() (string, error) {
		rendererMu.Lock()
		defer rendererMu.Unlock()
		r, ok := glamourCache[termWidth]
		if !ok {
			var err error
			r, err = glamour.NewTermRenderer(
				glamour.WithStyles(glamourStyle()),
				glamour.WithWordWrap(termWidth),
			)
			if err != nil {
				return "", fmt.Errorf("failed to initialize markdown renderer: %w", err)
			}
			if len(glamourCache) >= maxCachedRenderers {
				clear(glamourCache)
			}
			glamourCache[termWidth] = r
		}
		return r.Render(s)
	}()
	if err != nil {
		return "", fmt.Errorf("failed to render markdown: %w", err)
	}
	rendered = sanitizeRenderedANSI(rendered)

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

// terminalWidth returns the detected terminal width in columns, checking
// stdout/stderr/stdin TTYs and falling back to $COLUMNS (or 0 if unknown).
func terminalWidth() int {
	for _, f := range []*os.File{os.Stdout, os.Stderr, os.Stdin} {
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
		isANSI := (seq[0] == '\x1b' || seq[0] >= 0x80 && seq[0] <= 0x9f) && xansi.Strip(seq) == ""
		if isANSI {
			if firstStart == -1 {
				if left {
					leadingANSI.WriteString(seq)
				}
			} else if right {
				trailingANSI.WriteString(seq)
			}
		} else if strings.TrimSpace(seq) != "" {
			if firstStart == -1 {
				firstStart = offset
			}
			lastEnd = offset + size
			if right {
				trailingANSI.Reset()
			}
		}
		state = nextState
		offset += size
		rest = rest[size:]
	}
	if firstStart == -1 {
		return ""
	}
	start, end := 0, len(s)
	if left {
		start = firstStart
	}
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

func clearStylePrimitive(s *ansi.StylePrimitive) {
	s.Prefix = ""
	s.Suffix = ""
	s.BlockPrefix = ""
	s.BlockSuffix = ""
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
		clearStylePrimitive(&s.StylePrimitive)
	}

	for _, s := range []*ansi.StylePrimitive{
		&style.List.StylePrimitive,
		&style.Text,
		&style.Strikethrough,
		&style.Emph,
		&style.Strong,
		&style.HorizontalRule,
		&style.Link,
		&style.LinkText,
		&style.Image,
		&style.ImageText,
	} {
		clearStylePrimitive(s)
	}
	return style
})
