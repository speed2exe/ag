package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
)

func TestSubagentObserverLifecycleAndNesting(t *testing.T) {
	var buf bytes.Buffer
	p := render.NewPrinter(&buf)
	obs := newSubagentObserver(p)
	assertIndent := func(want int) {
		t.Helper()
		if p.IndentWidth() != want {
			t.Fatalf("indent = %d, want %d", p.IndentWidth(), want)
		}
	}

	onEvent1, onDone1 := obs.observe()
	assertIndent(2)
	onEvent1(&models.OutputText{Text: "sub1-active"})

	// Nested subagent increases indent and restores it on completion.
	onEvent2, onDone2 := obs.observe()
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
	obs := newSubagentObserver(render.NewPrinter(&buf))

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
	t.Cleanup(func() { _ = st.Close() })

	if err := st.SaveSession("work", "ctx-work"); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	tests := []struct {
		name       string
		closeStore bool
		settings   setting.Settings
		want       string
	}{
		{"explicit context id without session", false, setting.Settings{ContextId: "ctx-explicit"}, "ctx-explicit"},
		{"matching session returns stored context id", false, setting.Settings{SessionKey: "work"}, "ctx-work"},
		{"missing session returns empty", false, setting.Settings{SessionKey: "missing"}, ""},
		{"store error falls back to explicit context id", true, setting.Settings{SessionKey: "work", ContextId: "ctx-fallback"}, "ctx-fallback"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.closeStore {
				_ = st.Close()
			}
			if got := resolveInitialContextId(st, &tc.settings); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
