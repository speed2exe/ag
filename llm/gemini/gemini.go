// Package gemini implements llm.Model using the Gemini Interactions API.
package gemini

import (
	"context"
	"encoding/json/v2"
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

// Client implements llm.Model backed by the Gemini Interactions streaming API.
// It caches thought signatures per function-call ID so subsequent turns can
// replay the thought steps required by the Interactions API.
type Client struct {
	client   *genai.Client
	model    string
	thoughts sync.Map // callID (string) -> []interactions.Step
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
	steps := c.toSteps(messages)
	geminiTools := toTools(tools)

	events := make(chan models.Event, provider.StreamBufferSize)
	go func() {
		defer close(events)

		res, err := c.client.Interactions.Create(ctx, operations.CreateInteractionRequest{
			Body: operations.NewCreateInteractionRequestBody(interactions.CreateModelInteraction{
				Model:             interactions.Model(c.model),
				SystemInstruction: util.OptPtr(provider.JoinInstructions(instructions)),
				Input:             new(interactions.NewInteractionsInput(steps)),
				Tools:             geminiTools,
				Stream:            new(true),
				GenerationConfig: &interactions.GenerationConfig{
					ThinkingSummaries: new(interactions.ThinkingSummariesAuto),
				},
			}),
		})
		if err != nil {
			provider.Emit(ctx, events, &models.OutputErr{Err: fmt.Sprintf("interaction error: %v", err)})
			return
		}
		stream := res.InteractionSSEStreamEvent
		if stream == nil {
			return
		}
		defer stream.Close()

		var pendingThoughts []interactions.Step
		for stream.Next() {
			ev := stream.Value()
			delta := ev.GetDataStepDelta()
			if fc := ev.GetDataStepStart().GetStepFunctionCall(); fc != nil {
				if len(pendingThoughts) > 0 {
					c.thoughts.Store(fc.ID, pendingThoughts)
					pendingThoughts = nil
				}
				if !provider.Emit(ctx, events, &models.OutputFnCall{CallId: fc.ID, Name: fc.Name}) {
					return
				}
				if len(fc.Arguments) > 0 {
					if bs, err := json.Marshal(fc.Arguments); err == nil {
						if !provider.Emit(ctx, events, &models.OutputFnArgs{Args: string(bs)}) {
							return
						}
					}
				}
			}
			if td := delta.GetDeltaText(); td != nil {
				if !provider.Emit(ctx, events, &models.OutputText{Text: td.Text}) {
					return
				}
			}
			if thought := delta.GetDeltaThoughtSummary().GetContentText(); thought != nil {
				if !provider.Emit(ctx, events, &models.OutputReasoning{Reasoning: thought.Text}) {
					return
				}
			}
			if sig := deref(delta.GetDeltaThoughtSignature().GetSignature()); sig != "" {
				pendingThoughts = append(pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(sig)}))
			}
			if args := deref(delta.GetDeltaArgumentsDelta().GetArguments()); args != "" {
				if !provider.Emit(ctx, events, &models.OutputFnArgs{Args: args}) {
					return
				}
			}
			if u := ev.GetDataInteractionCompleted().GetInteraction().Usage; u != nil {
				if !provider.Emit(ctx, events, &models.TokenUsage{
					InputTokens:           deref(u.TotalInputTokens),
					InputTokensCached:     deref(u.TotalCachedTokens),
					OutputTokens:          deref(u.TotalOutputTokens),
					OutputTokensReasoning: deref(u.TotalThoughtTokens),
				}) {
					return
				}
			}
			if errEv := ev.GetDataError(); errEv != nil {
				if !provider.Emit(ctx, events, &models.OutputErr{Err: "interaction error: " + deref(errEv.GetError().GetMessage())}) {
					return
				}
			}
		}

		if err := stream.Err(); err != nil {
			provider.Emit(ctx, events, &models.OutputErr{Err: fmt.Sprintf("stream error: %v", err)})
		}
	}()

	return events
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
				if t, ok := c.thoughts.Load(tc.CallId); ok {
					steps = append(steps, t.([]interactions.Step)...)
				}
				args := map[string]any{}
				_ = json.Unmarshal([]byte(tc.Args), &args)
				steps = append(steps, interactions.NewStep(interactions.FunctionCallStep{
					ID:        tc.CallId,
					Name:      tc.Name,
					Arguments: args,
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
