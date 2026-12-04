// Package gemini implements llm.Model using the Gemini Interactions API.
package gemini

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"

	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

const maxCachedThoughts = 4096

// thoughtCache stores a bounded FIFO cache of thought steps keyed by tool call ID
// using a fixed-size ring buffer so long-running processes (e.g. a2aserver) do
// not leak unbounded memory or churn backing slices.
type thoughtCache struct {
	mu      sync.Mutex
	entries map[string][]interactions.Step
	ring    [maxCachedThoughts]string
	next    int
}

func (c *thoughtCache) put(callID string, steps []interactions.Step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]interactions.Step)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.entries) == maxCachedThoughts {
			delete(c.entries, c.ring[c.next])
		}
		c.ring[c.next] = callID
		c.next = (c.next + 1) % maxCachedThoughts
	}
	c.entries[callID] = steps
}

func (c *thoughtCache) get(callID string) ([]interactions.Step, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	steps, ok := c.entries[callID]
	return steps, ok
}

// Client implements llm.Model backed by the Gemini Interactions streaming API.
// It caches thought signatures per function-call ID so subsequent turns can
// replay the thought steps required by the Interactions API.
type Client struct {
	client   *genai.Client
	model    string
	thoughts thoughtCache
}

// New creates a new Gemini Client from s.
func New(s *setting.Settings) (*Client, error) {
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      s.GeminiApiKey,
		HTTPOptions: genai.HTTPOptions{BaseURL: s.GeminiBaseURL},
	})
	if err != nil {
		return nil, err
	}
	return &Client{client: client, model: s.GeminiModel}, nil
}

// GenerateStream streams a Gemini Interactions API response as models.Event values.
func (c *Client) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	body := interactions.CreateModelInteraction{
		Model:  interactions.Model(c.model),
		Input:  new(interactions.NewInteractionsInput(c.toSteps(messages))),
		Tools:  toTools(tools),
		Stream: new(true),
		GenerationConfig: &interactions.GenerationConfig{
			ThinkingSummaries: new(interactions.ThinkingSummariesAuto),
		},
	}
	if joined := provider.JoinInstructions(instructions); joined != "" {
		body.SystemInstruction = new(joined)
	}
	req := operations.CreateInteractionRequest{
		Body: operations.NewCreateInteractionRequestBody(body),
	}

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		res, err := c.client.Interactions.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("interaction error: %w", err)
		}
		stream := res.InteractionSSEStreamEvent
		if stream == nil {
			return errors.New("interaction error: empty response stream")
		}
		defer stream.Close()

		var (
			pendingThoughts []interactions.Step
			usage           *models.TokenUsage
		)
		for stream.Next() {
			ok, err := c.handleSSEEvent(stream.Value(), emit, &pendingThoughts, &usage)
			if err != nil {
				if usage != nil {
					_ = emit(usage)
				}
				return err
			}
			if !ok {
				return nil
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		if usage != nil {
			_ = emit(usage)
		}
		return nil
	})
}

func (c *Client) handleSSEEvent(
	ev *interactions.InteractionSSEStreamEvent,
	emit func(models.Event) bool,
	pendingThoughts *[]interactions.Step,
	usage **models.TokenUsage,
) (bool, error) {
	var out models.Event
	switch ev.Data.Type {
	case interactions.InteractionSSEEventTypeStepStart:
		fc := ev.GetDataStepStart().GetStepFunctionCall()
		if fc == nil {
			return true, nil
		}
		if len(*pendingThoughts) > 0 {
			c.thoughts.put(fc.ID, *pendingThoughts)
			*pendingThoughts = nil
		}
		if !emit(&models.OutputFnCall{CallId: fc.ID, Name: fc.Name}) {
			return false, nil
		}
		if len(fc.Arguments) > 0 {
			bs, err := json.Marshal(fc.Arguments)
			if err != nil {
				return false, fmt.Errorf("failed to marshal tool arguments for %s: %w", fc.Name, err)
			}
			out = &models.OutputFnArgs{Args: string(bs)}
		}
	case interactions.InteractionSSEEventTypeStepDelta:
		out = translateStepDelta(ev.GetDataStepDelta(), pendingThoughts)
	case interactions.InteractionSSEEventTypeInteractionCompleted:
		completed := ev.GetDataInteractionCompleted()
		if completed != nil {
			interaction := completed.GetInteraction()
			if interaction.Usage != nil {
				*usage = tokenUsageFromGemini(interaction.Usage)
			}
			switch interaction.Status {
			case interactions.InteractionSseEventInteractionStatusRequiresContinuation:
				// Continuation hop; keep streaming without emitting TokenUsage yet.
			case interactions.InteractionSseEventInteractionStatusFailed,
				interactions.InteractionSseEventInteractionStatusCancelled,
				interactions.InteractionSseEventInteractionStatusIncomplete,
				interactions.InteractionSseEventInteractionStatusBudgetExceeded:
				return false, fmt.Errorf("interaction %s", interaction.Status)
			}
		}
	case interactions.InteractionSSEEventTypeInteractionStatusUpdate:
		upd := ev.GetDataInteractionStatusUpdate()
		if upd != nil {
			if upd.Usage != nil {
				*usage = tokenUsageFromGemini(upd.Usage)
			}
			switch upd.Status {
			case interactions.InteractionStatusUpdateStatusFailed,
				interactions.InteractionStatusUpdateStatusCancelled,
				interactions.InteractionStatusUpdateStatusIncomplete,
				interactions.InteractionStatusUpdateStatusBudgetExceeded:
				return false, fmt.Errorf("interaction %s", upd.Status)
			}
		}
	case interactions.InteractionSSEEventTypeError:
		errObj := ev.GetDataError().GetError()
		msg := cmp.Or(deref(errObj.GetMessage()), deref(errObj.GetCode()), "unknown error")
		return false, fmt.Errorf("interaction error: %s", msg)
	}
	if out != nil && !emit(out) {
		return false, nil
	}
	return true, nil
}

func tokenUsageFromGemini(u *interactions.Usage) *models.TokenUsage {
	return &models.TokenUsage{
		InputTokens:           deref(u.TotalInputTokens),
		InputTokensCached:     deref(u.TotalCachedTokens),
		OutputTokens:          deref(u.TotalOutputTokens),
		OutputTokensReasoning: deref(u.TotalThoughtTokens),
	}
}

func translateStepDelta(delta *interactions.StepDelta, pendingThoughts *[]interactions.Step) models.Event {
	if delta == nil {
		return nil
	}
	switch delta.Delta.Type {
	case interactions.StepDeltaDataTypeText:
		if td := delta.GetDeltaText(); td != nil {
			return &models.OutputText{Text: td.Text}
		}
	case interactions.StepDeltaDataTypeThoughtSummary:
		if thought := delta.GetDeltaThoughtSummary().GetContentText(); thought != nil {
			return &models.OutputReasoning{Reasoning: thought.Text}
		}
	case interactions.StepDeltaDataTypeThoughtSignature:
		if sig := deref(delta.GetDeltaThoughtSignature().GetSignature()); sig != "" {
			*pendingThoughts = append(*pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(sig)}))
		}
	case interactions.StepDeltaDataTypeArgumentsDelta:
		if args := deref(delta.GetDeltaArgumentsDelta().GetArguments()); args != "" {
			return &models.OutputFnArgs{Args: args}
		}
	}
	return nil
}

func textContent(text string) []interactions.Content {
	return []interactions.Content{interactions.NewContent(interactions.TextContent{Text: text})}
}

func (c *Client) toSteps(messages []models.Message) []interactions.Step {
	steps := make([]interactions.Step, 0, len(messages))
	provider.WalkMessages("Gemini", messages, provider.MessageHandler{
		RequireLeadingUser: true,
		User: func(text string) {
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(text)}))
		},
		Assistant: func(text string) {
			steps = append(steps, interactions.NewStep(interactions.ModelOutputStep{Content: textContent(text)}))
		},
		ToolCalls: func(items []*models.ToolCall) {
			for _, tc := range items {
				if t, ok := c.thoughts.get(tc.CallId); ok {
					steps = append(steps, t...)
				}
				steps = append(steps, interactions.NewStep(interactions.FunctionCallStep{
					ID:        tc.CallId,
					Name:      tc.Name,
					Arguments: provider.ParseToolArgsMap(tc.Args),
				}))
			}
			for _, tc := range items {
				steps = append(steps, interactions.NewStep(interactions.FunctionResultStep{
					CallID: tc.CallId,
					Name:   new(tc.Name),
					Result: interactions.NewFunctionResultStepResultUnion(tc.Result),
				}))
			}
		},
	})
	return steps
}

func toTools(tools []*tool.Tool) []interactions.Tool {
	res := make([]interactions.Tool, 0, len(tools))
	for _, t := range tools {
		res = append(res, interactions.NewTool(interactions.Function{
			Name:        new(t.Name),
			Description: t.Description,
			Parameters:  provider.UnmarshalToolSchema[map[string]any](t),
		}))
	}
	return res
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}
