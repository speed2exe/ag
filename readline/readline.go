//go:build cgo

// Package readline provides interactive line reading with history support
// using GNU readline via CGo.
package readline

/*
#cgo pkg-config: readline

#include <errno.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <readline/readline.h>
#include <readline/history.h>
#include <unistd.h>

enum {
	AG_SIG_INT   = 1 << 0,
	AG_SIG_TERM  = 1 << 1,
	AG_SIG_WINCH = 1 << 2,
};

// Guarded by Go's mu mutex (only one ReadLine call runs at a time).
static int sig_pipe_read = -1;
static int pending_sigs = 0;
static int handled_abort = 0;

static int read_sig_pipe(void) {
	char buf[64];
	ssize_t n;
	do {
		n = read(sig_pipe_read, buf, sizeof(buf));
	} while (n < 0 && errno == EINTR);
	if (n <= 0) {
		return 0;
	}
	for (ssize_t i = 0; i < n; i++) {
		pending_sigs |= (unsigned char)buf[i];
	}
	return 1;
}

// Ctrl+C while readline owns the terminal should abort the current input
// (including any multi-line continuation buffered by the caller) without
// killing the process. SIGTERM/SIGHUP should unwind readline cleanly so the
// terminal is restored and the caller exits. Returns 0 if no abort is pending,
// '\n' on the first abort so readline dispatches rl_newline once, or EOF if
// rl_done is already set (breaking internal readers such as bracketed paste).
static int handle_pending_signals(void) {
	if (pending_sigs & AG_SIG_WINCH) {
		pending_sigs &= ~AG_SIG_WINCH;
		rl_resize_terminal();
	}
	int sig = pending_sigs & (AG_SIG_INT | AG_SIG_TERM);
	if (sig == 0) {
		return 0;
	}
	handled_abort |= sig;
	if (rl_done) {
		return EOF;
	}
	if (sig & AG_SIG_INT) {
		rl_echo_signal_char(SIGINT);
	}
	// Setting rl_done and returning '\n' normally dispatches to rl_newline,
	// which emits the single newline we want.
	rl_replace_line("", 0);
	rl_done = 1;
	return '\n';
}

// Custom rl_getc_function that waits on both stdin and the Go-managed signal
// pipe so signals delivered to any Go thread wake readline immediately without
// rl_event_hook's 100ms polling delay.
static int signal_getc(FILE *stream) {
	if (stream == NULL) {
		return EOF;
	}
	int in_fd = fileno(stream);
	if (in_fd < 0) {
		return EOF;
	}
	struct pollfd fds[2] = {
		{.fd = in_fd, .events = POLLIN},
		{.fd = sig_pipe_read, .events = POLLIN},
	};
	nfds_t nfds = sig_pipe_read >= 0 ? 2 : 1;
	for (;;) {
		int abort_ch = handle_pending_signals();
		if (abort_ch != 0) {
			return abort_ch;
		}
		int n = poll(fds, nfds, -1);
		if (n < 0) {
			if (errno == EINTR) {
				continue;
			}
			return EOF;
		}
		if (nfds == 2 && (fds[1].revents & POLLIN)) {
			if (!read_sig_pipe()) {
				sig_pipe_read = -1;
				nfds = 1;
			}
			continue;
		}
		if (nfds == 2 && (fds[1].revents & (POLLERR | POLLHUP | POLLNVAL))) {
			sig_pipe_read = -1;
			nfds = 1;
			continue;
		}
		if (fds[0].revents & (POLLIN | POLLHUP | POLLERR | POLLNVAL)) {
			unsigned char c;
			ssize_t r = read(in_fd, &c, 1);
			if (r == 1) {
				return (int)c;
			}
			if (r == 0) {
				return EOF;
			}
			if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) {
				continue;
			}
			return EOF;
		}
	}
}

static char *read_line_with_signals(const char *prompt, int sig_fd, int *sig_out) {
	int old_catch_signals = rl_catch_signals;
	int old_catch_sigwinch = rl_catch_sigwinch;
	rl_getc_func_t *old_getc = rl_getc_function;

	sig_pipe_read = sig_fd;
	pending_sigs = 0;
	handled_abort = 0;
	rl_catch_signals = 0;
	rl_catch_sigwinch = 0;
	rl_last_func = NULL;
	rl_getc_function = signal_getc;

	char *line = readline(prompt);

	rl_getc_function = old_getc;
	rl_catch_signals = old_catch_signals;
	rl_catch_sigwinch = old_catch_sigwinch;
	sig_pipe_read = -1;

	if (handled_abort != 0 && rl_last_func != rl_newline) {
		// Modal states (e.g. Ctrl+R incremental search) or EOF-unwound readers
		// (e.g. bracketed paste) exit without running rl_newline; advance one line.
		rl_crlf();
		if (rl_outstream != NULL) {
			fflush(rl_outstream);
		}
	}
	*sig_out = handled_abort;
	return line;
}
*/
import "C"

import (
	"errors"
	"io"
	"math"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"unsafe"
)

// ErrInterrupt is returned by ReadLine when the user presses Ctrl+C.
var ErrInterrupt = errors.New("interrupted")

var mu sync.Mutex

// ReadLine calls GNU readline with the given prompt string. ANSI escape codes
// in the prompt should be wrapped in \001...\002 so readline calculates visible
// prompt width accurately.
// Returns (line, nil) on success, ("", ErrInterrupt) on Ctrl+C, or ("", io.EOF) on EOF (Ctrl+D) or SIGTERM/SIGHUP.
func ReadLine(prompt string) (string, error) {
	mu.Lock()
	defer mu.Unlock()

	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()

	// Use os/signal.Notify rather than C sigaction so callers' signal.NotifyContext
	// subscriptions still receive SIGTERM/SIGHUP while ReadLine is active.
	sigCh := make(chan os.Signal, 16)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGWINCH)
	stopCh := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		gotTerm := false
		defer func() { done <- gotTerm }()
		for {
			select {
			case s := <-sigCh:
				b := byte(C.AG_SIG_TERM)
				switch s {
				case syscall.SIGINT:
					b = C.AG_SIG_INT
				case syscall.SIGWINCH:
					b = C.AG_SIG_WINCH
				default:
					gotTerm = true
				}
				_, _ = w.Write([]byte{b})
			case <-stopCh:
				return
			}
		}
	}()

	promptCStr := C.CString(prompt)
	defer C.free(unsafe.Pointer(promptCStr))

	var sig C.int
	line := C.read_line_with_signals(promptCStr, C.int(r.Fd()), &sig)
	defer C.free(unsafe.Pointer(line))

	signal.Stop(sigCh)
	close(stopCh)
	_ = w.Close() // unblocks any in-flight Write if the pipe filled up
	gotTerm := <-done
	for len(sigCh) > 0 {
		if s := <-sigCh; s == syscall.SIGTERM || s == syscall.SIGHUP {
			gotTerm = true
		}
	}

	if gotTerm || sig&C.AG_SIG_TERM != 0 {
		return "", io.EOF
	}
	if sig&C.AG_SIG_INT != 0 {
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
// Non-positive values are ignored (leaving history unstifled).
func StifleHistory(maxEntries int) {
	if maxEntries <= 0 {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	C.stifle_history(C.int(min(maxEntries, math.MaxInt32)))
}
