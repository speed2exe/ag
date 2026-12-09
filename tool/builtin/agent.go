// Package builtin provides the built-in tools registered with the agent
// runtime: bash, agent (isolated subagent), lua (C Lua via CGo), and compact.
package builtin

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// SubagentRunner executes an isolated subagent turn scoped to the requested
// tool names and skill paths, optionally continuing from contextId, invoking
// onEvent for each streaming event and returning the persisted context ID.
type SubagentRunner func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string, onEvent func(models.Event)) (string, error)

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

			var (
				obsEvent       func(models.Event)
				onDone         func(string)
				persistedCtxId string
				tokens         models.TokenUsage
				textBuf        strings.Builder
				lastText       string
				lastErr        *models.OutputErr
				inSummary      bool
			)
			if observe != nil {
				obsEvent, onDone = observe()
				defer func() {
					if onDone != nil {
						onDone(persistedCtxId)
					}
				}()
			}

			ctxID, err := run(ctx, strings.TrimSpace(input.ContextId), input.ToolNames, input.SkillPaths, input.Prompts, func(event models.Event) {
				if obsEvent != nil {
					obsEvent(event)
				}
				switch e := event.(type) {
				case *models.Log:
					if e.Kind == models.LogSummaryStart || e.Kind == models.LogSummaryEnd {
						inSummary = e.Kind == models.LogSummaryStart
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
					for _, tc := range e.Items {
						if tc.Name != models.AgentToolName {
							continue
						}
						var subOut models.AgentOutput
						if err := json.Unmarshal([]byte(tc.Result), &subOut); err == nil {
							tokens.Add(subOut.Tokens)
						}
					}
				case *models.OutputErr:
					lastErr = e
				}
			})
			persistedCtxId = ctxID
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out := &models.AgentOutput{
				ContextId: persistedCtxId,
				Tokens:    tokens,
			}
			if lastErr != nil {
				out.Error = fmt.Sprintf("error generating response: %s", lastErr.Err)
			} else {
				out.LastResponseText = cmp.Or(textBuf.String(), lastText)
			}
			return out, nil
		},
	)
}
