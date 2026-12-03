// Package openai implements llm.Model using the OpenAI Responses API.
package openai

import (
	"cmp"
	"context"
	"fmt"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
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
	params := responses.ResponseNewParams{
		Model: openai.ResponsesModel(c.model),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: toResponsesInput(messages),
		},
		Tools: toResponsesTools(tools),
	}
	if joined := provider.JoinInstructions(instructions); joined != "" {
		params.Instructions = param.NewOpt(joined)
	}

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		stream := c.client.Responses.NewStreaming(ctx, params)
		defer stream.Close()

		for stream.Next() {
			ev := stream.Current()
			var out models.Event
			switch ev.Type {
			case "response.output_text.delta":
				out = &models.OutputText{Text: ev.Delta.OfString}
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				out = &models.OutputReasoning{Reasoning: ev.Delta.OfString}
			case "response.output_item.added":
				if ev.Item.Type == "function_call" {
					out = &models.OutputFnCall{CallId: ev.Item.CallID, Name: ev.Item.Name}
				}
			case "response.function_call_arguments.delta":
				out = &models.OutputFnArgs{Args: ev.Delta.OfString}
			case "response.completed":
				out = tokenUsageFromResponse(ev.Response.Usage)
			case "response.incomplete":
				if !emit(tokenUsageFromResponse(ev.Response.Usage)) {
					return nil
				}
				return fmt.Errorf("response incomplete: %s", cmp.Or(ev.Response.IncompleteDetails.Reason, "unknown reason"))
			case "response.failed":
				return fmt.Errorf("response failed: %s", cmp.Or(ev.Response.Error.Message, string(ev.Response.Error.Code), "unknown error"))
			case "error":
				e := ev.AsError()
				return fmt.Errorf("response error: %s", cmp.Or(e.Message, e.Code, "unknown error"))
			}
			if out != nil && !emit(out) {
				return nil
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		return nil
	})
}

func tokenUsageFromResponse(usage responses.ResponseUsage) *models.TokenUsage {
	return &models.TokenUsage{
		InputTokens:           int(usage.InputTokens),
		InputTokensCached:     int(usage.InputTokensDetails.CachedTokens),
		OutputTokens:          int(usage.OutputTokens),
		OutputTokensReasoning: int(usage.OutputTokensDetails.ReasoningTokens),
	}
}

func easyMsgString(role responses.EasyInputMessageRole, text string) responses.ResponseInputItemUnionParam {
	return responses.ResponseInputItemUnionParam{
		OfMessage: &responses.EasyInputMessageParam{
			Role:    role,
			Content: responses.EasyInputMessageContentUnionParam{OfString: param.NewOpt(text)},
		},
	}
}

func toResponsesInput(messages []models.Message) responses.ResponseInputParam {
	var input responses.ResponseInputParam
	provider.WalkMessages("OpenAI", messages, provider.MessageHandler{
		User: func(text string) {
			input = append(input, easyMsgString(responses.EasyInputMessageRoleUser, text))
		},
		SystemReminder: func(text string) {
			input = append(input, easyMsgString(responses.EasyInputMessageRoleDeveloper, text))
		},
		Assistant: func(text string) {
			input = append(input, easyMsgString(responses.EasyInputMessageRoleAssistant, text))
		},
		ToolCalls: func(items []*models.ToolCall) {
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemUnionParam{
					OfFunctionCall: &responses.ResponseFunctionToolCallParam{
						CallID:    tc.CallId,
						Name:      tc.Name,
						Arguments: tc.Args,
					},
				})
			}
			for _, tc := range items {
				input = append(input, responses.ResponseInputItemUnionParam{
					OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
						CallID: tc.CallId,
						Output: tc.Result,
					},
				})
			}
		},
	})
	return input
}

func toResponsesTools(tools []*tool.Tool) []responses.ToolUnionParam {
	result := make([]responses.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		fn := responses.ToolUnionParam{
			OfFunction: &responses.FunctionToolParam{
				Name:       t.Name,
				Parameters: provider.ParseToolSchemaMap(t),
			},
		}
		if t.Description != nil {
			fn.OfFunction.Description = param.NewOpt(*t.Description)
		}
		result = append(result, fn)
	}
	return result
}
