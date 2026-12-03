package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/tool"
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

// maybeCompactMessages compacts or checkpoints messages when requested by the
// compact tool or when completed loop steps reach MaxStepsAfterUserPrompt.
// It returns compacted=true if messages were replaced, and ok=false only if
// ctx was cancelled.
func maybeCompactMessages(
	ctx context.Context,
	st *state.State,
	model llm.Model,
	tools []*tool.Tool,
	instructions []string,
	compactReq *compactRequest,
	messages []models.Message,
	completedSteps int,
	events chan<- models.Event,
) ([]models.Message, bool, bool) {
	var (
		next   []models.Message
		err    error
		action string
	)
	if requested, compactInstructions := compactReq.take(); requested {
		action = "compact"
		next, err = compactMessages(ctx, model, tools, instructions, messages, compactInstructions, events)
	} else if maxSteps := st.Settings.MaxStepsAfterUserPrompt; maxSteps > 0 && completedSteps >= maxSteps {
		action = "summarize"
		next, err = summarizeMessagesAfterUserPrompt(ctx, model, tools, instructions, messages, events)
	} else {
		return messages, false, true
	}

	if err != nil {
		if ctx.Err() != nil {
			return messages, false, false
		}
		log.Warnf("failed to %s messages: %v", action, err)
		st.Printer.Print(printer.ColorRed, fmt.Sprintf("failed to %s messages: %v\n", action, err), printer.Reset)
		return messages, false, true
	}

	events <- &models.Spin{}
	return next, true, true
}

func summarizeMessagesAfterUserPrompt(
	ctx context.Context,
	model llm.Model,
	tools []*tool.Tool,
	instructions []string,
	allMessages []models.Message,
	listener chan<- models.Event,
) ([]models.Message, error) {
	idx := lastUserPromptIndex(allMessages)
	if idx == -1 {
		return nil, fmt.Errorf("no user prompt found in messages")
	}
	summary, err := summarizeMessagesWithPrompt(ctx, model, tools, instructions, allMessages,
		consts.SummarizerAfterLastUserPrompt,
		"Summarizing messages after last user prompt to reduce context length...",
		"Finished summarizing messages.",
		listener)
	if err != nil {
		return nil, err
	}
	// Build a fresh slice rather than appending onto a subslice of allMessages.
	return append(slices.Clone(allMessages[:idx+1]), summary), nil
}

func compactMessages(
	ctx context.Context,
	model llm.Model,
	tools []*tool.Tool,
	systemInstructions []string,
	allMessages []models.Message,
	compactInstructions string,
	listener chan<- models.Event,
) ([]models.Message, error) {
	prompt := consts.SummarizerCompact
	if compactInstructions != "" {
		prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + compactInstructions
	}
	summary, err := summarizeMessagesWithPrompt(ctx, model, tools, systemInstructions, allMessages,
		prompt,
		"Compacting conversation messages...",
		"Finished compacting messages.",
		listener)
	if err != nil {
		return nil, err
	}
	// Preserve the latest user prompt (if present) followed by the compacted summary.
	if idx := lastUserPromptIndex(allMessages); idx != -1 {
		return []models.Message{allMessages[idx], summary}, nil
	}
	return []models.Message{summary}, nil
}

func trimMessagesToUserTurn(messages []models.Message, maxMessages int) []models.Message {
	if maxMessages <= 0 {
		return nil
	}
	if len(messages) > maxMessages {
		messages = messages[len(messages)-maxMessages:]
	}
	return dropLeadingNonUserMessages(messages)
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

func summarizeMessagesWithPrompt(
	ctx context.Context,
	model llm.Model,
	tools []*tool.Tool,
	instructions []string,
	messages []models.Message,
	summaryPrompt, startLog, endLog string,
	listener chan<- models.Event,
) (summary *models.Summary, retErr error) {
	listener <- &models.Log{Text: startLog, Kind: models.LogSummaryStart}
	listener <- &models.Spin{}
	defer func() {
		endText := endLog
		if retErr != nil {
			if ctx.Err() != nil {
				endText = "Cancelled summarizing messages."
			} else {
				endText = "Failed summarizing messages."
			}
		}
		listener <- &models.Log{Text: endText, Kind: models.LogSummaryEnd}
	}()

	// Pass the active instructions and tools alongside the cloned history so
	// provider prompt caches remain warm instead of re-prefilling from scratch.
	request := append(slices.Clone(messages), &models.UserPrompt{Text: summaryPrompt})
	sumCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		sb     strings.Builder
		sumErr error
	)
	for e := range model.GenerateStream(sumCtx, instructions, tools, request) {
		if sumErr != nil {
			continue
		}
		switch ev := e.(type) {
		case *models.OutputText:
			listener <- ev
			sb.WriteString(ev.Text)
		case *models.TokenUsage, *models.OutputReasoning:
			listener <- ev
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
		return nil, fmt.Errorf("summarization produced empty output")
	}
	return &models.Summary{Text: sb.String()}, nil
}
