package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// ContextStore persists and loads immutable conversation snapshots keyed by
// context ID, along with optional cached pre-turn summaries.
//
// Implementations must treat saved contexts as immutable for a given contextId.
// LoadContextSummary returns ("", nil) when no summary is cached.
// SaveContextSummary rejects empty or whitespace-only summaries and preserves
// the first stored value when a summary already exists. Summaries are keyed
// intentionally by contextId alone (not model, instructions, tools, or prompt
// version) so branches share one cached summary and prefix; callers can bypass
// a cached summary by raising or disabling MaxMessagesBeforeUserPrompt.
type ContextStore interface {
	LoadContext(contextId string) ([]models.Message, error)
	SaveContext(contextId string, messages []models.Message) error
	LoadContextSummary(contextId string) (string, error)
	SaveContextSummary(contextId, summary string) error
}

// Agent runs streaming agentic turns against an LLM with a fixed set of tools,
// system instructions, optional persistence, and context compaction limits.
type Agent struct {
	Model                       llm.Model
	Store                       ContextStore // optional; when nil, contexts are not loaded or saved
	Tools                       []*tool.Tool
	Instructions                []string
	MaxMessagesBeforeUserPrompt int
	MaxStepsAfterUserPrompt     int

	// MaxContextTokens forces compaction once the context reaches it, and
	// CompactReminderTokens is the lower size from which the model is invited
	// to call the compact tool at a moment of its choosing. <= 0 disables each.
	MaxContextTokens      int
	CompactReminderTokens int
}

type turnKey struct{}

func turnFromContext(ctx context.Context) *turnRunner {
	r, _ := ctx.Value(turnKey{}).(*turnRunner)
	return r
}

// turnRunner holds all mutable state for a single Agent.Run invocation.
// All steps, tool calls, and event callbacks run sequentially on one goroutine.
type turnRunner struct {
	agent       *Agent
	onEvent     func(models.Event)
	sourceCtxId string
	messages    []models.Message
	step        int

	// contextTokens approximates the size of the next request. compactBase is
	// its value on the first step after the last compaction attempt (0 before
	// any attempt, -1 until that step completes); see overLimit.
	contextTokens int
	compactBase   int

	ctxScope         map[string]bool
	compactRequested bool
	compactNotes     []string
}

func newTurnRunner(agent *Agent, onEvent func(models.Event)) *turnRunner {
	if onEvent == nil {
		onEvent = func(models.Event) {}
	}
	return &turnRunner{agent: agent, onEvent: onEvent}
}

func (r *turnRunner) requestCompaction(instructions string) {
	r.compactRequested = true
	if trimmed := strings.TrimSpace(instructions); trimmed != "" {
		r.compactNotes = append(r.compactNotes, trimmed)
	}
}

func (r *turnRunner) allowContext(contextId string) {
	if contextId == "" {
		return
	}
	if r.ctxScope == nil {
		r.ctxScope = make(map[string]bool)
	}
	r.ctxScope[contextId] = true
}

func (r *turnRunner) allowsContext(contextId string) bool {
	return r != nil && contextId != "" && r.ctxScope[contextId]
}

// emit checks ctx.Err() before (not after) calling onEvent; callers such as
// a2aserver's artifactSink cancel ctx inside onEvent on *models.ToolCalls and
// rely on emit still returning true so the batch is recorded before exiting.
func (r *turnRunner) emit(ctx context.Context, ev models.Event) bool {
	if ctx.Err() != nil {
		return false
	}
	r.onEvent(ev)
	return true
}

func (r *turnRunner) warnf(ctx context.Context, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	slog.Warn(msg)
	r.emit(ctx, &models.Log{Text: msg, Warn: true})
}

func agentOutputs(items []*models.ToolCall) iter.Seq[models.AgentOutput] {
	return func(yield func(models.AgentOutput) bool) {
		for _, tc := range items {
			if tc == nil || tc.Name != models.AgentToolName {
				continue
			}
			var out models.AgentOutput
			if err := json.Unmarshal([]byte(tc.Result), &out); err == nil && !yield(out) {
				return
			}
		}
	}
}

func (r *turnRunner) initHistory(ctxId string, messages []models.Message) {
	r.sourceCtxId = ctxId
	r.allowContext(ctxId)
	for _, msg := range messages {
		if tcs, ok := msg.(*models.ToolCalls); ok && tcs != nil {
			for out := range agentOutputs(tcs.Items) {
				r.allowContext(out.ContextId)
			}
		}
	}
	r.messages = slices.Clip(dropLeadingNonUserMessages(messages))
}

// Run executes a full agentic user turn, optionally continuing from prior
// conversation ctxId, invoking onEvent for each streaming models.Event.
//
// It returns the persisted context ID (or "" if nothing was persisted).
func (a *Agent) Run(ctx context.Context, ctxId, prompt string, onEvent func(models.Event)) string {
	if ctx.Err() != nil {
		return ""
	}
	runner := newTurnRunner(a, onEvent)
	if a.Store != nil && ctxId != "" {
		if messages, err := a.Store.LoadContext(ctxId); err != nil {
			runner.warnf(ctx, "failed to get context for id %s: %v", ctxId, err)
		} else {
			runner.initHistory(ctxId, messages)
		}
	}
	return runner.run(ctx, prompt)
}

// runWithHistory runs a turn against preloaded history. When ctxId != "",
// priorMessages must match a.Store.LoadContext(ctxId) so summary caching stays
// consistent with the stored snapshot.
func (a *Agent) runWithHistory(ctx context.Context, ctxId string, priorMessages []models.Message, prompt string, onEvent func(models.Event)) string {
	if ctx.Err() != nil {
		return ""
	}
	runner := newTurnRunner(a, onEvent)
	runner.initHistory(ctxId, priorMessages)
	return runner.run(ctx, prompt)
}

func (r *turnRunner) run(ctx context.Context, prompt string) string {
	if !r.maybeSummarizeBeforeUserPrompt(ctx) || !r.emit(ctx, &models.Spin{}) {
		return ""
	}

	r.messages = append(r.messages, &models.UserPrompt{Text: prompt, Time: time.Now().Truncate(time.Second)})
	r.contextTokens = estimateTokens(r.messages)
	if !r.runToolLoop(ctx) {
		return ""
	}

	if r.agent.Store == nil {
		return ""
	}
	newCtxId := time.Now().Format(time.RFC3339Nano) + "-" + rand.Text()[:8]
	if err := r.agent.Store.SaveContext(newCtxId, r.messages); err != nil {
		msg := fmt.Sprintf("failed to save context for id %s: %v", newCtxId, err)
		slog.Error(msg)
		r.emit(ctx, &models.Log{Text: msg, Warn: true})
		return ""
	}
	slog.Info("saved context", "id", newCtxId)
	return newCtxId
}

// runToolLoop executes repeated LLM calls and tool invocations until the model
// produces a turn with no tool calls or ctx is cancelled. It reports whether at
// least one model step completed.
func (r *turnRunner) runToolLoop(ctx context.Context) (progressed bool) {
	ctx = context.WithValue(ctx, turnKey{}, r)

	for {
		if ctx.Err() != nil || !r.maybeCompactMessages(ctx) {
			return progressed
		}

		r.step++
		msgs, calls, usage, ok := r.runModelStep(ctx)
		if !ok {
			return progressed
		}
		r.messages = append(r.messages, msgs...)
		r.recordContextTokens(usage, calls)
		progressed = true
		if len(calls) == 0 {
			return true
		}

		for _, toolCall := range calls {
			if ctx.Err() != nil {
				return true
			}
			toolCall.Result = executeToolCall(ctx, r.agent.Tools, toolCall)
			r.contextTokens += len(toolCall.Result) / charsPerToken
		}

		toolCalls := &models.ToolCalls{Items: calls}
		if !r.emit(ctx, toolCalls) {
			return true
		}
		r.messages = append(r.messages, toolCalls)
	}
}

// modelStep accumulates the output of one streamed model call.
type modelStep struct {
	messages  []models.Message
	toolCalls []*models.ToolCall
	usage     models.TokenUsage
	failed    bool

	text strings.Builder  // response text not yet in messages
	call *models.ToolCall // tool call still receiving arguments
	args strings.Builder
}

func (s *modelStep) flushText() {
	if s.text.Len() == 0 {
		return
	}
	s.messages = append(s.messages, &models.AgentResponse{Text: s.text.String()})
	s.text.Reset()
}

func (s *modelStep) flushCall() {
	if s.call == nil {
		return
	}
	// Some models (e.g. GLM) emit an empty arguments string for tools that
	// take no parameters instead of "{}". Default to an empty JSON object so
	// downstream JSON decoding does not fail and the call is not dropped.
	s.call.Args = cmp.Or(strings.TrimSpace(s.args.String()), "{}")
	s.toolCalls = append(s.toolCalls, s.call)
	s.call = nil
	s.args.Reset()
}

// accepts reports whether ev is well formed. Tool calls without an ID or name,
// and arguments that belong to no call, are dropped before being emitted. A new
// tool call, even a dropped one, ends the pending text and call.
func (s *modelStep) accepts(ev models.Event) bool {
	switch e := ev.(type) {
	case *models.OutputFnCall:
		s.flushText()
		s.flushCall()
		return e.CallId != "" && e.Name != ""
	case *models.OutputFnArgs:
		return s.call != nil
	}
	return true
}

// add records an accepted event.
func (s *modelStep) add(ev models.Event) {
	switch e := ev.(type) {
	case *models.OutputFnCall:
		s.call = &models.ToolCall{CallId: e.CallId, Name: e.Name}
	case *models.OutputFnArgs:
		s.args.WriteString(e.Args)
	case *models.TokenUsage:
		s.usage = *e
	case *models.OutputText:
		if e.Text != "" {
			s.flushCall()
			s.text.WriteString(e.Text)
		}
	case *models.OutputErr:
		s.flushText()
		s.messages = append(s.messages, e)
		s.failed = true
	}
}

// stepReminders returns the reminders sent with the next model call only.
func (r *turnRunner) stepReminders() string {
	reminders := []string{r.timeReminder(), r.compactReminder()}
	return strings.Join(slices.DeleteFunc(reminders, func(s string) bool { return s == "" }), "\n")
}

// timeReminder tells the model the current time, so that it notices time spent
// in earlier steps. It returns "" right after a user prompt, which carries its
// own time.
func (r *turnRunner) timeReminder() string {
	if n := len(r.messages); n > 0 {
		if _, ok := r.messages[n-1].(*models.UserPrompt); ok {
			return ""
		}
	}
	return "<system-reminder>Current time: " + time.Now().Format(time.RFC3339) + "</system-reminder>"
}

// runModelStep streams one model call. A failed stream keeps its messages but
// none of its tool calls. ok is false only if ctx was cancelled.
func (r *turnRunner) runModelStep(ctx context.Context) (messages []models.Message, toolCalls []*models.ToolCall, usage models.TokenUsage, ok bool) {
	var step modelStep
	opts := llm.GenerateOptions{EphemeralSuffix: r.stepReminders()}
	r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, slices.Clip(r.messages), opts, func(ev models.Event) {
		if !step.failed && step.accepts(ev) && r.emit(ctx, ev) {
			step.add(ev)
		}
	})
	if ctx.Err() != nil {
		return nil, nil, step.usage, false
	}
	step.flushText()
	if step.failed {
		return step.messages, nil, step.usage, true
	}
	step.flushCall()
	return step.messages, step.toolCalls, step.usage, true
}

// findTool returns the tool called name, or nil.
func findTool(tools []*tool.Tool, name string) *tool.Tool {
	for _, t := range tools {
		if t != nil && t.Name == name {
			return t
		}
	}
	return nil
}

func executeToolCall(ctx context.Context, tools []*tool.Tool, tc *models.ToolCall) (result string) {
	t := findTool(tools, tc.Name)
	if t == nil || t.Call == nil {
		return fmt.Sprintf("tool %s not found", tc.Name)
	}
	defer func() {
		if rec := recover(); rec != nil {
			result = fmt.Sprintf("failed to call tool %s: panic: %v", tc.Name, rec)
		}
	}()
	output, err := t.Call(ctx, []byte(tc.Args))
	if err != nil {
		return fmt.Sprintf("failed to call tool %s: %v", tc.Name, err)
	}
	return string(output)
}
