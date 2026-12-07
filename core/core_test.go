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

func TestFormatStepReminder(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 3, 4, 55, 0, 0, time.UTC)
	tests := []struct {
		name           string
		priorCtxId     string
		step, maxSteps int
		contextTokens  int
		now            time.Time
		want           string
		wantCompact    bool
	}{
		{
			name:          "unlimited steps without context or time",
			step:          3,
			maxSteps:      0,
			contextTokens: 0,
			want:          "<system-reminder>Agent loop step 3.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "early step with time and no context yet",
			step:          1,
			maxSteps:      32,
			contextTokens: 0,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Agent loop step 1/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "with prior context ID and time",
			priorCtxId:    "ctx-prior-1",
			step:          1,
			maxSteps:      32,
			contextTokens: 0,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Prior context ID: ctx-prior-1 | Agent loop step 1/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "with prior context ID and token count",
			priorCtxId:    "ctx-prior-2",
			step:          2,
			maxSteps:      32,
			contextTokens: 1500,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Prior context ID: ctx-prior-2 | Context: ~1.5k tokens | Agent loop step 2/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "small context token count renders exact integer",
			step:          2,
			maxSteps:      32,
			contextTokens: 850,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~850 tokens | Agent loop step 2/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "just above reminder threshold has no compact nudge",
			step:          26,
			maxSteps:      32,
			contextTokens: 31582,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~31.6k tokens | Agent loop step 26/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "at reminder threshold nudges compact",
			step:          27,
			maxSteps:      32,
			contextTokens: 42300,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~42.3k tokens | Agent loop step 27/32 (5 steps remaining after this one before a forced progress checkpoint). Consider calling `compact` to create a progress checkpoint soon.</system-reminder>",
			wantCompact:   true,
		},
		{
			name:          "one step remaining requires compact without extra format args",
			step:          31,
			maxSteps:      32,
			contextTokens: 85000,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~85.0k tokens | Agent loop step 31/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact:   true,
		},
		{
			name:          "at max steps requires compact",
			step:          32,
			maxSteps:      32,
			contextTokens: 1000,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~1.0k tokens | Agent loop step 32/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatStepReminder(tc.priorCtxId, tc.step, tc.maxSteps, tc.contextTokens, tc.now, true)
			if got != tc.want {
				t.Fatalf("formatStepReminder(%q, %d, %d, %d, %v) = %q, want %q", tc.priorCtxId, tc.step, tc.maxSteps, tc.contextTokens, tc.now, got, tc.want)
			}
			if strings.Contains(got, "%!(") {
				t.Fatalf("unexpected fmt formatting error in %q", got)
			}
			if strings.Contains(got, "compact") != tc.wantCompact {
				t.Fatalf("compact mention mismatch in %q (want %v)", got, tc.wantCompact)
			}
		})
	}
}

func TestAgentRunStepReminderPriorContextID(t *testing.T) {
	store := &memStore{}
	model := &fakeModel{
		callEvents: [][]models.Event{
			{&models.OutputText{Text: "first"}},
			{&models.OutputText{Text: "second"}},
			{&models.OutputText{Text: "missing"}},
		},
	}
	agent := &Agent{
		Model: model,
		Store: store,
	}

	drain := func(ch <-chan models.Event) {
		for range ch {
		}
	}
	lastReminder := func(callIdx int) string {
		msgs := model.calls[callIdx].messages
		rem, ok := msgs[len(msgs)-1].(*models.SystemReminder)
		if !ok {
			t.Fatalf("call %d last message = %T, want *models.SystemReminder", callIdx, msgs[len(msgs)-1])
		}
		return rem.Text
	}

	// 1. Fresh turn: no prior context ID.
	firstCtxID, stream := agent.Run(t.Context(), "", "turn 1")
	drain(stream)
	if rem := lastReminder(0); strings.Contains(rem, "Prior context ID:") {
		t.Fatalf("fresh turn reminder unexpectedly contained prior context ID: %q", rem)
	}

	// 2. Continuing from saved firstCtxID: reminder exposes Prior context ID.
	_, stream = agent.Run(t.Context(), firstCtxID, "turn 2")
	drain(stream)
	wantPart := "Prior context ID: " + firstCtxID
	if rem := lastReminder(1); !strings.Contains(rem, wantPart) {
		t.Fatalf("continuing turn reminder = %q, want substring %q", rem, wantPart)
	}

	// 3. Continuing from unknown context ID: LoadContext fails, so reminder omits it.
	_, stream = agent.Run(t.Context(), "does-not-exist", "turn 3")
	drain(stream)
	if rem := lastReminder(2); strings.Contains(rem, "Prior context ID:") {
		t.Fatalf("failed-load turn reminder unexpectedly contained prior context ID: %q", rem)
	}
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

	ctxID, stream := agent.Run(t.Context(), "missing-ctx", "hi")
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
	saved, ok := store.contexts[ctxID]
	if !ok || len(saved) != 2 {
		t.Fatalf("saved context = %+v, want [UserPrompt, AgentResponse]", saved)
	}
}

func TestRunToolLoopStepReminderTracksAndResetsContextSize(t *testing.T) {
	noopTool := &tool.Tool{
		Name: "noop",
		Call: func(context.Context, []byte) ([]byte, error) {
			return []byte("ok"), nil
		},
	}
	compactTool := &tool.Tool{
		Name: "compact",
		Call: func(ctx context.Context, _ []byte) ([]byte, error) {
			RequestCompact(ctx, "")
			return []byte("compacting"), nil
		},
	}

	model := &fakeModel{
		callEvents: [][]models.Event{
			// Step 1: emits usage + noop tool call.
			{
				&models.OutputFnCall{CallId: "c1", Name: "noop"},
				&models.OutputFnArgs{Args: "{}"},
				&models.TokenUsage{InputTokens: 12345},
			},
			// Step 2: emits larger usage + requests compaction.
			{
				&models.OutputFnCall{CallId: "c2", Name: "compact"},
				&models.OutputFnArgs{Args: "{}"},
				&models.TokenUsage{InputTokens: 25600},
			},
			// Compaction summarization call.
			{
				&models.OutputText{Text: "# Compacted summary"},
			},
			// Post-compaction step 1: finishes turn.
			{
				&models.OutputText{Text: "done"},
			},
		},
	}

	events := make(chan models.Event, 64)
	runner := &turnRunner{
		agent: &Agent{
			Model:                   model,
			Tools:                   []*tool.Tool{noopTool, compactTool},
			Instructions:            []string{"inst"},
			MaxStepsAfterUserPrompt: 10,
		},
		events:   events,
		messages: []models.Message{&models.UserPrompt{Text: "hello"}},
	}
	runner.runToolLoop(t.Context())

	if len(model.calls) != 4 {
		t.Fatalf("expected 4 model calls, got %d", len(model.calls))
	}

	reminderText := func(callIdx int) string {
		msgs := model.calls[callIdx].messages
		rem, ok := msgs[len(msgs)-1].(*models.SystemReminder)
		if !ok {
			t.Fatalf("call %d last message = %T, want *models.SystemReminder", callIdx, msgs[len(msgs)-1])
		}
		return rem.Text
	}

	step1 := reminderText(0)
	if !strings.Contains(step1, "Now: ") || strings.Contains(step1, "Context:") || !strings.Contains(step1, "Agent loop step 1/10.") {
		t.Fatalf("unexpected step 1 reminder: %q", step1)
	}

	step2 := reminderText(1)
	if !strings.Contains(step2, "Now: ") || !strings.Contains(step2, "Context: ~12.3k tokens") || !strings.Contains(step2, "Agent loop step 2/10.") {
		t.Fatalf("unexpected step 2 reminder: %q", step2)
	}

	postCompact := reminderText(3)
	if !strings.Contains(postCompact, "Now: ") || strings.Contains(postCompact, "Context:") || !strings.Contains(postCompact, "Agent loop step 1/10.") {
		t.Fatalf("unexpected post-compaction reminder: %q", postCompact)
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
		events: events,
	}
	summary, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		history,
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
		events: events,
	}
	_, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		[]models.Message{&models.UserPrompt{Text: "hello"}},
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
			events:     events,
			messages:   history,
			compactReq: compactRequest{requested: true},
		}
		outcome, ok := runner.maybeCompactMessages(t.Context(), 1, runner.agent.MaxStepsAfterUserPrompt)
		compacted := outcome == compactSucceeded
		if !ok || !compacted {
			t.Fatalf("got compacted=%v ok=%v, want true, true", compacted, ok)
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
			events:   events,
			messages: history,
		}
		outcome, ok := runner.maybeCompactMessages(t.Context(), 5, runner.agent.MaxStepsAfterUserPrompt)
		compacted := outcome == compactSucceeded
		if !ok || !compacted {
			t.Fatalf("got compacted=%v ok=%v, want true, true", compacted, ok)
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
	_, ch := agent.Run(t.Context(), "ctx-err", "hi")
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
	_, stream := agent.Run(t.Context(), "prior-1", "turn 2")
	for range stream {
	}

	if !checks.priorAllowed || !checks.subPrevAllowed || !checks.mintedAllowed || checks.unrelatedAllowed {
		t.Fatalf("unexpected scope checks: %+v", checks)
	}
	if IsTurnContextAllowed(t.Context(), "prior-1") {
		t.Fatal("expected bare context without active turn not to allow any context")
	}
}

func TestFormatStepStatusOmitsCompactWithoutTool(t *testing.T) {
	got := formatStepStatus(31, 32, false)
	want := "Agent loop step 31/32."
	if got != want {
		t.Fatalf("formatStepStatus(31, 32, false) = %q, want %q", got, want)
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
	collector, ok := runner.runModelStep(ctx, []models.Message{&models.UserPrompt{Text: "hi"}})
	if ok {
		t.Fatalf("runModelStep returned ok=true after cancellation, want false (messages=%+v)", collector.messages)
	}
	if len(collector.messages) != 0 {
		t.Fatalf("expected no finalized messages after cancellation, got %+v", collector.messages)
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
	newCtxID, stream := agent.Run(ctx, "missing", "hello")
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
	if _, saved := store.contexts[newCtxID]; saved {
		t.Fatalf("unexpectedly persisted context %s on cancellation during initial Spin", newCtxID)
	}
	if len(model.calls) != 0 {
		t.Fatalf("expected 0 model calls, got %d", len(model.calls))
	}
}

func TestManualCompactFailureAtThresholdBacksOffAutoCompact(t *testing.T) {
	t.Run("maybeCompactMessages outcome", func(t *testing.T) {
		makeRunner := func() *turnRunner {
			return &turnRunner{
				agent: &Agent{
					Model: &fakeModel{events: []models.Event{&models.OutputErr{Err: "compact failed"}}},
				},
				events:     make(chan models.Event, 16),
				messages:   []models.Message{&models.UserPrompt{Text: "task"}},
				compactReq: compactRequest{requested: true},
			}
		}

		if outcome, ok := makeRunner().maybeCompactMessages(t.Context(), 4, 5); !ok || outcome != compactAutoFailed {
			t.Fatalf("at threshold: got (%v, %v), want (%v, true)", outcome, ok, compactAutoFailed)
		}
		if outcome, ok := makeRunner().maybeCompactMessages(t.Context(), 2, 5); !ok || outcome != compactNotNeeded {
			t.Fatalf("before threshold: got (%v, %v), want (%v, true)", outcome, ok, compactNotNeeded)
		}
	})

	t.Run("runToolLoop backs off reminder instead of looping MUST compact", func(t *testing.T) {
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
				// Step 1/3: noop
				{&models.OutputFnCall{CallId: "c1", Name: "noop"}},
				// Step 2/3 (MUST compact): calls compact
				{&models.OutputFnCall{CallId: "c2", Name: models.CompactToolName}},
				// Manual compaction fails
				{&models.OutputErr{Err: "compact boom"}},
				// Step 3/5 (backed off): finishes turn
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

		if len(model.calls) != 4 {
			t.Fatalf("expected 4 model calls, got %d", len(model.calls))
		}
		lastMsgs := model.calls[3].messages
		rem, ok := lastMsgs[len(lastMsgs)-1].(*models.SystemReminder)
		if !ok {
			t.Fatalf("last call message = %T, want *models.SystemReminder", lastMsgs[len(lastMsgs)-1])
		}
		if !strings.Contains(rem.Text, "Agent loop step 3/5") || strings.Contains(rem.Text, "You MUST call") {
			t.Fatalf("expected backed-off step 3/5 reminder without MUST compact, got %q", rem.Text)
		}
	})
}
