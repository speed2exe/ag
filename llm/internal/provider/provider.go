// Package provider holds internal helpers shared across LLM provider clients
// (anthropic, openai, gemini).
package provider

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const streamBufferSize = 64

// Stream runs a provider streaming function in a goroutine, returning a buffered
// event channel that closes when run returns. If run returns a non-nil error
// (or panics) while ctx is still active, the error is emitted as a *models.OutputErr.
func Stream(ctx context.Context, run func(emit func(models.Event)) error) <-chan models.Event {
	events := make(chan models.Event, streamBufferSize)
	go func() {
		defer close(events)
		send := func(ev models.Event) {
			if ctx.Err() != nil {
				return
			}
			select {
			case events <- ev:
			case <-ctx.Done():
			}
		}
		defer func() {
			if r := recover(); r != nil {
				send(&models.OutputErr{Err: fmt.Sprintf("provider stream panic: %v", r)})
			}
		}()
		if err := run(send); err != nil {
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

// MapTools unmarshals each tool's JSON Schema into Schema and maps it via build.
func MapTools[Schema, Out any](tools []*tool.Tool, build func(t *tool.Tool, schema Schema) Out) ([]Out, error) {
	res := make([]Out, len(tools))
	for i, t := range tools {
		if t == nil {
			return nil, fmt.Errorf("missing tool input schema for tool <nil>")
		}
		if jsontext.Value(t.InputSchema).Kind() != '{' {
			return nil, fmt.Errorf("invalid tool input schema for tool %s: expected JSON object", t.Name)
		}
		var schema Schema
		if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
			return nil, fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err)
		}
		res[i] = build(t, schema)
	}
	return res, nil
}

// EmitUsage emits u when it is non-nil and contains at least one non-zero count.
func EmitUsage(emit func(models.Event), u *models.TokenUsage) {
	if u != nil && !u.IsZero() {
		emit(u)
	}
}

// EmitFnCall emits an OutputFnCall followed by its OutputFnArgs (if non-empty).
// It is a no-op when callID or name is empty.
func EmitFnCall(callID, name, args string, emit func(models.Event)) {
	if callID == "" || name == "" {
		return
	}
	emit(&models.OutputFnCall{CallId: callID, Name: name})
	if args != "" {
		emit(&models.OutputFnArgs{Args: args})
	}
}

// ParseToolArgsMap unmarshals a raw JSON tool-arguments string into a non-nil
// map suitable for provider APIs that require a JSON object input.
func ParseToolArgsMap(raw string) map[string]any {
	var args map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &args) != nil || args == nil {
		return map[string]any{}
	}
	return args
}

// NormalizeToolArgsJSON ensures raw tool arguments are a valid JSON object
// string, falling back to "{}" if raw is empty or malformed.
func NormalizeToolArgsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if v := jsontext.Value(trimmed); v.Kind() == '{' && v.IsValid() {
		return trimmed
	}
	return "{}"
}

// MessageHandler receives normalized conversation messages from WalkMessages.
// When RequireLeadingUser is true, assistant and tool-call messages preceding
// the first non-empty user message are skipped.
type MessageHandler struct {
	RequireLeadingUser bool
	User               func(text string)
	Assistant          func(text string)
	ToolCalls          func(items []*models.ToolCall)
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
	emitUser := func(text string) {
		if text != "" {
			seenUser = true
			h.User(text)
		}
	}
	emitAssistant := func(text string) {
		if text != "" && (!h.RequireLeadingUser || seenUser) {
			h.Assistant(text)
		}
	}

	for _, msg := range messages {
		if msg == nil {
			continue
		}
		switch m := msg.(type) {
		case *models.ContextId:
			if m != nil {
				panic(fmt.Sprintf("ContextId must be expanded before calling %s API", providerName))
			}
		case *models.Summary:
			if m != nil {
				emitUser(m.Text)
			}
		case *models.UserPrompt:
			if m != nil {
				emitUser(m.Text)
			}
		case *models.AgentReasoning:
			// Omitted: plain reasoning text lacks provider-issued signatures/IDs.
		case *models.AgentResponse:
			if m != nil {
				emitAssistant(m.Text)
			}
		case *models.OutputErr:
			if m != nil {
				emitAssistant(m.Err)
			}
		case *models.ToolCalls:
			if m == nil || len(m.Items) == 0 || (h.RequireLeadingUser && !seenUser) {
				continue
			}
			items := make([]*models.ToolCall, 0, len(m.Items))
			for _, tc := range m.Items {
				if tc == nil || tc.CallId == "" || tc.Name == "" || seenCallIds[tc.CallId] {
					continue
				}
				seenCallIds[tc.CallId] = true
				items = append(items, tc)
			}
			if len(items) > 0 {
				h.ToolCalls(items)
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
}

// maxCachedThoughts bounds the number of tool-call thought entries retained in
// memory by ThoughtCache so long-running processes do not leak memory.
const maxCachedThoughts = 4096

// ThoughtCache stores a bounded FIFO cache of provider-specific thought items
// keyed by tool call ID. Stored slices are cloned on Put and treated as
// immutable by callers.
type ThoughtCache[T any] struct {
	mu      sync.Mutex
	entries map[string][]T
	ring    []string
	next    int
}

// Put stores a clone of items under callID, evicting the oldest entry once
// maxCachedThoughts is reached.
func (c *ThoughtCache[T]) Put(callID string, items []T) {
	if c == nil || callID == "" || len(items) == 0 {
		return
	}
	cloned := slices.Clone(items)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]T)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.ring) < maxCachedThoughts {
			c.ring = append(c.ring, callID)
		} else {
			delete(c.entries, c.ring[c.next])
			c.ring[c.next] = callID
			c.next = (c.next + 1) % maxCachedThoughts
		}
	}
	c.entries[callID] = cloned
}

// Get returns the cached items for callID, or nil if absent or if c is nil.
// Callers must not mutate the returned slice.
func (c *ThoughtCache[T]) Get(callID string) []T {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[callID]
}
