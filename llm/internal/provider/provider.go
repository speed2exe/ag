// Package provider holds internal helpers shared across LLM provider clients
// (anthropic, openai, gemini).
package provider

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// StreamBufferSize is the default channel buffer capacity for provider event streams.
const StreamBufferSize = 64

// Emit sends ev on events unless ctx is cancelled first. Returns false if ctx
// was cancelled before the event could be sent.
func Emit(ctx context.Context, events chan<- models.Event, ev models.Event) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// Stream runs a provider streaming function in a goroutine, returning a buffered
// event channel that closes when run returns. If run returns a non-nil error
// while ctx is still active, the error is emitted as a *models.OutputErr.
func Stream(ctx context.Context, run func(emit func(models.Event) bool) error) <-chan models.Event {
	events := make(chan models.Event, StreamBufferSize)
	go func() {
		defer close(events)
		emit := func(ev models.Event) bool {
			return Emit(ctx, events, ev)
		}
		if err := run(emit); err != nil && ctx.Err() == nil {
			emit(&models.OutputErr{Err: err.Error()})
		}
	}()
	return events
}

// JoinInstructions joins system instruction blocks separated by blank lines.
func JoinInstructions(instructions []string) string {
	return strings.Join(instructions, "\n\n")
}

// ParseToolSchemaMap unmarshals a tool's JSON Schema bytes into a generic map.
// Panics if the tool's InputSchema is invalid JSON (a programmer error).
func ParseToolSchemaMap(t *tool.Tool) map[string]any {
	var params map[string]any
	if err := json.Unmarshal(t.InputSchema, &params); err != nil {
		panic(fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err))
	}
	return params
}

// ParseToolArgsMap unmarshals a raw JSON tool-arguments string into a non-nil
// map suitable for provider APIs that require a JSON object input.
func ParseToolArgsMap(raw string) map[string]any {
	args := map[string]any{}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &args)
	}
	return args
}
