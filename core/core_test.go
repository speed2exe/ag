package core

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

type recordedCall struct {
	instructions []string
	tools        []*tool.Tool
	messages     []models.Message
}

type fakeModel struct {
	calls      []recordedCall
	events     []models.Event
	callEvents [][]models.Event
}

func (f *fakeModel) GenerateStream(
	_ context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	callIdx := len(f.calls)
	f.calls = append(f.calls, recordedCall{
		instructions: slices.Clone(instructions),
		tools:        slices.Clone(tools),
		messages:     slices.Clone(messages),
	})
	events := f.events
	if callIdx < len(f.callEvents) {
		events = f.callEvents[callIdx]
	}
	ch := make(chan models.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

type memStore struct {
	contexts map[string][]models.Message
	loadErr  error
}

func (m *memStore) LoadContext(id string) ([]models.Message, error) {
	if m.loadErr != nil {
		return nil, m.loadErr
	}
	msgs, ok := m.contexts[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return slices.Clone(msgs), nil
}

func (m *memStore) SaveContext(id string, messages []models.Message) error {
	if m.contexts == nil {
		m.contexts = make(map[string][]models.Message)
	}
	m.contexts[id] = slices.Clone(messages)
	return nil
}

func TestAgentRunPersistsAndEmitsLoadWarning(t *testing.T) {
	store := &memStore{loadErr: errors.New("boom")}
	model := &fakeModel{
		events: []models.Event{&models.OutputText{Text: "hello back"}},
	}
	agent := &Agent{
		Model:        model,
		Store:        store,
		Instructions: []string{"sys"},
	}

	stream, contextID := agent.Run(t.Context(), "missing-ctx", "hi")
	var gotWarn bool
	var gotText string
	for ev := range stream {
		switch e := ev.(type) {
		case *models.Log:
			if e.Kind == models.LogWarn && strings.Contains(e.Text, "missing-ctx") {
				gotWarn = true
			}
		case *models.OutputText:
			gotText += e.Text
		}
	}
	if !gotWarn {
		t.Fatal("expected LogWarn event on LoadContext failure")
	}
	if gotText != "hello back" {
		t.Fatalf("gotText = %q, want %q", gotText, "hello back")
	}
	saved, ok := store.contexts[contextID()]
	if !ok || len(saved) != 2 {
		t.Fatalf("saved context = %+v, want [UserPrompt, AgentResponse]", saved)
	}
}

func TestSummarizeMessagesWithPromptPreservesCachePrefix(t *testing.T) {
	instructions := []string{"system rule 1", "system rule 2"}
	tools := []*tool.Tool{{Name: "bash"}, {Name: "compact"}}
	history := []models.Message{&models.UserPrompt{Text: "hello"}}

	model := &fakeModel{
		events: []models.Event{&models.OutputText{Text: "# Summary\nDone."}},
	}
	events := make(chan models.Event, 16)

	runner := &turnRunner{
		agent: &Agent{
			Model:        model,
			Tools:        tools,
			Instructions: instructions,
		},
		events:   events,
		messages: history,
	}
	summary, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		"summarize now",
		"start",
		"end",
	)
	if err != nil {
		t.Fatalf("summarizeMessagesWithPrompt returned unexpected error: %v", err)
	}
	if summary.Text != "# Summary\nDone." {
		t.Fatalf("summary.Text = %q, want %q", summary.Text, "# Summary\nDone.")
	}
	if len(model.calls) != 1 {
		t.Fatalf("expected 1 model call, got %d", len(model.calls))
	}
	call := model.calls[0]
	if !slices.Equal(call.instructions, instructions) {
		t.Fatalf("instructions = %v, want %v", call.instructions, instructions)
	}
	if !slices.Equal(call.tools, tools) {
		t.Fatalf("tools = %v, want %v", call.tools, tools)
	}
	if len(call.messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(call.messages))
	}
}

func TestSummarizeMessagesWithPromptRejectsEmptyOutput(t *testing.T) {
	model := &fakeModel{
		events: []models.Event{&models.OutputFnCall{CallId: "1", Name: "bash"}},
	}
	events := make(chan models.Event, 16)

	runner := &turnRunner{
		agent: &Agent{
			Model:        model,
			Tools:        []*tool.Tool{{Name: "bash"}},
			Instructions: []string{"sys"},
		},
		events:   events,
		messages: []models.Message{&models.UserPrompt{Text: "hello"}},
	}
	_, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		"summarize now",
		"start",
		"end",
	)
	if err == nil {
		t.Fatal("expected error for empty summarization output, got nil")
	}
}

func TestMaybeCompactMessagesForwardsInstructionsAndTools(t *testing.T) {
	instructions := []string{"inst"}
	tools := []*tool.Tool{{Name: "bash"}}
	history := []models.Message{
		&models.UserPrompt{Text: "task"},
		&models.AgentResponse{Text: "working"},
	}

	t.Run("requested compact", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Compacted"}},
		}
		events := make(chan models.Event, 16)

		runner := &turnRunner{
			agent: &Agent{
				Model:                   model,
				Tools:                   tools,
				Instructions:            instructions,
				MaxStepsAfterUserPrompt: 5,
			},
			events:              events,
			messages:            history,
			compactReq:          compactRequest{requested: true},
			step:                1,
			nextAutoCompactStep: 5,
		}
		if ok := runner.maybeCompactMessages(t.Context()); !ok {
			t.Fatal("maybeCompactMessages returned false")
		}
		if runner.step != 0 || runner.nextAutoCompactStep != 5 {
			t.Fatalf("post-compact step=%d nextAutoCompactStep=%d, want 0, 5", runner.step, runner.nextAutoCompactStep)
		}
		if len(runner.messages) != 2 {
			t.Fatalf("len(runner.messages) = %d, want 2", len(runner.messages))
		}
		if !slices.Equal(model.calls[0].instructions, instructions) || !slices.Equal(model.calls[0].tools, tools) {
			t.Fatalf("compact call did not preserve instructions/tools")
		}
	})

	t.Run("max steps checkpoint", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Progress checkpoint"}},
		}
		events := make(chan models.Event, 16)

		runner := &turnRunner{
			agent: &Agent{
				Model:                   model,
				Tools:                   tools,
				Instructions:            instructions,
				MaxStepsAfterUserPrompt: 5,
			},
			events:              events,
			messages:            history,
			step:                5,
			nextAutoCompactStep: 5,
		}
		if ok := runner.maybeCompactMessages(t.Context()); !ok {
			t.Fatal("maybeCompactMessages returned false")
		}
		if runner.step != 0 || runner.nextAutoCompactStep != 5 {
			t.Fatalf("post-checkpoint step=%d nextAutoCompactStep=%d, want 0, 5", runner.step, runner.nextAutoCompactStep)
		}
		if len(runner.messages) != 2 {
			t.Fatalf("len(runner.messages) = %d, want 2", len(runner.messages))
		}
		if !slices.Equal(model.calls[0].instructions, instructions) || !slices.Equal(model.calls[0].tools, tools) {
			t.Fatalf("checkpoint call did not preserve instructions/tools")
		}
	})
}

func TestRunToolLoopAbortsOnOutputErr(t *testing.T) {
	toolCalled := false
	dummyTool := &tool.Tool{
		Name: "dummy",
		Call: func(context.Context, []byte) ([]byte, error) {
			toolCalled = true
			return []byte(`{"ok":true}`), nil
		},
	}
	const streamErr = "upstream stream aborted"
	model := &fakeModel{
		callEvents: [][]models.Event{
			{
				&models.OutputFnCall{CallId: "c1", Name: "dummy"},
				&models.OutputFnArgs{Args: `{}`},
				&models.OutputErr{Err: streamErr},
			},
		},
	}

	agent := &Agent{
		Model: model,
		Tools: []*tool.Tool{dummyTool},
	}
	ch, _ := agent.Run(t.Context(), "ctx-err", "hi")
	var gotErr string
	for ev := range ch {
		if oe, ok := ev.(*models.OutputErr); ok {
			gotErr = oe.Err
		}
	}
	if toolCalled {
		t.Fatalf("expected tool NOT to be executed after OutputErr")
	}
	if gotErr != streamErr {
		t.Fatalf("gotErr = %q, want %q", gotErr, streamErr)
	}
}

func TestMaybeSummarizeBeforeUserPromptPreservesAnchor(t *testing.T) {
	model := &fakeModel{
		events: []models.Event{&models.OutputErr{Err: "summarize failed"}},
	}
	events := make(chan models.Event, 16)
	runner := &turnRunner{
		agent: &Agent{
			Model:                       model,
			MaxMessagesBeforeUserPrompt: 2,
		},
		events: events,
		messages: []models.Message{
			&models.UserPrompt{Text: "initial request"},
			&models.AgentResponse{Text: "step 1"},
			&models.AgentResponse{Text: "step 2"},
			&models.AgentResponse{Text: "step 3"},
		},
	}
	ok := runner.maybeSummarizeBeforeUserPrompt(t.Context())
	if !ok {
		t.Fatalf("expected fallback trim to succeed on non-cancel error")
	}
	if len(runner.messages) != 3 {
		t.Fatalf("len(runner.messages) = %d, want 3 (anchor + 2 tail messages)", len(runner.messages))
	}
	up, isUser := runner.messages[0].(*models.UserPrompt)
	if !isUser || up.Text != "initial request" {
		t.Fatalf("messages[0] = %#v, want initial UserPrompt anchor", runner.messages[0])
	}
}

func TestTurnRunnerEmitRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	events := make(chan models.Event, 4)
	r := &turnRunner{events: events}
	for range 20 {
		if r.emit(ctx, &models.Spin{}) {
			t.Fatal("emit returned true on already-canceled context")
		}
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events emitted, got %d", len(events))
	}
}

func TestMaybeSummarizeBeforeUserPromptTrailingMessageRetention(t *testing.T) {
	t.Run("retains trailing AgentResponse", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Summary"}},
		}
		events := make(chan models.Event, 16)
		trailing := &models.AgentResponse{Text: "which option do you prefer?"}
		runner := &turnRunner{
			agent: &Agent{
				Model:                       model,
				MaxMessagesBeforeUserPrompt: 2,
			},
			events: events,
			messages: []models.Message{
				&models.UserPrompt{Text: "first"},
				&models.AgentResponse{Text: "ack"},
				trailing,
			},
		}
		if ok := runner.maybeSummarizeBeforeUserPrompt(t.Context()); !ok {
			t.Fatal("expected maybeSummarizeBeforeUserPrompt to succeed")
		}
		if len(runner.messages) != 2 {
			t.Fatalf("len(runner.messages) = %d, want 2", len(runner.messages))
		}
		if sum, ok := runner.messages[0].(*models.Summary); !ok || sum.Text != "# Summary" {
			t.Fatalf("messages[0] = %#v, want Summary", runner.messages[0])
		}
		if got, ok := runner.messages[1].(*models.AgentResponse); !ok || got != trailing {
			t.Fatalf("messages[1] = %#v, want trailing AgentResponse", runner.messages[1])
		}
		if len(runner.recorded) != 1 {
			t.Fatalf("len(runner.recorded) = %d, want 1 (summary only)", len(runner.recorded))
		}
	})

	t.Run("drops trailing non-AgentResponse such as ToolCalls", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Summary"}},
		}
		events := make(chan models.Event, 16)
		runner := &turnRunner{
			agent: &Agent{
				Model:                       model,
				MaxMessagesBeforeUserPrompt: 2,
			},
			events: events,
			messages: []models.Message{
				&models.UserPrompt{Text: "first"},
				&models.AgentResponse{Text: "running tool"},
				&models.ToolCalls{Items: []*models.ToolCall{{CallId: "1", Name: "bash", Result: "ok"}}},
			},
		}
		if ok := runner.maybeSummarizeBeforeUserPrompt(t.Context()); !ok {
			t.Fatal("expected maybeSummarizeBeforeUserPrompt to succeed")
		}
		if len(runner.messages) != 1 {
			t.Fatalf("len(runner.messages) = %d, want 1 (trailing ToolCalls dropped)", len(runner.messages))
		}
		if sum, ok := runner.messages[0].(*models.Summary); !ok || sum.Text != "# Summary" {
			t.Fatalf("messages[0] = %#v, want Summary", runner.messages[0])
		}
		if len(runner.recorded) != 1 {
			t.Fatalf("len(runner.recorded) = %d, want 1 (summary only)", len(runner.recorded))
		}
	})
}

func TestTurnContextScopeSeedingAndIsolation(t *testing.T) {
	subOut, err := json.Marshal(models.AgentOutput{ContextId: "sub-from-prev-turn", LastResponseText: "done"})
	if err != nil {
		t.Fatalf("marshal AgentOutput: %v", err)
	}
	store := &memStore{
		contexts: map[string][]models.Message{
			"prior-1": {
				&models.UserPrompt{Text: "turn 1"},
				&models.ToolCalls{Items: []*models.ToolCall{
					{CallId: "c1", Name: models.AgentToolName, Args: `{"prompt":"sub"}`, Result: string(subOut)},
				}},
				&models.AgentResponse{Text: "ok"},
			},
			"unrelated": {
				&models.UserPrompt{Text: "secret"},
			},
		},
	}

	var checks struct {
		priorAllowed     bool
		subPrevAllowed   bool
		unrelatedAllowed bool
		mintedAllowed    bool
	}
	probeTool := &tool.Tool{
		Name: "probe",
		Call: func(ctx context.Context, _ []byte) ([]byte, error) {
			checks.priorAllowed = IsTurnContextAllowed(ctx, "prior-1")
			checks.subPrevAllowed = IsTurnContextAllowed(ctx, "sub-from-prev-turn")
			checks.unrelatedAllowed = IsTurnContextAllowed(ctx, "unrelated")
			AllowTurnContext(ctx, "minted-this-turn")
			checks.mintedAllowed = IsTurnContextAllowed(ctx, "minted-this-turn")
			return []byte("ok"), nil
		},
	}

	model := &fakeModel{
		callEvents: [][]models.Event{
			{&models.OutputFnCall{CallId: "p1", Name: "probe"}},
			{&models.OutputText{Text: "done"}},
		},
	}
	agent := &Agent{
		Model: model,
		Store: store,
		Tools: []*tool.Tool{probeTool},
	}
	stream, _ := agent.Run(t.Context(), "prior-1", "turn 2")
	for range stream {
	}

	if !checks.priorAllowed || !checks.subPrevAllowed || !checks.mintedAllowed || checks.unrelatedAllowed {
		t.Fatalf("unexpected scope checks: %+v", checks)
	}
	if IsTurnContextAllowed(t.Context(), "prior-1") {
		t.Fatal("expected bare context without active turn not to allow any context")
	}
}

func TestExecuteToolCallRecoversPanic(t *testing.T) {
	tools := map[string]*tool.Tool{
		"boom": {
			Name: "boom",
			Call: func(context.Context, []byte) ([]byte, error) { panic("kaboom") },
		},
	}
	got := executeToolCall(t.Context(), tools, &models.ToolCall{CallId: "1", Name: "boom", Args: "{}"})
	if !strings.Contains(got, "panic: kaboom") {
		t.Fatalf("executeToolCall = %q, want panic error message", got)
	}
}

type funcModel func(ctx context.Context, instructions []string, tools []*tool.Tool, messages []models.Message) <-chan models.Event

func (f funcModel) GenerateStream(ctx context.Context, instructions []string, tools []*tool.Tool, messages []models.Message) <-chan models.Event {
	return f(ctx, instructions, tools, messages)
}

func TestRunModelStepCanceledStreamDiscardsPartial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan models.Event)
	emitted := make(chan struct{})
	go func() {
		<-events
		cancel()
		close(emitted)
	}()

	model := funcModel(func(callCtx context.Context, _ []string, _ []*tool.Tool, _ []models.Message) <-chan models.Event {
		ch := make(chan models.Event)
		go func() {
			defer close(ch)
			ch <- &models.OutputText{Text: "partial"}
			<-emitted
			<-callCtx.Done()
		}()
		return ch
	})

	runner := &turnRunner{
		agent:  &Agent{Model: model},
		events: events,
	}
	collector := runner.runModelStep(ctx, []models.Message{&models.UserPrompt{Text: "hi"}})
	if collector != nil {
		t.Fatalf("runModelStep returned non-nil collector after cancellation (messages=%+v)", collector.messages)
	}
}

func TestAgentRunCancelDuringInitialSpinDoesNotPersist(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := &memStore{loadErr: errors.New("not found")}
	model := &fakeModel{events: []models.Event{&models.OutputText{Text: "unexpected"}}}
	agent := &Agent{Model: model, Store: store}

	// LoadContext error emits LogWarn into the 1-buffered events channel,
	// causing the subsequent initial Spin emit to block until cancelled.
	stream, contextID := agent.Run(ctx, "missing", "hello")
	deadline := time.Now().Add(time.Second)
	for len(stream) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(5 * time.Millisecond)
	cancel()

	var gotWarn, gotSpin bool
	for ev := range stream {
		switch ev.(type) {
		case *models.Log:
			gotWarn = true
		case *models.Spin:
			gotSpin = true
		}
	}
	if !gotWarn {
		t.Fatal("expected LogWarn before cancellation")
	}
	if gotSpin {
		t.Fatal("expected initial Spin not to be emitted after cancellation")
	}
	if gotID := contextID(); gotID != "" || len(store.contexts) != 0 {
		t.Fatalf("unexpectedly persisted context %q (%d stored) on cancellation during initial Spin", gotID, len(store.contexts))
	}
	if len(model.calls) != 0 {
		t.Fatalf("expected 0 model calls, got %d", len(model.calls))
	}
}

func TestManualCompactFailureAtThresholdBacksOffAutoCompact(t *testing.T) {
	t.Run("maybeCompactMessages backoff", func(t *testing.T) {
		makeRunner := func(step int) *turnRunner {
			return &turnRunner{
				agent: &Agent{
					Model:                   &fakeModel{events: []models.Event{&models.OutputErr{Err: "compact failed"}}},
					MaxStepsAfterUserPrompt: 5,
				},
				events:              make(chan models.Event, 16),
				messages:            []models.Message{&models.UserPrompt{Text: "task"}},
				compactReq:          compactRequest{requested: true},
				step:                step,
				nextAutoCompactStep: 5,
			}
		}

		atThreshold := makeRunner(4)
		if !atThreshold.maybeCompactMessages(t.Context()) || atThreshold.nextAutoCompactStep != 9 {
			t.Fatalf("at threshold: nextAutoCompactStep=%d, want 9", atThreshold.nextAutoCompactStep)
		}
		beforeThreshold := makeRunner(2)
		if !beforeThreshold.maybeCompactMessages(t.Context()) || beforeThreshold.nextAutoCompactStep != 5 {
			t.Fatalf("before threshold: nextAutoCompactStep=%d, want 5", beforeThreshold.nextAutoCompactStep)
		}
	})

	t.Run("runToolLoop backs off auto-compaction after manual failure at threshold", func(t *testing.T) {
		noopTool := &tool.Tool{
			Name: "noop",
			Call: func(context.Context, []byte) ([]byte, error) { return []byte("ok"), nil },
		}
		compactTool := &tool.Tool{
			Name: models.CompactToolName,
			Call: func(ctx context.Context, _ []byte) ([]byte, error) {
				RequestCompact(ctx, "")
				return []byte("scheduled"), nil
			},
		}
		model := &fakeModel{
			callEvents: [][]models.Event{
				// Step 1: noop
				{&models.OutputFnCall{CallId: "c1", Name: "noop"}},
				// Step 2 (threshold = 3-1): calls compact
				{&models.OutputFnCall{CallId: "c2", Name: models.CompactToolName}},
				// Manual compaction fails -> nextAutoCompactStep backs off from 3 to 5
				{&models.OutputErr{Err: "compact boom"}},
				// Step 3: noop (without backoff, completedSteps=3 would trigger auto-compact before step 4)
				{&models.OutputFnCall{CallId: "c3", Name: "noop"}},
				// Step 4: finishes turn directly without triggering auto-compaction
				{&models.OutputText{Text: "done"}},
			},
		}
		runner := &turnRunner{
			agent: &Agent{
				Model:                   model,
				Tools:                   []*tool.Tool{noopTool, compactTool},
				MaxStepsAfterUserPrompt: 3,
			},
			events:   make(chan models.Event, 64),
			messages: []models.Message{&models.UserPrompt{Text: "go"}},
		}
		runner.runToolLoop(t.Context())

		if len(model.calls) != 5 {
			t.Fatalf("expected 5 model calls (no immediate auto-compact at step 3), got %d", len(model.calls))
		}
		lastMsgs := model.calls[4].messages
		if _, ok := lastMsgs[len(lastMsgs)-1].(*models.ToolCalls); !ok {
			t.Fatalf("expected step 4 to end with ToolCalls (not summary prompt), got %T", lastMsgs[len(lastMsgs)-1])
		}
	})
}
