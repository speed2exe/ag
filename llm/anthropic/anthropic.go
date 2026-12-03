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

// usageAccumulator tracks Anthropic's separate uncached, cache-creation, and
// cache-read input counters across message_start and message_delta events so
// TokenUsage.InputTokens reports total input tokens consistently with OpenAI
// and Gemini.
type usageAccumulator struct {
	inputTokens           int
	cacheCreationTokens   int
	cacheReadTokens       int
	outputTokens          int
	outputTokensReasoning int
}

func (u *usageAccumulator) updateInput(input, cacheCreate, cacheRead int64) {
	if input > 0 {
		u.inputTokens = int(input)
	}
	if cacheCreate > 0 {
		u.cacheCreationTokens = int(cacheCreate)
	}
	if cacheRead > 0 {
		u.cacheReadTokens = int(cacheRead)
	}
}

func (u *usageAccumulator) toModel() *models.TokenUsage {
	return &models.TokenUsage{
		InputTokens:           u.inputTokens + u.cacheCreationTokens + u.cacheReadTokens,
		InputTokensCached:     u.cacheReadTokens,
		OutputTokens:          u.outputTokens,
		OutputTokensReasoning: u.outputTokensReasoning,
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

		var usage usageAccumulator
		for stream.Next() {
			anEvent := stream.Current()
			switch anEvent.Type {
			case "message_start":
				u := anEvent.Message.Usage
				usage.updateInput(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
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
				u := anEvent.Usage
				usage.updateInput(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
				usage.outputTokens = int(u.OutputTokens)
				usage.outputTokensReasoning = int(u.OutputTokensDetails.ThinkingTokens)
				if anEvent.Delta.StopReason != "" {
					if !emit(usage.toModel()) {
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
	provider.WalkMessages("Anthropic", messages, provider.MessageHandler{
		User: func(text string) {
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, textBlock(text))
		},
		Assistant: func(text string) {
			// Anthropic Messages API requires the first message to have role "user".
			if len(res) == 0 {
				return
			}
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, textBlock(text))
		},
		ToolCalls: func(items []*models.ToolCall) {
			if len(res) == 0 {
				return
			}
			useBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			resultBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			for _, tc := range items {
				useBlocks = append(useBlocks, anthropic.ContentBlockParamUnion{
					OfToolUse: &anthropic.ToolUseBlockParam{
						ID:    tc.CallId,
						Input: provider.ParseToolArgsMap(tc.Args),
						Name:  tc.Name,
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
		},
	})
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
