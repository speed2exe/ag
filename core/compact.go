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

type compactRequestKey struct{}

type compactRequest struct {
	mu           sync.Mutex
	requested    bool
	instructions string
}

type compactOutcome int

const (
	compactNotNeeded compactOutcome = iota
	compactSucceeded
	compactAutoFailed
)

// RequestCompact schedules conversation compaction for the active Agent.Run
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
// errors. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(ctx context.Context) bool {
	maxMsgs := r.agent.MaxMessagesBeforeUserPrompt
	if maxMsgs <= 0 || len(r.messages) <= maxMsgs {
		return true
	}

	summary, err := r.summarizeMessagesWithPrompt(ctx, r.messages,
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
			if idx := lastUserOrSummaryIndex(r.messages); idx != -1 {
				trimmed = make([]models.Message, 0, 1+len(tail))
				trimmed = append(trimmed, r.messages[idx])
				trimmed = append(trimmed, tail...)
			}
		}
		r.messages = slices.Clone(trimmed)
		r.recorded = slices.Clone(trimmed)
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
// compact tool or when completed loop steps reach autoCompactStep.
// It returns ok=false only if ctx was cancelled.
func (r *turnRunner) maybeCompactMessages(ctx context.Context, completedSteps, autoCompactStep int) (compactOutcome, bool) {
	var (
		next   []models.Message
		err    error
		action string
	)
	if requested, compactInstructions := r.compactReq.take(); requested {
		action = "compact"
		next, err = r.compactMessages(ctx, r.messages, compactInstructions)
	} else if autoCompactStep > 0 && completedSteps >= autoCompactStep {
		action = "summarize"
		next, err = r.summarizeMessagesAfterUserPrompt(ctx, r.messages)
	} else {
		return compactNotNeeded, true
	}

	if err != nil {
		if ctx.Err() != nil {
			return compactNotNeeded, false
		}
		r.warnf(ctx, "failed to %s messages: %v", action, err)
		if autoCompactStep > 0 && completedSteps >= autoCompactStep-1 {
			return compactAutoFailed, true
		}
		return compactNotNeeded, true
	}

	r.messages = next
	if !r.emit(ctx, &models.Spin{}) {
		return compactNotNeeded, false
	}
	return compactSucceeded, true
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
		promptAfterLastUserPrompt,
		"summarizing",
		"Summarizing messages after last user prompt to reduce context length...")
	if err != nil {
		return nil, err
	}
	return append(slices.Clip(allMessages[:idx+1]), summary), nil
}

func (r *turnRunner) compactMessages(
	ctx context.Context,
	allMessages []models.Message,
	compactInstructions string,
) ([]models.Message, error) {
	prompt := promptCompact
	if compactInstructions != "" {
		prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + compactInstructions
	}
	summary, err := r.summarizeMessagesWithPrompt(ctx, allMessages,
		prompt,
		"compacting",
		"Compacting conversation messages...")
	if err != nil {
		return nil, err
	}
	// Preserve the latest user prompt (if present) followed by the compacted summary.
	if idx := lastUserPromptIndex(allMessages); idx != -1 {
		return []models.Message{allMessages[idx], summary}, nil
	}
	return []models.Message{summary}, nil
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

func lastUserPromptIndex(messages []models.Message) int {
	for i, msg := range slices.Backward(messages) {
		if _, ok := msg.(*models.UserPrompt); ok {
			return i
		}
	}
	return -1
}

func lastUserOrSummaryIndex(messages []models.Message) int {
	for i, msg := range slices.Backward(messages) {
		if isUserTurn(msg) {
			return i
		}
	}
	return -1
}

func (r *turnRunner) summarizeMessagesWithPrompt(
	ctx context.Context,
	messages []models.Message,
	summaryPrompt, verb, startLog string,
) (summary *models.Summary, retErr error) {
	if !r.emit(ctx, &models.Log{Text: startLog, Kind: models.LogSummaryStart}) {
		return nil, ctx.Err()
	}
	defer func() {
		endText := fmt.Sprintf("Finished %s messages.", verb)
		if retErr != nil {
			if ctx.Err() != nil {
				endText = fmt.Sprintf("Cancelled %s messages.", verb)
			} else {
				endText = fmt.Sprintf("Failed %s messages.", verb)
			}
		}
		r.emitBestEffort(ctx, &models.Log{Text: endText, Kind: models.LogSummaryEnd})
	}()
	if !r.emit(ctx, &models.Spin{}) {
		return nil, ctx.Err()
	}

	// Pass the active instructions and tools alongside the cloned history so
	// provider prompt caches remain warm instead of re-prefilling from scratch.
	request := append(slices.Clip(messages), &models.UserPrompt{Text: summaryPrompt})
	sumCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		sb     strings.Builder
		sumErr error
	)
	for e := range r.agent.Model.GenerateStream(sumCtx, r.agent.Instructions, r.agent.Tools, request) {
		if sumErr != nil {
			continue
		}
		switch ev := e.(type) {
		case *models.OutputText:
			if !r.emit(ctx, ev) {
				sumErr = ctx.Err()
				cancel()
				continue
			}
			sb.WriteString(ev.Text)
		case *models.TokenUsage, *models.OutputReasoning:
			if !r.emit(ctx, ev) {
				sumErr = ctx.Err()
				cancel()
			}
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
