//go:build !cgo

// Package readline provides interactive line reading with history support.
// With CGO_ENABLED=0 it falls back to a plain bufio.Reader implementation;
// the CGo GNU readline implementation lives in readline_cgo.go.
package readline

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// reader is shared across calls so that buffered-but-unread bytes are not
// lost between consecutive ReadLine invocations. Unlike bufio.Scanner,
// bufio.Reader has no fixed line-length cap.
var (
	reader               = bufio.NewReader(os.Stdin)
	promptMarkerReplacer = strings.NewReplacer("\001", "", "\002", "")
)

// ReadLine reads a line from stdin using a plain bufio.Reader.
// Readline width-hint markers (\001 and \002) are stripped from prompt for
// parity with the CGo GNU readline implementation.
//
// Returns (line, nil) on success, ("", io.EOF) on EOF (Ctrl+D), or any
// underlying read error.
func ReadLine(prompt string) (string, error) {
	cleanPrompt := promptMarkerReplacer.Replace(prompt)
	fmt.Print(cleanPrompt)
	line, err := reader.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return strings.TrimSuffix(line, "\r"), nil
		}
		return "", err
	}
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	return line, nil
}

// AddHistory is a no-op when built without CGo; interactive line history is
// only supported by the GNU readline implementation.
func AddHistory(line string) {}
