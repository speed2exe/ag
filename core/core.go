// Package core implements the streaming agentic turn loop: loading and saving
// conversation context, executing tool calls, recording conversation history,
// and running automatic or on-demand context compaction.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/tool"
)

// toolCancelGrace bounds how long executeToolCall waits for a cancelled tool
// goroutine to unwind cleanly before detaching.
const toolCancelGrace = 2 * time.Second

func newContextID() string {
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	return time.Now().Format(time.RFC3339Nano) + "-" + hex.EncodeToString(suffix[:])
}

// GenerateStream runs a full agentic user turn against model with tools and
// instructions, optionally continuing from prior conversation ctxId.
//
// Precondition: ctx must carry a populated *state.State via state.WithState
// (CtxStore, Printer, and Settings are required).
//
// Returns the newly generated context ID and a streaming event channel that
// closes once the turn finishes (and the new context has been persisted).
func GenerateStream(
	ctx context.Context,
	model llm.Model,
	tools []*tool.Tool,
	instructions []string,
	ctxId string,
	prompt string,
) (string, <-chan models.Event) {
	st := state.GetState(ctx)
	userPrompt := &models.UserPrompt{Text: prompt}
	var messages []models.Message
	if ctxId != "" {
		var err error
		if messages, err = st.CtxStore.Load(ctxId); err != nil {
			log.Warnf("failed to get context for id %s: %v", ctxId, err)
			st.Printer.Print(printer.ColorRed, fmt.Sprintf("failed to get context for id %s: %v\n", ctxId, err), printer.Reset)
			ctxId = ""
		}
		messages = dropLeadingNonUserMessages(messages)
	}
	newCtxId := newContextID()

	events := make(chan models.Event, 1)
	go func() {
		defer close(events)

		recorder := &contextRecorder{store: st.CtxStore}
		if ctxId != "" {
			recorder.messages = []models.Message{&models.ContextId{Id: ctxId}}
		}
		defer func() {
			if err := recorder.saveToStore(newCtxId); err != nil {
				log.Errorf("failed to save context for id %s: %v", newCtxId, err)
			} else {
				log.Infof("saved context for id %s", newCtxId)
			}
		}()

		if maxMsgs := st.Settings.MaxMessagesBeforeUserPrompt; maxMsgs > 0 && len(messages) > maxMsgs {
			summary, err := summarizeMessagesWithPrompt(ctx, model, tools, instructions, messages,
				consts.SummarizerBeforeLastUserPrompt,
				"Summarizing messages before last user prompt to reduce context length...",
				"Finished summarizing messages.",
				events)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Warnf("failed to summarize messages: %v", err)
				st.Printer.Print(printer.ColorRed, fmt.Sprintf("failed to summarize messages: %v\n", err), printer.Reset)
				// Only take the last MaxMessagesBeforeUserPrompt messages as context,
				// aligned to a user turn so providers do not reject a leading tool/model turn.
				// The recorder and model mutate their own slices, so clone them separately.
				trimmed := trimMessagesToUserTurn(messages, maxMsgs)
				recorder.messages = slices.Clone(trimmed)
				messages = slices.Clone(trimmed)
			} else {
				recorder.messages = []models.Message{summary}
				// Keep the last message after the summary so a pending assistant question is not lost.
				messages = []models.Message{summary, messages[len(messages)-1]}
			}
		}

		// Add current user prompt.
		recorder.append(userPrompt)
		messages = append(messages, userPrompt)

		events <- &models.Spin{}
		runToolLoop(ctx, model, tools, instructions, messages, events, recorder)
	}()

	return newCtxId, events
}

// runToolLoop executes repeated LLM calls and tool invocations until the model
// produces a turn with no tool calls or ctx is cancelled.
func runToolLoop(
	ctx context.Context,
	model llm.Model,
	tools []*tool.Tool,
	instructions []string,
	messages []models.Message,
	events chan<- models.Event,
	recorder *contextRecorder,
) {
	st := state.GetState(ctx)
	compactReq := &compactRequest{}
	ctx = context.WithValue(ctx, compactRequestKey{}, compactReq)

	toolsByName := make(map[string]*tool.Tool, len(tools))
	for _, t := range tools {
		toolsByName[t.Name] = t
	}

	maxSteps := st.Settings.MaxStepsAfterUserPrompt
	step := 0
	lastInputTokens := 0
	for {
		if ctx.Err() != nil {
			return
		}

		var compacted, ok bool
		if messages, compacted, ok = maybeCompactMessages(ctx, st, model, tools, instructions, compactReq, messages, step, events); !ok {
			return
		}
		if compacted {
			recorder.reset(messages)
			step = 0
			lastInputTokens = 0
		}

		step++
		callMessages := appendStepReminder(messages, step, maxSteps, lastInputTokens, time.Now())
		extractor := &toolCallExtractor{toolCalls: &models.ToolCalls{}}
		output := &outputAccumulator{}
		for ev := range model.GenerateStream(ctx, instructions, tools, callMessages) {
			events <- ev
			extractor.extract(ev)
			output.collect(ev)
			if u, ok := ev.(*models.TokenUsage); ok && u.InputTokens > 0 {
				lastInputTokens = u.InputTokens
			}
		}

		output.finalize()
		recorder.append(output.recorded...)
		messages = append(messages, output.model...)

		extractor.finalize()
		if len(extractor.toolCalls.Items) == 0 {
			return
		}

		for _, toolCall := range extractor.toolCalls.Items {
			if ctx.Err() != nil {
				return
			}
			toolCall.Result = executeToolCall(ctx, toolsByName, toolCall)
		}
		if ctx.Err() != nil {
			return
		}

		events <- extractor.toolCalls
		recorder.append(extractor.toolCalls)
		messages = append(messages, extractor.toolCalls)
	}
}

// appendStepReminder returns a copy of messages with an ephemeral
// SystemReminder appended at the tail so the agent knows the current date/time,
// approximate context size, step, and checkpoint budget without mutating the
// cached prompt prefix or persisted conversation history.
func appendStepReminder(messages []models.Message, step, maxSteps, contextTokens int, now time.Time) []models.Message {
	out := make([]models.Message, len(messages)+1)
	copy(out, messages)
	out[len(messages)] = &models.SystemReminder{Text: formatStepReminder(step, maxSteps, contextTokens, now)}
	return out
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
		// unwinding before detaching so shared resources like Printer stay consistent.
		timer := time.NewTimer(toolCancelGrace)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
		return fmt.Sprintf("failed to call tool %s: tool call cancelled: %v", tc.Name, ctx.Err())
	case <-done:
		if err != nil {
			return fmt.Sprintf("failed to call tool %s: %v", tc.Name, err)
		}
		return string(output)
	}
}
