// Package log provides simple levelled debug logging to a file.
// Logging is a no-op unless enabled via Init; all logging functions are safe
// for concurrent use without checking whether logging is enabled.
package log

import (
	"fmt"
	"io"
	stdlog "log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

var (
	enabled atomic.Bool
	mu      sync.RWMutex
	logFile *os.File
	logger  = stdlog.New(io.Discard, "", stdlog.LstdFlags)
)

// Init truncates or creates path and directs package log output to it.
// Calling Init with an empty path disables logging and closes any previously
// opened log file.
func Init(path string) error {
	mu.Lock()
	defer mu.Unlock()

	if path == "" {
		return closeLocked()
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("failed to create log directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open log file: %w", err)
	}
	oldFile := logFile
	logFile = f
	logger.SetOutput(f)
	enabled.Store(true)
	if oldFile != nil {
		_ = oldFile.Close()
	}
	return nil
}

// Close disables logging and closes the underlying log file, if open.
func Close() error {
	mu.Lock()
	defer mu.Unlock()
	return closeLocked()
}

func closeLocked() error {
	enabled.Store(false)
	logger.SetOutput(io.Discard)
	if logFile == nil {
		return nil
	}
	err := logFile.Close()
	logFile = nil
	return err
}

func logf(prefix, format string, v ...any) {
	if !enabled.Load() {
		return
	}
	mu.RLock()
	defer mu.RUnlock()
	if logFile == nil {
		return
	}
	logger.Printf(prefix+format, v...)
}

// Infof logs a formatted message at INFO level. It is a no-op when logging is disabled.
func Infof(format string, v ...any) { logf("[INFO] ", format, v...) }

// Warnf logs a formatted message at WARN level. It is a no-op when logging is disabled.
func Warnf(format string, v ...any) { logf("[WARN] ", format, v...) }

// Errorf logs a formatted message at ERROR level. It is a no-op when logging is disabled.
func Errorf(format string, v ...any) { logf("[ERROR] ", format, v...) }
