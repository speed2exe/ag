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
	if ctx.Err() != nil || emit == nil {
		return
	}
	inputItems := toResponsesInput(messages)
	runStream(ctx, emit, func(send eventSender) error {
		if len(inputItems) == 0 {
			return errors.New("no non-empty messages to send to OpenAI API")
		}
		if opts.EphemeralSuffix != "" {
			inputItems = append(inputItems, responses.ResponseInputItemParamOfMessage(opts.EphemeralSuffix, responses.EasyInputMessageRoleUser))
		}
		respTools, err := mapTools(tools, func(t *tool.Tool, params map[string]any) responses.ToolUnionParam {
			fn := &responses.FunctionToolParam{
				Name:       t.Name,
				Parameters: params,
				Strict:     openai.Bool(false),
			}
			if t.Description != "" {
				fn.Description = openai.String(t.Description)
			}
			return responses.ToolUnionParam{OfFunction: fn}
		})
		if err != nil {
			return err
		}
		params := responses.ResponseNewParams{
			Model: c.model,
			Input: responses.ResponseNewParamsInputUnion{
				OfInputItemList: inputItems,
			},
			Tools: respTools,
		}
		if joined := joinInstructions(instructions); joined != "" {
			params.Instructions = openai.String(joined)
		}
		stream := c.client.Responses.NewStreaming(ctx, params)
		var (
			refusal      string
			refusalDelta strings.Builder
			completed    bool
			usage        responses.ResponseUsage
		)
		defer func() {
			send.usage(models.TokenUsage{
				InputTokens:           int(max(usage.InputTokens, 0)),
				InputTokensCached:     int(max(usage.InputTokensDetails.CachedTokens, 0)),
				OutputTokens:          int(max(usage.OutputTokens, 0)),
				OutputTokensReasoning: int(max(usage.OutputTokensDetails.ReasoningTokens, 0)),
			})
		}()
		if err := drainStream(ctx, stream, func() error {
			ev := stream.Current()
			switch ev.Type {
			case "response.output_text.delta":
				send.text(ev.Delta.OfString)
			case "response.refusal.delta":
				refusalDelta.WriteString(ev.Delta.OfString)
			case "response.refusal.done":
				refusal = cmp.Or(ev.Refusal, refusal)
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				send.reasoning(ev.Delta.OfString)
			case "response.output_item.done":
				if ev.Item.Type == "function_call" {
					send.fnCall(ev.Item.CallID, ev.Item.Name, ev.Item.Arguments)
				}
			case "response.completed":
				completed = true
				usage = ev.Response.Usage
				if msg := cmp.Or(refusal, refusalDelta.String()); msg != "" {
					return fmt.Errorf("response refused: %s", msg)
				}
			case "response.incomplete":
				usage = ev.Response.Usage
				return fmt.Errorf("response incomplete: %s", cmp.Or(ev.Response.IncompleteDetails.Reason, "unknown reason"))
			case "response.failed":
				usage = ev.Response.Usage
				return fmt.Errorf("response failed: %s", cmp.Or(ev.Response.Error.Message, string(ev.Response.Error.Code), "unknown error"))
			case "error":
				return fmt.Errorf("response error: %s", cmp.Or(ev.Message, ev.Code, "unknown error"))
			}
			return nil
		}); err != nil {
			return err
		}
		if !completed {
			return errors.New("stream truncated: ended before response.completed")
		}
		return nil
	})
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
