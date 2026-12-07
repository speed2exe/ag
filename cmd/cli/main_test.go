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
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSubagentObserverPostTurnCancellationAndIsolation(t *testing.T) {
	buf := &safeBuffer{}
	p := printer.New(buf)
	defer p.Flush()
	rootEP := render.NewEventPrinter(p)
	obs := newSubagentObserver(p, rootEP)

	// Calling Observe outside an active turn must be a no-op.
	noopEvent, noopDone := obs.Observe()
	noopEvent(&models.OutputText{Text: "before-turn"})
	noopDone("ctx-before")
	p.Flush()
	if got := buf.String(); got != "" {
		t.Fatalf("expected no output before beginTurn, got %q", got)
	}

	// Turn 1: observe subagent, print during turn, then endTurn.
	endTurn1 := obs.beginTurn()
	onEvent1, onDone1 := obs.Observe()
	onEvent1(&models.OutputText{Text: "sub1-active"})
	endTurn1()
	p.Flush()

	afterEnd1 := buf.String()
	if !strings.Contains(afterEnd1, "sub1-active") {
		t.Fatalf("expected sub1-active in output, got %q", afterEnd1)
	}
	if p.IndentWidth() != 0 {
		t.Fatalf("expected indent reset to 0 after endTurn1, got %d", p.IndentWidth())
	}

	// Post-turn callbacks from turn 1 must not print or alter indent.
	onEvent1(&models.OutputText{Text: "sub1-late"})
	onEvent1(&models.Spin{})
	onDone1("ctx-late-1")
	p.Flush()
	if got := buf.String(); got != afterEnd1 {
		t.Fatalf("expected no output after endTurn1, got extra %q", got[len(afterEnd1):])
	}
	if p.IndentWidth() != 0 {
		t.Fatalf("expected indent 0 after late callbacks, got %d", p.IndentWidth())
	}

	// Turn 2: stale turn 1 callbacks must not hijack turn 2.
	endTurn2 := obs.beginTurn()
	onEvent2, onDone2 := obs.Observe()
	onEvent1(&models.OutputText{Text: "sub1-hijack"})
	onDone1("ctx-hijack")
	onEvent2(&models.OutputText{Text: "sub2-active"})
	onDone2("ctx-2")
	endTurn2()
	p.Flush()

	finalOut := buf.String()
	if strings.Contains(finalOut, "sub1-hijack") || strings.Contains(finalOut, "ctx-hijack") {
		t.Fatalf("turn 1 callbacks hijacked turn 2 output: %q", finalOut)
	}
	if !strings.Contains(finalOut, "sub2-active") || !strings.Contains(finalOut, "--context-id ctx-2") {
		t.Fatalf("expected turn 2 output and context ID, got %q", finalOut)
	}
	if p.IndentWidth() != 0 {
		t.Fatalf("expected indent 0 after endTurn2, got %d", p.IndentWidth())
	}
}

func TestSubagentObserverConcurrentEndTurnRace(t *testing.T) {
	buf := &safeBuffer{}
	p := printer.New(buf)
	defer p.Flush()
	rootEP := render.NewEventPrinter(p)
	obs := newSubagentObserver(p, rootEP)

	for range 20 {
		endTurn := obs.beginTurn()
		onEvent, onDone := obs.Observe()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 10 {
				onEvent(&models.Spin{})
				onEvent(&models.OutputText{Text: "chunk"})
			}
			onDone("ctx-race")
		}()
		go func() {
			defer wg.Done()
			endTurn()
		}()
		wg.Wait()
	}
	p.Flush()
	if p.IndentWidth() != 0 {
		t.Fatalf("expected indent 0 after concurrent turns, got %d", p.IndentWidth())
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
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = saveSession(sessionPath, fmt.Sprintf("key-%d", idx), fmt.Sprintf("ctx-%d", idx))
		}(i)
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

func TestSubagentObserverEmptyContextIdSkipsBanner(t *testing.T) {
	var buf safeBuffer
	p := printer.New(&buf)
	rootEP := render.NewEventPrinter(p)
	obs := newSubagentObserver(p, rootEP)

	endTurn := obs.beginTurn()
	_, onDone := obs.Observe()
	onDone("")
	endTurn()
	p.Flush()

	if strings.Contains(buf.String(), "--context-id") {
		t.Fatalf("expected empty ctxID not to print --context-id banner, got %q", buf.String())
	}
}
