// Package printer provides thread-safe, buffered ANSI terminal output with
// automatic periodic flushing and nested indentation support.
package printer

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/log"
)

const flushInterval = 177 * time.Millisecond

// Printer wraps an io.Writer in a buffered, mutex-protected writer with
// optional left indentation. New starts a background goroutine that flushes
// periodically until ctx is cancelled. Callers should still call Flush before
// blocking for interactive input. All methods are safe for concurrent use.
type Printer struct {
	mu     sync.Mutex
	output *bufio.Writer
	indent int
}

// New creates a Printer writing to w and starts a background flush goroutine
// that runs until ctx is cancelled (performing one final flush on exit).
func New(ctx context.Context, w io.Writer) *Printer {
	p := &Printer{output: bufio.NewWriter(w)}
	go func() {
		ticker := time.NewTicker(flushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				p.Flush()
				return
			case <-ticker.C:
				p.Flush()
			}
		}
	}()
	return p
}

// Write implements io.Writer, inserting two spaces per indentation level after
// every carriage return or newline when indented.
func (p *Printer) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.indent == 0 {
		return p.output.Write(data)
	}
	indent := bytes.Repeat([]byte("  "), p.indent)
	total := 0
	for len(data) > 0 {
		idx := bytes.IndexAny(data, "\r\n")
		if idx == -1 {
			n, err := p.output.Write(data)
			return total + n, err
		}
		n, err := p.output.Write(data[:idx+1])
		total += n
		if err != nil {
			return total, err
		}
		_, _ = p.output.Write(indent)
		data = data[idx+1:]
	}
	return total, nil
}

// Indent increases the left indentation level by one (2 spaces).
func (p *Printer) Indent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indent++
}

// UnIndent decreases the left indentation level by one, down to a minimum of 0.
func (p *Printer) UnIndent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.indent > 0 {
		p.indent--
	}
}

// GetIndent returns the current indentation level.
func (p *Printer) GetIndent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.indent
}

// Flush writes any buffered bytes to the underlying io.Writer.
func (p *Printer) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.output.Flush(); err != nil {
		log.Errorf("failed to flush output stream: %v", err)
	}
}

// Log writes str highlighted in yellow.
func (p *Printer) Log(str string) {
	p.Print(ColorYellow, str, Reset)
}

// Print writes strs atomically to the configured writer with no added color or newline.
func (p *Printer) Print(strs ...string) {
	_, _ = p.Write([]byte(strings.Join(strs, "")))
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

	Bell                  = "\a"
	EnableFocusReporting  = "\033[?1004h"
	DisableFocusReporting = "\033[?1004l"
)
