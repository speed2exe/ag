//go:build cgo

// Package readline provides interactive line reading with history support
// using GNU readline via CGo.
package readline

/*
#cgo pkg-config: readline

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <readline/readline.h>
#include <readline/history.h>
#include <signal.h>
#include <stdatomic.h>

static atomic_int got_sigint = 0;
static atomic_int got_sigterm = 0;
static atomic_int got_sigwinch = 0;

static const int handled_signals[] = {SIGINT, SIGTERM, SIGHUP, SIGWINCH};
static struct sigaction old_actions[4];

static unsigned char *typeahead_buf = NULL;
static size_t typeahead_pos = 0;
static size_t typeahead_len = 0;

static void clear_typeahead(void) {
	free(typeahead_buf);
	typeahead_buf = NULL;
	typeahead_pos = 0;
	typeahead_len = 0;
	rl_input_available_hook = NULL;
}

static void push_typeahead(const unsigned char *data, size_t n) {
	size_t unread = typeahead_len - typeahead_pos;
	if (n == 0 || n > (size_t)-1 - unread) {
		return;
	}
	unsigned char *next = malloc(unread + n);
	if (next == NULL) {
		return;
	}
	if (unread > 0) {
		memcpy(next, typeahead_buf + typeahead_pos, unread);
	}
	memcpy(next + unread, data, n);
	free(typeahead_buf);
	typeahead_buf = next;
	typeahead_pos = 0;
	typeahead_len = unread + n;
}

static int typeahead_input_available(void) {
	return typeahead_pos < typeahead_len ? 1 : 0;
}

static int typeahead_getc(FILE *stream) {
	if (typeahead_pos < typeahead_len) {
		if (!got_sigint && !got_sigterm) {
			int c = typeahead_buf[typeahead_pos++];
			if (typeahead_pos == typeahead_len) {
				clear_typeahead();
			}
			return c;
		}
		clear_typeahead();
	}
	return rl_getc(stream);
}

static void init_readline(void) {
	rl_catch_signals = 0;  // don't install handlers for SIGINT/SIGTERM/SIGQUIT etc.
	rl_catch_sigwinch = 0; // don't install readline's SIGWINCH handler
	rl_getc_function = typeahead_getc;
}

static void native_signal_handler(int signo) {
	if (signo == SIGINT) {
		got_sigint = 1;
	} else if (signo == SIGWINCH) {
		got_sigwinch = 1;
	} else {
		got_sigterm = 1;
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
	if (rl_done || (!got_sigterm && !got_sigint)) {
		return 0;
	}
	rl_crlf();
	if (!got_sigterm) {
		rl_on_new_line();
	}
	rl_replace_line("", 0);
	rl_done = 1;
	return 0;
}

static void setup_signal_handlers(void) {
	struct sigaction action = {0};

	got_sigint = 0;
	got_sigterm = 0;
	got_sigwinch = 0;
	action.sa_handler = native_signal_handler;
	action.sa_flags = SA_ONSTACK;
	sigemptyset(&action.sa_mask);

	for (size_t i = 0; i < sizeof(handled_signals)/sizeof(handled_signals[0]); i++) {
		sigaction(handled_signals[i], &action, &old_actions[i]);
	}
	rl_event_hook = signal_event_hook;
	// Only install rl_input_available_hook while buffered typeahead exists so
	// readline falls back to its own select/FIONREAD check on live stdin once
	// the buffer drains.
	rl_input_available_hook = (typeahead_pos < typeahead_len) ? typeahead_input_available : NULL;
}

// Restores previous handlers before reading sticky signal flags so signals
// arriving between readline returning and handler restoration are observed.
// Returns 2 for SIGTERM/SIGHUP, 1 for SIGINT, or 0 if no signal fired.
static int restore_signal_handlers(void) {
	rl_event_hook = NULL;
	rl_input_available_hook = NULL;
	for (size_t i = 0; i < sizeof(handled_signals)/sizeof(handled_signals[0]); i++) {
		sigaction(handled_signals[i], &old_actions[i], NULL);
	}
	int sig = got_sigterm ? 2 : (got_sigint ? 1 : 0);
	if (sig != 0) {
		clear_typeahead();
	}
	return sig;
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
	C.init_readline()
}

// PushInput queues raw terminal input bytes to be consumed by subsequent
// ReadLine calls before reading live bytes from stdin.
func PushInput(data []byte) {
	if len(data) == 0 {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	C.push_typeahead((*C.uchar)(unsafe.Pointer(&data[0])), C.size_t(len(data)))
}

// ClearInput discards any queued input bytes previously added via PushInput.
func ClearInput() {
	mu.Lock()
	defer mu.Unlock()
	C.clear_typeahead()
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
	line := C.readline(promptCStr)
	if line != nil {
		defer C.free(unsafe.Pointer(line))
	}
	switch C.restore_signal_handlers() {
	case 2:
		return "", io.EOF
	case 1:
		return "", ErrInterrupt
	}
	if line == nil {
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
