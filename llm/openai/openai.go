// Package openai implements llm.Model using the OpenAI Responses API.
package openai

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	itemID      string
	outputIndex int64
	callID      string
	name        string
	addedArgs   string
	deltaArgs   strings.Builder
	emitted     bool
}

func (c *pendingFnCall) emit(emit func(models.Event)) {
	if c.emitted || c.callID == "" || c.name == "" {
		return
	}
	c.emitted = true
	provider.EmitFnCall(c.callID, c.name, cmp.Or(c.deltaArgs.String(), c.addedArgs), emit)
}

// streamState tracks streaming refusal text, completion state, usage, and
// in-flight function calls reconciled across both item ID and output index.
type streamState struct {
	emit      func(models.Event)
	refusal   strings.Builder
	completed bool
	usage     responses.ResponseUsage
	order     []*pendingFnCall
}

func (s *streamState) getOrCreate(itemID string, outputIndex int64) *pendingFnCall {
	if itemID != "" {
		for _, call := range s.order {
			if call.itemID == itemID {
				return call
			}
		}
	}
	for _, call := range slices.Backward(s.order) {
		if call.outputIndex != outputIndex {
			continue
		}
		if itemID == "" || call.itemID == "" {
			call.itemID = cmp.Or(call.itemID, itemID)
			return call
		}
		break
	}
	call := &pendingFnCall{itemID: itemID, outputIndex: outputIndex}
	s.order = append(s.order, call)
	return call
}

func (s *streamState) emitUsage() {
	u := &models.TokenUsage{
		InputTokens:           int(s.usage.InputTokens),
		InputTokensCached:     int(s.usage.InputTokensDetails.CachedTokens),
		OutputTokens:          int(s.usage.OutputTokens),
		OutputTokensReasoning: int(s.usage.OutputTokensDetails.ReasoningTokens),
	}
	if !u.IsZero() {
		s.emit(u)
	}
}

func (s *streamState) handleEvent(ev responses.ResponseStreamEventUnion) error {
	switch ev.Type {
	case "response.output_text.delta":
		if ev.Delta.OfString != "" {
			s.emit(&models.OutputText{Text: ev.Delta.OfString})
		}
	case "response.refusal.delta":
		s.refusal.WriteString(ev.Delta.OfString)
	case "response.refusal.done":
		if s.refusal.Len() == 0 && ev.Refusal != "" {
			s.refusal.WriteString(ev.Refusal)
		}
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		if ev.Delta.OfString != "" {
			s.emit(&models.OutputReasoning{Reasoning: ev.Delta.OfString})
		}
	case "response.output_item.added", "response.output_item.done":
		if ev.Item.Type == "function_call" {
			call := s.getOrCreate(ev.Item.ID, ev.OutputIndex)
			call.callID = cmp.Or(call.callID, ev.Item.CallID)
			call.name = cmp.Or(call.name, ev.Item.Name)
			if ev.Type == "response.output_item.done" {
				call.addedArgs = cmp.Or(ev.Item.Arguments, call.addedArgs)
				call.emit(s.emit)
			} else {
				call.addedArgs = cmp.Or(call.addedArgs, ev.Item.Arguments)
			}
		}
	case "response.function_call_arguments.delta":
		if ev.Delta.OfString != "" {
			s.getOrCreate(ev.ItemID, ev.OutputIndex).deltaArgs.WriteString(ev.Delta.OfString)
		}
	case "response.function_call_arguments.done":
		call := s.getOrCreate(ev.ItemID, ev.OutputIndex)
		call.addedArgs = cmp.Or(ev.Arguments, call.addedArgs)
		call.emit(s.emit)
	case "response.completed":
		s.completed = true
		s.usage = ev.Response.Usage
		if s.refusal.Len() > 0 {
			return fmt.Errorf("response refused: %s", s.refusal.String())
		}
		for _, call := range s.order {
			call.emit(s.emit)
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

	return provider.Stream(ctx, func(emit func(models.Event)) error {
		stream := c.client.Responses.NewStreaming(ctx, params)
		defer stream.Close()

		state := streamState{emit: emit}
		defer state.emitUsage()
		for stream.Next() {
			if err := state.handleEvent(stream.Current()); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		if !state.completed {
			return errors.New("stream truncated: ended before response.completed")
		}
		return nil
	})
}

func toResponsesInput(messages []models.Message) responses.ResponseInputParam {
	var input responses.ResponseInputParam
	provider.WalkMessages("OpenAI", messages, provider.MessageHandler{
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

func toResponsesTools(tools []*tool.Tool) ([]responses.ToolUnionParam, error) {
	return provider.MapTools(tools, func(t *tool.Tool, params map[string]any) responses.ToolUnionParam {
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
}
