// Package gemini implements llm.Model using the Gemini Interactions API.
package gemini

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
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
	callID    string
	name      string
	startArgs string
	deltaArgs strings.Builder
	emitted   bool
}

type streamState struct {
	pendingThoughts   []interactions.Step
	committedUsage    models.TokenUsage
	hopUsage          *models.TokenUsage
	hasUsage          bool
	terminalCompleted bool

	// Buffers per-index function calls until step.stop (or conflicting step /
	// EOF) so OutputFnCall and OutputFnArgs are emitted contiguously without
	// interleaving across parallel calls or leaking stale state across hops.
	fnOrder []int
	fnCalls map[int]*pendingFnCall
}

func newStreamState() *streamState {
	return &streamState{
		fnCalls: make(map[int]*pendingFnCall),
	}
}

func (s *streamState) recordHopUsage(u *interactions.Usage) {
	if u == nil {
		return
	}
	tu := tokenUsageFromGemini(u)
	if tu.InputTokens == 0 && tu.InputTokensCached == 0 && tu.OutputTokens == 0 && tu.OutputTokensReasoning == 0 {
		return
	}
	s.hopUsage = tu
	s.hasUsage = true
}

func (s *streamState) commitHopUsage() {
	if s.hopUsage == nil {
		return
	}
	s.committedUsage.Add(*s.hopUsage)
	s.hopUsage = nil
}

func (s *streamState) totalUsage() *models.TokenUsage {
	if !s.hasUsage {
		return nil
	}
	tot := s.committedUsage
	if s.hopUsage != nil {
		tot.Add(*s.hopUsage)
	}
	return &tot
}

func (s *streamState) addFnCall(index int, call *pendingFnCall) {
	if s.fnCalls == nil {
		s.fnCalls = make(map[int]*pendingFnCall)
	}
	if _, exists := s.fnCalls[index]; !exists {
		s.fnOrder = append(s.fnOrder, index)
	}
	s.fnCalls[index] = call
}

func (s *streamState) flushFnCall(index int, emit func(models.Event) bool) bool {
	call, ok := s.fnCalls[index]
	if !ok {
		return true
	}
	delete(s.fnCalls, index)
	if call.emitted {
		return true
	}
	call.emitted = true
	if !emit(&models.OutputFnCall{CallId: call.callID, Name: call.name}) {
		return false
	}
	args := call.deltaArgs.String()
	if args == "" {
		args = call.startArgs
	}
	if args != "" {
		return emit(&models.OutputFnArgs{Args: args})
	}
	return true
}

func (s *streamState) flushAllFnCalls(emit func(models.Event) bool) bool {
	for _, idx := range s.fnOrder {
		if !s.flushFnCall(idx, emit) {
			return false
		}
	}
	s.fnOrder = nil
	clear(s.fnCalls)
	return true
}

func (s *streamState) resetHopSteps(emit func(models.Event) bool) bool {
	return s.flushAllFnCalls(emit)
}

func (s *streamState) handleInteractionStatus(status string, isCompletedEvent bool, emit func(models.Event) bool) (bool, error) {
	switch status {
	case string(interactions.InteractionSseEventInteractionStatusRequiresContinuation):
		if !s.resetHopSteps(emit) {
			return false, nil
		}
		s.commitHopUsage()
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
		stream := res.InteractionSSEStreamEvent
		if stream == nil {
			return errors.New("interaction error: empty response stream")
		}
		defer stream.Close()

		state := newStreamState()
		for stream.Next() {
			ok, err := c.handleSSEEvent(stream.Value(), emit, state)
			if err != nil {
				if u := state.totalUsage(); u != nil {
					_ = emit(u)
				}
				return err
			}
			if !ok {
				return nil
			}
		}

		if err := stream.Err(); err != nil {
			if u := state.totalUsage(); u != nil {
				_ = emit(u)
			}
			return fmt.Errorf("stream error: %w", err)
		}
		if !state.terminalCompleted {
			if u := state.totalUsage(); u != nil {
				_ = emit(u)
			}
			return errors.New("stream truncated: ended before interaction.completed")
		}
		if !state.flushAllFnCalls(emit) {
			return nil
		}
		if u := state.totalUsage(); u != nil {
			if !emit(u) {
				return nil
			}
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
	case interactions.InteractionSSEEventTypeStepStart:
		return c.handleStepStart(ev.GetDataStepStart(), emit, state)
	case interactions.InteractionSSEEventTypeStepDelta:
		if out := translateStepDelta(ev.GetDataStepDelta(), state); out != nil && !emit(out) {
			return false, nil
		}
	case interactions.InteractionSSEEventTypeStepStop:
		if stop := ev.GetDataStepStop(); stop != nil {
			if !state.flushFnCall(stop.Index, emit) {
				return false, nil
			}
		}
	case interactions.InteractionSSEEventTypeInteractionCompleted:
		if completed := ev.GetDataInteractionCompleted(); completed != nil {
			interaction := completed.GetInteraction()
			state.recordHopUsage(interaction.Usage)
			return state.handleInteractionStatus(string(interaction.Status), true, emit)
		}
	case interactions.InteractionSSEEventTypeInteractionStatusUpdate:
		if upd := ev.GetDataInteractionStatusUpdate(); upd != nil {
			state.recordHopUsage(upd.Usage)
			return state.handleInteractionStatus(string(upd.Status), false, emit)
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
		if len(state.fnCalls) > 0 && !state.flushAllFnCalls(emit) {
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
		if len(state.fnCalls) > 0 && !state.flushAllFnCalls(emit) {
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
	if _, exists := state.fnCalls[start.Index]; exists {
		if !state.flushAllFnCalls(emit) {
			return false, nil
		}
	}
	fc := start.GetStepFunctionCall()
	if fc == nil {
		return true, nil
	}
	if len(state.pendingThoughts) > 0 {
		c.thoughts.Put(fc.ID, state.pendingThoughts)
		state.pendingThoughts = nil
	}
	var startArgs string
	if len(fc.Arguments) > 0 {
		bs, err := json.Marshal(fc.Arguments, json.Deterministic(true))
		if err != nil {
			return false, fmt.Errorf("failed to marshal tool arguments for %s: %w", fc.Name, err)
		}
		startArgs = string(bs)
	}
	state.addFnCall(start.Index, &pendingFnCall{
		callID:    fc.ID,
		name:      fc.Name,
		startArgs: startArgs,
	})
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
			if call, ok := state.fnCalls[delta.Index]; ok {
				call.deltaArgs.WriteString(args)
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
			if text == "" {
				return
			}
			steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: textContent(text)}))
		},
		Assistant: func(text string) {
			if text == "" {
				return
			}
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
