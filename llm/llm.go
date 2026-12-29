// Package llm defines the provider-agnostic Model interface and
// streaming client implementations for Anthropic, OpenAI, and Gemini.
package llm

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// GenerateOptions configures per-request generation behavior.
type GenerateOptions struct {
	// DisableCacheWrites disables prompt/prefix cache writes for this request
	// while preserving cached-prefix reads when supported by the provider
	// (e.g., one-off summarization calls whose appended prompt will not be
	// reused on subsequent turns).
	DisableCacheWrites bool

	// EphemeralSuffix, when non-empty, is appended as a trailing user-role text
	// item for this request only (e.g., per-step metadata that changes every
	// turn and is not persisted in history). Providers keep prompt-cache
	// breakpoints ahead of it when supported, and ignore it when messages
	// contains no sendable items.
	EphemeralSuffix string
}

// Model abstracts a streaming LLM provider.
//
// GenerateStream executes a model generation for the given system instructions,
// available tools, conversation history, and per-request options, invoking emit
// for each streaming models.Event until the turn finishes or ctx is cancelled.
// Provider and transport errors are emitted as *models.OutputErr events.
// Providers panic on unknown models.Message types.
type Model interface {
	GenerateStream(
		ctx context.Context,
		instructions []string,
		tools []*tool.Tool,
		messages []models.Message,
		opts GenerateOptions,
		emit func(models.Event),
	)
}

// eventSender emits guarded streaming events, suppressing empty chunks and
// zero-valued token usage counts.
type eventSender func(models.Event)

func (s eventSender) text(text string) {
	if text != "" {
		s(&models.OutputText{Text: text})
	}
}

func (s eventSender) reasoning(text string) {
	if text != "" {
		s(&models.OutputReasoning{Reasoning: text})
	}
}

func (s eventSender) fnArgs(args string) {
	if args != "" {
		s(&models.OutputFnArgs{Args: args})
	}
}

func (s eventSender) fnCall(callID, name, args string) {
	if callID != "" && name != "" {
		s(&models.OutputFnCall{CallId: callID, Name: name})
		s.fnArgs(args)
	}
}

func (s eventSender) usage(u models.TokenUsage) {
	if u != (models.TokenUsage{}) {
		s(&u)
	}
}

// runStream executes a provider streaming function synchronously, forwarding
// events to emit while ctx is active. If run returns a non-nil error (or
// panics) while ctx is still active, the error is emitted as a *models.OutputErr.
// Panics originating from emit itself propagate to the caller.
func runStream(ctx context.Context, emit func(models.Event), run func(send eventSender) error) {
	if ctx.Err() != nil || emit == nil {
		return
	}
	inEmit := false
	var send eventSender = func(ev models.Event) {
		if ctx.Err() == nil && !inEmit {
			inEmit = true
			emit(ev)
			inEmit = false
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if inEmit {
				panic(r)
			}
			send(&models.OutputErr{Err: fmt.Sprintf("provider stream panic: %v", r)})
		}
	}()
	if err := run(send); err != nil {
		send(&models.OutputErr{Err: err.Error()})
	}
}

// runStreamFor prepares provider messages before entering runStream so panics
// on unknown models.Message types escape runStream's recover(), then rejects
// empty message slices uniformly.
func runStreamFor[S ~[]E, E any](ctx context.Context, emit func(models.Event), provider string, build func() S, run func(S, eventSender) error) {
	if ctx.Err() != nil || emit == nil {
		return
	}
	msgs := build()
	runStream(ctx, emit, func(send eventSender) error {
		if len(msgs) == 0 {
			return fmt.Errorf("no non-empty messages to send to %s API", provider)
		}
		return run(msgs, send)
	})
}

type rawStream interface {
	Next() bool
	Err() error
	Close() error
}

// drainStream iterates an SDK event stream until EOF, context cancellation, or
// an error from onEvent/s.Err, closing s on return.
func drainStream(ctx context.Context, s rawStream, onEvent func() error) error {
	defer func() { _ = s.Close() }()
	for ctx.Err() == nil && s.Next() {
		if err := onEvent(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.Err(); err != nil {
		return fmt.Errorf("stream error: %w", err)
	}
	return nil
}

// joinInstructions joins non-empty system instruction blocks separated by blank lines.
func joinInstructions(instructions []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(instructions), func(s string) bool { return s == "" }), "\n\n")
}

// mapTools unmarshals each tool's JSON Schema object and maps it via build.
func mapTools[Out any](tools []*tool.Tool, build func(t *tool.Tool, schema map[string]any) Out) ([]Out, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	cmpTool := func(a, b *tool.Tool) int { return cmp.Compare(a.Name, b.Name) }
	for _, t := range tools {
		if t == nil {
			return nil, errors.New("missing tool input schema for tool <nil>")
		}
	}
	if !slices.IsSortedFunc(tools, cmpTool) {
		tools = slices.Clone(tools)
		slices.SortFunc(tools, cmpTool)
	}
	res := make([]Out, len(tools))
	for i, t := range tools {
		if jsontext.Value(t.InputSchema).Kind() != '{' {
			return nil, fmt.Errorf("invalid tool input schema for tool %s: expected JSON object", t.Name)
		}
		var schema map[string]any
		if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
			return nil, fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err)
		}
		delete(schema, "$schema")
		if typ, _ := schema["type"].(string); typ == "" {
			schema["type"] = "object"
		}
		res[i] = build(t, schema)
	}
	return res, nil
}

// parseToolArgsMap unmarshals a raw JSON tool-arguments string into a non-nil
// map suitable for provider APIs that require a JSON object input.
func parseToolArgsMap(raw string) map[string]any {
	var args map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &args) != nil || args == nil {
		return map[string]any{}
	}
	return args
}

// normalizeToolArgsJSON ensures raw tool arguments are a valid JSON object
// string, falling back to "{}" if raw is empty or malformed.
func normalizeToolArgsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if v := jsontext.Value(trimmed); v.Kind() == '{' && v.IsValid() {
		return trimmed
	}
	return "{}"
}

// messageHandler receives normalized conversation messages from walkMessages.
// When requireLeadingUser is true, assistant and tool-call messages preceding
// the first non-empty user message are skipped.
type messageHandler struct {
	requireLeadingUser bool
	user               func(text string)
	assistant          func(text string)
	toolCalls          func(items []*models.ToolCall)
}

// walkMessages translates canonical conversation history messages for an LLM
// provider, enforcing shared invariants:
//   - panics on unknown message types,
//   - skips nil/empty text messages and ToolCall entries with empty CallId or Name,
//   - deduplicates repeated ToolCall.CallId entries, and
//   - skips empty ToolCalls batches.
func walkMessages(messages []models.Message, h messageHandler) {
	seenCallIds := make(map[string]bool)
	allowAssistant := !h.requireLeadingUser
	emitUser := func(text string) {
		if text != "" {
			allowAssistant = true
			h.user(text)
		}
	}
	emitAssistant := func(text string) {
		if text != "" && allowAssistant {
			h.assistant(text)
		}
	}

	for _, msg := range messages {
		switch m := msg.(type) {
		case nil:
		case *models.Summary:
			if m != nil {
				emitUser(m.Text)
			}
		case *models.UserPrompt:
			if m != nil {
				emitUser(userPromptText(m))
			}
		case *models.AgentResponse:
			if m != nil {
				emitAssistant(m.Text)
			}
		case *models.OutputErr:
			if m != nil {
				emitAssistant(m.Err)
			}
		case *models.ToolCalls:
			if m == nil || !allowAssistant {
				continue
			}
			if items := newToolCalls(m.Items, seenCallIds); len(items) > 0 {
				h.toolCalls(items)
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
}

// userPromptText returns the prompt preceded by the time it was submitted, if
// known. The result depends only on m, so replayed history stays cacheable.
func userPromptText(m *models.UserPrompt) string {
	if m.Text == "" || m.Time.IsZero() {
		return m.Text
	}
	return "<system-reminder>Message sent at " + m.Time.Format(time.RFC3339) + "</system-reminder>\n\n" + m.Text
}

// newToolCalls returns the well-formed items whose CallId is not in seen, and
// adds them to it.
func newToolCalls(items []*models.ToolCall, seen map[string]bool) []*models.ToolCall {
	res := make([]*models.ToolCall, 0, len(items))
	for _, tc := range items {
		if tc != nil && tc.CallId != "" && tc.Name != "" && !seen[tc.CallId] {
			seen[tc.CallId] = true
			res = append(res, tc)
		}
	}
	return res
}

// maxCachedThoughts bounds the number of tool-call thought entries retained in
// memory by thoughtCache so long-running processes do not leak memory.
const maxCachedThoughts = 4096

func setPositive[T ~int | ~int64](dst *T, v T) {
	if v > 0 {
		*dst = v
	}
}

// thoughtCache stores a bounded FIFO cache of provider-specific thought items
// keyed by tool call ID. Stored slices are cloned on put and treated as
// immutable by callers.
type thoughtCache[T any] struct {
	mu      sync.Mutex
	entries map[string][]T
	order   []string
	head    int
}

func (c *thoughtCache[T]) put(callID string, items []T) {
	if callID == "" || len(items) == 0 {
		return
	}
	cloned := slices.Clone(items)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]T)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.order) < maxCachedThoughts {
			c.order = append(c.order, callID)
		} else {
			delete(c.entries, c.order[c.head])
			c.order[c.head] = callID
			c.head = (c.head + 1) % maxCachedThoughts
		}
	}
	c.entries[callID] = cloned
}

func (c *thoughtCache[T]) get(callID string) []T {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[callID]
}
