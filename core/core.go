// Package core implements the streaming agentic turn loop: loading and saving
// conversation context, executing tool calls, recording conversation history,
// and running automatic or on-demand context compaction.
package core

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// toolCancelGrace bounds how long executeToolCall waits for a cancelled tool
// goroutine to unwind cleanly before detaching.
const toolCancelGrace = 2 * time.Second

// ContextStore persists and loads conversation histories keyed by context ID.
type ContextStore interface {
	LoadContext(contextId string) ([]models.Message, error)
	SaveContext(contextId string, messages []models.Message) error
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
}

func newContextID() string {
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	return fmt.Sprintf("%s-%x", time.Now().Format(time.RFC3339Nano), suffix)
}

func appendMessage(messages []models.Message, msg models.Message) []models.Message {
	out := make([]models.Message, len(messages)+1)
	copy(out, messages)
	out[len(messages)] = msg
	return out
}

type turnContextScopeKey struct{}

type turnContextScope struct {
	mu      sync.RWMutex
	allowed map[string]struct{}
}

func newTurnContextScope() *turnContextScope {
	return &turnContextScope{allowed: make(map[string]struct{})}
}

func (s *turnContextScope) allow(contextId string) {
	if s == nil || contextId == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowed[contextId] = struct{}{}
}

func (s *turnContextScope) isAllowed(contextId string) bool {
	if s == nil || contextId == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.allowed[contextId]
	return ok
}

// AllowTurnContext authorizes contextId for continuation within the active
// Agent.Run turn bound to ctx (for example, after a subagent persists a new
// context). It is a no-op if ctx is not associated with an active turn.
func AllowTurnContext(ctx context.Context, contextId string) {
	scope, ok := ctx.Value(turnContextScopeKey{}).(*turnContextScope)
	if !ok || scope == nil {
		return
	}
	scope.allow(contextId)
}

// IsTurnContextAllowed reports whether contextId is authorized within the
// active Agent.Run turn bound to ctx (its loaded prior context, subagent
// contexts referenced in its loaded history, or contexts added via
// AllowTurnContext).
func IsTurnContextAllowed(ctx context.Context, contextId string) bool {
	scope, ok := ctx.Value(turnContextScopeKey{}).(*turnContextScope)
	if !ok || scope == nil {
		return false
	}
	return scope.isAllowed(contextId)
}

func allowSubagentContextsFromMessages(scope *turnContextScope, messages []models.Message) {
	for _, msg := range messages {
		tcs, ok := msg.(*models.ToolCalls)
		if !ok || tcs == nil {
			continue
		}
		for _, tc := range tcs.Items {
			if tc == nil || tc.Name != models.AgentToolName {
				continue
			}
			var out models.AgentOutput
			if err := json.Unmarshal([]byte(tc.Result), &out); err == nil && out.ContextId != "" {
				scope.allow(out.ContextId)
			}
		}
	}
}

// turnRunner holds all mutable state for a single Agent.Run invocation:
// messages is the active context sent to the LLM, recorded is the delta (or
// post-compaction snapshot) persisted to ContextStore, and compactReq captures
// on-demand compaction requests from the compact tool.
type turnRunner struct {
	agent      *Agent
	events     chan<- models.Event
	priorCtxId string
	ctxScope   *turnContextScope
	messages   []models.Message
	recorded   []models.Message
	compactReq compactRequest
}

func (r *turnRunner) emit(ctx context.Context, ev models.Event) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case r.events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *turnRunner) emitBestEffort(ctx context.Context, ev models.Event) {
	if ctx.Err() != nil {
		select {
		case r.events <- ev:
		default:
		}
		return
	}
	select {
	case r.events <- ev:
	case <-ctx.Done():
	}
}

func (r *turnRunner) warnf(ctx context.Context, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Warnf("%s", msg)
	r.emit(ctx, &models.Log{Text: msg, Kind: models.LogWarn})
}

func (r *turnRunner) loadHistory(ctx context.Context, ctxId string) {
	if r.agent.Store == nil || ctxId == "" {
		return
	}
	messages, err := r.agent.Store.LoadContext(ctxId)
	if err != nil {
		r.warnf(ctx, "failed to get context for id %s: %v", ctxId, err)
		return
	}
	r.priorCtxId = ctxId
	r.ctxScope.allow(ctxId)
	allowSubagentContextsFromMessages(r.ctxScope, messages)
	r.messages = dropLeadingNonUserMessages(messages)
	r.recorded = []models.Message{&models.ContextId{Id: ctxId}}
}

func (r *turnRunner) saveHistory(ctx context.Context, newCtxId string) {
	if err := r.agent.Store.SaveContext(newCtxId, r.recorded); err != nil {
		msg := fmt.Sprintf("failed to save context for id %s: %v", newCtxId, err)
		log.Errorf("%s", msg)
		r.emitBestEffort(ctx, &models.Log{Text: msg, Kind: models.LogWarn})
	} else {
		log.Infof("saved context for id %s", newCtxId)
	}
}

// Run executes a full agentic user turn, optionally continuing from prior
// conversation ctxId.
//
// It returns the newly generated context ID and a streaming event channel that
// closes once the turn finishes (and the new context has been persisted, if
// a.Store is non-nil).
func (a *Agent) Run(ctx context.Context, ctxId string, prompt string) (string, <-chan models.Event) {
	newCtxId := newContextID()
	events := make(chan models.Event, 1)

	go func() {
		defer close(events)

		if ctx.Err() != nil {
			return
		}

		runner := &turnRunner{agent: a, events: events, ctxScope: newTurnContextScope()}
		runner.loadHistory(ctx, ctxId)

		if !runner.maybeSummarizeBeforeUserPrompt(ctx) {
			return
		}

		userPrompt := &models.UserPrompt{Text: prompt}
		runner.recorded = append(runner.recorded, userPrompt)
		runner.messages = append(runner.messages, userPrompt)
		if a.Store != nil {
			defer runner.saveHistory(ctx, newCtxId)
		}

		if !runner.emit(ctx, &models.Spin{}) {
			return
		}
		runner.runToolLoop(ctx)
	}()

	return newCtxId, events
}

// runToolLoop executes repeated LLM calls and tool invocations until the model
// produces a turn with no tool calls or ctx is cancelled.
func (r *turnRunner) runToolLoop(ctx context.Context) {
	ctx = context.WithValue(ctx, compactRequestKey{}, &r.compactReq)
	ctx = context.WithValue(ctx, turnContextScopeKey{}, r.ctxScope)

	toolsByName := make(map[string]*tool.Tool, len(r.agent.Tools))
	for _, t := range r.agent.Tools {
		toolsByName[t.Name] = t
	}
	_, hasCompactTool := toolsByName[models.CompactToolName]

	maxSteps := r.agent.MaxStepsAfterUserPrompt
	nextAutoCompactStep := maxSteps
	step := 0
	lastInputTokens := 0
	for {
		if ctx.Err() != nil {
			return
		}

		outcome, ok := r.maybeCompactMessages(ctx, step, nextAutoCompactStep)
		if !ok {
			return
		}
		switch outcome {
		case compactSucceeded:
			r.recorded = slices.Clone(r.messages)
			step = 0
			nextAutoCompactStep = maxSteps
			lastInputTokens = 0
		case compactAutoFailed:
			// Back off auto-compaction by another full step window rather than
			// retrying a failing summarization call on every subsequent step.
			if maxSteps > 0 {
				nextAutoCompactStep = step + maxSteps
			}
		}

		step++
		callMessages := appendStepReminder(
			r.messages,
			r.priorCtxId,
			step,
			nextAutoCompactStep,
			lastInputTokens,
			time.Now(),
			hasCompactTool,
		)

		collector, ok := r.runModelStep(ctx, callMessages)
		if !ok {
			return
		}

		if collector.inputTokens > 0 {
			lastInputTokens = collector.inputTokens
		}
		r.recorded = append(r.recorded, collector.recorded...)
		r.messages = append(r.messages, collector.model...)

		if collector.hasErr || len(collector.toolCalls.Items) == 0 {
			return
		}

		for _, toolCall := range collector.toolCalls.Items {
			if ctx.Err() != nil {
				return
			}
			toolCall.Result = executeToolCall(ctx, toolsByName, toolCall)
		}
		if ctx.Err() != nil {
			return
		}

		toolCalls := &collector.toolCalls
		if !r.emit(ctx, toolCalls) {
			return
		}
		r.recorded = append(r.recorded, toolCalls)
		r.messages = append(r.messages, toolCalls)
	}
}

func (r *turnRunner) runModelStep(ctx context.Context, callMessages []models.Message) (stepCollector, bool) {
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var collector stepCollector
	aborted := false
	for ev := range r.agent.Model.GenerateStream(stepCtx, r.agent.Instructions, r.agent.Tools, callMessages) {
		if aborted {
			continue
		}
		if !r.emit(ctx, ev) {
			aborted = true
			cancel()
			continue
		}
		collector.collect(ev)
	}
	if aborted {
		return stepCollector{}, false
	}
	collector.finalize()
	return collector, true
}

// appendStepReminder returns a copy of messages with an ephemeral
// SystemReminder appended at the tail so the agent knows the current date/time,
// prior context ID (when continuing a stored conversation), approximate context
// size, step, and checkpoint budget without mutating the cached prompt prefix
// or persisted conversation history.
func appendStepReminder(messages []models.Message, priorCtxId string, step, maxSteps, contextTokens int, now time.Time, hasCompactTool bool) []models.Message {
	return appendMessage(messages, &models.SystemReminder{
		Text: formatStepReminder(priorCtxId, step, maxSteps, contextTokens, now, hasCompactTool),
	})
}

// compactReminderThreshold is the remaining-step count at or below which the
// step reminder starts suggesting an on-demand compact before the forced checkpoint.
const compactReminderThreshold = 5

const stepReminderTimeLayout = "Mon, 2006-01-02 15:04 MST"

func formatTokenCount(tokens int) string {
	if tokens >= 1000 {
		return fmt.Sprintf("%.1fk", float64(tokens)/1000)
	}
	return fmt.Sprintf("%d", tokens)
}

func formatStepReminder(priorCtxId string, step, maxSteps, contextTokens int, now time.Time, hasCompactTool bool) string {
	parts := make([]string, 0, 4)
	if !now.IsZero() {
		parts = append(parts, "Now: "+now.Format(stepReminderTimeLayout))
	}
	if priorCtxId != "" {
		parts = append(parts, "Prior context ID: "+priorCtxId)
	}
	if contextTokens > 0 {
		parts = append(parts, fmt.Sprintf("Context: ~%s tokens", formatTokenCount(contextTokens)))
	}
	parts = append(parts, formatStepStatus(step, maxSteps, hasCompactTool))
	return "<system-reminder>" + strings.Join(parts, " | ") + "</system-reminder>"
}

func formatStepStatus(step, maxSteps int, hasCompactTool bool) string {
	if maxSteps <= 0 {
		return fmt.Sprintf("Agent loop step %d.", step)
	}
	remaining := max(0, maxSteps-step)
	if !hasCompactTool {
		return fmt.Sprintf("Agent loop step %d/%d.", step, maxSteps)
	}
	switch {
	case remaining <= 1:
		return fmt.Sprintf(
			"Agent loop step %d/%d. You MUST call `compact` right now.",
			step, maxSteps,
		)
	case remaining <= compactReminderThreshold:
		return fmt.Sprintf(
			"Agent loop step %d/%d (%d steps remaining after this one before a forced progress checkpoint). Consider calling `compact` to create a progress checkpoint soon.",
			step, maxSteps, remaining,
		)
	default:
		return fmt.Sprintf(
			"Agent loop step %d/%d.",
			step, maxSteps,
		)
	}
}

func executeToolCall(ctx context.Context, toolsByName map[string]*tool.Tool, tc *models.ToolCall) string {
	t, ok := toolsByName[tc.Name]
	if !ok {
		return fmt.Sprintf("tool %s not found", tc.Name)
	}

	var (
		output []byte
		err    error
	)
	done := make(chan struct{}, 1)
	go func() {
		defer func() { done <- struct{}{} }()
		output, err = t.Call(ctx, []byte(tc.Args))
	}()
	select {
	case <-ctx.Done():
		// Give cooperative tools (e.g. bash, subagents) a short window to finish
		// unwinding before detaching so shared resources stay consistent.
		select {
		case <-done:
		case <-time.After(toolCancelGrace):
		}
		return fmt.Sprintf("failed to call tool %s: tool call cancelled: %v", tc.Name, ctx.Err())
	case <-done:
		if err != nil {
			return fmt.Sprintf("failed to call tool %s: %v", tc.Name, err)
		}
		return string(output)
	}
}
