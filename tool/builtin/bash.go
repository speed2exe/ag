// Package builtin provides the built-in local execution tools: bash and lua
// (C Lua via CGo).
package builtin

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const (
	maxOutputBytes        = 10 * 1024 * 1024 // 10 MiB per stream
	outputTruncatedSuffix = "\n... (output truncated)"
)

type cappedBuffer struct {
	buf       strings.Builder
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if rem := maxOutputBytes - c.buf.Len(); n > rem {
		p, c.truncated = p[:rem], true
	}
	_, _ = c.buf.Write(p)
	return n, nil
}

func (c *cappedBuffer) String() string {
	if c.truncated {
		return c.buf.String() + outputTruncatedSuffix
	}
	return c.buf.String()
}

type bashInput struct {
	Command string `json:"command"`
}

type bashOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// Bash returns the built-in shell execution tool ("bash -c <command>").
func Bash() *tool.Tool {
	return tool.NewJSONTool(
		models.BashToolName,
		`Runs a bash command (bash -c <cmd>).`,
		func(ctx context.Context, input *bashInput) (*bashOutput, error) {
			cmd := exec.CommandContext(ctx, "bash", "-c", input.Command)
			cmd.WaitDelay = 5 * time.Second
			configureCmdProcessGroup(cmd)

			stdoutBuf, stderrBuf := &cappedBuffer{}, &cappedBuffer{}
			cmd.Stdout = stdoutBuf
			cmd.Stderr = stderrBuf

			exitCode := 0
			if err := cmd.Run(); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
					exitCode = exitErr.ExitCode()
				} else if !errors.Is(err, exec.ErrWaitDelay) {
					return nil, fmt.Errorf("failed to run bash command: %w", err)
				}
			}

			return &bashOutput{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: exitCode,
			}, nil
		},
	)
}
