// Package anthropic implements llm.Model using the Anthropic Messages API.
package anthropic

import (
	"context"
	"fmt"
	"math"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

const defaultMaxTokens = int64(128 * 1024) // 128k tokens, per https://platform.claude.com/docs/en/models/overview

// Client implements llm.Model backed by the Anthropic Messages streaming API.
type Client struct {
	client anthropic.Client
	model  string
}

// New creates a new Anthropic Client from s.
func New(s *setting.Settings) *Client {
	var opts []option.RequestOption
	if s.AnthropicBaseUrl != "" {
		opts = append(opts, option.WithBaseURL(s.AnthropicBaseUrl))
	}
	return &Client{
		client: anthropic.NewClient(opts...),
		model:  s.AnthropicModel,
	}
}

// GenerateStream streams a Messages API response as models.Event values.
func (c *Client) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	stream := c.client.Messages.NewStreaming(ctx, anthropic.MessageNewParams{
		System:   toSystemPrompt(instructions),
		Messages: toAnthropicMessages(messages),
		Model:    c.model,
		Tools:    toAnthropicTools(tools),

		MaxTokens: defaultMaxTokens,
		Thinking: anthropic.ThinkingConfigParamUnion{
			OfEnabled: &anthropic.ThinkingConfigEnabledParam{
				BudgetTokens: int64(math.MaxInt32),
			},
		},
	})

	events := make(chan models.Event, provider.StreamBufferSize)
	go func() {
		defer close(events)
		defer stream.Close()

		for stream.Next() {
			anEvent := stream.Current()
			if anEvent.ContentBlock.Type == "tool_use" {
				if !provider.Emit(ctx, events, &models.OutputFnCall{
					CallId: anEvent.ContentBlock.ID,
					Name:   anEvent.ContentBlock.Name,
				}) {
					return
				}
				continue
			}

			delta := anEvent.Delta
			if delta.StopReason == anthropic.StopReasonEndTurn {
				if !provider.Emit(ctx, events, &models.TokenUsage{
					InputTokens:           int(anEvent.Usage.InputTokens),
					InputTokensCached:     int(anEvent.Usage.CacheReadInputTokens),
					OutputTokens:          int(anEvent.Usage.OutputTokens),
					OutputTokensReasoning: int(anEvent.Usage.OutputTokensDetails.ThinkingTokens),
				}) {
					return
				}
			}

			var out models.Event
			switch delta.Type {
			case "thinking_delta":
				out = &models.OutputReasoning{Reasoning: delta.Thinking}
			case "text_delta":
				out = &models.OutputText{Text: delta.Text}
			case "input_json_delta":
				out = &models.OutputFnArgs{Args: delta.PartialJSON}
			}
			if out != nil && !provider.Emit(ctx, events, out) {
				return
			}
		}

		if err := stream.Err(); err != nil {
			provider.Emit(ctx, events, &models.OutputErr{Err: fmt.Sprintf("stream error: %v", err)})
		}
	}()

	return events
}

func toAnthropicMessages(messages []models.Message) []anthropic.MessageParam {
	res := make([]anthropic.MessageParam, 0, len(messages))
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.ContextId:
			panic("ContextId must be expanded before calling Anthropic API")
		case *models.Summary:
			res = append(res, textMessage(anthropic.MessageParamRoleUser, m.Text))
		case *models.UserPrompt:
			res = append(res, textMessage(anthropic.MessageParamRoleUser, m.Text))
		case *models.SystemReminder:
			res = append(res, textMessage(anthropic.MessageParamRoleUser, m.Text))
		case *models.AgentReasoning:
			// Omitted: plain reasoning text lacks Anthropic thinking signatures.
		case *models.AgentResponse:
			res = append(res, textMessage(anthropic.MessageParamRoleAssistant, m.Text))
		case *models.OutputErr:
			res = append(res, textMessage(anthropic.MessageParamRoleAssistant, m.Err))
		case *models.ToolCalls:
			for _, tc := range m.Items {
				res = append(res, toolCallMessageParam(tc)...)
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
	return res
}

func toolCallMessageParam(tc *models.ToolCall) []anthropic.MessageParam {
	return []anthropic.MessageParam{
		{
			Content: []anthropic.ContentBlockParamUnion{{
				OfToolUse: &anthropic.ToolUseBlockParam{
					ID:     tc.CallId,
					Input:  tc.Args,
					Name:   tc.Name,
					Caller: anthropic.ToolUseBlockParamCallerUnion{OfDirect: &anthropic.DirectCallerParam{}},
				},
			}},
			Role: anthropic.MessageParamRoleAssistant,
		},
		{
			Content: []anthropic.ContentBlockParamUnion{{
				OfToolResult: &anthropic.ToolResultBlockParam{
					ToolUseID: tc.CallId,
					Content: []anthropic.ToolResultBlockParamContentUnion{
						{OfText: &anthropic.TextBlockParam{Text: tc.Result}},
					},
				},
			}},
			Role: anthropic.MessageParamRoleAssistant,
		},
	}
}

func textMessage(role anthropic.MessageParamRole, text string) anthropic.MessageParam {
	return anthropic.MessageParam{
		Content: []anthropic.ContentBlockParamUnion{{OfText: &anthropic.TextBlockParam{Text: text}}},
		Role:    role,
	}
}

func toAnthropicTools(tools []*tool.Tool) []anthropic.ToolUnionParam {
	toolParams := make([]anthropic.ToolUnionParam, len(tools))
	for i, t := range tools {
		var inputSchema anthropic.ToolInputSchemaParam
		if err := inputSchema.UnmarshalJSON(t.InputSchema); err != nil {
			panic(fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err))
		}
		desc := param.Null[string]()
		if t.Description != nil {
			desc = param.NewOpt(*t.Description)
		}
		toolParams[i] = anthropic.ToolUnionParam{
			OfTool: &anthropic.ToolParam{
				InputSchema: inputSchema,
				Name:        t.Name,
				Description: desc,
			},
		}
	}
	return toolParams
}

func toSystemPrompt(instructions []string) []anthropic.TextBlockParam {
	blocks := make([]anthropic.TextBlockParam, len(instructions))
	for i, instruction := range instructions {
		blocks[i] = anthropic.TextBlockParam{Text: instruction}
	}
	return blocks
}
