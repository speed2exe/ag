// Package provider holds internal helpers shared across LLM provider clients
// (anthropic, openai, gemini).
package provider

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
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
// (or panics) while ctx is still active, the error is emitted as a *models.OutputErr.
func Stream(ctx context.Context, run func(emit func(models.Event) bool) error) <-chan models.Event {
	events := make(chan models.Event, streamBufferSize)
	go func() {
		defer close(events)
		send := func(ev models.Event) bool {
			return emit(ctx, events, ev)
		}
		defer func() {
			if r := recover(); r != nil && ctx.Err() == nil {
				send(&models.OutputErr{Err: fmt.Sprintf("provider stream panic: %v", r)})
			}
		}()
		if err := run(send); err != nil && ctx.Err() == nil {
			send(&models.OutputErr{Err: err.Error()})
		}
	}()
	return events
}

// ErrorStream returns a closed, 1-buffered event channel containing a single
// *models.OutputErr for err. It is used for synchronous validation or
// conversion errors before spawning a streaming goroutine.
func ErrorStream(err error) <-chan models.Event {
	events := make(chan models.Event, 1)
	if err != nil {
		events <- &models.OutputErr{Err: err.Error()}
	}
	close(events)
	return events
}

// JoinInstructions joins non-empty system instruction blocks separated by blank lines.
func JoinInstructions(instructions []string) string {
	var nonEmpty []string
	for _, s := range instructions {
		if s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

// UnmarshalToolSchema unmarshals a tool's JSON Schema object bytes into T.
func UnmarshalToolSchema[T any](t *tool.Tool) (T, error) {
	var schema T
	if t == nil {
		return schema, fmt.Errorf("missing tool input schema for tool <nil>")
	}
	trimmed := bytes.TrimSpace(t.InputSchema)
	if len(trimmed) == 0 {
		return schema, fmt.Errorf("missing tool input schema for tool %s", t.Name)
	}
	if jsontext.Value(trimmed).Kind() != '{' {
		return schema, fmt.Errorf("invalid tool input schema for tool %s: expected JSON object", t.Name)
	}
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return schema, fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err)
	}
	return schema, nil
}

// ParseToolArgsMap unmarshals a raw JSON tool-arguments string into a non-nil
// map suitable for provider APIs that require a JSON object input.
func ParseToolArgsMap(raw string) map[string]any {
	var args map[string]any
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			args = map[string]any{}
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	return args
}

// NormalizeToolArgsJSON ensures raw tool arguments are a valid JSON object
// string, falling back to "{}" if raw is empty or malformed.
func NormalizeToolArgsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && jsontext.Value(trimmed).Kind() == '{' && jsontext.Value(trimmed).IsValid() {
		return trimmed
	}
	return "{}"
}

// MessageHandler receives normalized conversation messages from WalkMessages.
// SystemReminder defaults to User when nil. When RequireLeadingUser is true,
// assistant and tool-call messages preceding the first non-empty user message
// are skipped.
type MessageHandler struct {
	RequireLeadingUser bool
	User               func(text string)
	SystemReminder     func(text string)
	Assistant          func(text string)
	ToolCalls          func(items []*models.ToolCall)
}

// EmitFnCall emits an OutputFnCall followed by its resolved OutputFnArgs (if
// non-empty). It is a no-op (returning true) when callID or name is empty.
func EmitFnCall(callID, name, deltaArgs, fallbackArgs string, emit func(models.Event) bool) bool {
	if callID == "" || name == "" {
		return true
	}
	if !emit(&models.OutputFnCall{CallId: callID, Name: name}) {
		return false
	}
	args := deltaArgs
	if args == "" {
		args = fallbackArgs
	}
	if args != "" {
		return emit(&models.OutputFnArgs{Args: args})
	}
	return true
}

// WalkMessages translates canonical conversation history messages for an LLM
// provider, enforcing shared invariants:
//   - panics on unexpanded *models.ContextId or unknown message types,
//   - omits *models.AgentReasoning (providers lack persisted signatures/IDs),
//   - skips nil/empty text messages and ToolCall entries with empty CallId or Name,
//   - deduplicates repeated ToolCall.CallId entries, and
//   - skips empty ToolCalls batches.
func WalkMessages(providerName string, messages []models.Message, h MessageHandler) {
	seenCallIds := make(map[string]bool)
	seenUser := false
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		switch m := msg.(type) {
		case *models.ContextId:
			if m == nil {
				continue
			}
			panic(fmt.Sprintf("ContextId must be expanded before calling %s API", providerName))
		case *models.Summary:
			if m == nil || m.Text == "" {
				continue
			}
			seenUser = true
			h.User(m.Text)
		case *models.UserPrompt:
			if m == nil || m.Text == "" {
				continue
			}
			seenUser = true
			h.User(m.Text)
		case *models.SystemReminder:
			if m == nil || m.Text == "" {
				continue
			}
			seenUser = true
			if h.SystemReminder != nil {
				h.SystemReminder(m.Text)
			} else {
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
				if m == nil || m.Text == "" {
					continue
				}
				h.Assistant(m.Text)
			case *models.OutputErr:
				if m == nil || m.Err == "" {
					continue
				}
				h.Assistant(m.Err)
			case *models.ToolCalls:
				if m == nil || len(m.Items) == 0 {
					continue
				}
				items := make([]*models.ToolCall, 0, len(m.Items))
				for _, tc := range m.Items {
					if tc == nil || tc.CallId == "" || tc.Name == "" {
						continue
					}
					if seenCallIds[tc.CallId] {
						continue
					}
					seenCallIds[tc.CallId] = true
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
