//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package main

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/printer"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	enableFocusReporting  = "\033[?1004h"
	disableFocusReporting = "\033[?1004l"
	maxTypeaheadBytes     = 64 * 1024
)

// focusParser scans terminal input bytes for xterm DECSET 1004 focus events:
//   - ESC [ I: terminal gained focus
//   - ESC [ O: terminal lost focus
//
// All other bytes are preserved in typeahead (capped at maxTypeaheadBytes) so
// keystrokes typed while a turn is processing can be replayed into readline.
type focusParser struct {
	state     uint8 // 0=ground, 1=ESC, 2=CSI
	focused   bool
	typeahead []byte
}

func (p *focusParser) appendTypeahead(b byte) {
	if len(p.typeahead) < maxTypeaheadBytes {
		p.typeahead = append(p.typeahead, b)
	}
}

func (p *focusParser) feed(data []byte) {
	for _, b := range data {
		switch {
		case p.state == 1 && b == '[':
			p.state = 2
		case p.state == 2 && b == 'I':
			p.focused, p.state = true, 0
		case p.state == 2 && b == 'O':
			p.focused, p.state = false, 0
		default:
			p.flush()
			if b == 0x1b {
				p.state = 1
			} else {
				p.appendTypeahead(b)
			}
		}
	}
}

// flush emits any trailing incomplete ESC / ESC[ prefix when input watching ends.
func (p *focusParser) flush() {
	if p.state >= 1 {
		p.appendTypeahead(0x1b)
	}
	if p.state == 2 {
		p.appendTypeahead('[')
	}
	p.state = 0
}

// focusTracker monitors terminal focus events (DECSET 1004) while an
// interactive turn is executing. Stop must be called before returning control
// to readline so focus reporting and terminal settings are restored.
type focusTracker struct {
	fd          int
	printer     *printer.Printer
	origTermios *unix.Termios
	wakeR       *os.File
	wakeW       *os.File
	wg          sync.WaitGroup
	focused     atomic.Bool
	typeahead   []byte
	stopOnce    sync.Once
}

func restoreTermios(fd int, orig *unix.Termios) {
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, orig); err != nil {
		log.Warnf("failed to restore terminal state after focus tracking: %v", err)
	}
}

// startFocusTracker enables xterm focus reporting and switches stdin to
// non-canonical, no-echo mode (keeping ISIG enabled so Ctrl+C still sends
// SIGINT). Returns nil if stdin or stdout is not a terminal or setup fails.
func startFocusTracker(p *printer.Printer) *focusTracker {
	stdinFd := int(os.Stdin.Fd())
	if !term.IsTerminal(stdinFd) || !p.IsTTY() {
		return nil
	}

	termios, err := unix.IoctlGetTermios(stdinFd, ioctlReadTermios)
	if err != nil {
		log.Warnf("failed to get terminal state for focus tracking: %v", err)
		return nil
	}
	newState := *termios
	newState.Lflag &^= unix.ICANON | unix.ECHO
	newState.Cc[unix.VMIN] = 0
	newState.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(stdinFd, ioctlWriteTermios, &newState); err != nil {
		log.Warnf("failed to configure terminal for focus tracking: %v", err)
		return nil
	}

	ft, err := startFocusWatcher(stdinFd, p, termios)
	if err != nil {
		restoreTermios(stdinFd, termios)
		log.Warnf("failed to start focus watcher: %v", err)
		return nil
	}

	p.Print(enableFocusReporting)
	return ft
}

func startFocusWatcher(fd int, p *printer.Printer, origTermios *unix.Termios) (*focusTracker, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	ft := &focusTracker{
		fd:          fd,
		printer:     p,
		origTermios: origTermios,
		wakeR:       wakeR,
		wakeW:       wakeW,
	}
	ft.focused.Store(true)
	ft.wg.Go(ft.watch)
	return ft, nil
}

func pollRetry(fds []unix.PollFd, timeout int) (int, error) {
	for {
		n, err := unix.Poll(fds, timeout)
		if !errors.Is(err, unix.EINTR) {
			return n, err
		}
	}
}

func (ft *focusTracker) watch() {
	parser := focusParser{focused: true}
	defer func() {
		parser.flush()
		ft.typeahead = parser.typeahead
	}()

	buf := make([]byte, 256)
	pollFds := []unix.PollFd{
		{Fd: int32(ft.fd), Events: unix.POLLIN},
		{Fd: int32(ft.wakeR.Fd()), Events: unix.POLLIN},
	}

	readAndFeed := func(revents int16) (int, bool) {
		nr, err := unix.Read(ft.fd, buf)
		if err != nil {
			return 0, errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN)
		}
		if nr <= 0 {
			// With VMIN=0, VTIME=0 on a TTY, a 0-byte read means no bytes were
			// ready (spurious POLLIN), not EOF.
			return 0, ft.origTermios != nil && revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) == 0
		}
		parser.feed(buf[:nr])
		ft.focused.Store(parser.focused)
		return nr, true
	}

	for {
		if _, err := pollRetry(pollFds, -1); err != nil {
			return
		}
		if pollFds[0].Revents&unix.POLLIN != 0 {
			if _, ok := readAndFeed(pollFds[0].Revents); !ok {
				return
			}
		}
		if pollFds[1].Revents != 0 {
			stdinOnly := pollFds[:1]
			for range 16 {
				n, err := pollRetry(stdinOnly, 0)
				if err != nil || n <= 0 || stdinOnly[0].Revents&unix.POLLIN == 0 {
					return
				}
				if nr, ok := readAndFeed(stdinOnly[0].Revents); !ok || nr == 0 {
					return
				}
			}
			return
		}
		if pollFds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
	}
}

// Stop disables focus reporting, stops the input watcher, restores terminal
// settings, and returns whether the terminal was focused when stopped along
// with any non-focus keystrokes buffered while watching.
// Stop is idempotent and safe to call on a nil receiver.
func (ft *focusTracker) Stop() (bool, []byte) {
	if ft == nil {
		return true, nil
	}
	ft.stopOnce.Do(func() {
		if ft.printer != nil {
			ft.printer.Print(disableFocusReporting)
		}
		_ = ft.wakeW.Close()
		ft.wg.Wait()
		_ = ft.wakeR.Close()
		if ft.origTermios != nil {
			restoreTermios(ft.fd, ft.origTermios)
		}
	})
	return ft.focused.Load(), ft.typeahead
}
