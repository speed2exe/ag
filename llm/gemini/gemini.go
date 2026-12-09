// Package gemini implements llm.Model using the Gemini Interactions API.
package gemini

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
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
	thoughts provider.ThoughtCache[interactions.Step]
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

type pendingFnCall struct {
	index     int
	callID    string
	name      string
	startArgs string
	deltaArgs strings.Builder
}

type streamState struct {
	thoughts          *provider.ThoughtCache[interactions.Step]
	emit              func(models.Event)
	pendingThoughts   []interactions.Step
	committedUsage    models.TokenUsage
	hopUsage          models.TokenUsage
	hopEnded          bool
	terminalCompleted bool

	// Buffers per-index function calls in arrival order until step.stop (or
	// conflicting step / EOF) so OutputFnCall and OutputFnArgs are emitted
	// contiguously without interleaving across parallel calls or leaking stale
	// state across hops.
	fnCalls []*pendingFnCall
}

func (s *streamState) addThoughtSignature(sig *string) {
	if v := deref(sig); v != "" {
		s.pendingThoughts = append(s.pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(v)}))
	}
}

func (s *streamState) totalUsage() *models.TokenUsage {
	tot := s.committedUsage
	tot.Add(s.hopUsage)
	if tot.IsZero() {
		return nil
	}
	return &tot
}

func (s *streamState) emitFnCall(c *pendingFnCall) {
	s.emit(&models.OutputFnCall{CallId: c.callID, Name: c.name})
	if args := cmp.Or(c.deltaArgs.String(), c.startArgs); args != "" {
		s.emit(&models.OutputFnArgs{Args: args})
	}
}

func (s *streamState) fnCallIndex(index int) int {
	return slices.IndexFunc(s.fnCalls, func(c *pendingFnCall) bool { return c.index == index })
}

func (s *streamState) flushAllFnCalls() {
	for _, call := range s.fnCalls {
		s.emitFnCall(call)
	}
	s.fnCalls = nil
}

func (s *streamState) handleInteractionStatus(status interactions.InteractionSseEventInteractionStatus, u *interactions.Usage, isCompletedEvent bool) error {
	if u != nil {
		tu := models.TokenUsage{
			InputTokens:           deref(u.TotalInputTokens),
			InputTokensCached:     deref(u.TotalCachedTokens),
			OutputTokens:          deref(u.TotalOutputTokens),
			OutputTokensReasoning: deref(u.TotalThoughtTokens),
		}
		if !tu.IsZero() {
			s.hopUsage = tu
		}
	}
	switch status {
	case interactions.InteractionSseEventInteractionStatusRequiresContinuation:
		s.flushAllFnCalls()
		s.hopEnded = true
		s.terminalCompleted = false
	case interactions.InteractionSseEventInteractionStatusFailed,
		interactions.InteractionSseEventInteractionStatusCancelled,
		interactions.InteractionSseEventInteractionStatusIncomplete,
		interactions.InteractionSseEventInteractionStatusBudgetExceeded:
		return fmt.Errorf("interaction %s", status)
	default:
		if isCompletedEvent {
			s.flushAllFnCalls()
			s.terminalCompleted = true
		}
	}
	return nil
}

// GenerateStream streams a Gemini Interactions API response as models.Event values.
func (c *Client) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	steps := c.toSteps(messages)
	if len(steps) == 0 {
		return provider.ErrorStream(errors.New("no non-empty messages to send to Gemini API"))
	}
	geminiTools, err := provider.MapTools(tools, func(t *tool.Tool, params map[string]any) interactions.Tool {
		fn := interactions.Function{
			Name:       new(t.Name),
			Parameters: params,
		}
		if t.Description != "" {
			fn.Description = new(t.Description)
		}
		return interactions.NewTool(fn)
	})
	if err != nil {
		return provider.ErrorStream(err)
	}
	body := interactions.CreateModelInteraction{
		Model:  interactions.Model(c.model),
		Input:  new(interactions.NewInteractionsInput(steps)),
		Tools:  geminiTools,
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

	return provider.Stream(ctx, func(emit func(models.Event)) error {
		res, err := c.client.Interactions.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("interaction error: %w", err)
		}
		stream := res.GetInteractionSSEStreamEvent()
		if stream == nil {
			return errors.New("interaction error: empty response stream")
		}
		defer stream.Close()

		state := streamState{thoughts: &c.thoughts, emit: emit}
		defer func() { provider.EmitUsage(emit, state.totalUsage()) }()
		for ctx.Err() == nil && stream.Next() {
			if err := state.handleSSEEvent(stream.Value()); err != nil {
				return err
			}
		}

		if err := stream.Err(); err != nil {
			return fmt.Errorf("stream error: %w", err)
		}
		if !state.terminalCompleted {
			return errors.New("stream truncated: ended before interaction.completed")
		}
		return nil
	})
}

func (s *streamState) handleSSEEvent(ev *interactions.InteractionSSEStreamEvent) error {
	if ev == nil {
		return nil
	}
	d := ev.Data
	if s.hopEnded && (d.InteractionCreatedEvent != nil || d.StepStart != nil || d.StepDelta != nil || d.StepStop != nil) {
		s.committedUsage.Add(s.hopUsage)
		s.hopUsage = models.TokenUsage{}
		s.hopEnded = false
	}
	switch {
	case d.StepStart != nil:
		return s.handleStepStart(d.StepStart)
	case d.StepDelta != nil:
		s.handleStepDelta(d.StepDelta)
	case d.StepStop != nil:
		if i := s.fnCallIndex(d.StepStop.Index); i >= 0 {
			call := s.fnCalls[i]
			s.fnCalls = slices.Delete(s.fnCalls, i, i+1)
			s.emitFnCall(call)
		}
	case d.InteractionCompletedEvent != nil:
		interaction := d.InteractionCompletedEvent.Interaction
		return s.handleInteractionStatus(interaction.Status, interaction.Usage, true)
	case d.InteractionStatusUpdate != nil:
		upd := d.InteractionStatusUpdate
		return s.handleInteractionStatus(interactions.InteractionSseEventInteractionStatus(upd.Status), upd.Usage, false)
	case d.ErrorEvent != nil:
		errObj := d.ErrorEvent.Error
		msg := cmp.Or(deref(errObj.GetMessage()), deref(errObj.GetCode()), "unknown error")
		return fmt.Errorf("interaction error: %s", msg)
	}
	return nil
}

func (s *streamState) handleStepStart(start *interactions.StepStart) error {
	switch {
	case start.Step.ThoughtStep != nil:
		thought := start.Step.ThoughtStep
		s.flushAllFnCalls()
		s.addThoughtSignature(thought.Signature)
		for _, item := range thought.Summary {
			if item.TextContent != nil && item.TextContent.Text != "" {
				s.emit(&models.OutputReasoning{Reasoning: item.TextContent.Text})
			}
		}
	case start.Step.ModelOutputStep != nil:
		s.flushAllFnCalls()
		for _, item := range start.Step.ModelOutputStep.Content {
			if item.TextContent != nil && item.TextContent.Text != "" {
				s.emit(&models.OutputText{Text: item.TextContent.Text})
			}
		}
	default:
		if s.fnCallIndex(start.Index) >= 0 {
			s.flushAllFnCalls()
		}
		fc := start.Step.FunctionCallStep
		if fc == nil || fc.ID == "" || fc.Name == "" {
			return nil
		}
		s.thoughts.Put(fc.ID, s.pendingThoughts)
		s.pendingThoughts = nil
		var startArgs string
		if len(fc.Arguments) > 0 {
			bs, err := json.Marshal(fc.Arguments, json.Deterministic(true))
			if err != nil {
				return fmt.Errorf("failed to marshal tool arguments for %s: %w", fc.Name, err)
			}
			startArgs = string(bs)
		}
		s.fnCalls = append(s.fnCalls, &pendingFnCall{
			index:     start.Index,
			callID:    fc.ID,
			name:      fc.Name,
			startArgs: startArgs,
		})
	}
	return nil
}

func (s *streamState) handleStepDelta(delta *interactions.StepDelta) {
	d := delta.Delta
	switch {
	case d.TextDelta != nil && d.TextDelta.Text != "":
		s.emit(&models.OutputText{Text: d.TextDelta.Text})
	case d.ThoughtSummaryDelta != nil:
		if thought := d.ThoughtSummaryDelta.GetContentText(); thought != nil && thought.Text != "" {
			s.emit(&models.OutputReasoning{Reasoning: thought.Text})
		}
	case d.ThoughtSignatureDelta != nil:
		s.addThoughtSignature(d.ThoughtSignatureDelta.Signature)
	case d.ArgumentsDelta != nil:
		if args := deref(d.ArgumentsDelta.Arguments); args != "" {
			if i := s.fnCallIndex(delta.Index); i >= 0 {
				s.fnCalls[i].deltaArgs.WriteString(args)
			}
		}
	}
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
				steps = append(steps, c.thoughts.Get(tc.CallId)...)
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

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}
