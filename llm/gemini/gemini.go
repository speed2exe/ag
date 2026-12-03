// Package gemini implements llm.Model using the Gemini Interactions API.
package gemini

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"

	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/util"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

const maxCachedThoughts = 4096

// thoughtCache stores a bounded FIFO cache of thought steps keyed by tool call ID
// so long-running processes (e.g. a2aserver) do not leak unbounded memory.
type thoughtCache struct {
	mu      sync.Mutex
	entries map[string][]interactions.Step
	order   []string
}

func (c *thoughtCache) put(callID string, steps []interactions.Step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]interactions.Step)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.order) >= maxCachedThoughts {
			evict := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, evict)
		}
		c.order = append(c.order, callID)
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
	req := operations.CreateInteractionRequest{
		Body: operations.NewCreateInteractionRequestBody(interactions.CreateModelInteraction{
			Model:             interactions.Model(c.model),
			SystemInstruction: util.OptPtr(provider.JoinInstructions(instructions)),
			Input:             new(interactions.NewInteractionsInput(c.toSteps(messages))),
			Tools:             toTools(tools),
			Stream:            new(true),
			GenerationConfig: &interactions.GenerationConfig{
				ThinkingSummaries: new(interactions.ThinkingSummariesAuto),
			},
		}),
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

		var pendingThoughts []interactions.Step
		for stream.Next() {
			ev := stream.Value()
			switch ev.Data.Type {
			case interactions.InteractionSSEEventTypeStepStart:
				fc := ev.GetDataStepStart().GetStepFunctionCall()
				if fc == nil {
					continue
				}
				if len(pendingThoughts) > 0 {
					c.thoughts.put(fc.ID, pendingThoughts)
					pendingThoughts = nil
				}
				if !emit(&models.OutputFnCall{CallId: fc.ID, Name: fc.Name}) {
					return nil
				}
				if len(fc.Arguments) > 0 {
					if bs, err := json.Marshal(fc.Arguments); err == nil {
						if !emit(&models.OutputFnArgs{Args: string(bs)}) {
							return nil
						}
					}
				}
			case interactions.InteractionSSEEventTypeStepDelta:
				delta := ev.GetDataStepDelta()
				if delta == nil {
					continue
				}
				switch delta.Delta.Type {
				case interactions.StepDeltaDataTypeText:
					if td := delta.GetDeltaText(); td != nil && !emit(&models.OutputText{Text: td.Text}) {
						return nil
					}
				case interactions.StepDeltaDataTypeThoughtSummary:
					if thought := delta.GetDeltaThoughtSummary().GetContentText(); thought != nil {
						if !emit(&models.OutputReasoning{Reasoning: thought.Text}) {
							return nil
						}
					}
				case interactions.StepDeltaDataTypeThoughtSignature:
					if sig := deref(delta.GetDeltaThoughtSignature().GetSignature()); sig != "" {
						pendingThoughts = append(pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(sig)}))
					}
				case interactions.StepDeltaDataTypeArgumentsDelta:
					if args := deref(delta.GetDeltaArgumentsDelta().GetArguments()); args != "" {
						if !emit(&models.OutputFnArgs{Args: args}) {
							return nil
						}
					}
				}
			case interactions.InteractionSSEEventTypeInteractionCompleted:
				if u := ev.GetDataInteractionCompleted().GetInteraction().Usage; u != nil {
					if !emit(&models.TokenUsage{
						InputTokens:           deref(u.TotalInputTokens),
						InputTokensCached:     deref(u.TotalCachedTokens),
						OutputTokens:          deref(u.TotalOutputTokens),
						OutputTokensReasoning: deref(u.TotalThoughtTokens),
					}) {
						return nil
					}
				}
			case interactions.InteractionSSEEventTypeError:
				errObj := ev.GetDataError().GetError()
				msg := deref(errObj.GetMessage())
				if msg == "" {
					msg = deref(errObj.GetCode())
				}
				if !emit(&models.OutputErr{Err: "interaction error: " + msg}) {
					return nil
				}
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		return nil
	})
}

func textContent(text string) []interactions.Content {
	return []interactions.Content{interactions.NewContent(interactions.TextContent{Text: text})}
}

func (c *Client) toSteps(messages []models.Message) (steps []interactions.Step) {
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.ContextId:
			panic("ContextId must be expanded before calling Gemini API")
		case *models.Summary:
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(m.Text)}))
		case *models.UserPrompt:
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(m.Text)}))
		case *models.SystemReminder:
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(m.Text)}))
		case *models.AgentReasoning:
			// Omitted: Gemini requires signed ThoughtStep blocks (cached in c.thoughts)
			// rather than plain reasoning summary text.
		case *models.AgentResponse:
			// Gemini Interactions API requires history to begin with a user input step.
			if len(steps) == 0 {
				continue
			}
			steps = append(steps, interactions.NewStep(interactions.ModelOutputStep{Content: textContent(m.Text)}))
		case *models.OutputErr:
			if len(steps) == 0 {
				continue
			}
			steps = append(steps, interactions.NewStep(interactions.ModelOutputStep{Content: textContent(m.Err)}))
		case *models.ToolCalls:
			if len(steps) == 0 {
				continue
			}
			for _, tc := range m.Items {
				if t, ok := c.thoughts.get(tc.CallId); ok {
					steps = append(steps, t...)
				}
				steps = append(steps, interactions.NewStep(interactions.FunctionCallStep{
					ID:        tc.CallId,
					Name:      tc.Name,
					Arguments: provider.ParseToolArgsMap(tc.Args),
				}))
			}
			for _, tc := range m.Items {
				steps = append(steps, interactions.NewStep(interactions.FunctionResultStep{
					CallID: tc.CallId,
					Name:   new(tc.Name),
					Result: interactions.NewFunctionResultStepResultUnion(tc.Result),
				}))
			}
		default:
			panic(fmt.Sprintf("unsupported message type: %T", msg))
		}
	}
	return steps
}

func toTools(tools []*tool.Tool) (res []interactions.Tool) {
	for _, t := range tools {
		res = append(res, interactions.NewTool(interactions.Function{
			Name:        new(t.Name),
			Description: t.Description,
			Parameters:  provider.ParseToolSchemaMap(t),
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
