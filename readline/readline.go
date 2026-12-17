//go:build cgo

// Package readline provides interactive line reading with history support
// using GNU readline via CGo.
package readline

/*
#cgo pkg-config: readline

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <readline/readline.h>
#include <readline/history.h>
#include <signal.h>
#include <stdatomic.h>
#include <unistd.h>

enum {
	AG_SIG_INT   = 1 << 0,
	AG_SIG_TERM  = 1 << 1,
	AG_SIG_WINCH = 1 << 2,
	AG_SIG_ABORT = AG_SIG_INT | AG_SIG_TERM,
};

static atomic_int got_sigs = 0;
static int sig_pipe_read = -1;
static atomic_int sig_pipe_write = -1;

static const int handled_signals[] = {SIGINT, SIGTERM, SIGHUP, SIGWINCH};
#define HANDLED_SIGNAL_COUNT (sizeof(handled_signals) / sizeof(handled_signals[0]))

// Initializes a process-lifetime non-blocking self-pipe used to wake poll()
// immediately when a signal is delivered to any Go OS thread. Kept open for
// process lifetime so an in-flight signal handler can never write to a reused fd.
static void init_sig_pipe(void) {
	if (sig_pipe_read >= 0) {
		return;
	}
	int fds[2];
	if (pipe(fds) != 0) {
		return;
	}
	for (int i = 0; i < 2; i++) {
		int fl = fcntl(fds[i], F_GETFL, 0);
		if (fl < 0 || fcntl(fds[i], F_SETFL, fl | O_NONBLOCK) != 0) {
			close(fds[0]);
			close(fds[1]);
			return;
		}
		int fdfl = fcntl(fds[i], F_GETFD, 0);
		if (fdfl >= 0) {
			fcntl(fds[i], F_SETFD, fdfl | FD_CLOEXEC);
		}
	}
	sig_pipe_read = fds[0];
	atomic_store(&sig_pipe_write, fds[1]);
}

static void drain_sig_pipe(void) {
	if (sig_pipe_read < 0) {
		return;
	}
	char buf[64];
	for (;;) {
		ssize_t r = read(sig_pipe_read, buf, sizeof(buf));
		if (r > 0 || (r < 0 && errno == EINTR)) {
			continue;
		}
		break;
	}
}

static void native_signal_handler(int signo) {
	int saved_errno = errno;
	int bit = signo == SIGWINCH ? AG_SIG_WINCH : signo == SIGINT ? AG_SIG_INT : AG_SIG_TERM;
	atomic_fetch_or(&got_sigs, bit);
	int wfd = atomic_load(&sig_pipe_write);
	if (wfd >= 0) {
		char b = 1;
		ssize_t ignored = write(wfd, &b, 1);
		(void)ignored;
	}
	errno = saved_errno;
}

// Ctrl+C while readline owns the terminal should abort the current input
// (including any multi-line continuation buffered by the caller) without
// killing the process. SIGTERM/SIGHUP should unwind readline cleanly so the
// terminal is restored and the caller exits. Returns 0 if no abort is pending,
// '\n' on the first abort so readline dispatches rl_newline once, or EOF if
// rl_done is already set (breaking internal readers such as bracketed paste).
static int handle_pending_signals(void) {
	if (atomic_fetch_and(&got_sigs, ~AG_SIG_WINCH) & AG_SIG_WINCH) {
		rl_resize_terminal();
	}
	int sig = atomic_load(&got_sigs) & AG_SIG_ABORT;
	if (sig == 0) {
		return 0;
	}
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

// Custom rl_getc_function that waits on both stdin and the signal self-pipe so
// signals delivered to any Go thread wake readline immediately without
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

		int n = poll(fds, nfds, nfds == 2 ? -1 : 100);
		if (n < 0) {
			if (errno == EINTR) {
				continue;
			}
			return EOF;
		}

		if (nfds == 2 && (fds[1].revents & POLLIN)) {
			drain_sig_pipe();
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

// Runs readline with custom signal handlers installed and restores previous
// handlers before reading sticky signal flags so signals arriving while
// unwinding are observed. Sets *sig_out to a bitmask of SIGINT (1) and SIGTERM/SIGHUP (2).
static char *read_line_with_signals(const char *prompt, int *sig_out) {
	struct sigaction action = {0};
	struct sigaction old_actions[HANDLED_SIGNAL_COUNT];
	int installed[HANDLED_SIGNAL_COUNT] = {0};

	init_sig_pipe();
	drain_sig_pipe();

	int old_catch_signals = rl_catch_signals;
	int old_catch_sigwinch = rl_catch_sigwinch;
	rl_catch_signals = 0;
	rl_catch_sigwinch = 0;
	atomic_store(&got_sigs, 0);
	rl_last_func = NULL;
	action.sa_handler = native_signal_handler;
	action.sa_flags = SA_ONSTACK;
	sigemptyset(&action.sa_mask);

	for (size_t i = 0; i < HANDLED_SIGNAL_COUNT; i++) {
		installed[i] = sigaction(handled_signals[i], &action, &old_actions[i]) == 0;
	}
	rl_getc_func_t *old_getc = rl_getc_function;
	rl_getc_function = signal_getc;

	char *line = readline(prompt);

	rl_getc_function = old_getc;
	rl_catch_signals = old_catch_signals;
	rl_catch_sigwinch = old_catch_sigwinch;
	for (size_t i = 0; i < HANDLED_SIGNAL_COUNT; i++) {
		if (installed[i]) {
			sigaction(handled_signals[i], &old_actions[i], NULL);
		}
	}
	int sig = atomic_load(&got_sigs) & AG_SIG_ABORT;
	if (sig != 0 && rl_last_func != rl_newline) {
		// Modal states (e.g. Ctrl+R incremental search) or EOF-unwound readers
		// (e.g. bracketed paste) exit without running rl_newline; advance one line.
		rl_crlf();
		if (rl_outstream != NULL) {
			fflush(rl_outstream);
		}
	}
	*sig_out = sig;
	return line;
}

*/
import "C"

import (
	"errors"
	"io"
	"math"
	"sync"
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

	promptCStr := C.CString(prompt)
	defer C.free(unsafe.Pointer(promptCStr))

	var sig C.int
	line := C.read_line_with_signals(promptCStr, &sig)
	defer C.free(unsafe.Pointer(line))
	if sig&C.AG_SIG_TERM != 0 {
		return "", io.EOF
	}
	if sig&C.AG_SIG_INT != 0 && (line == nil || *line == 0) {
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
