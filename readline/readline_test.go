//go:build cgo

package readline_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/speed2exe/ag/readline"
)

const helperEnv = "AG_READLINE_TEST_HELPER"

func TestReadlineTypeaheadHelper(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		return
	}

	var results []string
	record := func(label string, line string, err error) {
		switch {
		case err == nil:
			results = append(results, fmt.Sprintf("%s=OK:%s", label, line))
		case errors.Is(err, io.EOF):
			results = append(results, fmt.Sprintf("%s=EOF", label))
		default:
			results = append(results, fmt.Sprintf("%s=ERR:%v", label, err))
		}
	}

	// 1. Multiple lines + backspace editing + trailing partial line completed from live stdin.
	readline.PushInput([]byte("helxo\x7f\x7flo\npart"))
	l1, err := readline.ReadLine("")
	record("L1", l1, err)
	l2, err := readline.ReadLine("")
	record("L2", l2, err)

	// 2. Append across multiple PushInput calls + escape sequence (left arrow + insert) + CR.
	readline.PushInput([]byte("ab\033"))
	readline.PushInput([]byte("[D!\r"))
	l3, err := readline.ReadLine("")
	record("L3", l3, err)
	readline.AddHistory(l3)

	// 3. History recall via escape sequence in typeahead.
	readline.PushInput([]byte("\033[A!\n"))
	l4, err := readline.ReadLine("")
	record("L4", l4, err)

	// 4. Split escape sequence spanning typeahead -> live stdin.
	readline.PushInput([]byte("xy\033"))
	l5, err := readline.ReadLine("")
	record("L5", l5, err)

	// 5. Large input exceeding readline's 512-byte rl_stuff_char buffer.
	big := strings.Repeat("z", 1200)
	readline.PushInput([]byte(big + "\n"))
	l6, err := readline.ReadLine("")
	record("L6_LEN", fmt.Sprintf("%d", len(l6)), err)

	// 6. ClearInput discards queued typeahead so next ReadLine reads live stdin.
	readline.PushInput([]byte("stale\n"))
	readline.ClearInput()
	l7, err := readline.ReadLine("")
	record("L7", l7, err)

	// 7. Ctrl+D on empty line in typeahead returns io.EOF.
	readline.PushInput([]byte("\x04"))
	l8, err := readline.ReadLine("")
	record("L8", l8, err)

	fmt.Fprintln(os.Stderr, strings.Join(results, "|"))
	os.Exit(0)
}

func TestPushInputAndClearInput(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestReadlineTypeaheadHelper$")
	cmd.Env = append(os.Environ(), helperEnv+"=1", "TERM=xterm-256color")
	// Live stdin bytes consumed after typeahead drains in L2, L5, and L7.
	cmd.Stdin = strings.NewReader("ial\n[D!\nfresh\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("helper failed: %v\nstdout: %q\nstderr: %q", err, stdout.String(), stderr.String())
	}

	got := strings.TrimSpace(stderr.String())
	want := strings.Join([]string{
		"L1=OK:hello",
		"L2=OK:partial",
		"L3=OK:a!b",
		"L4=OK:a!b!",
		"L5=OK:x!y",
		"L6_LEN=OK:1200",
		"L7=OK:fresh",
		"L8=EOF",
	}, "|")
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}
