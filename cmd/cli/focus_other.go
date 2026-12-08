//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos)

package main

import "github.com/speed2exe/ag/printer"

type focusTracker struct{}

func startFocusTracker(_ *printer.Printer) *focusTracker {
	return nil
}

func (*focusTracker) Stop() (bool, []byte) {
	return true, nil
}
