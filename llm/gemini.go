package llm

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

// geminiClient implements Model backed by the Gemini Interactions streaming API.
// It caches thought signatures per function-call ID so subsequent turns can
// replay the thought steps required by the Interactions API.
type geminiClient struct {
	client   *genai.Client
	model    string
	thoughts thoughtCache[interactions.Step]
}

func newGeminiClient(s *setting.Settings) (*geminiClient, error) {
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      s.GeminiApiKey,
		HTTPOptions: genai.HTTPOptions{BaseURL: s.GeminiBaseURL},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create gemini client: %w", err)
	}
	return &geminiClient{client: client, model: s.GeminiModel}, nil
}

type pendingFnCall struct {
	index                   int
	callID, name, startArgs string
	deltaArgs               strings.Builder
}

type geminiStreamState struct {
	thoughts          *thoughtCache[interactions.Step]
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

func (s *geminiStreamState) addThoughtSignature(sig *string) {
	if sig != nil && *sig != "" {
		s.pendingThoughts = append(s.pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: sig}))
	}
}

func (s *geminiStreamState) emitFnCall(c *pendingFnCall) {
	s.emit(&models.OutputFnCall{CallId: c.callID, Name: c.name})
	if args := cmp.Or(c.deltaArgs.String(), c.startArgs); args != "" {
		s.emit(&models.OutputFnArgs{Args: args})
	}
}

func (s *geminiStreamState) fnCallIndex(index int) int {
	return slices.IndexFunc(s.fnCalls, func(c *pendingFnCall) bool { return c.index == index })
}

func (s *geminiStreamState) flushAllFnCalls() {
	for _, call := range s.fnCalls {
		s.emitFnCall(call)
	}
	s.fnCalls = nil
}

func (s *geminiStreamState) totalUsage() models.TokenUsage {
	tot := s.committedUsage
	tot.Add(s.hopUsage)
	return tot
}

func (s *geminiStreamState) handleInteractionStatus(status interactions.InteractionSseEventInteractionStatus, u *interactions.Usage, isCompletedEvent bool) error {
	if u != nil {
		tu := models.TokenUsage{
			InputTokens:           deref(u.TotalInputTokens),
			InputTokensCached:     deref(u.TotalCachedTokens),
			OutputTokens:          deref(u.TotalOutputTokens),
			OutputTokensReasoning: deref(u.TotalThoughtTokens),
		}
		if tu != (models.TokenUsage{}) {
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
func (c *geminiClient) GenerateStream(
	ctx context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
	emit func(models.Event),
) {
	steps := c.toSteps(messages)
	runStream(ctx, emit, func(send func(models.Event)) error {
		if len(steps) == 0 {
			return errors.New("no non-empty messages to send to Gemini API")
		}
		geminiTools, err := mapTools(tools, func(t *tool.Tool, params map[string]any) interactions.Tool {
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
			return err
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
		if joined := joinInstructions(instructions); joined != "" {
			body.SystemInstruction = new(joined)
		}
		req := operations.CreateInteractionRequest{
			Body: operations.NewCreateInteractionRequestBody(body),
		}
		res, err := c.client.Interactions.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("interaction error: %w", err)
		}
		stream := res.GetInteractionSSEStreamEvent()
		if stream == nil {
			return errors.New("interaction error: empty response stream")
		}

		state := geminiStreamState{thoughts: &c.thoughts, emit: send}
		defer func() {
			emitUsage(send, state.totalUsage())
		}()
		if err := drainStream(ctx, stream, func() error {
			return state.handleSSEEvent(stream.Value())
		}); err != nil {
			return err
		}
		if !state.terminalCompleted {
			return errors.New("stream truncated: ended before interaction.completed")
		}
		return nil
	})
}

func (s *geminiStreamState) handleSSEEvent(ev *interactions.InteractionSSEStreamEvent) error {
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
		delta := d.StepDelta.Delta
		switch {
		case delta.TextDelta != nil && delta.TextDelta.Text != "":
			s.emit(&models.OutputText{Text: delta.TextDelta.Text})
		case delta.ThoughtSummaryDelta != nil:
			if thought := delta.ThoughtSummaryDelta.GetContentText(); thought != nil && thought.Text != "" {
				s.emit(&models.OutputReasoning{Reasoning: thought.Text})
			}
		case delta.ThoughtSignatureDelta != nil:
			s.addThoughtSignature(delta.ThoughtSignatureDelta.Signature)
		case delta.ArgumentsDelta != nil:
			if args := deref(delta.ArgumentsDelta.Arguments); args != "" {
				if i := s.fnCallIndex(d.StepDelta.Index); i >= 0 {
					s.fnCalls[i].deltaArgs.WriteString(args)
				}
			}
		}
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

func (s *geminiStreamState) handleStepStart(start *interactions.StepStart) error {
	if start.Step.FunctionCallStep == nil || s.fnCallIndex(start.Index) >= 0 {
		s.flushAllFnCalls()
	}
	switch {
	case start.Step.ThoughtStep != nil:
		thought := start.Step.ThoughtStep
		s.addThoughtSignature(thought.Signature)
		for _, item := range thought.Summary {
			if item.TextContent != nil && item.TextContent.Text != "" {
				s.emit(&models.OutputReasoning{Reasoning: item.TextContent.Text})
			}
		}
	case start.Step.ModelOutputStep != nil:
		for _, item := range start.Step.ModelOutputStep.Content {
			if item.TextContent != nil && item.TextContent.Text != "" {
				s.emit(&models.OutputText{Text: item.TextContent.Text})
			}
		}
	case start.Step.FunctionCallStep != nil:
		fc := start.Step.FunctionCallStep
		if fc.ID == "" || fc.Name == "" {
			return nil
		}
		s.thoughts.put(fc.ID, s.pendingThoughts)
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

func textContent(text string) []interactions.Content {
	return []interactions.Content{interactions.NewContent(interactions.TextContent{Text: text})}
}

func (c *geminiClient) toSteps(messages []models.Message) []interactions.Step {
	steps := make([]interactions.Step, 0, len(messages))
	walkMessages(messages, messageHandler{
		requireLeadingUser: true,
		user: func(text string) {
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(text)}))
		},
		assistant: func(text string) {
			steps = append(steps, interactions.NewStep(interactions.ModelOutputStep{Content: textContent(text)}))
		},
		toolCalls: func(items []*models.ToolCall) {
			for _, tc := range items {
				steps = append(steps, c.thoughts.get(tc.CallId)...)
				steps = append(steps, interactions.NewStep(interactions.FunctionCallStep{
					ID:        tc.CallId,
					Name:      tc.Name,
					Arguments: parseToolArgsMap(tc.Args),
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
