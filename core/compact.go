package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/speed2exe/ag/models"
)

type compactRequest struct {
	mu           sync.Mutex
	requested    bool
	instructions string
}

// RequestCompact schedules conversation compaction for the active Agent.Run
// loop bound to ctx. It returns false if ctx is not associated with an active loop.
func RequestCompact(ctx context.Context, instructions string) bool {
	r := turnFromContext(ctx)
	if r == nil {
		return false
	}
	r.compactReq.add(instructions)
	return true
}

func (r *compactRequest) add(instructions string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested = true
	if trimmed := strings.TrimSpace(instructions); trimmed != "" {
		if r.instructions != "" {
			r.instructions += "\n"
		}
		r.instructions += trimmed
	}
}

func (r *compactRequest) take() (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.requested {
		return false, ""
	}
	instructions := r.instructions
	r.requested = false
	r.instructions = ""
	return true, instructions
}

// maybeSummarizeBeforeUserPrompt summarizes prior conversation history when it
// exceeds MaxMessagesBeforeUserPrompt, falling back to a tail trim on non-cancel
// errors. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(ctx context.Context) bool {
	maxMsgs := r.agent.MaxMessagesBeforeUserPrompt
	if maxMsgs <= 0 || len(r.messages) <= maxMsgs {
		return true
	}

	summary, err := r.summarizeMessagesWithPrompt(ctx,
		promptBeforeLastUserPrompt,
		"summarizing",
		"Summarizing messages before last user prompt to reduce context length...")
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		r.warnf(ctx, "failed to summarize messages: %v", err)
		// Only take the last MaxMessagesBeforeUserPrompt messages as context,
		// aligned to a user turn so providers do not reject a leading tool/model turn.
		// If the tail contains no user/summary turn (e.g. a long multi-step tool run),
		// keep the most recent user/summary message ahead of the tail rather than wiping
		// the entire conversation history.
		tail := r.messages[len(r.messages)-maxMsgs:]
		trimmed := dropLeadingNonUserMessages(tail)
		if len(trimmed) == 0 {
			if idx := lastMessageIndex(r.messages, isUserTurn); idx != -1 {
				r.messages = slices.Concat(r.messages[idx:idx+1], tail)
			} else {
				r.messages = nil
			}
		} else {
			r.messages = slices.Clone(trimmed)
		}
		r.recorded = slices.Clone(r.messages)
		return true
	}

	// Keep the last message after the summary for the model only when it is an
	// assistant response so a pending assistant question is not lost, while
	// recorded history starts from summary.
	if last, ok := r.messages[len(r.messages)-1].(*models.AgentResponse); ok {
		r.messages = []models.Message{summary, last}
	} else {
		r.messages = []models.Message{summary}
	}
	r.recorded = []models.Message{summary}
	return true
}

// maybeCompactMessages compacts or checkpoints r.messages when requested by the
// compact tool or when completed loop steps reach nextAutoCompactStep.
// Returns false only if ctx was cancelled.
func (r *turnRunner) maybeCompactMessages(ctx context.Context) bool {
	requested, compactInstructions := r.compactReq.take()
	if !requested && (r.nextAutoCompactStep <= 0 || r.step < r.nextAutoCompactStep) {
		return true
	}

	lastUserIdx := lastMessageIndex(r.messages, func(msg models.Message) bool {
		_, ok := msg.(*models.UserPrompt)
		return ok
	})

	var (
		action  string
		summary *models.Summary
		err     error
	)
	if requested {
		action = "compact"
		prompt := promptCompact
		if compactInstructions != "" {
			prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + compactInstructions
		}
		summary, err = r.summarizeMessagesWithPrompt(ctx, prompt, "compacting", "Compacting conversation messages...")
	} else {
		action = "summarize"
		if lastUserIdx == -1 {
			err = errors.New("no user prompt found in messages")
		} else {
			summary, err = r.summarizeMessagesWithPrompt(ctx,
				promptAfterLastUserPrompt,
				"summarizing",
				"Summarizing messages after last user prompt to reduce context length...")
		}
	}

	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		r.warnf(ctx, "failed to %s messages: %v", action, err)
		if r.nextAutoCompactStep > 0 && r.step >= r.nextAutoCompactStep-1 {
			// Back off auto-compaction by another full step window rather than
			// retrying a failing summarization call on every subsequent step.
			r.nextAutoCompactStep = r.step + r.agent.MaxStepsAfterUserPrompt
		}
		return true
	}

	if !requested {
		r.messages = append(slices.Clip(r.messages[:lastUserIdx+1]), summary)
	} else if lastUserIdx != -1 {
		r.messages = []models.Message{r.messages[lastUserIdx], summary}
	} else {
		r.messages = []models.Message{summary}
	}
	r.recorded = slices.Clone(r.messages)
	r.step = 0
	r.nextAutoCompactStep = r.agent.MaxStepsAfterUserPrompt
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

func (r *turnRunner) summarizeMessagesWithPrompt(
	ctx context.Context,
	summaryPrompt, verb, startLog string,
) (summary *models.Summary, retErr error) {
	if !r.emit(ctx, &models.Log{Text: startLog, Kind: models.LogSummaryStart}) {
		return nil, ctx.Err()
	}
	defer func() {
		status := "Finished"
		if retErr != nil {
			if ctx.Err() != nil {
				status = "Cancelled"
			} else {
				status = "Failed"
			}
		}
		r.emitBestEffort(ctx, &models.Log{Text: fmt.Sprintf("%s %s messages.", status, verb), Kind: models.LogSummaryEnd})
	}()
	if !r.emit(ctx, &models.Spin{}) {
		return nil, ctx.Err()
	}

	// Pass the active instructions and tools alongside the cloned history so
	// provider prompt caches remain warm instead of re-prefilling from scratch.
	request := append(slices.Clip(r.messages), &models.UserPrompt{Text: summaryPrompt})
	sumCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		sb     strings.Builder
		sumErr error
	)
	for e := range r.agent.Model.GenerateStream(sumCtx, r.agent.Instructions, r.agent.Tools, request) {
		if sumErr != nil || ctx.Err() != nil {
			continue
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
			cancel()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sumErr != nil {
		return nil, sumErr
	}
	if strings.TrimSpace(sb.String()) == "" {
		return nil, errors.New("summarization produced empty output")
	}
	return &models.Summary{Text: sb.String()}, nil
}
