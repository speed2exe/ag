//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package main

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/speed2exe/ag/printer"
)

func TestFocusParser(t *testing.T) {
	tests := []struct {
		name   string
		chunks [][]byte
		want   bool
	}{
		{name: "initial state is focused", chunks: nil, want: true},
		{name: "focus out", chunks: [][]byte{[]byte("\033[O")}, want: false},
		{name: "focus out then focus in", chunks: [][]byte{[]byte("\033[O"), []byte("\033[I")}, want: true},
		{name: "focus out split across reads", chunks: [][]byte{[]byte("\033"), []byte("["), []byte("O")}, want: false},
		{name: "repeated ESC before CSI O", chunks: [][]byte{[]byte("\033\033[O")}, want: false},
		{name: "CSI ESC followed by CSI O", chunks: [][]byte{[]byte("\033[\033[O")}, want: false},
		{name: "interleaved keystrokes and other CSI sequences ignored", chunks: [][]byte{[]byte("hello\033[A\033[1;5O\033[Oworld\033[1;5I")}, want: false},
		{name: "multiple events in single read", chunks: [][]byte{[]byte("\033[O\033[I\033[O")}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := focusParser{focused: true}
			for _, chunk := range tc.chunks {
				p.feed(chunk)
			}
			if p.focused != tc.want {
				t.Fatalf("focused = %v, want %v", p.focused, tc.want)
			}
		})
	}
}

func TestFocusWatcherLifecycle(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	var out bytes.Buffer
	ft, err := startFocusWatcher(int(r.Fd()), false, printer.New(&out), nil)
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
	if out.String() != disableFocusReporting {
		t.Fatalf("got disable output %q, want %q", out.String(), disableFocusReporting)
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
