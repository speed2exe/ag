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
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultMaxTokens            = 32000 // model-safe output limit across Claude 3.7/4/4.5/4.6
	defaultThinkingBudgetTokens = 16000 // must be strictly less than defaultMaxTokens
)

type anthropicClient struct {
	client   anthropic.Client
	model    string
	thoughts thoughtCache[anthropicThought]
}

// NewAnthropic constructs a Model backed by the Anthropic Messages API.
func NewAnthropic(apiKey, baseURL, model string) Model {
	var opts []option.RequestOption
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &anthropicClient{
		client: anthropic.NewClient(opts...),
		model:  model,
	}
}

// GenerateStream streams a Messages API response as models.Event values.
func (c *anthropicClient) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
	opts GenerateOptions,
	emit func(models.Event),
) {
	// Anthropic has no write-only cache-disable mode (opts.DisableCacheWrites):
	// omitting CacheControl disables cache reads as well as writes, which would
	// re-prefill the entire conversation prefix at full uncached input cost.
	runStreamFor(ctx, emit, "Anthropic", func() []anthropic.MessageParam {
		return c.toAnthropicMessages(messages, len(tools) > 0)
	}, func(anthropicMsgs []anthropic.MessageParam, send eventSender) error {
		params, err := c.buildParams(instructions, tools, anthropicMsgs, opts)
		if err != nil {
			return err
		}
		state := anthropicStreamState{thoughts: &c.thoughts, send: send}
		stream := c.client.Messages.NewStreaming(ctx, params)
		defer func() { send.usage(state.tokenUsage()) }()
		if err := drainStream(ctx, stream, func() error {
			state.handleEvent(stream.Current())
			return nil
		}); err != nil {
			return err
		}
		if !state.sawMessageStop && state.stopReason == "" {
			return errors.New("stream truncated: ended before message completion")
		}
		switch state.stopReason {
		case anthropic.StopReasonMaxTokens,
			anthropic.StopReasonRefusal,
			anthropic.StopReasonModelContextWindowExceeded:
			return fmt.Errorf("response stopped: %s", state.stopReason)
		}
		return nil
	})
}

func (c *anthropicClient) buildParams(instructions []string, tools []*tool.Tool, msgs []anthropic.MessageParam, opts GenerateOptions) (anthropic.MessageNewParams, error) {
	params := anthropic.MessageNewParams{
		Model:     c.model,
		MaxTokens: defaultMaxTokens,
	}
	var err error
	if params.Tools, err = mapTools(tools, toAnthropicTool); err != nil {
		return params, err
	}
	if joined := joinInstructions(instructions); joined != "" {
		params.System = []anthropic.TextBlockParam{{Text: joined}}
	}
	if canEnableThinking(msgs) {
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(defaultThinkingBudgetTokens)
	}
	if opts.EphemeralSuffix == "" {
		params.CacheControl = anthropic.NewCacheControlEphemeralParam()
	} else {
		// Place the cache breakpoint before the throwaway suffix so the
		// conversation prefix stays reusable when the suffix changes next turn.
		markLastCacheableBlock(msgs)
		msgs = appendAnthropicRole(msgs, anthropic.MessageParamRoleUser, anthropic.NewTextBlock(opts.EphemeralSuffix))
	}
	params.Messages = msgs
	return params, nil
}

func toAnthropicTool(t *tool.Tool, schema map[string]any) anthropic.ToolUnionParam {
	// Marshal via param.Override so map keys serialize in deterministic order for prompt caching.
	tp := &anthropic.ToolParam{
		InputSchema: param.Override[anthropic.ToolInputSchemaParam](schema),
		Name:        t.Name,
	}
	if t.Description != "" {
		tp.Description = anthropic.String(t.Description)
	}
	return anthropic.ToolUnionParam{OfTool: tp}
}

type anthropicStreamState struct {
	thoughts        *thoughtCache[anthropicThought]
	send            eventSender
	usage           anthropic.Usage
	stopReason      anthropic.StopReason
	sawMessageStop  bool
	activeBlock     int64
	blockType       string
	thinking        strings.Builder
	signature       strings.Builder
	pendingThoughts []anthropicThought
	textSeen        bool
}

// anthropicThought is a cached thinking or redacted_thinking block. afterText
// marks blocks streamed after assistant text in the same response.
type anthropicThought struct {
	block     anthropic.ContentBlockParamUnion
	afterText bool
}

func (s *anthropicStreamState) addThought(block anthropic.ContentBlockParamUnion) {
	s.pendingThoughts = append(s.pendingThoughts, anthropicThought{block: block, afterText: s.textSeen})
}

func (s *anthropicStreamState) addText(text string) {
	s.textSeen = s.textSeen || text != ""
	s.send.text(text)
}

func (s *anthropicStreamState) resetBlock() {
	s.blockType = ""
	s.thinking.Reset()
	s.signature.Reset()
}

func (s *anthropicStreamState) handleEvent(ev anthropic.MessageStreamEventUnion) {
	switch ev.Type {
	case "message_start":
		s.usage = ev.Message.Usage
	case "content_block_start":
		s.activeBlock = ev.Index
		s.resetBlock()
		s.startBlock(ev.ContentBlock)
	case "content_block_delta":
		activeType := ""
		if ev.Index == s.activeBlock {
			activeType = s.blockType
		}
		s.handleDelta(ev.Delta, activeType)
	case "content_block_stop":
		if ev.Index == s.activeBlock {
			if s.blockType == "thinking" && s.signature.Len() > 0 {
				s.addThought(anthropic.NewThinkingBlock(s.signature.String(), s.thinking.String()))
			}
			s.resetBlock()
		}
	case "message_delta":
		u := ev.Usage
		setPositive(&s.usage.InputTokens, u.InputTokens)
		setPositive(&s.usage.CacheCreationInputTokens, u.CacheCreationInputTokens)
		setPositive(&s.usage.CacheReadInputTokens, u.CacheReadInputTokens)
		setPositive(&s.usage.OutputTokens, u.OutputTokens)
		setPositive(&s.usage.OutputTokensDetails.ThinkingTokens, u.OutputTokensDetails.ThinkingTokens)
		s.stopReason = cmp.Or(ev.Delta.StopReason, s.stopReason)
	case "message_stop":
		s.sawMessageStop = true
	}
}

func (s *anthropicStreamState) startBlock(cb anthropic.ContentBlockStartEventContentBlockUnion) {
	switch cb.Type {
	case "thinking":
		s.blockType = "thinking"
		s.thinking.WriteString(cb.Thinking)
		s.signature.WriteString(cb.Signature)
		s.send.reasoning(cb.Thinking)
	case "text":
		s.addText(cb.Text)
	case "redacted_thinking":
		if cb.Data != "" {
			s.addThought(anthropic.NewRedactedThinkingBlock(cb.Data))
		}
	case "tool_use":
		if cb.ID != "" && cb.Name != "" {
			s.blockType = "tool_use"
			s.thoughts.put(cb.ID, s.pendingThoughts)
			s.pendingThoughts = nil
			s.send.fnCall(cb.ID, cb.Name, "")
		}
	}
}

// handleDelta applies delta to a block of type activeType, which is "" when the
// block is not the active one.
func (s *anthropicStreamState) handleDelta(delta anthropic.MessageStreamEventUnionDelta, activeType string) {
	switch delta.Type {
	case "thinking_delta":
		if activeType == "thinking" {
			s.thinking.WriteString(delta.Thinking)
			s.send.reasoning(delta.Thinking)
		}
	case "signature_delta":
		if activeType == "thinking" {
			s.signature.WriteString(delta.Signature)
		}
	case "text_delta":
		s.addText(delta.Text)
	case "input_json_delta":
		if activeType == "tool_use" {
			s.send.fnArgs(delta.PartialJSON)
		}
	}
}

func (s *anthropicStreamState) tokenUsage() models.TokenUsage {
	cacheRead := max(s.usage.CacheReadInputTokens, 0)
	return models.TokenUsage{
		InputTokens:           int(max(s.usage.InputTokens, 0) + max(s.usage.CacheCreationInputTokens, 0) + cacheRead),
		InputTokensCached:     int(cacheRead),
		OutputTokens:          int(max(s.usage.OutputTokens, 0)),
		OutputTokensReasoning: int(max(s.usage.OutputTokensDetails.ThinkingTokens, 0)),
	}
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
			if !hasLeadingThought(m.Content) {
				return false
			}
		}
	}
	return true
}

func hasLeadingThought(blocks []anthropic.ContentBlockParamUnion) bool {
	return len(blocks) > 0 && (blocks[0].OfThinking != nil || blocks[0].OfRedactedThinking != nil)
}

func thoughtBlocks(thoughts []anthropicThought) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(thoughts))
	for _, th := range thoughts {
		blocks = append(blocks, th.block)
	}
	return blocks
}

func appendAnthropicRole(msgs []anthropic.MessageParam, role anthropic.MessageParamRole, blocks ...anthropic.ContentBlockParamUnion) []anthropic.MessageParam {
	if n := len(msgs); n > 0 && msgs[n-1].Role == role {
		msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
		return msgs
	}
	return append(msgs, anthropic.MessageParam{Role: role, Content: blocks})
}

func markLastCacheableBlock(msgs []anthropic.MessageParam) {
	cc := anthropic.NewCacheControlEphemeralParam()
	for i := len(msgs) - 1; i >= 0; i-- {
		for j := len(msgs[i].Content) - 1; j >= 0; j-- {
			b := msgs[i].Content[j]
			switch {
			case b.OfText != nil && b.OfText.Text != "":
				b.OfText.CacheControl = cc
				return
			case b.OfToolResult != nil && len(b.OfToolResult.Content) > 0:
				b.OfToolResult.CacheControl = cc
				return
			case b.OfToolUse != nil:
				b.OfToolUse.CacheControl = cc
				return
			}
		}
	}
}

// toAnthropicMessages converts messages to alternating user and assistant
// turns. Tool calls become plain text when allowToolBlocks is false, since the
// API rejects tool blocks in requests that define no tools.
func (c *anthropicClient) toAnthropicMessages(messages []models.Message, allowToolBlocks bool) []anthropic.MessageParam {
	res := make([]anthropic.MessageParam, 0, len(messages))
	appendRole := func(role anthropic.MessageParamRole, blocks ...anthropic.ContentBlockParamUnion) {
		res = appendAnthropicRole(res, role, blocks...)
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
				thoughts := c.thoughts.get(tc.CallId)
				if n := len(res); i == 0 && n > 0 && res[n-1].Role == anthropic.MessageParamRoleAssistant {
					var leading []anthropicThought
					leading, thoughts = splitLeadingThoughts(thoughts)
					res[n-1].Content = slices.Concat(thoughtBlocks(leading), res[n-1].Content)
				}
				useBlocks = append(useBlocks, thoughtBlocks(thoughts)...)
				useBlocks = append(useBlocks, anthropic.NewToolUseBlock(tc.CallId, parseToolArgsMap(tc.Args), tc.Name))
				resultBlocks = append(resultBlocks, toolResultBlock(tc))
			}
			appendRole(anthropic.MessageParamRoleAssistant, useBlocks...)
			appendRole(anthropic.MessageParamRoleUser, resultBlocks...)
		},
	})
	return res
}

// splitLeadingThoughts splits the thoughts of a turn's first tool call into
// those that go ahead of the turn's text and those that stay before the call.
// Anthropic requires the turn to begin with its initial thinking blocks, so
// thoughts streamed after the text stay in place only if others lead the turn.
func splitLeadingThoughts(thoughts []anthropicThought) (leading, rest []anthropicThought) {
	n := slices.IndexFunc(thoughts, func(th anthropicThought) bool { return th.afterText })
	if n <= 0 {
		n = len(thoughts)
	}
	return thoughts[:n], thoughts[n:]
}

func toolResultBlock(tc *models.ToolCall) anthropic.ContentBlockParamUnion {
	if tc.Result == "" {
		// Avoid anthropic.NewToolResultBlock emitting an empty text block.
		return anthropic.ContentBlockParamUnion{
			OfToolResult: &anthropic.ToolResultBlockParam{ToolUseID: tc.CallId},
		}
	}
	return anthropic.NewToolResultBlock(tc.CallId, tc.Result, false)
}
