package app

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

//go:embed prompts/before_user_prompt.md
var promptBeforeLastUserPrompt string

//go:embed prompts/after_user_prompt.md
var promptAfterLastUserPrompt string

//go:embed prompts/compact.md
var promptCompact string

const compactToolName = "compact"

// compactTool returns the built-in conversation compaction tool, which
// schedules on-demand history summarization for the active Agent.Run loop.
func compactTool() *tool.Tool {
	type input struct {
		Instructions string `json:"instructions,omitempty" jsonschema:"Optional guidance on what to prioritize or preserve when compacting the conversation history."`
	}
	type output struct {
		Compacted bool   `json:"compacted"`
		Message   string `json:"message"`
	}
	return tool.NewJSONTool(
		compactToolName,
		`Compact the conversation history into a summary to reduce context size. Use this when the context becomes long or noisy (e.g., after finishing a subtask or accumulating large tool outputs), or when the user asks to compact the conversation.`,
		func(ctx context.Context, in *input) (*output, error) {
			r := turnFromContext(ctx)
			if r == nil {
				return nil, errors.New("no active conversation to compact")
			}
			r.requestCompaction(in.Instructions)
			return &output{
				Compacted: true,
				Message:   "Conversation compaction scheduled; history will be compacted before the next step.",
			}, nil
		},
	)
}

// maybeSummarizeBeforeUserPrompt summarizes prior conversation history when it
// exceeds MaxMessagesBeforeUserPrompt, falling back to a tail trim on non-cancel
// errors. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(ctx context.Context) bool {
	maxMsgs := r.agent.MaxMessagesBeforeUserPrompt
	if maxMsgs <= 0 || len(r.messages) <= maxMsgs {
		return true
	}

	var summary *models.Summary
	canCache := r.agent.Store != nil && r.sourceCtxId != ""
	if canCache {
		if cached, err := r.agent.Store.LoadContextSummary(r.sourceCtxId); err != nil {
			r.warnf(ctx, "failed to load cached summary for context %s: %v", r.sourceCtxId, err)
		} else if strings.TrimSpace(cached) != "" {
			if !r.emit(ctx, &models.Log{Text: "Reusing cached summary for earlier messages."}) {
				return false
			}
			summary = &models.Summary{Text: cached}
		}
	}
	if summary == nil {
		var ok bool
		summary, ok = r.summarize(ctx,
			promptBeforeLastUserPrompt,
			"Summarizing messages before last user prompt to reduce context length...",
			false)
		if !ok {
			return false
		}
		if summary != nil && canCache {
			if err := r.agent.Store.SaveContextSummary(r.sourceCtxId, summary.Text); err != nil {
				r.warnf(ctx, "failed to save cached summary for context %s: %v", r.sourceCtxId, err)
			}
		}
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
	requested, notes := r.compactRequested, r.compactNotes
	r.compactRequested = false
	r.compactNotes = nil
	maxSteps := r.agent.MaxStepsAfterUserPrompt
	if !requested && (maxSteps <= 0 || r.step < maxSteps) {
		return true
	}

	prompt := promptAfterLastUserPrompt
	startLog := "Summarizing messages after last user prompt to reduce context length..."
	if requested {
		prompt = promptCompact
		startLog = "Compacting conversation messages..."
		if len(notes) > 0 {
			prompt += "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + strings.Join(notes, "\n")
		}
	}

	summary, ok := r.summarize(ctx, prompt, startLog, requested)
	if !ok {
		return false
	}
	if summary == nil {
		if maxSteps > 0 && r.step >= maxSteps-1 {
			// Back off auto-compaction by another full step window rather than
			// retrying a failing summarization call on every subsequent step.
			r.step = 0
		}
		return r.emit(ctx, &models.Spin{})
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

func (r *turnRunner) summarize(ctx context.Context, summaryPrompt, startLog string, compact bool) (*models.Summary, bool) {
	if !r.emit(ctx, &models.Log{Text: startLog}) {
		return nil, false
	}
	action, verb := "summarize", "summarizing"
	if compact {
		action, verb = "compact", "compacting"
	}

	var (
		sb     strings.Builder
		sumErr error
	)
	if r.emit(ctx, &models.Spin{}) {
		// Pass the active instructions and tools alongside the cloned history so
		// providers can reuse any existing cached prefix on reads, while explicitly
		// disabling cache writes for the throwaway summarization suffix.
		request := append(slices.Clip(r.messages), &models.UserPrompt{Text: summaryPrompt})
		r.agent.Model.GenerateStream(ctx, r.agent.Instructions, r.agent.Tools, request, llm.GenerateOptions{DisableCacheWrites: true}, func(e models.Event) {
			if sumErr != nil || ctx.Err() != nil {
				return
			}
			switch ev := e.(type) {
			case *models.OutputText:
				if r.emit(ctx, &models.Summary{Text: ev.Text}) {
					sb.WriteString(ev.Text)
				}
			case *models.TokenUsage, *models.OutputReasoning:
				r.emit(ctx, ev)
			case *models.OutputErr:
				sumErr = fmt.Errorf("error from summarization: %s", ev.Err)
			}
		})
	}

	endLog := func(status string) {
		r.onEvent(&models.Log{Text: fmt.Sprintf("%s %s messages.", status, verb)})
	}
	if ctx.Err() != nil {
		endLog("Cancelled")
		return nil, false
	}
	if sumErr == nil && strings.TrimSpace(sb.String()) == "" {
		sumErr = errors.New("summarization produced empty output")
	}
	if sumErr != nil {
		endLog("Failed")
		r.warnf(ctx, "failed to %s messages: %v", action, sumErr)
		return nil, true
	}
	endLog("Finished")
	return &models.Summary{Text: sb.String()}, true
}
