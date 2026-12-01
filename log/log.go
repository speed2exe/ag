// Package log provides simple levelled debug logging to a file.
// Logging is a no-op unless enabled via Init; all logging functions are safe
// for concurrent use without checking whether logging is enabled.
package log

import (
	"fmt"
	stdlog "log"
	"os"
	"sync"
	"sync/atomic"
)

var (
	enabled atomic.Bool
	mu      sync.Mutex
	logFile *os.File
)

// Init truncates or creates filepath and redirects the standard library logger
// to it. Calling Init with an empty filepath disables logging and closes any
// previously opened log file.
func Init(filepath string) error {
	mu.Lock()
	defer mu.Unlock()

	if logFile != nil {
		_ = logFile.Close()
		logFile = nil
	}
	if filepath == "" {
		enabled.Store(false)
		return nil
	}
	f, err := os.Create(filepath)
	if err != nil {
		enabled.Store(false)
		return fmt.Errorf("failed to open log file: %w", err)
	}
	logFile = f
	stdlog.SetOutput(f)
	enabled.Store(true)
	return nil
}

// Close disables logging and closes the underlying log file, if open.
func Close() error {
	mu.Lock()
	defer mu.Unlock()

	enabled.Store(false)
	if logFile == nil {
		return nil
	}
	err := logFile.Close()
	logFile = nil
	return err
}

// Infof logs a formatted message at INFO level. It is a no-op when logging is disabled.
func Infof(format string, v ...any) {
	if enabled.Load() {
		stdlog.Printf("[INFO] "+format, v...)
	}
}

// Warnf logs a formatted message at WARN level. It is a no-op when logging is disabled.
func Warnf(format string, v ...any) {
	if enabled.Load() {
		stdlog.Printf("[WARN] "+format, v...)
	}
}

// Errorf logs a formatted message at ERROR level. It is a no-op when logging is disabled.
func Errorf(format string, v ...any) {
	if enabled.Load() {
		stdlog.Printf("[ERROR] "+format, v...)
	}
}
