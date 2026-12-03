package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/models"
)

type compactRequestKey struct{}

type compactRequest struct {
	mu           sync.Mutex
	requested    bool
	instructions string
}

// RequestCompact schedules conversation compaction for the active GenerateStream
// loop bound to ctx. It returns false if ctx is not associated with an active loop.
func RequestCompact(ctx context.Context, instructions string) bool {
	req, ok := ctx.Value(compactRequestKey{}).(*compactRequest)
	if !ok || req == nil {
		return false
	}
	req.mu.Lock()
	defer req.mu.Unlock()
	req.requested = true
	if trimmed := strings.TrimSpace(instructions); trimmed != "" {
		if req.instructions != "" {
			req.instructions += "\n"
		}
		req.instructions += trimmed
	}
	return true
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
// errors. Returns ok=false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(
	ctx context.Context,
	messages, recorded []models.Message,
) ([]models.Message, []models.Message, bool) {
	maxMsgs := r.st.Settings.MaxMessagesBeforeUserPrompt
	if maxMsgs <= 0 || len(messages) <= maxMsgs {
		return messages, recorded, true
	}

	summary, err := r.summarizeMessagesWithPrompt(ctx, messages,
		consts.SummarizerBeforeLastUserPrompt,
		"Summarizing messages before last user prompt to reduce context length...",
		"Finished summarizing messages.")
	if err != nil {
		if ctx.Err() != nil {
			return messages, recorded, false
		}
		warnAndPrint(r.st.Printer, "failed to summarize messages: %v", err)
		// Only take the last MaxMessagesBeforeUserPrompt messages as context,
		// aligned to a user turn so providers do not reject a leading tool/model turn.
		// Recorded history and model messages mutate separately, so clone each.
		trimmed := dropLeadingNonUserMessages(messages[len(messages)-maxMsgs:])
		return slices.Clone(trimmed), slices.Clone(trimmed), true
	}

	// Keep the last message after the summary for the model so a pending
	// assistant question is not lost, while recorded history starts from summary.
	return []models.Message{summary, messages[len(messages)-1]}, []models.Message{summary}, true
}

// maybeCompactMessages compacts or checkpoints messages when requested by the
// compact tool or when completed loop steps reach MaxStepsAfterUserPrompt.
// It returns compacted=true if messages were replaced, and ok=false only if
// ctx was cancelled.
func (r *turnRunner) maybeCompactMessages(
	ctx context.Context,
	messages []models.Message,
	completedSteps int,
) ([]models.Message, bool, bool) {
	var (
		next   []models.Message
		err    error
		action string
	)
	if requested, compactInstructions := r.compactReq.take(); requested {
		action = "compact"
		next, err = r.compactMessages(ctx, messages, compactInstructions)
	} else if maxSteps := r.st.Settings.MaxStepsAfterUserPrompt; maxSteps > 0 && completedSteps >= maxSteps {
		action = "summarize"
		next, err = r.summarizeMessagesAfterUserPrompt(ctx, messages)
	} else {
		return messages, false, true
	}

	if err != nil {
		if ctx.Err() != nil {
			return messages, false, false
		}
		warnAndPrint(r.st.Printer, "failed to %s messages: %v", action, err)
		return messages, false, true
	}

	r.events <- &models.Spin{}
	return next, true, true
}

func (r *turnRunner) summarizeMessagesAfterUserPrompt(
	ctx context.Context,
	allMessages []models.Message,
) ([]models.Message, error) {
	idx := lastUserPromptIndex(allMessages)
	if idx == -1 {
		return nil, errors.New("no user prompt found in messages")
	}
	summary, err := r.summarizeMessagesWithPrompt(ctx, allMessages,
		consts.SummarizerAfterLastUserPrompt,
		"Summarizing messages after last user prompt to reduce context length...",
		"Finished summarizing messages.")
	if err != nil {
		return nil, err
	}
	return appendMessage(allMessages[:idx+1], summary), nil
}

func (r *turnRunner) compactMessages(
	ctx context.Context,
	allMessages []models.Message,
	compactInstructions string,
) ([]models.Message, error) {
	prompt := consts.SummarizerCompact
	if compactInstructions != "" {
		prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + compactInstructions
	}
	summary, err := r.summarizeMessagesWithPrompt(ctx, allMessages,
		prompt,
		"Compacting conversation messages...",
		"Finished compacting messages.")
	if err != nil {
		return nil, err
	}
	// Preserve the latest user prompt (if present) followed by the compacted summary.
	if idx := lastUserPromptIndex(allMessages); idx != -1 {
		return []models.Message{allMessages[idx], summary}, nil
	}
	return []models.Message{summary}, nil
}

// dropLeadingNonUserMessages removes any leading messages before the first user
// turn (UserPrompt or Summary). Providers like Gemini and Anthropic reject
// conversation histories that start with a function call or model turn.
func dropLeadingNonUserMessages(messages []models.Message) []models.Message {
	for i, msg := range messages {
		switch msg.(type) {
		case *models.UserPrompt, *models.Summary:
			return messages[i:]
		}
	}
	return nil
}

func lastUserPromptIndex(messages []models.Message) int {
	for i, msg := range slices.Backward(messages) {
		if _, ok := msg.(*models.UserPrompt); ok {
			return i
		}
	}
	return -1
}

func (r *turnRunner) summarizeMessagesWithPrompt(
	ctx context.Context,
	messages []models.Message,
	summaryPrompt, startLog, endLog string,
) (summary *models.Summary, retErr error) {
	r.events <- &models.Log{Text: startLog, Kind: models.LogSummaryStart}
	r.events <- &models.Spin{}
	defer func() {
		endText := endLog
		if retErr != nil {
			if ctx.Err() != nil {
				endText = "Cancelled summarizing messages."
			} else {
				endText = "Failed summarizing messages."
			}
		}
		r.events <- &models.Log{Text: endText, Kind: models.LogSummaryEnd}
	}()

	// Pass the active instructions and tools alongside the cloned history so
	// provider prompt caches remain warm instead of re-prefilling from scratch.
	request := appendMessage(messages, &models.UserPrompt{Text: summaryPrompt})
	sumCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		sb     strings.Builder
		sumErr error
	)
	for e := range r.model.GenerateStream(sumCtx, r.instructions, r.tools, request) {
		if sumErr != nil {
			continue
		}
		switch ev := e.(type) {
		case *models.OutputText:
			r.events <- ev
			sb.WriteString(ev.Text)
		case *models.TokenUsage, *models.OutputReasoning:
			r.events <- ev
		case *models.OutputErr:
			sumErr = fmt.Errorf("error from summarization: %s", ev.Err)
			cancel()
		}
	}
	if sumErr != nil {
		return nil, sumErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(sb.String()) == "" {
		return nil, errors.New("summarization produced empty output")
	}
	return &models.Summary{Text: sb.String()}, nil
}
