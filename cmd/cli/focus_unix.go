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

// focusTracker monitors terminal focus events (DECSET 1004) while an
// interactive turn is executing. Stop must be called before returning control
// to readline so focus reporting and terminal settings are restored.
type focusTracker struct {
	fd         int
	wakeR      *os.File
	wakeW      *os.File
	done       chan struct{}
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

	newState := *termios
	newState.Lflag &^= unix.ICANON | unix.ECHO
	newState.Cc[unix.VMIN] = 1
	newState.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(stdinFd, ioctlWriteTermios, &newState); err != nil {
		log.Warnf("failed to configure terminal for focus tracking: %v", err)
		return nil
	}

	beforeStop := func() {
		p.Print(printer.DisableFocusReporting)
		p.Flush()
	}
	afterStop := func() {
		if err := unix.IoctlSetTermios(stdinFd, ioctlWriteTermios, &oldState); err != nil {
			log.Warnf("failed to restore terminal state after focus tracking: %v", err)
		}
	}

	p.Print(printer.EnableFocusReporting)
	p.Flush()

	ft, err := startFocusWatcher(stdinFd, beforeStop, afterStop)
	if err != nil {
		log.Warnf("failed to start focus watcher: %v", err)
		beforeStop()
		afterStop()
		return nil
	}
	return ft
}

func startFocusWatcher(fd int, beforeStop, afterStop func()) (*focusTracker, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	ft := &focusTracker{
		fd:         fd,
		wakeR:      wakeR,
		wakeW:      wakeW,
		done:       make(chan struct{}),
		beforeStop: beforeStop,
		afterStop:  afterStop,
	}
	ft.focused.Store(true)

	go ft.watch()
	return ft, nil
}

func (ft *focusTracker) watch() {
	defer close(ft.done)

	parser := newFocusParser()
	buf := make([]byte, 64)
	pollFds := []unix.PollFd{
		{Fd: int32(ft.fd), Events: unix.POLLIN},
		{Fd: int32(ft.wakeR.Fd()), Events: unix.POLLIN},
	}

	drain := func() {
		stdinOnly := []unix.PollFd{{Fd: int32(ft.fd), Events: unix.POLLIN}}
		for range 16 {
			n, err := unix.Poll(stdinOnly, 0)
			if err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if n <= 0 || stdinOnly[0].Revents&unix.POLLIN == 0 {
				return
			}
			nr, err := unix.Read(ft.fd, buf)
			if err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if nr <= 0 {
				return
			}
			parser.feed(buf[:nr])
			ft.focused.Store(parser.focused)
		}
	}

	for {
		_, err := unix.Poll(pollFds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if pollFds[0].Revents&unix.POLLIN != 0 {
			nr, err := unix.Read(ft.fd, buf)
			if err != nil {
				if !errors.Is(err, unix.EINTR) && !errors.Is(err, unix.EAGAIN) {
					return
				}
			} else if nr == 0 {
				return
			} else {
				parser.feed(buf[:nr])
				ft.focused.Store(parser.focused)
			}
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
		<-ft.done
		_ = ft.wakeR.Close()
		if ft.afterStop != nil {
			ft.afterStop()
		}
	})
	return ft.focused.Load()
}
