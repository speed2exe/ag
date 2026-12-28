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

	r.messages = append(r.messages, &models.UserPrompt{Text: prompt})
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
		msgs, calls, ok := r.runModelStep(ctx)
		if !ok {
			return progressed
		}
		r.messages = append(r.messages, msgs...)
		progressed = true
		if len(calls) == 0 {
			return true
		}

		for _, toolCall := range calls {
			if ctx.Err() != nil {
				return true
			}
			toolCall.Result = executeToolCall(ctx, r.agent.Tools, toolCall)
		}

		toolCalls := &models.ToolCalls{Items: calls}
		if !r.emit(ctx, toolCalls) {
			return true
		}
		r.messages = append(r.messages, toolCalls)
	}
}

func (r *turnRunner) stepReminder() string {
	maxSteps := r.agent.MaxStepsAfterUserPrompt
	if maxSteps <= 0 {
		return ""
	}
	remaining := max(maxSteps-r.step, 0)
	if remaining > 0 {
		unit := "steps"
		if remaining == 1 {
			unit = "step"
		}
		return fmt.Sprintf(
			"<system-reminder>Step %d of %d (%d %s remaining after this step before automatic progress checkpoint).</system-reminder>",
			r.step, maxSteps, remaining, unit,
		)
	}
	compactHint := ""
	if slices.ContainsFunc(r.agent.Tools, func(t *tool.Tool) bool {
		return t != nil && t.Name == compactToolName
	}) {
		compactHint = ", or call " + compactToolName + " to summarize with custom instructions instead"
	}
	return fmt.Sprintf(
		"<system-reminder>Step %d of %d (0 steps remaining before automatic progress checkpoint). If you call tools on this step, an automatic progress checkpoint will run before the next step. Reply without tool calls to finish%s.</system-reminder>",
		r.step, maxSteps, compactHint,
	)
}

func (r *turnRunner) runModelStep(ctx context.Context) (messages []models.Message, toolCalls []*models.ToolCall, ok bool) {
	var (
		textBuf     strings.Builder
		hasErr      bool
		currentTool *models.ToolCall
		currentArgs strings.Builder
	)
	flushText := func() {
		if textBuf.Len() == 0 {
			return
		}
		messages = append(messages, &models.AgentResponse{Text: textBuf.String()})
		textBuf.Reset()
	}
	flushTool := func() {
		if currentTool == nil {
			return
		}
		// Some models (e.g. GLM) emit an empty arguments string for tools that
		// take no parameters instead of "{}". Default to an empty JSON object so
		// downstream JSON decoding does not fail and the call is not dropped.
		currentTool.Args = cmp.Or(strings.TrimSpace(currentArgs.String()), "{}")
		toolCalls = append(toolCalls, currentTool)
		currentTool = nil
		currentArgs.Reset()
	}

	opts := llm.GenerateOptions{EphemeralSuffix: r.stepReminder()}
	r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, slices.Clip(r.messages), opts, func(ev models.Event) {
		if hasErr || ctx.Err() != nil {
			return
		}
		if fc, ok := ev.(*models.OutputFnCall); ok && (fc.CallId == "" || fc.Name == "") {
			flushText()
			flushTool()
			return
		}
		if _, ok := ev.(*models.OutputFnArgs); ok && currentTool == nil {
			return
		}
		if !r.emit(ctx, ev) {
			return
		}
		switch e := ev.(type) {
		case *models.OutputFnCall:
			flushText()
			flushTool()
			currentTool = &models.ToolCall{CallId: e.CallId, Name: e.Name}
		case *models.OutputFnArgs:
			currentArgs.WriteString(e.Args)
		case *models.OutputText:
			if e.Text == "" {
				return
			}
			flushTool()
			textBuf.WriteString(e.Text)
		case *models.OutputErr:
			flushText()
			messages = append(messages, e)
			hasErr = true
		}
	})
	if ctx.Err() != nil {
		return nil, nil, false
	}
	flushText()
	if hasErr {
		return messages, nil, true
	}
	flushTool()
	return messages, toolCalls, true
}

func executeToolCall(ctx context.Context, tools []*tool.Tool, tc *models.ToolCall) (result string) {
	idx := slices.IndexFunc(tools, func(t *tool.Tool) bool { return t != nil && t.Name == tc.Name })
	if idx < 0 || tools[idx].Call == nil {
		return fmt.Sprintf("tool %s not found", tc.Name)
	}
	defer func() {
		if rec := recover(); rec != nil {
			result = fmt.Sprintf("failed to call tool %s: panic: %v", tc.Name, rec)
		}
	}()
	output, err := tools[idx].Call(ctx, []byte(tc.Args))
	if err != nil {
		return fmt.Sprintf("failed to call tool %s: %v", tc.Name, err)
	}
	return string(output)
}
