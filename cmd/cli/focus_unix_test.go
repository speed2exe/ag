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
		name          string
		chunks        []string
		wantFocused   bool
		wantTypeahead string
	}{
		{name: "initial state is focused", wantFocused: true},
		{name: "focus out", chunks: []string{"\033[O"}, wantFocused: false},
		{name: "focus out then focus in", chunks: []string{"\033[O", "\033[I"}, wantFocused: true},
		{name: "focus out split across reads", chunks: []string{"\033", "[", "O"}, wantFocused: false},
		{name: "repeated ESC before CSI O", chunks: []string{"\033\033[O"}, wantFocused: false, wantTypeahead: "\033"},
		{name: "CSI ESC followed by CSI O", chunks: []string{"\033[\033[O"}, wantFocused: false, wantTypeahead: "\033["},
		{name: "interleaved keystrokes and other CSI sequences preserved", chunks: []string{"hello\033[A\033[1;5O\033[Oworld\033[1;5I"}, wantFocused: false, wantTypeahead: "hello\033[A\033[1;5Oworld\033[1;5I"},
		{name: "multiple events in single read", chunks: []string{"\033[O\033[I\033[O"}, wantFocused: false},
		{name: "non-CSI escape sequence preserved", chunks: []string{"a\033xb"}, wantFocused: true, wantTypeahead: "a\033xb"},
		{name: "trailing ESC flushed on stop", chunks: []string{"abc\033"}, wantFocused: true, wantTypeahead: "abc\033"},
		{name: "trailing CSI flushed on stop", chunks: []string{"abc\033["}, wantFocused: true, wantTypeahead: "abc\033["},
		{name: "arrow key split across reads", chunks: []string{"ab\033", "[D!"}, wantFocused: true, wantTypeahead: "ab\033[D!"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := focusParser{focused: true}
			for _, chunk := range tc.chunks {
				p.feed([]byte(chunk))
			}
			p.flush()
			if p.focused != tc.wantFocused {
				t.Fatalf("focused = %v, want %v", p.focused, tc.wantFocused)
			}
			if string(p.typeahead) != tc.wantTypeahead {
				t.Fatalf("typeahead = %q, want %q", p.typeahead, tc.wantTypeahead)
			}
		})
	}
}

func TestFocusParserTypeaheadCap(t *testing.T) {
	p := focusParser{focused: true}
	p.feed(bytes.Repeat([]byte{'a'}, maxTypeaheadBytes+128))
	// Focus events must still be tracked after the typeahead buffer fills.
	p.feed([]byte("\033[O"))
	p.flush()

	if len(p.typeahead) != maxTypeaheadBytes {
		t.Fatalf("len(typeahead) = %d, want %d", len(p.typeahead), maxTypeaheadBytes)
	}
	if p.focused {
		t.Fatal("focused = true, want false after ESC[O past buffer cap")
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
	ft, err := startFocusWatcher(int(r.Fd()), printer.New(&out), nil)
	if err != nil {
		t.Fatalf("startFocusWatcher: %v", err)
	}

	// Send keystrokes interleaved with a focus-out split across two writes.
	if _, err := w.Write([]byte("hi \033[")); err != nil {
		t.Fatalf("write part 1: %v", err)
	}
	if _, err := w.Write([]byte("Othere\033")); err != nil {
		t.Fatalf("write part 2: %v", err)
	}

	// Wait briefly for watcher to observe focus-out before stopping.
	deadline := time.Now().Add(time.Second)
	for ft.focused.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	focused, typeahead := ft.Stop()
	if focused {
		t.Fatal("Stop() focused = true, want false after ESC[O")
	}
	if string(typeahead) != "hi there\033" {
		t.Fatalf("Stop() typeahead = %q, want %q", typeahead, "hi there\033")
	}
	// Stop must be idempotent and preserve both focus state and typeahead.
	focused2, typeahead2 := ft.Stop()
	if focused2 || string(typeahead2) != "hi there\033" {
		t.Fatalf("second Stop() = (%v, %q), want (false, %q)", focused2, typeahead2, "hi there\033")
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

	ft, err := startFocusWatcher(int(r.Fd()), nil, nil)
	if err != nil {
		t.Fatalf("startFocusWatcher: %v", err)
	}

	// Write typeahead + focus-out and immediately call Stop; Stop should drain both.
	if _, err := w.Write([]byte("next prompt\n\033[O")); err != nil {
		t.Fatalf("write: %v", err)
	}

	focused, typeahead := ft.Stop()
	if focused {
		t.Fatal("Stop() focused = true, want false after queued ESC[O")
	}
	if string(typeahead) != "next prompt\n" {
		t.Fatalf("Stop() typeahead = %q, want %q", typeahead, "next prompt\n")
	}
}
