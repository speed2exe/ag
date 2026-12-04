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

func fcntlFlock(fd uintptr, lockType int16) error {
	lk := unix.Flock_t{
		Type:   lockType,
		Whence: io.SeekStart,
	}
	for {
		err := unix.FcntlFlock(fd, unix.F_SETLKW, &lk)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func lockSessionFile(path string) (func(), error) {
	sessionLockMu.Lock()
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		sessionLockMu.Unlock()
		return nil, err
	}
	if err := fcntlFlock(f.Fd(), unix.F_WRLCK); err != nil {
		_ = f.Close()
		sessionLockMu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = fcntlFlock(f.Fd(), unix.F_UNLCK)
			_ = f.Close()
			sessionLockMu.Unlock()
		})
	}, nil
}
