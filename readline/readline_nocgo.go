//go:build !cgo

// Package readline provides interactive line reading with history support.
// With CGO_ENABLED=0 it falls back to a plain bufio.Scanner implementation;
// the CGo GNU readline implementation lives in readline_cgo.go.
package readline

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// scanner is shared across calls so that buffered-but-unread bytes are not
// lost between consecutive ReadLine invocations.
var scanner = bufio.NewScanner(os.Stdin)

// ReadLine reads a line from stdin using a plain bufio.Scanner.
// Readline width-hint markers (\001 and \002) are stripped from prompt for
// parity with the CGo GNU readline implementation.
//
// Returns (line, nil) on success, ("", io.EOF) on EOF (Ctrl+D), or any
// underlying scanner error.
func ReadLine(prompt string) (string, error) {
	cleanPrompt := strings.NewReplacer("\001", "", "\002", "").Replace(prompt)
	fmt.Print(cleanPrompt)
	if scanner.Scan() {
		return scanner.Text(), nil
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", io.EOF
}

// AddHistory is a no-op when built without CGo; interactive line history is
// only supported by the GNU readline implementation.
func AddHistory(line string) {}
