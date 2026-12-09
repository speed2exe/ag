// Package log provides simple levelled debug logging to a file.
// Logging is a no-op unless enabled via Init; all logging functions are safe
// for concurrent use without checking whether logging is enabled.
package log

import (
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"sync"
)

var (
	mu      sync.RWMutex
	logger  *stdlog.Logger
	logFile *os.File
)

// Init truncates or creates path and directs package log output to it.
// Calling Init with an empty path disables logging and closes any previously
// opened log file.
func Init(path string) error {
	mu.Lock()
	defer mu.Unlock()

	var (
		f *os.File
		l *stdlog.Logger
	)
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("failed to create log directory: %w", err)
		}
		var err error
		if f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err != nil {
			return fmt.Errorf("failed to open log file: %w", err)
		}
		l = stdlog.New(f, "", stdlog.LstdFlags)
	}
	oldFile := logFile
	logFile, logger = f, l
	if oldFile != nil {
		if err := oldFile.Close(); err != nil && path == "" {
			return err
		}
	}
	return nil
}

// Close disables logging and closes the underlying log file, if open.
func Close() error { return Init("") }

func logf(prefix, format string, v ...any) {
	mu.RLock()
	defer mu.RUnlock()
	if logger != nil {
		logger.Printf(prefix+format, v...)
	}
}

// Infof logs a formatted message at INFO level. It is a no-op when logging is disabled.
func Infof(format string, v ...any) { logf("[INFO] ", format, v...) }

// Warnf logs a formatted message at WARN level. It is a no-op when logging is disabled.
func Warnf(format string, v ...any) { logf("[WARN] ", format, v...) }

// Errorf logs a formatted message at ERROR level. It is a no-op when logging is disabled.
func Errorf(format string, v ...any) { logf("[ERROR] ", format, v...) }
