// Package printer provides thread-safe, buffered ANSI terminal output with
// lazy periodic flushing and nested indentation support.
package printer

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/log"
	"golang.org/x/term"
)

const flushInterval = 177 * time.Millisecond

// Printer wraps an io.Writer in a buffered, mutex-protected writer with
// optional left indentation. Writes to non-discard writers arm a one-shot
// flush timer so streaming chunks flush promptly without keeping an idle
// background goroutine running. Callers should still call Flush (or Close on
// shutdown) before blocking for interactive input. All methods are safe for
// concurrent use.
type Printer struct {
	mu          sync.Mutex
	output      *bufio.Writer
	autoFlush   bool
	ttyFD       int
	flushTimer  *time.Timer
	indentStr   string
	atLineStart bool
}

// New creates a Printer writing to w.
func New(w io.Writer) *Printer {
	ttyFD := -1
	if f, ok := w.(*os.File); ok {
		fd := int(f.Fd())
		if term.IsTerminal(fd) {
			ttyFD = fd
		}
	}
	return &Printer{
		output:    bufio.NewWriter(w),
		autoFlush: w != io.Discard,
		ttyFD:     ttyFD,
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

func (p *Printer) scheduleFlushLocked() {
	if !p.autoFlush || p.flushTimer != nil || p.output.Buffered() == 0 {
		return
	}
	p.flushTimer = time.AfterFunc(flushInterval, p.Flush)
}

func (p *Printer) writeStringLocked(s string) error {
	for len(s) > 0 {
		idx := strings.IndexAny(s, "\r\n")
		chunk := s
		if idx >= 0 {
			chunk = s[:idx]
		}
		if len(chunk) > 0 {
			if p.atLineStart && p.indentStr != "" {
				if _, err := p.output.WriteString(p.indentStr); err != nil {
					return err
				}
			}
			p.atLineStart = false
			if _, err := p.output.WriteString(chunk); err != nil {
				return err
			}
		}
		if idx == -1 {
			return nil
		}
		end := idx + 1
		if s[idx] == '\r' && end < len(s) && s[end] == '\n' {
			end++
		}
		if _, err := p.output.WriteString(s[idx:end]); err != nil {
			return err
		}
		p.atLineStart = true
		s = s[end:]
	}
	return nil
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

// ResetIndent resets the left indentation level to 0.
func (p *Printer) ResetIndent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indentStr = ""
}

// IndentWidth returns the current left indentation width in columns.
func (p *Printer) IndentWidth() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.indentStr)
}

// Flush writes any buffered bytes to the underlying io.Writer and cancels any
// pending auto-flush timer.
func (p *Printer) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushLocked()
}

// Close stops any pending auto-flush timer, disables future auto-flush timers,
// and flushes any remaining buffered bytes.
func (p *Printer) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.autoFlush = false
	p.flushLocked()
}

func (p *Printer) flushLocked() {
	if p.flushTimer != nil {
		p.flushTimer.Stop()
		p.flushTimer = nil
	}
	if p.output.Buffered() == 0 {
		return
	}
	if err := p.output.Flush(); err != nil {
		log.Errorf("failed to flush output stream: %v", err)
	}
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
	for _, s := range strs {
		if err := p.writeStringLocked(s); err != nil {
			break
		}
	}
	p.scheduleFlushLocked()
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
