package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/speed2exe/ag/internal/fileutil"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
)

func TestSubagentObserverLifecycleAndNesting(t *testing.T) {
	var buf bytes.Buffer
	p := printer.New(&buf)
	obs := newSubagentObserver(p)

	onEvent1, onDone1 := obs.Observe()
	if p.IndentWidth() != 2 {
		t.Fatalf("indent = %d, want 2", p.IndentWidth())
	}
	onEvent1(&models.OutputText{Text: "sub1-active"})

	// Nested subagent increases indent and restores it on completion.
	onEvent2, onDone2 := obs.Observe()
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

	_, onDone := obs.Observe()
	onDone("")

	if strings.Contains(buf.String(), "--context-id") {
		t.Fatalf("expected empty ctxID not to print --context-id banner, got %q", buf.String())
	}
}

func TestNilFocusTrackerStop(t *testing.T) {
	var nilTracker *focusTracker
	focused, typeahead := nilTracker.Stop()
	if !focused || len(typeahead) != 0 {
		t.Fatalf("(*focusTracker)(nil).Stop() = (%v, %q), want (true, %q)", focused, typeahead, "")
	}
}

func TestSaveSessionConcurrentAndLockSessionFile(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "sessions.json")

	unlock, err := lockSessionFile(sessionPath)
	if err != nil {
		t.Fatalf("lockSessionFile: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(sessionPath + ".lock")
		if err != nil {
			t.Fatalf("stat lock file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("lock file perm = %04o, want 0600", perm)
		}
	}
	// Unlock should be safe to call more than once.
	unlock()
	unlock()

	const workers = 16
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			errs[i] = saveSession(sessionPath, fmt.Sprintf("key-%d", i), fmt.Sprintf("ctx-%d", i))
		})
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d saveSession error: %v", i, err)
		}
	}

	sessions, err := fileutil.LoadStringMap(sessionPath)
	if err != nil {
		t.Fatalf("LoadStringMap: %v", err)
	}
	if len(sessions) != workers {
		t.Fatalf("len(sessions) = %d, want %d (sessions=%v)", len(sessions), workers, sessions)
	}
	for i := range workers {
		k := fmt.Sprintf("key-%d", i)
		want := fmt.Sprintf("ctx-%d", i)
		if sessions[k] != want {
			t.Fatalf("sessions[%q] = %q, want %q", k, sessions[k], want)
		}
	}
}

func TestSaveSessionRejectsEmptyPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	for _, badPath := range []string{"", "   ", "\t\n"} {
		if err := saveSession(badPath, "k", "v"); err == nil {
			t.Fatalf("saveSession(%q, ...) = nil, want error", badPath)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no .lock file in CWD, stat err = %v", err)
	}
}

func TestResolveInitialContextId(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "sessions.json")
	if err := saveSession(sessionPath, "work", "ctx-work"); err != nil {
		t.Fatalf("saveSession: %v", err)
	}

	// No SessionKey returns explicit ContextId.
	if got := resolveInitialContextId(&setting.Settings{
		ContextId:   "ctx-explicit",
		SessionPath: sessionPath,
	}); got != "ctx-explicit" {
		t.Fatalf("got %q, want ctx-explicit", got)
	}

	// Matching SessionKey returns stored context ID.
	if got := resolveInitialContextId(&setting.Settings{
		SessionKey:  "work",
		SessionPath: sessionPath,
	}); got != "ctx-work" {
		t.Fatalf("got %q, want ctx-work", got)
	}

	// Missing SessionKey falls back to empty ContextId.
	if got := resolveInitialContextId(&setting.Settings{
		SessionKey:  "missing",
		SessionPath: sessionPath,
	}); got != "" {
		t.Fatalf("got %q, want empty string", got)
	}

	// Missing session file falls back cleanly.
	if got := resolveInitialContextId(&setting.Settings{
		SessionKey:  "work",
		SessionPath: filepath.Join(dir, "nonexistent.json"),
	}); got != "" {
		t.Fatalf("got %q, want empty string", got)
	}

	// Corrupt session file falls back cleanly without panicking.
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if got := resolveInitialContextId(&setting.Settings{
		SessionKey:  "work",
		SessionPath: corruptPath,
	}); got != "" {
		t.Fatalf("got %q, want empty string", got)
	}
}
