package printer

import (
	"bytes"
	"io"
	"testing"
)

func TestPrinterIndentAndCRLF(t *testing.T) {
	var buf bytes.Buffer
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
	_, _ = p.Write([]byte("x\r\ny"))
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
