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
#include <stdatomic.h>

static atomic_int got_sig = 0; // 0 = none, 1 = SIGINT, 2 = SIGTERM/SIGHUP
static atomic_int got_sigwinch = 0;

static const int handled_signals[] = {SIGINT, SIGTERM, SIGHUP, SIGWINCH};
#define HANDLED_SIGNAL_COUNT (sizeof(handled_signals) / sizeof(handled_signals[0]))

static void native_signal_handler(int signo) {
	if (signo == SIGWINCH) {
		got_sigwinch = 1;
	} else if (signo == SIGINT) {
		int expected = 0;
		atomic_compare_exchange_strong(&got_sig, &expected, 1);
	} else {
		got_sig = 2;
	}
}

// Ctrl+C while readline owns the terminal should abort the current input
// (including any multi-line continuation buffered by the caller) without
// killing the process. SIGTERM/SIGHUP should unwind readline cleanly so the
// terminal is restored and the caller exits. Redraw/termination/resize happen
// in readline's event hook, outside of signal context.
static int signal_event_hook(void) {
	if (atomic_exchange(&got_sigwinch, 0)) {
		rl_resize_terminal();
	}
	if (rl_done || !got_sig) {
		return 0;
	}
	// Setting rl_done causes rl_read_key to return '\n', which normally
	// dispatches to rl_newline and emits the single newline we want.
	// Calling rl_crlf() here would emit a duplicate second newline.
	rl_replace_line("", 0);
	rl_done = 1;
	return 0;
}

// Runs readline with custom signal handlers installed and restores previous
// handlers before reading sticky signal flags so signals arriving while
// unwinding are observed. Sets *sig_out to 2 (SIGTERM/SIGHUP), 1 (SIGINT), or 0.
static char *read_line_with_signals(const char *prompt, int *sig_out) {
	struct sigaction action = {0};
	struct sigaction old_actions[HANDLED_SIGNAL_COUNT];

	got_sig = 0;
	got_sigwinch = 0;
	rl_last_func = NULL;
	action.sa_handler = native_signal_handler;
	action.sa_flags = SA_ONSTACK;
	sigemptyset(&action.sa_mask);

	for (size_t i = 0; i < HANDLED_SIGNAL_COUNT; i++) {
		sigaction(handled_signals[i], &action, &old_actions[i]);
	}
	rl_event_hook = signal_event_hook;

	char *line = readline(prompt);

	rl_event_hook = NULL;
	for (size_t i = 0; i < HANDLED_SIGNAL_COUNT; i++) {
		sigaction(handled_signals[i], &old_actions[i], NULL);
	}
	int sig = got_sig;
	if (sig != 0 && line != NULL && rl_last_func != rl_newline) {
		// Modal states (e.g. Ctrl+R incremental search) consume the synthetic
		// '\n' from rl_read_key without running rl_newline; advance one line.
		rl_crlf();
	}
	*sig_out = sig;
	return line;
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
// SIGINT/SIGTERM/SIGHUP are handled by read_line_with_signals instead.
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

	var sig C.int
	line := C.read_line_with_signals(promptCStr, &sig)
	if line != nil {
		defer C.free(unsafe.Pointer(line))
	}
	if sig == 1 {
		return "", ErrInterrupt
	}
	if sig == 2 || line == nil {
		return "", io.EOF
	}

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
