package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const bashMaxOutputBytes = 10 * 1024 * 1024 // 10 MiB per stream

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if rem := c.limit - c.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:rem])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	if c.truncated {
		return c.buf.String() + "\n... (output truncated)"
	}
	return c.buf.String()
}

// Bash returns the built-in shell execution tool ("bash -c <command>").
func Bash() *tool.Tool {
	return tool.NewJSONTool(
		models.BashToolName,
		`Runs a bash command (bash -c <cmd>).`,
		func(ctx context.Context, input *models.BashInput) (*models.BashOutput, error) {
			cmd := exec.CommandContext(ctx, "bash", "-c", input.Command)
			cmd.WaitDelay = 5 * time.Second
			configureCmdProcessGroup(cmd)

			stdoutBuf := &cappedBuffer{limit: bashMaxOutputBytes}
			stderrBuf := &cappedBuffer{limit: bashMaxOutputBytes}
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

			return &models.BashOutput{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: exitCode,
			}, nil
		},
	)
}
