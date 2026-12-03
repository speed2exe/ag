// Package core implements the streaming agentic turn loop: loading and saving
// conversation context, executing tool calls, recording conversation history,
// and running automatic or on-demand context compaction.
package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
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

type turnRunner struct {
	agent      *Agent
	events     chan<- models.Event
	compactReq *compactRequest
}

func (r *turnRunner) warnf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Warnf("%s", msg)
	r.events <- &models.Log{Text: msg, Kind: models.LogWarn}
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

		runner := &turnRunner{
			agent:      a,
			events:     events,
			compactReq: &compactRequest{},
		}

		var messages []models.Message
		if a.Store != nil && ctxId != "" {
			var err error
			if messages, err = a.Store.LoadContext(ctxId); err != nil {
				runner.warnf("failed to get context for id %s: %v", ctxId, err)
				ctxId = ""
			}
			messages = dropLeadingNonUserMessages(messages)
		}

		var recorded []models.Message
		if ctxId != "" {
			recorded = []models.Message{&models.ContextId{Id: ctxId}}
		}
		if a.Store != nil {
			defer func() {
				if err := a.Store.SaveContext(newCtxId, recorded); err != nil {
					log.Errorf("failed to save context for id %s: %v", newCtxId, err)
				} else {
					log.Infof("saved context for id %s", newCtxId)
				}
			}()
		}

		var ok bool
		if messages, recorded, ok = runner.maybeSummarizeBeforeUserPrompt(ctx, messages, recorded); !ok {
			return
		}

		userPrompt := &models.UserPrompt{Text: prompt}
		recorded = append(recorded, userPrompt)
		messages = append(messages, userPrompt)

		events <- &models.Spin{}
		runner.runToolLoop(ctx, messages, &recorded)
	}()

	return newCtxId, events
}

// runToolLoop executes repeated LLM calls and tool invocations until the model
// produces a turn with no tool calls or ctx is cancelled.
func (r *turnRunner) runToolLoop(ctx context.Context, messages []models.Message, recorded *[]models.Message) {
	if r.compactReq == nil {
		r.compactReq = &compactRequest{}
	}
	ctx = context.WithValue(ctx, compactRequestKey{}, r.compactReq)

	toolsByName := make(map[string]*tool.Tool, len(r.agent.Tools))
	for _, t := range r.agent.Tools {
		toolsByName[t.Name] = t
	}

	maxSteps := r.agent.MaxStepsAfterUserPrompt
	step := 0
	lastInputTokens := 0
	for {
		if ctx.Err() != nil {
			return
		}

		var compacted, ok bool
		if messages, compacted, ok = r.maybeCompactMessages(ctx, messages, step); !ok {
			return
		}
		if compacted {
			*recorded = slices.Clone(messages)
			step = 0
			lastInputTokens = 0
		}

		step++
		callMessages := appendStepReminder(messages, step, maxSteps, lastInputTokens, time.Now())
		var collector stepCollector
		for ev := range r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, callMessages) {
			r.events <- ev
			collector.collect(ev)
		}
		collector.finalize()

		if collector.inputTokens > 0 {
			lastInputTokens = collector.inputTokens
		}
		*recorded = append(*recorded, collector.recorded...)
		messages = append(messages, collector.model...)

		if len(collector.toolCalls.Items) == 0 {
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
		r.events <- toolCalls
		*recorded = append(*recorded, toolCalls)
		messages = append(messages, toolCalls)
	}
}

// appendStepReminder returns a copy of messages with an ephemeral
// SystemReminder appended at the tail so the agent knows the current date/time,
// approximate context size, step, and checkpoint budget without mutating the
// cached prompt prefix or persisted conversation history.
func appendStepReminder(messages []models.Message, step, maxSteps, contextTokens int, now time.Time) []models.Message {
	return appendMessage(messages, &models.SystemReminder{
		Text: formatStepReminder(step, maxSteps, contextTokens, now),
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

func formatStepReminder(step, maxSteps, contextTokens int, now time.Time) string {
	parts := make([]string, 0, 3)
	if !now.IsZero() {
		parts = append(parts, "Now: "+now.Format(stepReminderTimeLayout))
	}
	if contextTokens > 0 {
		parts = append(parts, fmt.Sprintf("Context: ~%s tokens", formatTokenCount(contextTokens)))
	}
	parts = append(parts, formatStepStatus(step, maxSteps))
	return "<system-reminder>" + strings.Join(parts, " | ") + "</system-reminder>"
}

func formatStepStatus(step, maxSteps int) string {
	if maxSteps <= 0 {
		return fmt.Sprintf("Agent loop step %d.", step)
	}
	remaining := maxSteps - step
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
