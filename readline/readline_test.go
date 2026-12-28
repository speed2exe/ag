//go:build cgo

package readline

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadLineHelper(t *testing.T) {
	if os.Getenv("AG_READLINE_HELPER") != "1" {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	line, err := ReadLine("READY\n")
	if os.Getenv("AG_READLINE_WAIT_CTX") == "1" {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	status := "ok:" + line
	switch {
	case errors.Is(err, ErrInterrupt):
		status = "interrupt"
	case errors.Is(err, io.EOF):
		status = "eof"
	case err != nil:
		status = "err:" + err.Error()
	}
	_, _ = fmt.Fprintf(os.Stderr, "%s|ctxCanceled=%v\n", status, ctx.Err() != nil)
	os.Exit(0)
}

func runReadLineHelper(t *testing.T, waitCtx bool, interact func(stdin io.WriteCloser, pid int)) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReadLineHelper$")
	cmd.Env = append(os.Environ(), "AG_READLINE_HELPER=1", "TERM=dumb")
	if waitCtx {
		cmd.Env = append(cmd.Env, "AG_READLINE_WAIT_CTX=1")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || !strings.Contains(scanner.Text(), "READY") {
		_ = cmd.Process.Kill()
		t.Fatalf("helper did not print prompt: text=%q err=%v", scanner.Text(), scanner.Err())
	}
	interact(stdin, cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper failed: %v (stderr=%q)", err, stderr.String())
	}
	return strings.TrimSpace(stderr.String())
}

func TestReadLineSignals(t *testing.T) {
	if got := runReadLineHelper(t, false, func(stdin io.WriteCloser, _ int) {
		_, _ = io.WriteString(stdin, "hello\n")
	}); got != "ok:hello|ctxCanceled=false" {
		t.Fatalf("normal line = %q", got)
	}
	if got := runReadLineHelper(t, false, func(stdin io.WriteCloser, _ int) {
		_ = stdin.Close()
	}); got != "eof|ctxCanceled=false" {
		t.Fatalf("eof = %q", got)
	}
	if got := runReadLineHelper(t, false, func(_ io.WriteCloser, pid int) {
		_ = syscall.Kill(pid, syscall.SIGINT)
	}); got != "interrupt|ctxCanceled=false" {
		t.Fatalf("sigint = %q", got)
	}
	if got := runReadLineHelper(t, true, func(_ io.WriteCloser, pid int) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}); got != "eof|ctxCanceled=true" {
		t.Fatalf("sigterm = %q", got)
	}
}
