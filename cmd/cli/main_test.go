package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
)

func TestSubagentObserverLifecycleAndNesting(t *testing.T) {
	var buf bytes.Buffer
	p := printer.New(&buf)
	obs := newSubagentObserver(p)

	onEvent1, onDone1 := obs.observe()
	if p.IndentWidth() != 2 {
		t.Fatalf("indent = %d, want 2", p.IndentWidth())
	}
	onEvent1(&models.OutputText{Text: "sub1-active"})

	// Nested subagent increases indent and restores it on completion.
	onEvent2, onDone2 := obs.observe()
	if p.IndentWidth() != 4 {
		t.Fatalf("nested indent = %d, want 4", p.IndentWidth())
	}
	onEvent2(&models.OutputText{Text: "sub2-active"})
	onDone2("ctx-2")
	onDone2("ctx-2-dup") // idempotent
	if p.IndentWidth() != 2 {
		t.Fatalf("indent after nested done = %d, want 2", p.IndentWidth())
	}

	onDone1("ctx-1")
	onDone1("ctx-1-dup") // idempotent
	if p.IndentWidth() != 0 {
		t.Fatalf("indent after done = %d, want 0", p.IndentWidth())
	}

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
	p := printer.New(&buf)
	obs := newSubagentObserver(p)

	_, onDone := obs.observe()
	onDone("")

	if strings.Contains(buf.String(), "--context-id") {
		t.Fatalf("expected empty ctxID not to print --context-id banner, got %q", buf.String())
	}
}

func TestResolveInitialContextId(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SaveSession("work", "ctx-work"); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	// No SessionKey returns explicit ContextId.
	if got := resolveInitialContextId(st, &setting.Settings{
		ContextId: "ctx-explicit",
	}); got != "ctx-explicit" {
		t.Fatalf("got %q, want ctx-explicit", got)
	}

	// Matching SessionKey returns stored context ID.
	if got := resolveInitialContextId(st, &setting.Settings{
		SessionKey: "work",
	}); got != "ctx-work" {
		t.Fatalf("got %q, want ctx-work", got)
	}

	// Missing SessionKey falls back to empty ContextId.
	if got := resolveInitialContextId(st, &setting.Settings{
		SessionKey: "missing",
	}); got != "" {
		t.Fatalf("got %q, want empty string", got)
	}

	// Store error falls back cleanly to explicit ContextId.
	_ = st.Close()
	if got := resolveInitialContextId(st, &setting.Settings{
		SessionKey: "work",
		ContextId:  "ctx-fallback",
	}); got != "ctx-fallback" {
		t.Fatalf("got %q, want ctx-fallback", got)
	}
}
