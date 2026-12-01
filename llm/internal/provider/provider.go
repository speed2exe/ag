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
	select {
	case events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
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
