package render

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/term"
)

const (
	reset       = "\033[0m"
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorBlue   = "\033[34m"
	colorPurple = "\033[35m"
	colorCyan   = "\033[36m"
	bell        = "\a"

	colorBrightBlack = "\033[90m"

	bgRed         = "\033[41m"
	bgYellow      = "\033[43m"
	bgWhite       = "\033[47m"
	bgBrightBlack = "\033[100m"

	clearLine = "\033[2K"
	up1Line   = "\033[1A"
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

// NewPrinter creates a Printer writing to w.
func NewPrinter(w io.Writer) *Printer {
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

// width returns the terminal width in columns for this Printer's writer
// (falling back to $COLUMNS), or 0 if the writer is not a terminal or its
// width cannot be determined.
func (p *Printer) width() int {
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

func (p *Printer) indent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indentStr += "  "
}

func (p *Printer) unIndent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.indentStr) >= 2 {
		p.indentStr = p.indentStr[:len(p.indentStr)-2]
	}
}

func (p *Printer) indentWidth() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.indentStr)
}

// Log writes sanitized str highlighted in yellow.
func (p *Printer) Log(str string) {
	str = sanitizeTerminal(str)
	if body, hasNL := strings.CutSuffix(str, "\n"); hasNL {
		p.Print(colorYellow, body, reset, "\n")
		return
	}
	p.Print(colorYellow, str, reset)
}

// Error writes sanitized msg highlighted in red followed by a newline.
func (p *Printer) Error(msg string) {
	p.Print(colorRed, sanitizeTerminal(msg), reset, "\n")
}

// ContextID writes a formatted "--context-id <id>" line when id is non-empty.
func (p *Printer) ContextID(id string) {
	if id != "" {
		p.Print(colorPurple, "--context-id ", sanitizeTerminal(id), reset, "\n")
	}
}

// Bell rings the terminal bell.
func (p *Printer) Bell() {
	p.Print(bell)
}

// Print writes strs atomically to the configured writer with no added color or newline.
func (p *Printer) Print(strs ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf.Reset()
	for _, s := range strs {
		for len(s) > 0 {
			if p.atLineStart && s[0] != '\r' && s[0] != '\n' {
				p.buf.WriteString(p.indentStr)
				p.atLineStart = false
			}
			if i := strings.IndexAny(s, "\r\n"); i >= 0 {
				p.buf.WriteString(s[:i+1])
				p.atLineStart = true
				s = s[i+1:]
			} else {
				p.buf.WriteString(s)
				break
			}
		}
	}
	if p.buf.Len() > 0 {
		if _, err := p.output.Write(p.buf.Bytes()); err != nil {
			slog.Error("failed to write output stream", "err", err)
		}
		if p.buf.Cap() > 64*1024 {
			p.buf = bytes.Buffer{}
		}
	}
}
