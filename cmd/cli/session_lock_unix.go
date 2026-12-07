//go:build unix

package main

import (
	"errors"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

var sessionLockMu sync.Mutex

func lockSessionFile(path string) (func(), error) {
	sessionLockMu.Lock()
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		sessionLockMu.Unlock()
		return nil, err
	}
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart}
	for {
		err = unix.FcntlFlock(f.Fd(), unix.F_SETLKW, &lk)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		sessionLockMu.Unlock()
		return nil, err
	}
	return sync.OnceFunc(func() {
		_ = f.Close()
		sessionLockMu.Unlock()
	}), nil
}
