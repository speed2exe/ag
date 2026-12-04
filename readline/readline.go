//go:build cgo

// Package readline provides interactive line reading with history support
// using GNU readline via CGo.
package readline

/*
#cgo pkg-config: readline

#include <stdio.h>
#include <stdlib.h>
#include <readline/readline.h>
#include <readline/history.h>
#include <signal.h>

static volatile sig_atomic_t got_sigint = 0;
static volatile sig_atomic_t got_sigterm = 0;
static int was_interrupted = 0;
static int was_terminated = 0;

static struct sigaction old_sigint_action;
static struct sigaction old_sigterm_action;
static struct sigaction old_sighup_action;

static void native_signal_handler(int signo) {
	if (signo == SIGINT) {
		got_sigint = 1;
	} else {
		got_sigterm = 1;
	}
}

// Ctrl+C while readline owns the terminal should abort the current input
// (including any multi-line continuation buffered by the caller) without
// killing the process. SIGTERM/SIGHUP should unwind readline cleanly so the
// terminal is restored and the caller exits. Redraw/termination happens in
// readline's event hook, outside of signal context.
static int signal_event_hook(void) {
	if (got_sigterm) {
		got_sigterm = 0;
		was_terminated = 1;

		rl_crlf();
		rl_replace_line("", 0);
		rl_done = 1;

		return 0;
	}
	if (!got_sigint) {
		return 0;
	}
	got_sigint = 0;
	was_interrupted = 1;

	rl_crlf();
	rl_on_new_line();
	rl_replace_line("", 0);
	rl_done = 1;

	return 0;
}

static void setup_signal_handlers(void) {
	struct sigaction action = {0};

	was_interrupted = 0;
	was_terminated = 0;
	got_sigint = 0;
	got_sigterm = 0;
	action.sa_handler = native_signal_handler;
	action.sa_flags = SA_ONSTACK;
	sigemptyset(&action.sa_mask);

	sigaction(SIGINT, &action, &old_sigint_action);
	sigaction(SIGTERM, &action, &old_sigterm_action);
	sigaction(SIGHUP, &action, &old_sighup_action);
	rl_event_hook = signal_event_hook;
}

static int readline_was_interrupted(void) {
	return was_interrupted;
}

static int readline_was_terminated(void) {
	return was_terminated;
}

static void restore_signal_handlers(void) {
	rl_event_hook = NULL;
	got_sigint = 0;
	got_sigterm = 0;
	sigaction(SIGINT, &old_sigint_action, NULL);
	sigaction(SIGTERM, &old_sigterm_action, NULL);
	sigaction(SIGHUP, &old_sighup_action, NULL);
}

*/
import "C"

import (
	"errors"
	"io"
	"sync"
	"unsafe"
)

// ErrInterrupt is returned by ReadLine when the user presses Ctrl+C.
var ErrInterrupt = errors.New("interrupted")

var mu sync.Mutex

// ReadLine is only ever called in interactive mode, where stdin and stdout are
// already the terminal. Stop readline from installing its own signal handlers;
// SIGINT/SIGTERM/SIGHUP are handled by setup_signal_handlers instead.
func init() {
	C.rl_catch_signals = 0  /* don't install handlers for SIGINT/SIGTERM/SIGQUIT etc. */
	C.rl_catch_sigwinch = 0 /* don't install readline's SIGWINCH handler */
}

// ReadLine calls GNU readline with the given prompt string. ANSI escape codes
// in the prompt should be wrapped in \001...\002 so readline calculates visible
// prompt width accurately.
// Returns (line, nil) on success, ("", ErrInterrupt) on Ctrl+C, or ("", io.EOF) on EOF (Ctrl+D).
func ReadLine(prompt string) (string, error) {
	mu.Lock()
	defer mu.Unlock()

	promptCStr := C.CString(prompt)
	defer C.free(unsafe.Pointer(promptCStr))

	C.setup_signal_handlers()
	defer C.restore_signal_handlers()

	line := C.readline(promptCStr)
	if C.readline_was_terminated() != 0 {
		if line != nil {
			C.free(unsafe.Pointer(line))
		}
		return "", io.EOF
	}
	if C.readline_was_interrupted() != 0 {
		if line != nil {
			C.free(unsafe.Pointer(line))
		}
		return "", ErrInterrupt
	}
	if line == nil {
		return "", io.EOF
	}
	defer C.free(unsafe.Pointer(line))

	return C.GoString(line), nil
}

// AddHistory appends line to GNU readline's in-memory history list.
func AddHistory(line string) {
	mu.Lock()
	defer mu.Unlock()

	s := C.CString(line)
	defer C.free(unsafe.Pointer(s))
	C.add_history(s)
}

// StifleHistory caps GNU readline's in-memory history list to maxEntries.
func StifleHistory(maxEntries int) {
	if maxEntries <= 0 {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	C.stifle_history(C.int(maxEntries))
}
