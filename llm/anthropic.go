package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultMaxTokens            = int64(32000) // model-safe output limit across Claude 3.7/4/4.5/4.6
	defaultThinkingBudgetTokens = int64(16000) // must be strictly less than defaultMaxTokens
)

type anthropicClient struct {
	client   anthropic.Client
	model    string
	thoughts thoughtCache[anthropic.ContentBlockParamUnion]
}

func newAnthropicClient(s *setting.Settings) *anthropicClient {
	var opts []option.RequestOption
	if s.AnthropicBaseUrl != "" {
		opts = append(opts, option.WithBaseURL(s.AnthropicBaseUrl))
	}
	return &anthropicClient{
		client: anthropic.NewClient(opts...),
		model:  s.AnthropicModel,
	}
}

// GenerateStream streams a Messages API response as models.Event values.
func (c *anthropicClient) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
	emit func(models.Event),
) {
	anthropicMsgs := c.toAnthropicMessages(messages, len(tools) > 0)
	runStream(ctx, emit, func(send func(models.Event)) error {
		if len(anthropicMsgs) == 0 {
			return errors.New("no non-empty messages to send to Anthropic API")
		}
		anthropicTools, err := mapTools(tools, func(t *tool.Tool, schema anthropic.ToolInputSchemaParam) anthropic.ToolUnionParam {
			// Drop non-functional JSON Schema metadata like $schema to keep
			// ExtraFields deterministic for prompt caching.
			delete(schema.ExtraFields, "$schema")
			tp := &anthropic.ToolParam{
				InputSchema: schema,
				Name:        t.Name,
			}
			if t.Description != "" {
				tp.Description = anthropic.String(t.Description)
			}
			return anthropic.ToolUnionParam{OfTool: tp}
		})
		if err != nil {
			return err
		}
		params := anthropic.MessageNewParams{
			Messages:     anthropicMsgs,
			Model:        c.model,
			Tools:        anthropicTools,
			MaxTokens:    defaultMaxTokens,
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}
		if joined := joinInstructions(instructions); joined != "" {
			params.System = []anthropic.TextBlockParam{{Text: joined}}
		}
		if canEnableThinking(anthropicMsgs) {
			params.Thinking = anthropic.ThinkingConfigParamOfEnabled(defaultThinkingBudgetTokens)
		}

		var (
			inputTok, cacheCreateTok, cacheReadTok, outputTok, reasoningTok int64
			stopReason                                                      anthropic.StopReason
			sawMessageStop                                                  bool
			activeBlock                                                     int64
			blockType                                                       string
			thinking, signature                                             strings.Builder
			pendingThoughts                                                 []anthropic.ContentBlockParamUnion
		)
		updateUsage := func(in, cacheCreate, cacheRead, out, reasoning int64) {
			inputTok = cmp.Or(max(in, 0), inputTok)
			cacheCreateTok = cmp.Or(max(cacheCreate, 0), cacheCreateTok)
			cacheReadTok = cmp.Or(max(cacheRead, 0), cacheReadTok)
			outputTok = cmp.Or(max(out, 0), outputTok)
			reasoningTok = cmp.Or(max(reasoning, 0), reasoningTok)
		}
		resetBlock := func() {
			blockType = ""
			thinking.Reset()
			signature.Reset()
		}

		stream := c.client.Messages.NewStreaming(ctx, params)
		defer func() {
			emitUsage(send, models.TokenUsage{
				InputTokens:           int(inputTok + cacheCreateTok + cacheReadTok),
				InputTokensCached:     int(cacheReadTok),
				OutputTokens:          int(outputTok),
				OutputTokensReasoning: int(reasoningTok),
			})
		}()
		if err := drainStream(ctx, stream, func() error {
			anEvent := stream.Current()
			switch anEvent.Type {
			case "message_start":
				u := anEvent.Message.Usage
				updateUsage(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens, 0)
			case "content_block_start":
				cb := anEvent.ContentBlock
				activeBlock = anEvent.Index
				resetBlock()
				switch cb.Type {
				case "thinking":
					blockType = "thinking"
					thinking.WriteString(cb.Thinking)
					signature.WriteString(cb.Signature)
					if cb.Thinking != "" {
						send(&models.OutputReasoning{Reasoning: cb.Thinking})
					}
				case "text":
					if cb.Text != "" {
						send(&models.OutputText{Text: cb.Text})
					}
				case "redacted_thinking":
					if cb.Data != "" {
						pendingThoughts = append(pendingThoughts, anthropic.NewRedactedThinkingBlock(cb.Data))
					}
				case "tool_use":
					if cb.ID != "" && cb.Name != "" {
						blockType = "tool_use"
						c.thoughts.put(cb.ID, pendingThoughts)
						pendingThoughts = nil
						send(&models.OutputFnCall{CallId: cb.ID, Name: cb.Name})
					}
				}
			case "content_block_delta":
				delta := anEvent.Delta
				sameBlock := anEvent.Index == activeBlock
				switch delta.Type {
				case "thinking_delta":
					if sameBlock && blockType == "thinking" {
						thinking.WriteString(delta.Thinking)
					}
					if delta.Thinking != "" {
						send(&models.OutputReasoning{Reasoning: delta.Thinking})
					}
				case "signature_delta":
					if sameBlock && blockType == "thinking" {
						signature.WriteString(delta.Signature)
					}
				case "text_delta":
					if delta.Text != "" {
						send(&models.OutputText{Text: delta.Text})
					}
				case "input_json_delta":
					if sameBlock && blockType == "tool_use" && delta.PartialJSON != "" {
						send(&models.OutputFnArgs{Args: delta.PartialJSON})
					}
				}
			case "content_block_stop":
				if anEvent.Index == activeBlock {
					if blockType == "thinking" && signature.Len() > 0 {
						pendingThoughts = append(pendingThoughts, anthropic.NewThinkingBlock(signature.String(), thinking.String()))
					}
					resetBlock()
				}
			case "message_delta":
				u := anEvent.Usage
				updateUsage(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens, u.OutputTokensDetails.ThinkingTokens)
				stopReason = cmp.Or(anEvent.Delta.StopReason, stopReason)
			case "message_stop":
				sawMessageStop = true
			}
			return nil
		}); err != nil {
			return err
		}
		if !sawMessageStop && stopReason == "" {
			return errors.New("stream truncated: ended before message completion")
		}
		switch stopReason {
		case anthropic.StopReasonMaxTokens,
			anthropic.StopReasonRefusal,
			anthropic.StopReasonModelContextWindowExceeded:
			return fmt.Errorf("response stopped: %s", stopReason)
		}
		return nil
	})
}

// canEnableThinking reports whether extended thinking can be safely enabled for
// msgs under Anthropic's Messages API constraints:
//   - the final message cannot be an assistant prefill, and
//   - every assistant turn in the active tool-use loop (after the last user
//     message containing zero tool_result blocks) that contains tool_use must
//     begin with a signed thinking or redacted_thinking block.
func canEnableThinking(msgs []anthropic.MessageParam) bool {
	if len(msgs) == 0 || msgs[len(msgs)-1].Role == anthropic.MessageParamRoleAssistant {
		return false
	}
	// Walk backward through the active tool-use loop, stopping at the last user
	// message with zero tool_result blocks.
	for _, m := range slices.Backward(msgs) {
		switch m.Role {
		case anthropic.MessageParamRoleUser:
			if !slices.ContainsFunc(m.Content, func(b anthropic.ContentBlockParamUnion) bool {
				return b.OfToolResult != nil
			}) {
				return true
			}
		case anthropic.MessageParamRoleAssistant:
			if !hasLeadingThought(m.Content) &&
				slices.ContainsFunc(m.Content, func(b anthropic.ContentBlockParamUnion) bool {
					return b.OfToolUse != nil
				}) {
				return false
			}
		}
	}
	return true
}

func hasLeadingThought(blocks []anthropic.ContentBlockParamUnion) bool {
	return len(blocks) > 0 && (blocks[0].OfThinking != nil || blocks[0].OfRedactedThinking != nil)
}

func (c *anthropicClient) toAnthropicMessages(messages []models.Message, allowToolBlocks bool) []anthropic.MessageParam {
	res := make([]anthropic.MessageParam, 0, len(messages))
	appendRole := func(role anthropic.MessageParamRole, blocks ...anthropic.ContentBlockParamUnion) {
		if n := len(res); n > 0 && res[n-1].Role == role {
			res[n-1].Content = append(res[n-1].Content, blocks...)
			return
		}
		res = append(res, anthropic.MessageParam{Role: role, Content: blocks})
	}
	walkMessages(messages, messageHandler{
		requireLeadingUser: true,
		user: func(text string) {
			appendRole(anthropic.MessageParamRoleUser, anthropic.NewTextBlock(text))
		},
		assistant: func(text string) {
			appendRole(anthropic.MessageParamRoleAssistant, anthropic.NewTextBlock(text))
		},
		toolCalls: func(items []*models.ToolCall) {
			useBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			resultBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			for i, tc := range items {
				if !allowToolBlocks {
					useBlocks = append(useBlocks, anthropic.NewTextBlock(
						fmt.Sprintf("[Tool call: %s(%s)]", tc.Name, normalizeToolArgsJSON(tc.Args)),
					))
					resultBlocks = append(resultBlocks, anthropic.NewTextBlock(
						fmt.Sprintf("[Tool result: %s]\n%s", tc.Name, cmp.Or(tc.Result, "(empty)")),
					))
					continue
				}
				if cached := c.thoughts.get(tc.CallId); len(cached) > 0 {
					// Anthropic requires initial thinking/redacted_thinking blocks at
					// the beginning of the assistant turn ahead of any text/tool_use.
					if i == 0 && len(res) > 0 && res[len(res)-1].Role == anthropic.MessageParamRoleAssistant && !hasLeadingThought(res[len(res)-1].Content) {
						res[len(res)-1].Content = slices.Concat(cached, res[len(res)-1].Content)
					} else {
						useBlocks = append(useBlocks, cached...)
					}
				}
				useBlocks = append(useBlocks, anthropic.NewToolUseBlock(tc.CallId, parseToolArgsMap(tc.Args), tc.Name))
				if tc.Result == "" {
					// Avoid anthropic.NewToolResultBlock emitting an empty text block.
					resultBlocks = append(resultBlocks, anthropic.ContentBlockParamUnion{
						OfToolResult: &anthropic.ToolResultBlockParam{ToolUseID: tc.CallId},
					})
				} else {
					resultBlocks = append(resultBlocks, anthropic.NewToolResultBlock(tc.CallId, tc.Result, false))
				}
			}
			appendRole(anthropic.MessageParamRoleAssistant, useBlocks...)
			appendRole(anthropic.MessageParamRoleUser, resultBlocks...)
		},
	})
	return res
}
