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
	p := New(t.Context(), &buf)
	p.Indent()
	p.Print("a\r\nb\nc")
	p.Flush()

	want := "a\r\n  b\n  c"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	p.UnIndent()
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
	p := New(t.Context(), io.Discard)
	p.Print("hello", " ", "world")
	p.Flush()
}
