// Package anthropic implements llm.Model using the Anthropic Messages API.
package anthropic

import (
	"context"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultMaxTokens            = int64(128 * 1024) // 128k tokens, per https://platform.claude.com/docs/en/models/overview
	defaultThinkingBudgetTokens = int64(64 * 1024)  // must be strictly less than defaultMaxTokens
)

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
	params := anthropic.MessageNewParams{
		System:    toSystemPrompt(instructions),
		Messages:  toAnthropicMessages(messages),
		Model:     c.model,
		Tools:     toAnthropicTools(tools),
		MaxTokens: defaultMaxTokens,
		Thinking: anthropic.ThinkingConfigParamUnion{
			OfEnabled: &anthropic.ThinkingConfigEnabledParam{
				BudgetTokens: defaultThinkingBudgetTokens,
			},
		},
	}

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		stream := c.client.Messages.NewStreaming(ctx, params)
		defer stream.Close()

		var usage models.TokenUsage
		for stream.Next() {
			anEvent := stream.Current()
			switch anEvent.Type {
			case "message_start":
				usage.InputTokens = int(anEvent.Message.Usage.InputTokens)
				usage.InputTokensCached = int(anEvent.Message.Usage.CacheReadInputTokens)
			case "content_block_start":
				if anEvent.ContentBlock.Type == "tool_use" {
					if !emit(&models.OutputFnCall{
						CallId: anEvent.ContentBlock.ID,
						Name:   anEvent.ContentBlock.Name,
					}) {
						return nil
					}
				}
			case "content_block_delta":
				delta := anEvent.Delta
				var out models.Event
				switch delta.Type {
				case "thinking_delta":
					out = &models.OutputReasoning{Reasoning: delta.Thinking}
				case "text_delta":
					out = &models.OutputText{Text: delta.Text}
				case "input_json_delta":
					out = &models.OutputFnArgs{Args: delta.PartialJSON}
				}
				if out != nil && !emit(out) {
					return nil
				}
			case "message_delta":
				if anEvent.Usage.InputTokens > 0 {
					usage.InputTokens = int(anEvent.Usage.InputTokens)
				}
				if anEvent.Usage.CacheReadInputTokens > 0 {
					usage.InputTokensCached = int(anEvent.Usage.CacheReadInputTokens)
				}
				usage.OutputTokens = int(anEvent.Usage.OutputTokens)
				usage.OutputTokensReasoning = int(anEvent.Usage.OutputTokensDetails.ThinkingTokens)
				if anEvent.Delta.StopReason != "" {
					u := usage
					if !emit(&u) {
						return nil
					}
				}
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		return nil
	})
}

func appendRoleBlocks(dst []anthropic.MessageParam, role anthropic.MessageParamRole, blocks ...anthropic.ContentBlockParamUnion) []anthropic.MessageParam {
	if len(blocks) == 0 {
		return dst
	}
	if n := len(dst); n > 0 && dst[n-1].Role == role {
		dst[n-1].Content = append(dst[n-1].Content, blocks...)
		return dst
	}
	return append(dst, anthropic.MessageParam{
		Role:    role,
		Content: blocks,
	})
}

func toAnthropicMessages(messages []models.Message) []anthropic.MessageParam {
	res := make([]anthropic.MessageParam, 0, len(messages))
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.ContextId:
			panic("ContextId must be expanded before calling Anthropic API")
		case *models.Summary:
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, textBlock(m.Text))
		case *models.UserPrompt:
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, textBlock(m.Text))
		case *models.SystemReminder:
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, textBlock(m.Text))
		case *models.AgentReasoning:
			// Omitted: plain reasoning text lacks Anthropic thinking signatures.
		case *models.AgentResponse:
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, textBlock(m.Text))
		case *models.OutputErr:
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, textBlock(m.Err))
		case *models.ToolCalls:
			if len(m.Items) == 0 {
				continue
			}
			useBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Items))
			resultBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Items))
			for _, tc := range m.Items {
				useBlocks = append(useBlocks, anthropic.ContentBlockParamUnion{
					OfToolUse: &anthropic.ToolUseBlockParam{
						ID:     tc.CallId,
						Input:  provider.ParseToolArgsMap(tc.Args),
						Name:   tc.Name,
						Caller: anthropic.ToolUseBlockParamCallerUnion{OfDirect: &anthropic.DirectCallerParam{}},
					},
				})
				resultBlocks = append(resultBlocks, anthropic.ContentBlockParamUnion{
					OfToolResult: &anthropic.ToolResultBlockParam{
						ToolUseID: tc.CallId,
						Content: []anthropic.ToolResultBlockParamContentUnion{
							{OfText: &anthropic.TextBlockParam{Text: tc.Result}},
						},
					},
				})
			}
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, useBlocks...)
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, resultBlocks...)
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
	return res
}

func textBlock(text string) anthropic.ContentBlockParamUnion {
	return anthropic.ContentBlockParamUnion{OfText: &anthropic.TextBlockParam{Text: text}}
}

func toAnthropicTools(tools []*tool.Tool) []anthropic.ToolUnionParam {
	toolParams := make([]anthropic.ToolUnionParam, len(tools))
	for i, t := range tools {
		var inputSchema anthropic.ToolInputSchemaParam
		if err := inputSchema.UnmarshalJSON(t.InputSchema); err != nil {
			panic(fmt.Errorf("failed to unmarshal tool input schema for tool %s: %w", t.Name, err))
		}
		var desc param.Opt[string]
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
