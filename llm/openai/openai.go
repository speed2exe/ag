// Package openai implements llm.Model using the OpenAI Responses API.
package openai

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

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

type pendingFnCall struct {
	itemID    string
	callID    string
	name      string
	addedArgs string
	deltaArgs strings.Builder
	emitted   bool
}

// fnCallTracker reconciles function-call streaming events across both item ID
// and output index so a missing item.id on output_item.added followed by a
// present item.id on delta/done events updates the same pendingFnCall entry.
type fnCallTracker struct {
	byID  map[string]*pendingFnCall
	byIdx map[int64]*pendingFnCall
	order []*pendingFnCall
}

func newFnCallTracker() *fnCallTracker {
	return &fnCallTracker{
		byID:  make(map[string]*pendingFnCall),
		byIdx: make(map[int64]*pendingFnCall),
	}
}

func (t *fnCallTracker) lookup(itemID string, outputIndex int64) *pendingFnCall {
	if itemID != "" {
		if call, ok := t.byID[itemID]; ok {
			return call
		}
	}
	if call, ok := t.byIdx[outputIndex]; ok {
		if itemID == "" || call.itemID == "" || call.itemID == itemID {
			if itemID != "" && call.itemID == "" {
				call.itemID = itemID
				t.byID[itemID] = call
			}
			return call
		}
	}
	return nil
}

func (t *fnCallTracker) getOrCreate(itemID string, outputIndex int64) *pendingFnCall {
	if call := t.lookup(itemID, outputIndex); call != nil {
		return call
	}
	call := &pendingFnCall{itemID: itemID}
	if itemID != "" {
		t.byID[itemID] = call
	}
	if _, exists := t.byIdx[outputIndex]; !exists {
		t.byIdx[outputIndex] = call
	}
	t.order = append(t.order, call)
	return call
}

func emitPendingFnCall(call *pendingFnCall, fallbackArgs string, emit func(models.Event) bool) bool {
	if call == nil || call.emitted {
		return true
	}
	call.emitted = true
	if !emit(&models.OutputFnCall{CallId: call.callID, Name: call.name}) {
		return false
	}
	args := call.deltaArgs.String()
	if args == "" {
		args = cmp.Or(fallbackArgs, call.addedArgs)
	}
	if args != "" {
		return emit(&models.OutputFnArgs{Args: args})
	}
	return true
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
	respTools, err := toResponsesTools(tools)
	if err != nil {
		return provider.ErrorStream(err)
	}
	params := responses.ResponseNewParams{
		Model: openai.ResponsesModel(c.model),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: inputItems,
		},
		Tools: respTools,
	}
	if joined := provider.JoinInstructions(instructions); joined != "" {
		params.Instructions = openai.String(joined)
	}

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		stream := c.client.Responses.NewStreaming(ctx, params)
		defer stream.Close()

		var (
			refusal   strings.Builder
			completed bool
			tracker   = newFnCallTracker()
		)
		flushAllFnCalls := func() bool {
			for _, call := range tracker.order {
				if !emitPendingFnCall(call, "", emit) {
					return false
				}
			}
			return true
		}
		for stream.Next() {
			ev := stream.Current()
			var out models.Event
			switch ev.Type {
			case "response.output_text.delta":
				if ev.Delta.OfString != "" {
					out = &models.OutputText{Text: ev.Delta.OfString}
				}
			case "response.refusal.delta":
				refusal.WriteString(ev.Delta.OfString)
			case "response.refusal.done":
				if refusal.Len() == 0 && ev.Refusal != "" {
					refusal.WriteString(ev.Refusal)
				}
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				if ev.Delta.OfString != "" {
					out = &models.OutputReasoning{Reasoning: ev.Delta.OfString}
				}
			case "response.output_item.added":
				if ev.Item.Type == "function_call" {
					call := tracker.getOrCreate(ev.Item.ID, ev.OutputIndex)
					if call.callID == "" {
						call.callID = ev.Item.CallID
					}
					if call.name == "" {
						call.name = ev.Item.Name
					}
					if call.addedArgs == "" && ev.Item.Arguments != "" {
						call.addedArgs = ev.Item.Arguments
					}
				}
			case "response.function_call_arguments.delta":
				if ev.Delta.OfString != "" {
					call := tracker.getOrCreate(ev.ItemID, ev.OutputIndex)
					call.deltaArgs.WriteString(ev.Delta.OfString)
				}
			case "response.function_call_arguments.done":
				if call := tracker.lookup(ev.ItemID, ev.OutputIndex); call != nil {
					if call.callID != "" || call.name != "" {
						if !emitPendingFnCall(call, ev.Arguments, emit) {
							return nil
						}
					} else if call.addedArgs == "" && ev.Arguments != "" {
						call.addedArgs = ev.Arguments
					}
				}
			case "response.output_item.done":
				if ev.Item.Type == "function_call" {
					call := tracker.getOrCreate(ev.Item.ID, ev.OutputIndex)
					if call.callID == "" {
						call.callID = ev.Item.CallID
					}
					if call.name == "" {
						call.name = ev.Item.Name
					}
					if !emitPendingFnCall(call, ev.Item.Arguments, emit) {
						return nil
					}
				}
			case "response.completed":
				completed = true
				if !flushAllFnCalls() {
					return nil
				}
				if hasResponseUsage(ev.Response.Usage) {
					if !emit(tokenUsageFromResponse(ev.Response.Usage)) {
						return nil
					}
				}
				if refusal.Len() > 0 {
					return fmt.Errorf("response refused: %s", refusal.String())
				}
			case "response.incomplete":
				if hasResponseUsage(ev.Response.Usage) {
					if !emit(tokenUsageFromResponse(ev.Response.Usage)) {
						return nil
					}
				}
				return fmt.Errorf("response incomplete: %s", cmp.Or(ev.Response.IncompleteDetails.Reason, "unknown reason"))
			case "response.failed":
				if hasResponseUsage(ev.Response.Usage) {
					_ = emit(tokenUsageFromResponse(ev.Response.Usage))
				}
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
		if !completed {
			return errors.New("stream truncated: ended before response.completed")
		}
		return nil
	})
}

func hasResponseUsage(usage responses.ResponseUsage) bool {
	return usage.InputTokens > 0 || usage.OutputTokens > 0 ||
		usage.InputTokensDetails.CachedTokens > 0 || usage.OutputTokensDetails.ReasoningTokens > 0
}

func tokenUsageFromResponse(usage responses.ResponseUsage) *models.TokenUsage {
	return &models.TokenUsage{
		InputTokens:           int(usage.InputTokens),
		InputTokensCached:     int(usage.InputTokensDetails.CachedTokens),
		OutputTokens:          int(usage.OutputTokens),
		OutputTokensReasoning: int(usage.OutputTokensDetails.ReasoningTokens),
	}
}

func toResponsesInput(messages []models.Message) responses.ResponseInputParam {
	var input responses.ResponseInputParam
	provider.WalkMessages("OpenAI", messages, provider.MessageHandler{
		User: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleUser))
		},
		SystemReminder: func(text string) {
			input = append(input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleDeveloper))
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

func toResponsesTools(tools []*tool.Tool) ([]responses.ToolUnionParam, error) {
	result := make([]responses.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		params, err := provider.UnmarshalToolSchema[map[string]any](t)
		if err != nil {
			return nil, err
		}
		fn := &responses.FunctionToolParam{
			Name:       t.Name,
			Parameters: params,
			Strict:     openai.Bool(false),
		}
		if t.Description != nil {
			fn.Description = openai.String(*t.Description)
		}
		result = append(result, responses.ToolUnionParam{OfFunction: fn})
	}
	return result, nil
}
