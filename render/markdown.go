// Package render formats streaming agent events, Markdown, and fenced code
// blocks for ANSI terminal output.
package render

import (
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
)

var (
	markdownStyle = func() ansi.StyleConfig {
		style := styles.DraculaStyleConfig
		zero := new(uint)
		style.Document.BlockPrefix, style.Document.BlockSuffix, style.Document.Margin = "", "", zero
		style.BlockQuote.Indent = zero
		style.CodeBlock.Margin = zero
		style.Table.Margin = zero
		style.Heading.BlockSuffix = ""
		for _, h := range []*ansi.StyleBlock{&style.H1, &style.H2, &style.H3, &style.H4, &style.H5, &style.H6} {
			h.Prefix = ""
		}
		return style
	}()

	rendererMu      sync.Mutex
	rendererByWidth = map[int]*glamour.TermRenderer{}
)

const maxCachedRenderers = 8

func fencedCodeBlock(lang, body string) string {
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + body + "\n" + fence
}

func renderWithGlamour(width int, s string) (string, error) {
	rendererMu.Lock()
	defer rendererMu.Unlock()
	r := rendererByWidth[width]
	if r == nil {
		var err error
		r, err = glamour.NewTermRenderer(glamour.WithStyles(markdownStyle), glamour.WithWordWrap(width))
		if err != nil {
			return "", fmt.Errorf("failed to initialize markdown renderer: %w", err)
		}
		if len(rendererByWidth) >= maxCachedRenderers {
			clear(rendererByWidth)
		}
		rendererByWidth[width] = r
	}
	rendered, err := r.Render(s)
	if err != nil {
		return "", fmt.Errorf("failed to render markdown: %w", err)
	}
	return rendered, nil
}

func renderMarkdown(termWidth int, s string, trimLeft bool) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	rendered, err := renderWithGlamour(max(0, termWidth), s)
	if err != nil {
		return "", err
	}
	rendered = sanitizeANSI(rendered, true)

	// Trim trailing spaces from each line and drop empty boundary lines in one pass.
	lines := strings.Split(rendered, "\n")
	start, end := -1, 0
	for i, line := range lines {
		lines[i] = trimANSISpace(line, trimLeft && start == -1)
		if lines[i] != "" {
			if start == -1 {
				start = i
			}
			end = i + 1
		}
	}
	if end == 0 {
		return "", nil
	}
	return strings.Join(lines[start:end], "\n"), nil
}

// trimANSISpace trims trailing (and optionally leading) whitespace from s while
// keeping surrounding ANSI escape sequences intact.
func trimANSISpace(s string, trimLeft bool) string {
	var leading strings.Builder
	start, lastEnd := 0, -1
	if trimLeft {
		start = -1
	}
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			end, _ := scanCSI(s, i+2)
			if start == -1 {
				leading.WriteString(s[i:end])
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			if start == -1 {
				start = i
			}
			lastEnd = i + size
		}
		i += size
	}
	if lastEnd == -1 {
		return ""
	}
	var trailing strings.Builder
	for i := lastEnd; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			end, _ := scanCSI(s, i+2)
			seq := s[i:end]
			trailing.WriteString(seq)
			if seq == reset || seq == "\x1b[m" {
				break
			}
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	if leading.Len() == start && lastEnd+trailing.Len() == len(s) {
		return s
	}
	return leading.String() + s[start:lastEnd] + trailing.String()
}
