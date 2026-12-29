package app

import (
	"context"
	_ "embed"
	"encoding/json/v2"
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

const (
	compactToolName = "compact"

	// charsPerToken is the rough ratio used to estimate tokens from text.
	charsPerToken = 4

	// minCompactTokens is the history size below which the compact tool declines
	// to run, since the summary would save little and cost detail.
	minCompactTokens = 10_000

	// maxRecentTokens caps the most recent steps kept verbatim by compaction.
	maxRecentTokens = 16_000
)

// compactOutput is the compact tool result. The tool itself can only report
// "scheduled" or "skipped"; the runner replaces "scheduled" with the outcome.
type compactOutput struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// compactTool returns the built-in conversation compaction tool, which
// schedules on-demand history summarization for the active Agent.Run loop.
func compactTool() *tool.Tool {
	type input struct {
		Instructions string `json:"instructions,omitempty" jsonschema:"Optional guidance on what to prioritize or preserve when compacting the conversation history."`
	}
	return tool.NewJSONTool(
		compactToolName,
		`Replace the conversation history with a summary to reduce context size, keeping only the latest request and the last few steps verbatim. Call it on its own, not alongside other tools. Use it when the context is large and you have just finished a self-contained part of the work, or when the user asks to compact the conversation. Avoid it in the middle of an edit or debugging, since detail is lost.`,
		func(ctx context.Context, in *input) (*compactOutput, error) {
			r := turnFromContext(ctx)
			if r == nil {
				return nil, errors.New("no active conversation to compact")
			}
			if tokens := estimateTokens(r.messages); tokens < minCompactTokens {
				return &compactOutput{
					Status:  "skipped",
					Message: fmt.Sprintf("Nothing was compacted: the history is only about %d tokens, too small to be worth it. Continue without compacting.", tokens),
				}, nil
			}
			r.requestCompaction(in.Instructions)
			return &compactOutput{
				Status:  "scheduled",
				Message: "Compaction will run before the next step.",
			}, nil
		},
	)
}

// estimateTokens roughly sizes messages from their text length.
func estimateTokens(messages []models.Message) int {
	chars := 0
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.UserPrompt:
			chars += len(m.Text)
		case *models.AgentResponse:
			chars += len(m.Text)
		case *models.Summary:
			chars += len(m.Text)
		case *models.OutputErr:
			chars += len(m.Err)
		case *models.ToolCalls:
			for _, tc := range m.Items {
				if tc != nil {
					chars += len(tc.Name) + len(tc.Args) + len(tc.Result)
				}
			}
		}
	}
	return chars / charsPerToken
}

// recordContextTokens updates contextTokens after a model step, before its
// tools run. It falls back to an estimate, which misses instructions and tool
// schemas, when the provider reports no usage.
func (r *turnRunner) recordContextTokens(usage models.TokenUsage, calls []*models.ToolCall) {
	if usage.InputTokens > 0 {
		r.contextTokens = usage.InputTokens + usage.OutputTokens
	} else {
		r.contextTokens = estimateTokens(r.messages) + estimateTokens([]models.Message{&models.ToolCalls{Items: calls}})
	}
	if r.compactBase < 0 {
		r.compactBase = r.contextTokens
	}
}

// overLimit reports whether the context has reached limit. After a compaction
// attempt it must also have grown noticeably, so that a failed attempt or a
// context that stays large is not retried on every step.
func (r *turnRunner) overLimit(limit int) bool {
	return limit > 0 && r.compactBase >= 0 && r.contextTokens >= max(limit, r.compactBase+limit/8)
}

// compactReminder invites the model to compact at a moment of its choosing once
// the context reaches CompactReminderTokens. It returns "" below that size.
func (r *turnRunner) compactReminder() string {
	if !r.overLimit(r.agent.CompactReminderTokens) || findTool(r.agent.Tools, compactToolName) == nil {
		return ""
	}
	return fmt.Sprintf("<system-reminder>Context: %dk tokens, past the point where compacting pays off. You choose when. "+
		"If you have just finished a self-contained part of the work (for example tests pass and it is committed) and the next part does not need the raw output above, "+
		"call `%s` now, on its own, before starting the next part. "+
		"If you are in the middle of an edit or debugging, keep going and compact at the next such point.</system-reminder>",
		r.contextTokens/1000, compactToolName)
}

// maybeSummarizeBeforeUserPrompt summarizes prior conversation history when it
// exceeds MaxMessagesBeforeUserPrompt or MaxContextTokens, falling back to a
// tail trim on non-cancel errors. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeSummarizeBeforeUserPrompt(ctx context.Context) bool {
	maxMsgs := r.agent.MaxMessagesBeforeUserPrompt
	overMsgs := maxMsgs > 0 && len(r.messages) > maxMsgs
	maxTokens := r.agent.MaxContextTokens
	if !overMsgs && (maxTokens <= 0 || estimateTokens(r.messages) < maxTokens) {
		return true
	}

	summary, ok := r.sourceSummary(ctx)
	if !ok {
		return false
	}
	if summary == nil {
		// Few but large messages are left to maybeCompactMessages.
		if overMsgs {
			r.messages = trimToTail(r.messages, maxMsgs)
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

// sourceSummary returns a summary of the prior conversation, reusing the one
// cached for sourceCtxId if there is one. The summary is nil if summarization
// failed; ok is false only if ctx was cancelled.
func (r *turnRunner) sourceSummary(ctx context.Context) (summary *models.Summary, ok bool) {
	canCache := r.agent.Store != nil && r.sourceCtxId != ""
	if canCache {
		cached, err := r.agent.Store.LoadContextSummary(r.sourceCtxId)
		if err != nil {
			r.warnf(ctx, "failed to load cached summary for context %s: %v", r.sourceCtxId, err)
		} else if strings.TrimSpace(cached) != "" {
			return &models.Summary{Text: cached}, r.emit(ctx, &models.Log{Text: "Reusing cached summary for earlier messages."})
		}
	}

	summary, ok = r.summarize(ctx,
		promptBeforeLastUserPrompt,
		"Summarizing messages before last user prompt to reduce context length...",
		false)
	if summary != nil && canCache {
		if err := r.agent.Store.SaveContextSummary(r.sourceCtxId, summary.Text); err != nil {
			r.warnf(ctx, "failed to save cached summary for context %s: %v", r.sourceCtxId, err)
		}
	}
	return summary, ok
}

// trimToTail keeps the last n messages, aligned to a user turn so providers do
// not reject a leading tool/model turn. If the tail contains no user/summary
// turn (e.g. a long multi-step tool run), the most recent one is kept ahead of
// the tail rather than wiping the entire conversation history.
func trimToTail(messages []models.Message, n int) []models.Message {
	tail := messages[len(messages)-n:]
	if trimmed := dropLeadingNonUserMessages(tail); len(trimmed) > 0 {
		return slices.Clone(trimmed)
	}
	if idx := lastMessageIndex(messages, isUserTurn); idx != -1 {
		return slices.Concat(messages[idx:idx+1], tail)
	}
	return nil
}

// maybeCompactMessages compacts r.messages when requested by the compact tool,
// or when the context reaches MaxContextTokens or the completed loop steps reach
// MaxStepsAfterUserPrompt. The last user prompt and the most recent steps are
// kept verbatim. Returns false only if ctx was cancelled.
func (r *turnRunner) maybeCompactMessages(ctx context.Context) bool {
	requested, notes := r.compactRequested, r.compactNotes
	r.compactRequested = false
	r.compactNotes = nil
	maxSteps := r.agent.MaxStepsAfterUserPrompt
	overSteps := maxSteps > 0 && r.step >= maxSteps
	overTokens := r.step > 0 && r.overLimit(r.agent.MaxContextTokens)
	if !requested && !overSteps && !overTokens {
		return true
	}

	lastUserIdx := lastMessageIndex(r.messages, func(msg models.Message) bool {
		_, ok := msg.(*models.UserPrompt)
		return ok
	})
	// A forced checkpoint keeps earlier turns, unless they are so large that
	// keeping them would leave the context near its limit.
	full := requested || (r.agent.MaxContextTokens > 0 &&
		estimateTokens(r.messages[:max(lastUserIdx, 0)]) > r.agent.MaxContextTokens/4)

	prompt := promptAfterLastUserPrompt
	startLog := "Summarizing messages after last user prompt to reduce context length..."
	if full {
		prompt = compactPrompt(notes)
		startLog = "Compacting conversation messages..."
	}
	summary, ok := r.summarize(ctx, prompt, startLog, full)
	if !ok {
		return false
	}

	r.compactBase = -1
	if requested {
		r.setCompactResult(compactOutcome(summary != nil))
	}
	if summary != nil {
		r.messages = compactedHistory(r.messages, lastUserIdx, full, summary)
		r.step = 0
	} else if maxSteps > 0 && r.step >= maxSteps-1 {
		// Back off auto-compaction by another full step window rather than
		// retrying a failing summarization call on every subsequent step.
		r.step = 0
	}
	return r.emit(ctx, &models.Spin{})
}

// compactPrompt returns the full compaction prompt, with any guidance the
// agent passed to the compact tool.
func compactPrompt(notes []string) string {
	if len(notes) == 0 {
		return promptCompact
	}
	return promptCompact + "\n\n# CALLER COMPACTION INSTRUCTIONS\nThe agent requested special focus for this compaction (follow these unless they conflict with accuracy rules or would drop critical constraints/resumption state):\n" + strings.Join(notes, "\n")
}

func compactOutcome(compacted bool) compactOutput {
	if !compacted {
		return compactOutput{
			Status:  "failed",
			Message: "Compaction failed and the history is unchanged. Continue the task; do not retry right away.",
		}
	}
	return compactOutput{
		Status:  "compacted",
		Message: "Earlier history was replaced by the summary below. Continue the task from there.",
	}
}

// compactedHistory rebuilds messages around summary, keeping the user prompt at
// lastUserIdx (if >= 0), the most recent steps after it, and, unless full, the
// turns before it.
func compactedHistory(messages []models.Message, lastUserIdx int, full bool, summary *models.Summary) []models.Message {
	var kept, recent []models.Message
	if lastUserIdx >= 0 {
		kept = messages[:lastUserIdx+1]
		if full {
			kept = kept[lastUserIdx:]
		}
		recent = recentSteps(messages[lastUserIdx+1:])
	}
	// The summary goes after the recent steps, in the order things happened;
	// placed before them, models mistake the kept steps for repeated work.
	return slices.Concat(kept, recent, []models.Message{summary})
}

// setCompactResult replaces the result of the compact calls in the last message
// with the actual outcome. The calls are copied because observers may still
// hold the emitted ones.
func (r *turnRunner) setCompactResult(out compactOutput) {
	if len(r.messages) == 0 {
		return
	}
	last, ok := r.messages[len(r.messages)-1].(*models.ToolCalls)
	if !ok {
		return
	}
	result, err := json.Marshal(out)
	if err != nil {
		return
	}
	items := slices.Clone(last.Items)
	for i, tc := range items {
		if tc != nil && tc.Name == compactToolName {
			updated := *tc
			updated.Result = string(result)
			items[i] = &updated
		}
	}
	r.messages[len(r.messages)-1] = &models.ToolCalls{Items: items}
}

// recentSteps returns the longest run of whole trailing steps (response text
// plus its tool calls) that fits in a quarter of messages, up to
// maxRecentTokens. It never reaches back past a user turn.
func recentSteps(messages []models.Message) []models.Message {
	isToolCalls := func(msg models.Message) bool {
		_, ok := msg.(*models.ToolCalls)
		return ok
	}
	if len(messages) == 0 || !isToolCalls(messages[len(messages)-1]) {
		return nil
	}
	budget := min(estimateTokens(messages)/4, maxRecentTokens)
	start := len(messages)
	for i, msg := range slices.Backward(messages) {
		if isUserTurn(msg) || estimateTokens(messages[i:]) > budget {
			break
		}
		if i == 0 || isUserTurn(messages[i-1]) || isToolCalls(messages[i-1]) {
			start = i
		}
	}
	return messages[start:]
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
