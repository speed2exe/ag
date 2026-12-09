// Package openai implements llm.Model using the OpenAI Responses API.
package openai

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

// Client implements llm.Model backed by the OpenAI Responses streaming API.
type Client struct {
	client openai.Client
	model  string
}

// New creates a new OpenAI Client from s.
func New(s *setting.Settings) *Client {
	var opts []option.RequestOption
	if s.OpenAIApiKey != "" {
		opts = append(opts, option.WithAPIKey(s.OpenAIApiKey))
	}
	if s.OpenAIBaseURL != "" {
		opts = append(opts, option.WithBaseURL(s.OpenAIBaseURL))
	}
	return &Client{
		client: openai.NewClient(opts...),
		model:  s.OpenAIModel,
	}
}

// GenerateStream streams an OpenAI Responses API generation as models.Event values.
func (c *Client) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	inputItems := toResponsesInput(messages)
	if len(inputItems) == 0 {
		return provider.ErrorStream(errors.New("no non-empty messages to send to OpenAI API"))
	}
	respTools, err := provider.MapTools(tools, func(t *tool.Tool, params map[string]any) responses.ToolUnionParam {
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
		return provider.ErrorStream(err)
	}
	params := responses.ResponseNewParams{
		Model: c.model,
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: inputItems,
		},
		Tools: respTools,
	}
	if joined := provider.JoinInstructions(instructions); joined != "" {
		params.Instructions = openai.String(joined)
	}

	return provider.Stream(ctx, func(emit func(models.Event)) error {
		stream := c.client.Responses.NewStreaming(ctx, params)
		defer stream.Close()

		var (
			refusal   string
			completed bool
			usage     responses.ResponseUsage
		)
		defer func() {
			provider.EmitUsage(emit, models.TokenUsage{
				InputTokens:           int(usage.InputTokens),
				InputTokensCached:     int(usage.InputTokensDetails.CachedTokens),
				OutputTokens:          int(usage.OutputTokens),
				OutputTokensReasoning: int(usage.OutputTokensDetails.ReasoningTokens),
			})
		}()
		for ctx.Err() == nil && stream.Next() {
			ev := stream.Current()
			switch ev.Type {
			case "response.output_text.delta":
				if ev.Delta.OfString != "" {
					emit(&models.OutputText{Text: ev.Delta.OfString})
				}
			case "response.refusal.done":
				refusal = ev.Refusal
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				if ev.Delta.OfString != "" {
					emit(&models.OutputReasoning{Reasoning: ev.Delta.OfString})
				}
			case "response.output_item.done":
				if ev.Item.Type == "function_call" && ev.Item.CallID != "" && ev.Item.Name != "" {
					emit(&models.OutputFnCall{CallId: ev.Item.CallID, Name: ev.Item.Name})
					if ev.Item.Arguments != "" {
						emit(&models.OutputFnArgs{Args: ev.Item.Arguments})
					}
				}
			case "response.completed":
				completed = true
				usage = ev.Response.Usage
				if refusal != "" {
					return fmt.Errorf("response refused: %s", refusal)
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
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		if !completed {
			return errors.New("stream truncated: ended before response.completed")
		}
		return nil
	})
}

func toResponsesInput(messages []models.Message) responses.ResponseInputParam {
	var input responses.ResponseInputParam
	provider.WalkMessages(messages, provider.MessageHandler{
		User: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleUser))
		},
		Assistant: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleAssistant))
		},
		ToolCalls: func(items []*models.ToolCall) {
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemParamOfFunctionCall(provider.NormalizeToolArgsJSON(tc.Args), tc.CallId, tc.Name))
			}
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemParamOfFunctionCallOutput(tc.CallId, tc.Result))
			}
		},
	})
	return input
}
