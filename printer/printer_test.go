package printer

import (
	"bytes"
	"io"
	"sync"
	"testing"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestPrinterIndentAndCRLF(t *testing.T) {
	var buf lockedBuffer
	p := New(&buf)
	p.Indent()
	if got := p.IndentWidth(); got != 2 {
		t.Fatalf("IndentWidth() = %d, want 2", got)
	}
	p.Print("a\r\nb\nc")
	p.Flush()

	want := "a\r\n  b\n  c"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	p.UnIndent()
	if got := p.IndentWidth(); got != 0 {
		t.Fatalf("IndentWidth() = %d, want 0", got)
	}
	buf.Reset()
	n, err := p.Write([]byte("x\r\ny"))
	if err != nil || n != 4 {
		t.Fatalf("Write returned (%d, %v), want (4, nil)", n, err)
	}
	p.Flush()
	if got := buf.String(); got != "x\r\ny" {
		t.Fatalf("got %q, want %q", got, "x\r\ny")
	}
}

func TestPrinterDiscardNoPanic(t *testing.T) {
	p := New(io.Discard)
	p.Print("hello", " ", "world")
	p.Flush()
}

func TestPrinterUnIndentAfterNewlineNoStraySpaces(t *testing.T) {
	var buf lockedBuffer
	p := New(&buf)
	defer p.Close()

	p.Print("parent\n")
	p.Indent()
	p.Print("child1\nchild2\n")
	p.UnIndent()
	p.Print("after\n")
	p.Flush()

	want := "parent\n  child1\n  child2\nafter\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
