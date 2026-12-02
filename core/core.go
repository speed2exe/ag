// Package core implements the streaming agentic turn loop: loading and saving
// conversation context, executing tool calls, recording conversation history,
// and running automatic or on-demand context compaction.
package core

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/util"
)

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
			st.Printer.Print(printer.ColorRed, fmt.Sprintf("failed to get context for id %s: %v\n", ctxId, err), printer.Reset)
		}
		messages = dropLeadingNonUserMessages(messages)
	}
	newCtxId := time.Now().Format(time.RFC3339Nano)

	events := make(chan models.Event, 1)
	go func() {
		defer close(events)

		recorder := &contextRecorder{store: st.CtxStore}
		if len(messages) > st.Settings.MaxMessagesBeforeUserPrompt {
			summary, err := summarizeMessagesWithPrompt(ctx, model, tools, instructions, messages,
				consts.SummarizerBeforeLastUserPrompt,
				"Summarizing messages before last user prompt to reduce context length...",
				"Finished summarizing messages.",
				events)
			if err != nil {
				st.Printer.Print(printer.ColorRed, fmt.Sprintf("failed to summarize messages: %v\n", err), printer.Reset)
				// Only take the last MaxMessagesBeforeUserPrompt messages as context,
				// aligned to a user turn so providers do not reject a leading tool/model turn.
				// The recorder and model mutate their own slices, so clone them separately.
				trimmed := trimMessagesToUserTurn(messages, st.Settings.MaxMessagesBeforeUserPrompt)
				recorder.messages = slices.Clone(trimmed)
				messages = slices.Clone(trimmed)
			} else {
				recorder.messages = []models.Message{summary}
				// Keep the last message after the summary so a pending assistant question is not lost.
				messages = []models.Message{summary, messages[len(messages)-1]}
			}
		} else if ctxId != "" {
			recorder.messages = []models.Message{&models.ContextId{Id: ctxId}}
		}

		// Add current user prompt.
		recorder.messages = append(recorder.messages, userPrompt)
		messages = append(messages, userPrompt)

		// Emit Spin before forwarding the inner turn loop to avoid racing with events.
		events <- &models.Spin{}
		innerEvents := util.FeedChan(runToolLoop(ctx, model, tools, instructions, messages), events)
		util.StreamActions(innerEvents, recorder.record)
		if err := recorder.saveToStore(newCtxId); err != nil {
			log.Errorf("failed to save context for id %s: %v", newCtxId, err)
		} else {
			log.Infof("saved context for id %s", newCtxId)
		}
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
) <-chan models.Event {
	st := state.GetState(ctx)
	compactReq := &compactRequest{}
	ctx = context.WithValue(ctx, compactRequestKey{}, compactReq)

	toolsByName := make(map[string]*tool.Tool, len(tools))
	for _, t := range tools {
		toolsByName[t.Name] = t
	}

	events := make(chan models.Event, 1)
	go func() {
		defer close(events)
		maxSteps := st.Settings.MaxStepsAfterUserPrompt
		step := 0
		for {
			if ctx.Err() != nil {
				return
			}

			var compacted, ok bool
			if messages, compacted, ok = maybeCompactMessages(ctx, st, model, tools, instructions, compactReq, messages, step, events); !ok {
				return
			}
			if compacted {
				step = 0
			}

			step++
			callMessages := appendStepReminder(messages, step, maxSteps)
			curEvents := util.FeedChan(model.GenerateStream(ctx, instructions, tools, callMessages), events)
			extractor := &toolCallExtractor{toolCalls: &models.ToolCalls{}}
			output := &outputAccumulator{}
			util.StreamActions(curEvents, extractor.extract, output.collect)

			output.finalize()
			messages = append(messages, output.messages...)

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

			events <- extractor.toolCalls
			messages = append(messages, extractor.toolCalls)
		}
	}()

	return events
}

// appendStepReminder returns a copy of messages with an ephemeral
// SystemReminder appended at the tail so the agent knows its current step and
// checkpoint budget without mutating the cached prompt prefix or persisted
// conversation history.
func appendStepReminder(messages []models.Message, step, maxSteps int) []models.Message {
	out := make([]models.Message, len(messages)+1)
	copy(out, messages)
	out[len(messages)] = &models.SystemReminder{Text: formatStepReminder(step, maxSteps)}
	return out
}

// compactReminderThreshold is the remaining-step count at or below which the
// step reminder starts suggesting an on-demand compact before the forced checkpoint.
const compactReminderThreshold = 5

func formatStepReminder(step, maxSteps int) string {
	if maxSteps <= 0 {
		return fmt.Sprintf("<system-reminder>Agent loop step %d.</system-reminder>", step)
	}
	remaining := maxSteps - step
	switch {
	case remaining <= 1:
		return fmt.Sprintf(
			"<system-reminder>Agent loop step %d/%d. You MUST call `compact` right now.</system-reminder>",
			step, maxSteps,
		)
	case remaining <= compactReminderThreshold:
		return fmt.Sprintf(
			"<system-reminder>Agent loop step %d/%d (%d steps remaining after this one before a forced progress checkpoint). Consider calling `compact` to create a progress checkpoint soon.</system-reminder>",
			step, maxSteps, remaining,
		)
	default:
		return fmt.Sprintf(
			"<system-reminder>Agent loop step %d/%d.</system-reminder>",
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
		return fmt.Sprintf("failed to call tool %s: tool call cancelled: %v", tc.Name, ctx.Err())
	case <-done:
		if err != nil {
			return fmt.Sprintf("failed to call tool %s: %v", tc.Name, err)
		}
		return string(output)
	}
}
