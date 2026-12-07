//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package main

import (
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestFocusWatcherLifecycle(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	var beforeCalls, afterCalls atomic.Int32
	ft, err := startFocusWatcher(
		int(r.Fd()),
		false,
		func() { beforeCalls.Add(1) },
		func() { afterCalls.Add(1) },
	)
	if err != nil {
		t.Fatalf("startFocusWatcher: %v", err)
	}

	// Send focus-out split across two writes.
	if _, err := w.Write([]byte("\033[")); err != nil {
		t.Fatalf("write part 1: %v", err)
	}
	if _, err := w.Write([]byte("O")); err != nil {
		t.Fatalf("write part 2: %v", err)
	}

	// Wait briefly for watcher to observe focus-out before stopping.
	deadline := time.Now().Add(time.Second)
	for ft.focused.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if ft.Stop() {
		t.Fatal("Stop() = true, want false after ESC[O")
	}
	// Stop must be idempotent and preserve the final state.
	if ft.Stop() {
		t.Fatal("second Stop() = true, want false")
	}
	if got := beforeCalls.Load(); got != 1 {
		t.Fatalf("beforeStop calls = %d, want 1", got)
	}
	if got := afterCalls.Load(); got != 1 {
		t.Fatalf("afterStop calls = %d, want 1", got)
	}
}

func TestFocusWatcherDrainsQueuedEventOnStop(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	ft, err := startFocusWatcher(int(r.Fd()), false, nil, nil)
	if err != nil {
		t.Fatalf("startFocusWatcher: %v", err)
	}

	// Write focus-out and immediately call Stop; Stop should drain it.
	if _, err := w.Write([]byte("\033[O")); err != nil {
		t.Fatalf("write: %v", err)
	}

	if ft.Stop() {
		t.Fatal("Stop() = true, want false after queued ESC[O")
	}
}
