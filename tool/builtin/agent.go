// Package builtin provides the built-in tools registered with the agent
// runtime: bash, agent (isolated subagent), lua (C Lua via CGo), and compact.
package builtin

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// SubagentTurn represents an active subagent invocation. Events streams the
// turn's events until completion, after which ContextId (when non-nil) returns
// the persisted context ID (or "" if the context was not persisted).
type SubagentTurn struct {
	Events    <-chan models.Event
	ContextId func() string
}

// SubagentRunner launches an isolated subagent turn scoped to the requested
// tool names and skill paths, optionally continuing from contextId.
type SubagentRunner func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string) (*SubagentTurn, error)

// TurnObserver optionally observes a subagent turn's streaming events
// (for example, to render indented terminal output in CLI mode).
type TurnObserver func() (onEvent func(models.Event), onDone func(ctxID string))

// Agent returns the built-in subagent delegation tool.
func Agent(run SubagentRunner, observe TurnObserver) *tool.Tool {
	return tool.NewJSONTool(
		models.AgentToolName,
		"Delegate task to a subagent that DOES NOT have context of the parent agent, and can only use the tools and skills provided. Optionally pass context_id to continue an existing conversation (for example, from a previous agent call).",
		func(ctx context.Context, input *models.AgentInput) (*models.AgentOutput, error) {
			if run == nil {
				return nil, errors.New("subagent runner is not configured")
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			turn, err := run(ctx, strings.TrimSpace(input.ContextId), input.ToolNames, input.SkillPaths, input.Prompts)
			if err != nil {
				return nil, err
			}
			if turn == nil || turn.Events == nil {
				return nil, errors.New("subagent runner returned nil event stream")
			}
			return collectSubagentOutput(ctx, turn, observe)
		},
	)
}

func drainTurnEvents(events <-chan models.Event) {
	for range events {
	}
}

func collectSubagentOutput(ctx context.Context, turn *SubagentTurn, observe TurnObserver) (*models.AgentOutput, error) {
	defer drainTurnEvents(turn.Events)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		onEvent        func(models.Event)
		onDone         func(string)
		persistedCtxId string
	)
	if observe != nil {
		onEvent, onDone = observe()
	}
	if onDone != nil {
		defer func() { onDone(persistedCtxId) }()
	}

	var (
		tokens    models.TokenUsage
		textBuf   strings.Builder
		lastText  string
		lastErr   *models.OutputErr
		inSummary bool
	)
	for event := range turn.Events {
		if onEvent != nil {
			onEvent(event)
		}
		switch e := event.(type) {
		case *models.Log:
			switch e.Kind {
			case models.LogSummaryStart:
				inSummary = true
			case models.LogSummaryEnd:
				inSummary = false
			}
		case *models.OutputText:
			if !inSummary {
				textBuf.WriteString(e.Text)
			}
		case *models.TokenUsage:
			tokens.Add(*e)
		case *models.ToolCalls:
			inSummary = false
			if textBuf.Len() > 0 {
				lastText = textBuf.String()
				textBuf.Reset()
			}
			lastErr = nil
			addNestedSubagentTokens(&tokens, e.Items)
		case *models.OutputErr:
			lastErr = e
		}
	}
	if turn.ContextId != nil {
		persistedCtxId = turn.ContextId()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if textBuf.Len() > 0 {
		lastText = textBuf.String()
	}

	out := &models.AgentOutput{
		ContextId:                  persistedCtxId,
		TotalInputTokens:           tokens.InputTokens,
		TotalInputTokensCached:     tokens.InputTokensCached,
		TotalOutputTokens:          tokens.OutputTokens,
		TotalOutputTokensReasoning: tokens.OutputTokensReasoning,
	}
	if lastErr != nil {
		out.Error = new(fmt.Sprintf("error generating response: %s", lastErr.Err))
	} else {
		out.LastResponseText = lastText
	}
	return out, nil
}

func addNestedSubagentTokens(dst *models.TokenUsage, items []*models.ToolCall) {
	for _, tc := range items {
		if tc.Name != models.AgentToolName {
			continue
		}
		var subOut models.AgentOutput
		if err := json.Unmarshal([]byte(tc.Result), &subOut); err == nil {
			dst.Add(models.TokenUsage{
				InputTokens:           subOut.TotalInputTokens,
				InputTokensCached:     subOut.TotalInputTokensCached,
				OutputTokens:          subOut.TotalOutputTokens,
				OutputTokensReasoning: subOut.TotalOutputTokensReasoning,
			})
		}
	}
}
