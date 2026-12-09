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

	rendererMu     sync.Mutex
	cachedWidth    = -1
	cachedRenderer *glamour.TermRenderer
)

func fencedCodeBlock(lang, body string) string {
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + body + "\n" + fence
}

func renderMarkdown(termWidth int, s string, trimLeft bool) (string, error) {
	if !trimLeft {
		s = strings.TrimSpace(s)
	}
	if s == "" {
		return "", nil
	}
	width := max(0, termWidth)
	rendererMu.Lock()
	defer rendererMu.Unlock()
	if cachedRenderer == nil || cachedWidth != width {
		r, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle), glamour.WithWordWrap(width))
		if err != nil {
			return "", fmt.Errorf("failed to initialize markdown renderer: %w", err)
		}
		cachedWidth, cachedRenderer = width, r
	}
	rendered, err := cachedRenderer.Render(s)
	if err != nil {
		return "", fmt.Errorf("failed to render markdown: %w", err)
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
	if !trimLeft {
		start = 0
	}
	return strings.Join(lines[start:end], "\n"), nil
}

// trimANSISpace trims trailing (and optionally leading) whitespace from s while
// keeping surrounding ANSI escape sequences intact.
func trimANSISpace(s string, trimLeft bool) string {
	var leadingANSI, trailingANSI strings.Builder
	firstStart, lastEnd := -1, -1
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			end, _ := scanCSI(s, i+2)
			if firstStart == -1 {
				if trimLeft {
					leadingANSI.WriteString(s[i:end])
				}
			} else {
				trailingANSI.WriteString(s[i:end])
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			if firstStart == -1 {
				firstStart = i
			}
			lastEnd = i + size
			trailingANSI.Reset()
		}
		i += size
	}
	if firstStart == -1 {
		return ""
	}
	start := 0
	if trimLeft {
		start = firstStart
	}
	if start == 0 && lastEnd == len(s) {
		return s
	}
	return leadingANSI.String() + s[start:lastEnd] + trailingANSI.String()
}
