package core

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/speed2exe/ag/models"
)

//go:embed prompts/before_user_prompt.md
var promptBeforeLastUserPrompt string

//go:embed prompts/after_user_prompt.md
var promptAfterLastUserPrompt string

//go:embed prompts/compact.md
var promptCompact string

// RequestCompact schedules conversation compaction for the active Agent.Run
// loop bound to ctx. It returns false if ctx is not associated with an active loop.
func RequestCompact(ctx context.Context, instructions string) bool {
	r := turnFromContext(ctx)
	if r == nil {
		return false
	}
	r.mu.Lock()
	r.compactRequested = true
	if trimmed := strings.TrimSpace(instructions); trimmed != "" {
		r.compactNotes = append(r.compactNotes, trimmed)
	}
	r.mu.Unlock()
	return true
}

// maybeSummarizeBeforeUserPrompt summarizes prior conversation history when it
// exceeds MaxMessagesBeforeUserPrompt, falling back to a tail trim on non-cancel
// errors. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(ctx context.Context) bool {
	maxMsgs := r.agent.MaxMessagesBeforeUserPrompt
	if maxMsgs <= 0 || len(r.messages) <= maxMsgs {
		return true
	}

	summary, ok := r.trySummarize(ctx,
		promptBeforeLastUserPrompt,
		"summarize", "summarizing",
		"Summarizing messages before last user prompt to reduce context length...")
	if !ok {
		return false
	}
	if summary == nil {
		// Only take the last MaxMessagesBeforeUserPrompt messages as context,
		// aligned to a user turn so providers do not reject a leading tool/model turn.
		// If the tail contains no user/summary turn (e.g. a long multi-step tool run),
		// keep the most recent user/summary message ahead of the tail rather than wiping
		// the entire conversation history.
		tail := r.messages[len(r.messages)-maxMsgs:]
		if trimmed := dropLeadingNonUserMessages(tail); len(trimmed) > 0 {
			r.messages = slices.Clone(trimmed)
		} else if idx := lastMessageIndex(r.messages, isUserTurn); idx != -1 {
			r.messages = slices.Concat(r.messages[idx:idx+1], tail)
		} else {
			r.messages = nil
		}
		return true
	}

	// Keep the last message after the summary when it is an assistant response
	// so a pending assistant question is not lost.
	if last, ok := r.messages[len(r.messages)-1].(*models.AgentResponse); ok {
		r.messages = []models.Message{summary, last}
	} else {
		r.messages = []models.Message{summary}
	}
	return true
}

// maybeCompactMessages compacts or checkpoints r.messages when requested by the
// compact tool or when completed loop steps reach MaxStepsAfterUserPrompt.
// Returns false only if ctx was cancelled.
func (r *turnRunner) maybeCompactMessages(ctx context.Context) bool {
	r.mu.Lock()
	requested, notes := r.compactRequested, r.compactNotes
	r.compactRequested = false
	r.compactNotes = nil
	r.mu.Unlock()
	maxSteps := r.agent.MaxStepsAfterUserPrompt
	if !requested && (maxSteps <= 0 || r.step < maxSteps) {
		return true
	}

	action, verb, prompt := "summarize", "summarizing", promptAfterLastUserPrompt
	startLog := "Summarizing messages after last user prompt to reduce context length..."
	if requested {
		action, verb, prompt = "compact", "compacting", promptCompact
		startLog = "Compacting conversation messages..."
		if len(notes) > 0 {
			prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + strings.Join(notes, "\n")
		}
	}

	summary, ok := r.trySummarize(ctx, prompt, action, verb, startLog)
	if !ok {
		return false
	}
	if summary == nil {
		if maxSteps > 0 && r.step >= maxSteps-1 {
			// Back off auto-compaction by another full step window rather than
			// retrying a failing summarization call on every subsequent step.
			r.step = 0
		}
		return true
	}

	lastUserIdx := lastMessageIndex(r.messages, func(msg models.Message) bool {
		_, ok := msg.(*models.UserPrompt)
		return ok
	})
	switch {
	case lastUserIdx < 0:
		r.messages = []models.Message{summary}
	case requested:
		r.messages = []models.Message{r.messages[lastUserIdx], summary}
	default:
		r.messages = append(slices.Clip(r.messages[:lastUserIdx+1]), summary)
	}
	r.step = 0
	return r.emit(ctx, &models.Spin{})
}

func isUserTurn(msg models.Message) bool {
	switch msg.(type) {
	case *models.UserPrompt, *models.Summary:
		return true
	}
	return false
}

// dropLeadingNonUserMessages removes any leading messages before the first user
// turn (UserPrompt or Summary). Providers like Gemini and Anthropic reject
// conversation histories that start with a function call or model turn.
func dropLeadingNonUserMessages(messages []models.Message) []models.Message {
	if idx := slices.IndexFunc(messages, isUserTurn); idx != -1 {
		return messages[idx:]
	}
	return nil
}

func lastMessageIndex(messages []models.Message, match func(models.Message) bool) int {
	for i, msg := range slices.Backward(messages) {
		if match(msg) {
			return i
		}
	}
	return -1
}

func (r *turnRunner) trySummarize(ctx context.Context, summaryPrompt, action, verb, startLog string) (*models.Summary, bool) {
	summary, err := r.summarizeMessagesWithPrompt(ctx, summaryPrompt, verb, startLog)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		r.warnf(ctx, "failed to %s messages: %v", action, err)
		return nil, true
	}
	return summary, true
}

func (r *turnRunner) summarizeMessagesWithPrompt(
	ctx context.Context,
	summaryPrompt, verb, startLog string,
) (summary *models.Summary, retErr error) {
	if !r.emit(ctx, &models.Log{Text: startLog, Kind: models.LogSummaryStart}) {
		return nil, ctx.Err()
	}
	defer func() {
		status := "Finished"
		switch {
		case retErr == nil:
		case ctx.Err() != nil:
			status = "Cancelled"
		default:
			status = "Failed"
		}
		r.emitAlways(&models.Log{Text: fmt.Sprintf("%s %s messages.", status, verb), Kind: models.LogSummaryEnd})
	}()
	if !r.emit(ctx, &models.Spin{}) {
		return nil, ctx.Err()
	}

	// Pass the active instructions and tools alongside the cloned history so
	// provider prompt caches remain warm instead of re-prefilling from scratch.
	request := append(slices.Clip(r.messages), &models.UserPrompt{Text: summaryPrompt})
	var (
		sb     strings.Builder
		sumErr error
	)
	r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, request, func(e models.Event) {
		if sumErr != nil || ctx.Err() != nil {
			return
		}
		switch ev := e.(type) {
		case *models.OutputText:
			if r.emit(ctx, ev) {
				sb.WriteString(ev.Text)
			}
		case *models.TokenUsage, *models.OutputReasoning:
			r.emit(ctx, ev)
		case *models.OutputErr:
			sumErr = fmt.Errorf("error from summarization: %s", ev.Err)
		}
	})
	if err := cmp.Or(ctx.Err(), sumErr); err != nil {
		return nil, err
	}
	if strings.TrimSpace(sb.String()) == "" {
		return nil, errors.New("summarization produced empty output")
	}
	return &models.Summary{Text: sb.String()}, nil
}
