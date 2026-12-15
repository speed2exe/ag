package render

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
)

func TestPrinterIndentAndCRLF(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf)
	p.indent()
	if got := p.indentWidth(); got != 2 {
		t.Fatalf("indentWidth() = %d, want 2", got)
	}
	p.Print("a\r\nb\nc")

	want := "a\r\n  b\n  c"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	p.unIndent()
	if got := p.indentWidth(); got != 0 {
		t.Fatalf("indentWidth() = %d, want 0", got)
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
	p.indent()
	p.Print("child1\nchild2\n")
	p.unIndent()
	p.Print("after\n")

	want := "parent\n  child1\n  child2\nafter\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSubagentObserverLifecycleAndNesting(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf)
	obs := NewEventPrinter(p).SubagentObserver()
	assertIndent := func(want int) {
		t.Helper()
		if p.indentWidth() != want {
			t.Fatalf("indent = %d, want %d", p.indentWidth(), want)
		}
	}

	onEvent1, onDone1 := obs()
	assertIndent(2)
	onEvent1(&models.OutputText{Text: "sub1-active"})

	// Nested subagent increases indent and restores it on completion.
	onEvent2, onDone2 := obs()
	assertIndent(4)
	onEvent2(&models.OutputText{Text: "sub2-active"})
	onDone2("ctx-2")
	onDone2("ctx-2-dup") // idempotent
	assertIndent(2)

	onDone1("ctx-1")
	onDone1("ctx-1-dup") // idempotent
	assertIndent(0)

	out := buf.String()
	for _, want := range []string{"sub1-active", "sub2-active", "--context-id ctx-2", "--context-id ctx-1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "dup") {
		t.Fatalf("duplicate onDone printed banner: %q", out)
	}
}

func TestSubagentObserverEmptyContextIdSkipsBanner(t *testing.T) {
	var buf bytes.Buffer
	obs := NewEventPrinter(NewPrinter(&buf)).SubagentObserver()

	_, onDone := obs()
	onDone("")

	if strings.Contains(buf.String(), "--context-id") {
		t.Fatalf("expected empty ctxID not to print --context-id banner, got %q", buf.String())
	}
}
