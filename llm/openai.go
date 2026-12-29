package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

type openaiClient struct {
	client openai.Client
	model  string
}

// NewOpenAI constructs a Model backed by the OpenAI Responses API.
func NewOpenAI(apiKey, baseURL, model string) Model {
	var opts []option.RequestOption
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &openaiClient{
		client: openai.NewClient(opts...),
		model:  model,
	}
}

// GenerateStream streams an OpenAI Responses API generation as models.Event values.
func (c *openaiClient) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
	opts GenerateOptions,
	emit func(models.Event),
) {
	// OpenAI Responses API manages prompt caching automatically and does not
	// expose a per-request parameter to opt out of caching (opts.DisableCacheWrites).
	runStreamFor(ctx, emit, "OpenAI", func() responses.ResponseInputParam {
		return toResponsesInput(messages)
	}, func(inputItems responses.ResponseInputParam, send eventSender) error {
		params, err := c.buildParams(instructions, tools, inputItems, opts)
		if err != nil {
			return err
		}

		state := openaiStreamState{send: send}
		stream := c.client.Responses.NewStreaming(ctx, params)
		defer func() { send.usage(state.tokenUsage()) }()
		if err := drainStream(ctx, stream, func() error {
			return state.handleEvent(stream.Current())
		}); err != nil {
			return err
		}
		if !state.completed {
			return errors.New("stream truncated: ended before response.completed")
		}
		return nil
	})
}

func (c *openaiClient) buildParams(instructions []string, tools []*tool.Tool, input responses.ResponseInputParam, opts GenerateOptions) (responses.ResponseNewParams, error) {
	params := responses.ResponseNewParams{Model: c.model}
	var err error
	if params.Tools, err = mapTools(tools, toOpenAITool); err != nil {
		return params, err
	}
	if joined := joinInstructions(instructions); joined != "" {
		params.Instructions = openai.String(joined)
	}
	if opts.EphemeralSuffix != "" {
		input = append(input, responses.ResponseInputItemParamOfMessage(opts.EphemeralSuffix, responses.EasyInputMessageRoleUser))
	}
	params.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	return params, nil
}

func toOpenAITool(t *tool.Tool, schema map[string]any) responses.ToolUnionParam {
	fn := &responses.FunctionToolParam{
		Name:       t.Name,
		Parameters: schema,
		Strict:     openai.Bool(false),
	}
	if t.Description != "" {
		fn.Description = openai.String(t.Description)
	}
	return responses.ToolUnionParam{OfFunction: fn}
}

type openaiStreamState struct {
	send         eventSender
	refusal      string
	refusalDelta strings.Builder
	completed    bool
	usage        responses.ResponseUsage
}

func (s *openaiStreamState) handleEvent(ev responses.ResponseStreamEventUnion) error {
	switch ev.Type {
	case "response.output_text.delta":
		s.send.text(ev.Delta.OfString)
	case "response.refusal.delta":
		s.refusalDelta.WriteString(ev.Delta.OfString)
	case "response.refusal.done":
		s.refusal = cmp.Or(ev.Refusal, s.refusal)
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		s.send.reasoning(ev.Delta.OfString)
	case "response.output_item.done":
		if ev.Item.Type == "function_call" {
			s.send.fnCall(ev.Item.CallID, ev.Item.Name, ev.Item.Arguments)
		}
	case "response.completed":
		s.completed = true
		s.usage = ev.Response.Usage
		if msg := cmp.Or(s.refusal, s.refusalDelta.String()); msg != "" {
			return fmt.Errorf("response refused: %s", msg)
		}
	case "response.incomplete":
		s.usage = ev.Response.Usage
		return fmt.Errorf("response incomplete: %s", cmp.Or(ev.Response.IncompleteDetails.Reason, "unknown reason"))
	case "response.failed":
		s.usage = ev.Response.Usage
		return fmt.Errorf("response failed: %s", cmp.Or(ev.Response.Error.Message, string(ev.Response.Error.Code), "unknown error"))
	case "error":
		return fmt.Errorf("response error: %s", cmp.Or(ev.Message, ev.Code, "unknown error"))
	}
	return nil
}

func (s *openaiStreamState) tokenUsage() models.TokenUsage {
	return models.TokenUsage{
		InputTokens:           int(max(s.usage.InputTokens, 0)),
		InputTokensCached:     int(max(s.usage.InputTokensDetails.CachedTokens, 0)),
		OutputTokens:          int(max(s.usage.OutputTokens, 0)),
		OutputTokensReasoning: int(max(s.usage.OutputTokensDetails.ReasoningTokens, 0)),
	}
}

func toResponsesInput(messages []models.Message) responses.ResponseInputParam {
	input := make(responses.ResponseInputParam, 0, len(messages))
	walkMessages(messages, messageHandler{
		user: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleUser))
		},
		assistant: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleAssistant))
		},
		toolCalls: func(items []*models.ToolCall) {
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemParamOfFunctionCall(normalizeToolArgsJSON(tc.Args), tc.CallId, tc.Name))
			}
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemParamOfFunctionCallOutput(tc.CallId, tc.Result))
			}
		},
	})
	return input
}
