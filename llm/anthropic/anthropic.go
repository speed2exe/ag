// Package anthropic implements llm.Model using the Anthropic Messages API.
package anthropic

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultMaxTokens            = int64(32000) // model-safe output limit across Claude 3.7/4/4.5/4.6
	defaultThinkingBudgetTokens = int64(16000) // must be strictly less than defaultMaxTokens
	maxCachedThoughts           = 4096
)

// thoughtCache stores a bounded FIFO cache of signed thinking and
// redacted_thinking blocks keyed by tool call ID so multi-turn tool calls
// replay the unmodified blocks required when extended thinking is enabled.
type thoughtCache struct {
	mu      sync.Mutex
	entries map[string][]anthropic.ContentBlockParamUnion
	ring    [maxCachedThoughts]string
	next    int
}

func (c *thoughtCache) put(callID string, blocks []anthropic.ContentBlockParamUnion) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]anthropic.ContentBlockParamUnion)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.entries) == maxCachedThoughts {
			delete(c.entries, c.ring[c.next])
		}
		c.ring[c.next] = callID
		c.next = (c.next + 1) % maxCachedThoughts
	}
	c.entries[callID] = blocks
}

func (c *thoughtCache) get(callID string) ([]anthropic.ContentBlockParamUnion, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	blocks, ok := c.entries[callID]
	return blocks, ok
}

// Client implements llm.Model backed by the Anthropic Messages streaming API.
type Client struct {
	client   anthropic.Client
	model    string
	thoughts thoughtCache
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
	seen                  bool
	inputTokens           int
	cacheCreationTokens   int
	cacheReadTokens       int
	outputTokens          int
	outputTokensReasoning int
}

func (u *usageAccumulator) updateInput(input, cacheCreate, cacheRead int64) {
	if input > 0 {
		u.inputTokens = int(input)
		u.seen = true
	}
	if cacheCreate > 0 {
		u.cacheCreationTokens = int(cacheCreate)
		u.seen = true
	}
	if cacheRead > 0 {
		u.cacheReadTokens = int(cacheRead)
		u.seen = true
	}
}

func (u *usageAccumulator) updateOutput(output, reasoning int64) {
	if output > 0 {
		u.outputTokens = int(output)
		u.seen = true
	}
	if reasoning > 0 {
		u.outputTokensReasoning = int(reasoning)
		u.seen = true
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
	anthropicMsgs := toAnthropicMessagesWithOptions(messages, &c.thoughts, len(tools) > 0)
	if len(anthropicMsgs) == 0 {
		return provider.ErrorStream(errors.New("no non-empty messages to send to Anthropic API"))
	}
	anthropicTools, err := toAnthropicTools(tools)
	if err != nil {
		return provider.ErrorStream(err)
	}
	params := anthropic.MessageNewParams{
		System:       toSystemPrompt(instructions),
		Messages:     anthropicMsgs,
		Model:        c.model,
		Tools:        anthropicTools,
		MaxTokens:    defaultMaxTokens,
		CacheControl: anthropic.NewCacheControlEphemeralParam(),
	}
	if canEnableThinking(anthropicMsgs) {
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(defaultThinkingBudgetTokens)
	}

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		stream := c.client.Messages.NewStreaming(ctx, params)
		defer stream.Close()

		var (
			usage           usageAccumulator
			stopReason      anthropic.StopReason
			sawMessageStop  bool
			inThinkingBlock bool
			thinkingBuf     strings.Builder
			signatureBuf    strings.Builder
			pendingThoughts []anthropic.ContentBlockParamUnion
		)
		for stream.Next() {
			anEvent := stream.Current()
			var out models.Event
			switch anEvent.Type {
			case "message_start":
				u := anEvent.Message.Usage
				usage.updateInput(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
				usage.updateOutput(u.OutputTokens, 0)
			case "content_block_start":
				switch anEvent.ContentBlock.Type {
				case "thinking":
					inThinkingBlock = true
					thinkingBuf.Reset()
					signatureBuf.Reset()
					thinkingBuf.WriteString(anEvent.ContentBlock.Thinking)
					signatureBuf.WriteString(anEvent.ContentBlock.Signature)
					if anEvent.ContentBlock.Thinking != "" {
						out = &models.OutputReasoning{Reasoning: anEvent.ContentBlock.Thinking}
					}
				case "text":
					if anEvent.ContentBlock.Text != "" {
						out = &models.OutputText{Text: anEvent.ContentBlock.Text}
					}
				case "redacted_thinking":
					if anEvent.ContentBlock.Data != "" {
						pendingThoughts = append(pendingThoughts, anthropic.NewRedactedThinkingBlock(anEvent.ContentBlock.Data))
					}
				case "tool_use":
					if len(pendingThoughts) > 0 {
						c.thoughts.put(anEvent.ContentBlock.ID, pendingThoughts)
						pendingThoughts = nil
					}
					out = &models.OutputFnCall{
						CallId: anEvent.ContentBlock.ID,
						Name:   anEvent.ContentBlock.Name,
					}
				}
			case "content_block_delta":
				delta := anEvent.Delta
				switch delta.Type {
				case "thinking_delta":
					if inThinkingBlock {
						thinkingBuf.WriteString(delta.Thinking)
					}
					if delta.Thinking != "" {
						out = &models.OutputReasoning{Reasoning: delta.Thinking}
					}
				case "signature_delta":
					if inThinkingBlock {
						signatureBuf.WriteString(delta.Signature)
					}
				case "text_delta":
					if delta.Text != "" {
						out = &models.OutputText{Text: delta.Text}
					}
				case "input_json_delta":
					if delta.PartialJSON != "" {
						out = &models.OutputFnArgs{Args: delta.PartialJSON}
					}
				}
			case "content_block_stop":
				if inThinkingBlock {
					if signatureBuf.Len() > 0 {
						pendingThoughts = append(pendingThoughts, anthropic.NewThinkingBlock(signatureBuf.String(), thinkingBuf.String()))
					}
					inThinkingBlock = false
					thinkingBuf.Reset()
					signatureBuf.Reset()
				}
			case "message_delta":
				u := anEvent.Usage
				usage.updateInput(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
				usage.updateOutput(u.OutputTokens, u.OutputTokensDetails.ThinkingTokens)
				if anEvent.Delta.StopReason != "" {
					stopReason = anEvent.Delta.StopReason
				}
			case "message_stop":
				sawMessageStop = true
			}
			if out != nil && !emit(out) {
				return nil
			}
		}

		if err := stream.Err(); err != nil {
			if usage.seen {
				_ = emit(usage.toModel())
			}
			return fmt.Errorf("stream error: %w", err)
		}
		if usage.seen {
			if !emit(usage.toModel()) {
				return nil
			}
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
	// Find the start of the active tool-use loop: walk backward past any user
	// message that contains at least one tool_result block (even if coalesced
	// with a trailing SystemReminder text block), stopping at the last user
	// message with zero tool_result blocks.
	loopStart := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != anthropic.MessageParamRoleUser {
			continue
		}
		hasToolResult := false
		for _, blk := range msgs[i].Content {
			if blk.OfToolResult != nil {
				hasToolResult = true
				break
			}
		}
		if !hasToolResult {
			loopStart = i
			break
		}
	}
	for i := loopStart + 1; i < len(msgs); i++ {
		if msgs[i].Role != anthropic.MessageParamRoleAssistant || len(msgs[i].Content) == 0 {
			continue
		}
		hasToolUse := false
		for _, blk := range msgs[i].Content {
			if blk.OfToolUse != nil {
				hasToolUse = true
				break
			}
		}
		if !hasToolUse {
			continue
		}
		first := msgs[i].Content[0]
		if first.OfThinking == nil && first.OfRedactedThinking == nil {
			return false
		}
	}
	return true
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

func newToolResultBlock(callID, result string) anthropic.ContentBlockParamUnion {
	if result == "" {
		return anthropic.ContentBlockParamUnion{
			OfToolResult: &anthropic.ToolResultBlockParam{
				ToolUseID: callID,
			},
		}
	}
	return anthropic.NewToolResultBlock(callID, result, false)
}

func toAnthropicMessages(messages []models.Message) []anthropic.MessageParam {
	return toAnthropicMessagesWithOptions(messages, nil, true)
}

func toAnthropicMessagesWithThoughts(messages []models.Message, thoughts *thoughtCache) []anthropic.MessageParam {
	return toAnthropicMessagesWithOptions(messages, thoughts, true)
}

func toAnthropicMessagesWithOptions(messages []models.Message, thoughts *thoughtCache, allowToolBlocks bool) []anthropic.MessageParam {
	res := make([]anthropic.MessageParam, 0, len(messages))
	provider.WalkMessages("Anthropic", messages, provider.MessageHandler{
		RequireLeadingUser: true,
		User: func(text string) {
			if text == "" {
				return
			}
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, anthropic.NewTextBlock(text))
		},
		Assistant: func(text string) {
			if text == "" || len(res) == 0 {
				return
			}
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, anthropic.NewTextBlock(text))
		},
		ToolCalls: func(items []*models.ToolCall) {
			if len(res) == 0 {
				return
			}
			if !allowToolBlocks {
				// Anthropic rejects tool_use/tool_result blocks when no tools
				// are declared on the request (e.g. a tool-less subagent
				// continuing a history that previously called tools). Flatten
				// prior tool turns into plain text blocks while preserving role
				// alternation.
				useBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
				resultBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
				for _, tc := range items {
					useBlocks = append(useBlocks, anthropic.NewTextBlock(
						fmt.Sprintf("[Tool call: %s(%s)]", tc.Name, provider.NormalizeToolArgsJSON(tc.Args)),
					))
					resultText := tc.Result
					if resultText == "" {
						resultText = "(empty)"
					}
					resultBlocks = append(resultBlocks, anthropic.NewTextBlock(
						fmt.Sprintf("[Tool result: %s]\n%s", tc.Name, resultText),
					))
				}
				res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, useBlocks...)
				res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, resultBlocks...)
				return
			}
			useBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			resultBlocks := make([]anthropic.ContentBlockParamUnion, 0, len(items))
			var leadingThoughts []anthropic.ContentBlockParamUnion
			for i, tc := range items {
				if cached, ok := thoughts.get(tc.CallId); ok && len(cached) > 0 {
					if i == 0 {
						leadingThoughts = cached
					} else {
						// Preserve interleaved thinking blocks in their exact position
						// before the subsequent tool_use block.
						useBlocks = append(useBlocks, cached...)
					}
				}
				useBlocks = append(useBlocks, anthropic.NewToolUseBlock(tc.CallId, provider.ParseToolArgsMap(tc.Args), tc.Name))
				resultBlocks = append(resultBlocks, newToolResultBlock(tc.CallId, tc.Result))
			}
			// Anthropic requires the initial thinking/redacted_thinking blocks to
			// appear at the beginning of the assistant turn preceding any text or
			// tool_use blocks.
			if len(leadingThoughts) > 0 {
				if n := len(res); n > 0 && res[n-1].Role == anthropic.MessageParamRoleAssistant {
					first := res[n-1].Content[0]
					if first.OfThinking == nil && first.OfRedactedThinking == nil {
						res[n-1].Content = append(append([]anthropic.ContentBlockParamUnion{}, leadingThoughts...), res[n-1].Content...)
					} else {
						useBlocks = append(append([]anthropic.ContentBlockParamUnion{}, leadingThoughts...), useBlocks...)
					}
				} else {
					useBlocks = append(append([]anthropic.ContentBlockParamUnion{}, leadingThoughts...), useBlocks...)
				}
			}
			res = appendRoleBlocks(res, anthropic.MessageParamRoleAssistant, useBlocks...)
			res = appendRoleBlocks(res, anthropic.MessageParamRoleUser, resultBlocks...)
		},
	})
	return res
}

func toAnthropicTools(tools []*tool.Tool) ([]anthropic.ToolUnionParam, error) {
	toolParams := make([]anthropic.ToolUnionParam, len(tools))
	for i, t := range tools {
		schema, err := provider.UnmarshalToolSchema[anthropic.ToolInputSchemaParam](t)
		if err != nil {
			return nil, err
		}
		// Drop non-functional JSON Schema metadata like $schema to keep
		// ExtraFields deterministic for prompt caching.
		delete(schema.ExtraFields, "$schema")
		tp := &anthropic.ToolParam{
			InputSchema: schema,
			Name:        t.Name,
		}
		if t.Description != nil {
			tp.Description = anthropic.String(*t.Description)
		}
		toolParams[i] = anthropic.ToolUnionParam{OfTool: tp}
	}
	return toolParams, nil
}

func toSystemPrompt(instructions []string) []anthropic.TextBlockParam {
	blocks := make([]anthropic.TextBlockParam, 0, len(instructions))
	for _, instruction := range instructions {
		if instruction == "" {
			continue
		}
		blocks = append(blocks, anthropic.TextBlockParam{Text: instruction})
	}
	return blocks
}
