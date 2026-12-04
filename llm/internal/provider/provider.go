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

const streamBufferSize = 64

func emit(ctx context.Context, events chan<- models.Event, ev models.Event) bool {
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
	events := make(chan models.Event, streamBufferSize)
	go func() {
		defer close(events)
		send := func(ev models.Event) bool {
			return emit(ctx, events, ev)
		}
		if err := run(send); err != nil && ctx.Err() == nil {
			send(&models.OutputErr{Err: err.Error()})
		}
	}()
	return events
}

// JoinInstructions joins system instruction blocks separated by blank lines.
func JoinInstructions(instructions []string) string {
	return strings.Join(instructions, "\n\n")
}

// UnmarshalToolSchema unmarshals a tool's JSON Schema bytes into T.
// Panics if the tool's InputSchema is invalid JSON (a programmer error).
func UnmarshalToolSchema[T any](t *tool.Tool) T {
	var schema T
	if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
		panic(fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err))
	}
	return schema
}

// ParseToolArgsMap unmarshals a raw JSON tool-arguments string into a non-nil
// map suitable for provider APIs that require a JSON object input.
func ParseToolArgsMap(raw string) map[string]any {
	var args map[string]any
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &args)
	}
	if args == nil {
		args = map[string]any{}
	}
	return args
}

// MessageHandler receives normalized conversation messages from WalkMessages.
// SystemReminder defaults to User when nil. When RequireLeadingUser is true,
// assistant and tool-call messages preceding the first user message are skipped.
type MessageHandler struct {
	RequireLeadingUser bool
	User               func(text string)
	SystemReminder     func(text string)
	Assistant          func(text string)
	ToolCalls          func(items []*models.ToolCall)
}

// WalkMessages translates canonical conversation history messages for an LLM
// provider, enforcing shared invariants:
//   - panics on unexpanded *models.ContextId or unknown message types,
//   - omits *models.AgentReasoning (providers lack persisted signatures/IDs),
//   - deduplicates repeated non-empty ToolCall.CallId entries, and
//   - skips empty ToolCalls batches.
func WalkMessages(providerName string, messages []models.Message, h MessageHandler) {
	seenCallIds := make(map[string]bool)
	seenUser := false
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.ContextId:
			panic(fmt.Sprintf("ContextId must be expanded before calling %s API", providerName))
		case *models.Summary:
			seenUser = true
			h.User(m.Text)
		case *models.UserPrompt:
			seenUser = true
			h.User(m.Text)
		case *models.SystemReminder:
			if h.SystemReminder != nil {
				h.SystemReminder(m.Text)
			} else {
				seenUser = true
				h.User(m.Text)
			}
		case *models.AgentReasoning:
			// Omitted: plain reasoning text lacks provider-issued signatures/IDs.
		case *models.AgentResponse, *models.OutputErr, *models.ToolCalls:
			if h.RequireLeadingUser && !seenUser {
				continue
			}
			switch m := m.(type) {
			case *models.AgentResponse:
				h.Assistant(m.Text)
			case *models.OutputErr:
				h.Assistant(m.Err)
			case *models.ToolCalls:
				if len(m.Items) == 0 {
					continue
				}
				items := make([]*models.ToolCall, 0, len(m.Items))
				for _, tc := range m.Items {
					if tc == nil {
						continue
					}
					if tc.CallId != "" {
						if seenCallIds[tc.CallId] {
							continue
						}
						seenCallIds[tc.CallId] = true
					}
					items = append(items, tc)
				}
				if len(items) > 0 {
					h.ToolCalls(items)
				}
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
}
