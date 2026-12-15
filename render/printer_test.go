package render

import (
	"bytes"
	"io"
	"testing"
)

func TestPrinterIndentAndCRLF(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf)
	p.Indent()
	if got := p.IndentWidth(); got != 2 {
		t.Fatalf("IndentWidth() = %d, want 2", got)
	}
	p.Print("a\r\nb\nc")

	want := "a\r\n  b\n  c"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	p.UnIndent()
	if got := p.IndentWidth(); got != 0 {
		t.Fatalf("IndentWidth() = %d, want 0", got)
	}
	buf.Reset()
	p.Print("x\r\ny")
	if got := buf.String(); got != "x\r\ny" {
		t.Fatalf("got %q, want %q", got, "x\r\ny")
	}
}

func TestPrinterDiscardNoPanic(t *testing.T) {
	p := NewPrinter(io.Discard)
	p.Print("hello", " ", "world")
}

func TestPrinterUnIndentAfterNewlineNoStraySpaces(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf)

	p.Print("parent\n")
	p.Indent()
	p.Print("child1\nchild2\n")
	p.UnIndent()
	p.Print("after\n")

	want := "parent\n  child1\n  child2\nafter\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
