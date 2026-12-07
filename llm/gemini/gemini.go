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

type thoughtCache = provider.ThoughtCache[interactions.Step]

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
	if s == nil {
		return nil, errors.New("settings cannot be nil")
	}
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

func (s *streamState) recordHopUsage(u *interactions.Usage) {
	if u == nil {
		return
	}
	tu := tokenUsageFromGemini(u)
	if tu.IsZero() {
		return
	}
	s.hopUsage = tu
}

func (s *streamState) beginHopIfEnded() {
	if !s.hopEnded {
		return
	}
	s.committedUsage.Add(s.hopUsage)
	s.hopUsage = models.TokenUsage{}
	s.hopEnded = false
}

func (s *streamState) totalUsage() *models.TokenUsage {
	tot := s.committedUsage
	tot.Add(s.hopUsage)
	if tot.IsZero() {
		return nil
	}
	return &tot
}

func (s *streamState) flushFnCall(index int, emit func(models.Event) bool) bool {
	i := slices.IndexFunc(s.fnCalls, func(c *pendingFnCall) bool { return c.index == index })
	if i < 0 {
		return true
	}
	call := s.fnCalls[i]
	s.fnCalls = slices.Delete(s.fnCalls, i, i+1)
	return provider.EmitFnCall(call.callID, call.name, cmp.Or(call.deltaArgs.String(), call.startArgs), emit)
}

func (s *streamState) flushAllFnCalls(emit func(models.Event) bool) bool {
	calls := s.fnCalls
	s.fnCalls = nil
	for _, call := range calls {
		if !provider.EmitFnCall(call.callID, call.name, cmp.Or(call.deltaArgs.String(), call.startArgs), emit) {
			return false
		}
	}
	return true
}

func (s *streamState) handleInteractionStatus(status string, u *interactions.Usage, isCompletedEvent bool, emit func(models.Event) bool) (bool, error) {
	s.recordHopUsage(u)
	switch status {
	case string(interactions.InteractionSseEventInteractionStatusRequiresContinuation):
		if !s.flushAllFnCalls(emit) {
			return false, nil
		}
		s.hopEnded = true
		s.terminalCompleted = false
	case string(interactions.InteractionSseEventInteractionStatusFailed),
		string(interactions.InteractionSseEventInteractionStatusCancelled),
		string(interactions.InteractionSseEventInteractionStatusIncomplete),
		string(interactions.InteractionSseEventInteractionStatusBudgetExceeded):
		return false, fmt.Errorf("interaction %s", status)
	default:
		if isCompletedEvent {
			if !s.flushAllFnCalls(emit) {
				return false, nil
			}
			s.terminalCompleted = true
		}
	}
	return true, nil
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
	geminiTools, err := toTools(tools)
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

	return provider.Stream(ctx, func(emit func(models.Event) bool) error {
		res, err := c.client.Interactions.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("interaction error: %w", err)
		}
		stream := res.GetInteractionSSEStreamEvent()
		if stream == nil {
			return errors.New("interaction error: empty response stream")
		}
		defer stream.Close()

		var state streamState
		defer func() {
			if u := state.totalUsage(); u != nil {
				_ = emit(u)
			}
		}()
		for stream.Next() {
			ok, err := c.handleSSEEvent(stream.Value(), emit, &state)
			if err != nil {
				return err
			}
			if !ok {
				return nil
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

func (c *Client) handleSSEEvent(
	ev *interactions.InteractionSSEStreamEvent,
	emit func(models.Event) bool,
	state *streamState,
) (bool, error) {
	if ev == nil {
		return true, nil
	}
	switch ev.Data.Type {
	case interactions.InteractionSSEEventTypeInteractionCreated:
		state.beginHopIfEnded()
	case interactions.InteractionSSEEventTypeStepStart:
		state.beginHopIfEnded()
		return c.handleStepStart(ev.GetDataStepStart(), emit, state)
	case interactions.InteractionSSEEventTypeStepDelta:
		state.beginHopIfEnded()
		if out := translateStepDelta(ev.GetDataStepDelta(), state); out != nil && !emit(out) {
			return false, nil
		}
	case interactions.InteractionSSEEventTypeStepStop:
		state.beginHopIfEnded()
		if stop := ev.GetDataStepStop(); stop != nil {
			if !state.flushFnCall(stop.Index, emit) {
				return false, nil
			}
		}
	case interactions.InteractionSSEEventTypeInteractionCompleted:
		if completed := ev.GetDataInteractionCompleted(); completed != nil {
			interaction := completed.GetInteraction()
			return state.handleInteractionStatus(string(interaction.Status), interaction.Usage, true, emit)
		}
	case interactions.InteractionSSEEventTypeInteractionStatusUpdate:
		if upd := ev.GetDataInteractionStatusUpdate(); upd != nil {
			return state.handleInteractionStatus(string(upd.Status), upd.Usage, false, emit)
		}
	case interactions.InteractionSSEEventTypeError:
		errObj := ev.GetDataError().GetError()
		msg := cmp.Or(deref(errObj.GetMessage()), deref(errObj.GetCode()), "unknown error")
		return false, fmt.Errorf("interaction error: %s", msg)
	}
	return true, nil
}

func (c *Client) handleStepStart(
	start *interactions.StepStart,
	emit func(models.Event) bool,
	state *streamState,
) (bool, error) {
	if start == nil {
		return true, nil
	}
	if thought := start.GetStepThought(); thought != nil {
		if !state.flushAllFnCalls(emit) {
			return false, nil
		}
		if sig := deref(thought.GetSignature()); sig != "" {
			state.pendingThoughts = append(state.pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(sig)}))
		}
		for _, item := range thought.GetSummary() {
			if item.TextContent != nil && item.TextContent.Text != "" {
				if !emit(&models.OutputReasoning{Reasoning: item.TextContent.Text}) {
					return false, nil
				}
			}
		}
		return true, nil
	}
	if mo := start.GetStepModelOutput(); mo != nil {
		if !state.flushAllFnCalls(emit) {
			return false, nil
		}
		for _, item := range mo.GetContent() {
			if item.TextContent != nil && item.TextContent.Text != "" {
				if !emit(&models.OutputText{Text: item.TextContent.Text}) {
					return false, nil
				}
			}
		}
		return true, nil
	}
	if slices.ContainsFunc(state.fnCalls, func(c *pendingFnCall) bool { return c.index == start.Index }) {
		if !state.flushAllFnCalls(emit) {
			return false, nil
		}
	}
	fc := start.GetStepFunctionCall()
	if fc == nil || fc.ID == "" || fc.Name == "" {
		return true, nil
	}
	c.thoughts.Put(fc.ID, state.pendingThoughts)
	state.pendingThoughts = nil
	var startArgs string
	if len(fc.Arguments) > 0 {
		bs, err := json.Marshal(fc.Arguments, json.Deterministic(true))
		if err != nil {
			return false, fmt.Errorf("failed to marshal tool arguments for %s: %w", fc.Name, err)
		}
		startArgs = string(bs)
	}
	state.fnCalls = append(state.fnCalls, &pendingFnCall{
		index:     start.Index,
		callID:    fc.ID,
		name:      fc.Name,
		startArgs: startArgs,
	})
	return true, nil
}

func tokenUsageFromGemini(u *interactions.Usage) models.TokenUsage {
	return models.TokenUsage{
		InputTokens:           deref(u.TotalInputTokens),
		InputTokensCached:     deref(u.TotalCachedTokens),
		OutputTokens:          deref(u.TotalOutputTokens),
		OutputTokensReasoning: deref(u.TotalThoughtTokens),
	}
}

func translateStepDelta(delta *interactions.StepDelta, state *streamState) models.Event {
	if delta == nil {
		return nil
	}
	switch delta.Delta.Type {
	case interactions.StepDeltaDataTypeText:
		if td := delta.GetDeltaText(); td != nil && td.Text != "" {
			return &models.OutputText{Text: td.Text}
		}
	case interactions.StepDeltaDataTypeThoughtSummary:
		if thought := delta.GetDeltaThoughtSummary().GetContentText(); thought != nil && thought.Text != "" {
			return &models.OutputReasoning{Reasoning: thought.Text}
		}
	case interactions.StepDeltaDataTypeThoughtSignature:
		if sig := deref(delta.GetDeltaThoughtSignature().GetSignature()); sig != "" {
			state.pendingThoughts = append(state.pendingThoughts, interactions.NewStep(interactions.ThoughtStep{Signature: new(sig)}))
		}
	case interactions.StepDeltaDataTypeArgumentsDelta:
		if args := deref(delta.GetDeltaArgumentsDelta().GetArguments()); args != "" {
			if i := slices.IndexFunc(state.fnCalls, func(c *pendingFnCall) bool { return c.index == delta.Index }); i >= 0 {
				state.fnCalls[i].deltaArgs.WriteString(args)
			}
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
				if t, ok := c.thoughts.Get(tc.CallId); ok {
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

func toTools(tools []*tool.Tool) ([]interactions.Tool, error) {
	res := make([]interactions.Tool, 0, len(tools))
	for _, t := range tools {
		params, err := provider.UnmarshalToolSchema[map[string]any](t)
		if err != nil {
			return nil, err
		}
		res = append(res, interactions.NewTool(interactions.Function{
			Name:        new(t.Name),
			Description: t.Description,
			Parameters:  params,
		}))
	}
	return res, nil
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}
