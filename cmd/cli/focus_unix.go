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
)

// focusTracker monitors terminal focus events (DECSET 1004) while an
// interactive turn is executing. Stop must be called before returning control
// to readline so focus reporting and terminal settings are restored.
type focusTracker struct {
	fd         int
	wakeR      *os.File
	wakeW      *os.File
	wg         sync.WaitGroup
	focused    atomic.Bool
	stopOnce   sync.Once
	beforeStop func()
	afterStop  func()
}

// startFocusTracker enables xterm focus reporting and switches stdin to
// non-canonical, no-echo mode (keeping ISIG enabled so Ctrl+C still sends
// SIGINT). Returns nil if stdin or stdout is not a terminal or setup fails.
func startFocusTracker(p *printer.Printer) *focusTracker {
	stdinFd := int(os.Stdin.Fd())
	stdoutFd := int(os.Stdout.Fd())
	if !term.IsTerminal(stdinFd) || !term.IsTerminal(stdoutFd) {
		return nil
	}

	termios, err := unix.IoctlGetTermios(stdinFd, ioctlReadTermios)
	if err != nil {
		log.Warnf("failed to get terminal state for focus tracking: %v", err)
		return nil
	}
	oldState := *termios

	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		log.Warnf("failed to create focus watcher pipe: %v", err)
		return nil
	}

	newState := *termios
	newState.Lflag &^= unix.ICANON | unix.ECHO
	newState.Cc[unix.VMIN] = 1
	newState.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(stdinFd, ioctlWriteTermios, &newState); err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		log.Warnf("failed to configure terminal for focus tracking: %v", err)
		return nil
	}

	beforeStop := func() {
		p.Print(disableFocusReporting)
		p.Flush()
	}
	afterStop := func() {
		if err := unix.IoctlSetTermios(stdinFd, ioctlWriteTermios, &oldState); err != nil {
			log.Warnf("failed to restore terminal state after focus tracking: %v", err)
		}
	}

	p.Print(enableFocusReporting)
	p.Flush()

	return launchFocusWatcher(stdinFd, wakeR, wakeW, beforeStop, afterStop)
}

func startFocusWatcher(fd int, beforeStop, afterStop func()) (*focusTracker, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return launchFocusWatcher(fd, wakeR, wakeW, beforeStop, afterStop), nil
}

func launchFocusWatcher(fd int, wakeR, wakeW *os.File, beforeStop, afterStop func()) *focusTracker {
	ft := &focusTracker{
		fd:         fd,
		wakeR:      wakeR,
		wakeW:      wakeW,
		beforeStop: beforeStop,
		afterStop:  afterStop,
	}
	ft.focused.Store(true)
	ft.wg.Go(ft.watch)
	return ft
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
	parser := newFocusParser()
	buf := make([]byte, 64)
	pollFds := []unix.PollFd{
		{Fd: int32(ft.fd), Events: unix.POLLIN},
		{Fd: int32(ft.wakeR.Fd()), Events: unix.POLLIN},
	}

	readAndFeed := func() bool {
		nr, err := unix.Read(ft.fd, buf)
		if err != nil {
			return errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN)
		}
		if nr <= 0 {
			return false
		}
		parser.feed(buf[:nr])
		ft.focused.Store(parser.focused)
		return true
	}

	drain := func() {
		stdinOnly := pollFds[:1]
		for range 16 {
			n, err := pollRetry(stdinOnly, 0)
			if err != nil || n <= 0 || stdinOnly[0].Revents&unix.POLLIN == 0 {
				return
			}
			if !readAndFeed() {
				return
			}
		}
	}

	for {
		if _, err := pollRetry(pollFds, -1); err != nil {
			return
		}
		if pollFds[0].Revents&unix.POLLIN != 0 && !readAndFeed() {
			return
		}
		if pollFds[1].Revents != 0 {
			drain()
			return
		}
		if pollFds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
	}
}

// Stop disables focus reporting, stops the input watcher, restores terminal
// settings, and reports whether the terminal was focused when stopped.
// Stop is idempotent and safe to call on a nil receiver.
func (ft *focusTracker) Stop() bool {
	if ft == nil {
		return true
	}
	ft.stopOnce.Do(func() {
		if ft.beforeStop != nil {
			ft.beforeStop()
		}
		_ = ft.wakeW.Close()
		ft.wg.Wait()
		_ = ft.wakeR.Close()
		if ft.afterStop != nil {
			ft.afterStop()
		}
	})
	return ft.focused.Load()
}
