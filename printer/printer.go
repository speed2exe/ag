// Package printer provides thread-safe ANSI terminal output with nested
// indentation support.
package printer

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/speed2exe/ag/log"
	"golang.org/x/term"
)

// Printer wraps an io.Writer in a mutex-protected writer with optional left
// indentation. Each Print call formats into a reusable buffer and flushes it
// atomically to the underlying writer. All methods are safe for concurrent use.
type Printer struct {
	mu          sync.Mutex
	output      io.Writer
	buf         bytes.Buffer
	ttyFD       int
	indentStr   string
	atLineStart bool
}

// New creates a Printer writing to w.
func New(w io.Writer) *Printer {
	ttyFD := -1
	if f, ok := w.(*os.File); ok {
		if fd := int(f.Fd()); term.IsTerminal(fd) {
			ttyFD = fd
		}
	}
	return &Printer{
		output: w,
		ttyFD:  ttyFD,
	}
}

// IsTTY reports whether the Printer's underlying writer is an interactive terminal.
func (p *Printer) IsTTY() bool {
	return p.ttyFD >= 0
}

// Width returns the terminal width in columns for this Printer's writer
// (falling back to $COLUMNS), or 0 if the writer is not a terminal or its
// width cannot be determined.
func (p *Printer) Width() int {
	if p.ttyFD < 0 {
		return 0
	}
	if w, _, err := term.GetSize(p.ttyFD); err == nil && w > 0 {
		return w
	}
	if w, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && w > 0 {
		return w
	}
	return 0
}

func (p *Printer) writeStringLocked(s string) {
	for len(s) > 0 {
		idx := strings.IndexAny(s, "\r\n")
		chunk := s
		if idx >= 0 {
			chunk = s[:idx]
		}
		if len(chunk) > 0 {
			if p.atLineStart && p.indentStr != "" {
				p.buf.WriteString(p.indentStr)
			}
			p.atLineStart = false
			p.buf.WriteString(chunk)
		}
		if idx == -1 {
			return
		}
		p.buf.WriteByte(s[idx])
		p.atLineStart = true
		s = s[idx+1:]
	}
}

// Indent increases the left indentation level by one (2 spaces).
func (p *Printer) Indent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indentStr += "  "
}

// UnIndent decreases the left indentation level by one, down to a minimum of 0.
func (p *Printer) UnIndent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.indentStr) >= 2 {
		p.indentStr = p.indentStr[:len(p.indentStr)-2]
	}
}

// IndentWidth returns the current left indentation width in columns.
func (p *Printer) IndentWidth() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.indentStr)
}

// Log writes str highlighted in yellow.
func (p *Printer) Log(str string) {
	if body, hasNL := strings.CutSuffix(str, "\n"); hasNL {
		p.Print(ColorYellow, body, Reset, "\n")
		return
	}
	p.Print(ColorYellow, str, Reset)
}

// Print writes strs atomically to the configured writer with no added color or newline.
func (p *Printer) Print(strs ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf.Reset()
	for _, s := range strs {
		p.writeStringLocked(s)
	}
	if p.buf.Len() > 0 {
		if _, err := p.output.Write(p.buf.Bytes()); err != nil {
			log.Errorf("failed to write output stream: %v", err)
		}
	}
}

// ANSI escape sequences for terminal colors, backgrounds, and cursor control.
const (
	Reset = "\033[0m"

	ColorRed         = "\033[31m"
	ColorGreen       = "\033[32m"
	ColorYellow      = "\033[33m"
	ColorBlue        = "\033[34m"
	ColorPurple      = "\033[35m"
	ColorCyan        = "\033[36m"
	ColorBrightBlack = "\033[90m"

	BgRed         = "\033[41m"
	BgYellow      = "\033[43m"
	BgWhite       = "\033[47m"
	BgBrightBlack = "\033[100m"

	ClearLine = "\033[2K"
	Up1Line   = "\033[1A"

	Bell = "\a"
)
