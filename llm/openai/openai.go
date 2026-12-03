// Package openai implements llm.Model using the OpenAI Responses API.
package openai

import (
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
				reason := ev.Response.IncompleteDetails.Reason
				if reason == "" {
					reason = "unknown reason"
				}
				out = &models.OutputErr{Err: fmt.Sprintf("response incomplete: %s", reason)}
			case "response.failed":
				msg := ev.Response.Error.Message
				if msg == "" {
					msg = string(ev.Response.Error.Code)
				}
				out = &models.OutputErr{Err: fmt.Sprintf("response failed: %s", msg)}
			case "error":
				e := ev.AsError()
				out = &models.OutputErr{Err: fmt.Sprintf("response error: %s", e.Message)}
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
	// The Responses API rejects the whole request when a call_id shows up more
	// than once, so only the first occurrence of a tool call is sent.
	seenCallIds := make(map[string]struct{})
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.ContextId:
			panic("ContextId must be expanded before calling OpenAI API")
		case *models.Summary:
			input = append(input, easyMsgString(responses.EasyInputMessageRoleUser, m.Text))
		case *models.UserPrompt:
			input = append(input, easyMsgString(responses.EasyInputMessageRoleUser, m.Text))
		case *models.SystemReminder:
			input = append(input, easyMsgString(responses.EasyInputMessageRoleDeveloper, m.Text))
		case *models.AgentReasoning:
			// Omitted: replaying ResponseReasoningItemParam requires server-issued
			// item IDs and encrypted content that are not persisted.
		case *models.AgentResponse:
			input = append(input, easyMsgString(responses.EasyInputMessageRoleAssistant, m.Text))
		case *models.OutputErr:
			input = append(input, easyMsgString(responses.EasyInputMessageRoleAssistant, m.Err))
		case *models.ToolCalls:
			callItems := make([]*models.ToolCall, 0, len(m.Items))
			for _, tc := range m.Items {
				if tc.CallId != "" {
					if _, seen := seenCallIds[tc.CallId]; seen {
						continue
					}
					seenCallIds[tc.CallId] = struct{}{}
				}
				callItems = append(callItems, tc)
			}
			for _, tc := range callItems {
				input = append(input, responses.ResponseInputItemUnionParam{
					OfFunctionCall: &responses.ResponseFunctionToolCallParam{
						CallID:    tc.CallId,
						Name:      tc.Name,
						Arguments: tc.Args,
					},
				})
			}
			for _, tc := range callItems {
				input = append(input, responses.ResponseInputItemUnionParam{
					OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
						CallID: tc.CallId,
						Output: tc.Result,
					},
				})
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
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
