// Package core implements the streaming agentic turn loop: loading and saving
// conversation context, executing tool calls, recording conversation history,
// and running automatic or on-demand context compaction.
package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

type turnKey struct{}

func turnFromContext(ctx context.Context) *turnRunner {
	r, _ := ctx.Value(turnKey{}).(*turnRunner)
	return r
}

func allowTurnContext(ctx context.Context, contextId string) {
	if r := turnFromContext(ctx); r != nil && contextId != "" {
		r.allowContext(contextId)
	}
}

// IsTurnContextAllowed reports whether contextId is authorized within the
// active Agent.Run turn bound to ctx (its loaded prior context, subagent
// contexts referenced in its loaded history, or subagent contexts persisted
// during the turn).
func IsTurnContextAllowed(ctx context.Context, contextId string) bool {
	r := turnFromContext(ctx)
	if r == nil || contextId == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.ctxScope[contextId]
	r.mu.Unlock()
	return ok
}

// turnRunner holds all mutable state for a single Agent.Run invocation:
// messages is the active context sent to the LLM, recorded is the delta (or
// post-compaction snapshot) persisted to ContextStore, and mu guards concurrent
// access to ctxScope and on-demand compaction requests.
type turnRunner struct {
	agent               *Agent
	events              chan<- models.Event
	messages            []models.Message
	recorded            []models.Message
	step                int
	nextAutoCompactStep int

	mu               sync.Mutex
	ctxScope         map[string]struct{}
	compactRequested bool
	compactNotes     []string
}

func (r *turnRunner) allowContext(contextId string) {
	r.mu.Lock()
	if r.ctxScope == nil {
		r.ctxScope = make(map[string]struct{})
	}
	r.ctxScope[contextId] = struct{}{}
	r.mu.Unlock()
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
	if !r.emit(ctx, ev) {
		select {
		case r.events <- ev:
		default:
		}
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
	r.allowContext(ctxId)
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
				r.allowContext(out.ContextId)
			}
		}
	}
	r.messages = dropLeadingNonUserMessages(messages)
	r.recorded = []models.Message{&models.ContextId{Id: ctxId}}
}

// Run executes a full agentic user turn, optionally continuing from prior
// conversation ctxId.
//
// It returns a streaming event channel that closes once the turn finishes (and
// the new context has been persisted, if a.Store is non-nil), along with a
// function returning the persisted context ID (or "" if nothing was persisted).
func (a *Agent) Run(ctx context.Context, ctxId string, prompt string) (<-chan models.Event, func() string) {
	newCtxId := newContextID()
	events := make(chan models.Event, 1)
	var saved atomic.Bool

	go func() {
		defer close(events)

		if ctx.Err() != nil {
			return
		}

		runner := &turnRunner{agent: a, events: events}
		runner.loadHistory(ctx, ctxId)

		if !runner.maybeSummarizeBeforeUserPrompt(ctx) {
			return
		}

		if !runner.emit(ctx, &models.Spin{}) {
			return
		}

		userPrompt := &models.UserPrompt{Text: prompt}
		runner.recorded = append(runner.recorded, userPrompt)
		runner.messages = append(runner.messages, userPrompt)
		if a.Store != nil {
			defer func() {
				if err := a.Store.SaveContext(newCtxId, runner.recorded); err != nil {
					msg := fmt.Sprintf("failed to save context for id %s: %v", newCtxId, err)
					log.Errorf("%s", msg)
					runner.emitBestEffort(ctx, &models.Log{Text: msg, Kind: models.LogWarn})
					return
				}
				log.Infof("saved context for id %s", newCtxId)
				saved.Store(true)
				allowTurnContext(ctx, newCtxId)
			}()
		}

		runner.runToolLoop(ctx)
	}()

	return events, func() string {
		if saved.Load() {
			return newCtxId
		}
		return ""
	}
}

// runToolLoop executes repeated LLM calls and tool invocations until the model
// produces a turn with no tool calls or ctx is cancelled.
func (r *turnRunner) runToolLoop(ctx context.Context) {
	ctx = context.WithValue(ctx, turnKey{}, r)

	toolsByName := make(map[string]*tool.Tool, len(r.agent.Tools))
	for _, t := range r.agent.Tools {
		if t != nil {
			toolsByName[t.Name] = t
		}
	}
	r.step = 0
	r.nextAutoCompactStep = r.agent.MaxStepsAfterUserPrompt
	for {
		if ctx.Err() != nil {
			return
		}
		if !r.maybeCompactMessages(ctx) {
			return
		}

		r.step++
		collector := r.runModelStep(ctx, slices.Clip(r.messages))
		if collector == nil {
			return
		}
		r.recorded = append(r.recorded, collector.messages...)
		if collector.hasErr || len(collector.toolCalls) == 0 {
			return
		}
		r.messages = append(r.messages, collector.messages...)

		for _, toolCall := range collector.toolCalls {
			if ctx.Err() != nil {
				return
			}
			toolCall.Result = executeToolCall(ctx, toolsByName, toolCall)
		}

		toolCalls := &models.ToolCalls{Items: collector.toolCalls}
		if !r.emit(ctx, toolCalls) {
			return
		}
		r.recorded = append(r.recorded, toolCalls)
		r.messages = append(r.messages, toolCalls)
	}
}

type stepResult struct {
	messages  []models.Message
	toolCalls []*models.ToolCall
	hasErr    bool
}

func (r *turnRunner) runModelStep(ctx context.Context, callMessages []models.Message) *stepResult {
	var (
		res         stepResult
		buf         strings.Builder
		isReasoning bool
		currentTool *models.ToolCall
		currentArgs strings.Builder
	)
	flushBuf := func() {
		if buf.Len() == 0 {
			return
		}
		if isReasoning {
			res.messages = append(res.messages, &models.AgentReasoning{Reasoning: buf.String()})
		} else {
			res.messages = append(res.messages, &models.AgentResponse{Text: buf.String()})
		}
		buf.Reset()
	}
	flushTool := func(keep bool) {
		if keep && currentTool != nil {
			// Some models (e.g. GLM) emit an empty arguments string for tools that
			// take no parameters instead of "{}". Default to an empty JSON object so
			// downstream JSON decoding does not fail and the call is not dropped.
			currentTool.Args = cmp.Or(strings.TrimSpace(currentArgs.String()), "{}")
			res.toolCalls = append(res.toolCalls, currentTool)
		}
		currentTool = nil
		currentArgs.Reset()
	}
	writeOutput := func(reasoning bool, text string) {
		flushTool(true)
		if isReasoning != reasoning {
			flushBuf()
			isReasoning = reasoning
		}
		buf.WriteString(text)
	}

	for ev := range r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, callMessages) {
		if !r.emit(ctx, ev) {
			continue
		}
		switch e := ev.(type) {
		case *models.OutputFnCall:
			flushBuf()
			flushTool(true)
			if e.CallId != "" && e.Name != "" {
				currentTool = &models.ToolCall{CallId: e.CallId, Name: e.Name}
			}
		case *models.OutputFnArgs:
			if currentTool != nil {
				currentArgs.WriteString(e.Args)
			}
		case *models.OutputReasoning:
			writeOutput(true, e.Reasoning)
		case *models.OutputText:
			writeOutput(false, e.Text)
		case *models.OutputErr:
			flushBuf()
			flushTool(false)
			res.messages = append(res.messages, e)
			res.hasErr = true
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	flushBuf()
	flushTool(true)
	return &res
}

func executeToolCall(ctx context.Context, toolsByName map[string]*tool.Tool, tc *models.ToolCall) string {
	t, ok := toolsByName[tc.Name]
	if !ok || t.Call == nil {
		return fmt.Sprintf("tool %s not found", tc.Name)
	}

	var (
		output []byte
		err    error
	)
	done := make(chan struct{}, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("panic: %v", rec)
			}
			done <- struct{}{}
		}()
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
