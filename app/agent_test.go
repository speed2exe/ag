package app

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

type recordedCall struct {
	instructions []string
	tools        []*tool.Tool
	messages     []models.Message
	opts         llm.GenerateOptions
}

type fakeModel struct {
	calls      []recordedCall
	events     []models.Event
	callEvents [][]models.Event
}

func newFakeModel(evs ...models.Event) *fakeModel { return &fakeModel{events: evs} }

func (f *fakeModel) GenerateStream(
	_ context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
	opts llm.GenerateOptions,
	emit func(models.Event),
) {
	callIdx := len(f.calls)
	f.calls = append(f.calls, recordedCall{
		instructions: slices.Clone(instructions),
		tools:        slices.Clone(tools),
		messages:     slices.Clone(messages),
		opts:         opts,
	})
	events := f.events
	if callIdx < len(f.callEvents) {
		events = f.callEvents[callIdx]
	}
	for _, ev := range events {
		emit(ev)
	}
}

func newRunner(agent *Agent, msgs ...models.Message) *turnRunner {
	return &turnRunner{agent: agent, onEvent: func(models.Event) {}, messages: msgs}
}

type memStore struct {
	contexts       map[string][]models.Message
	summaries      map[string]string
	loadErr        error
	loadSummaryErr error
	saveSummaryErr error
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

func (m *memStore) LoadContextSummary(id string) (string, error) {
	if m.loadSummaryErr != nil {
		return "", m.loadSummaryErr
	}
	return m.summaries[id], nil
}

func (m *memStore) SaveContextSummary(id, summary string) error {
	if m.saveSummaryErr != nil {
		return m.saveSummaryErr
	}
	if m.summaries == nil {
		m.summaries = make(map[string]string)
	}
	if _, exists := m.summaries[id]; !exists {
		m.summaries[id] = summary
	}
	return nil
}

func TestAgentRunPersistsAndEmitsLoadWarning(t *testing.T) {
	store := &memStore{loadErr: errors.New("boom")}
	model := newFakeModel(&models.OutputText{Text: "hello back"})
	agent := &Agent{
		Model:        model,
		Store:        store,
		Instructions: []string{"sys"},
	}

	var gotWarn bool
	var gotText string
	contextID := agent.Run(t.Context(), "missing-ctx", "hi", func(ev models.Event) {
		switch e := ev.(type) {
		case *models.Log:
			if e.Warn && strings.Contains(e.Text, "missing-ctx") {
				gotWarn = true
			}
		case *models.OutputText:
			gotText += e.Text
		}
	})
	if !gotWarn {
		t.Fatal("expected warning Log event on LoadContext failure")
	}
	if gotText != "hello back" {
		t.Fatalf("gotText = %q, want %q", gotText, "hello back")
	}
	if saved, ok := store.contexts[contextID]; !ok || len(saved) != 2 {
		t.Fatalf("saved context = %+v, want [UserPrompt, AgentResponse]", saved)
	}
	if len(model.calls) != 1 || model.calls[0].opts.DisableCacheWrites {
		t.Fatalf("expected normal turn to keep cache writes enabled, calls=%+v", model.calls)
	}
}

func TestSummarizeMessagesWithPromptPreservesCachePrefix(t *testing.T) {
	instructions := []string{"system rule 1", "system rule 2"}
	tools := []*tool.Tool{{Name: "bash"}, {Name: "compact"}}
	model := newFakeModel(&models.OutputText{Text: "# Summary\nDone."})
	runner := newRunner(&Agent{Model: model, Tools: tools, Instructions: instructions}, &models.UserPrompt{Text: "hello"})

	summary, ok := runner.summarize(t.Context(), "summarize now", "start", false)
	if !ok || summary == nil || summary.Text != "# Summary\nDone." {
		t.Fatalf("summarize = (%+v, %v), want summary '# Summary\\nDone.' and ok=true", summary, ok)
	}
	if len(model.calls) != 1 {
		t.Fatalf("expected 1 model call, got %d", len(model.calls))
	}
	call := model.calls[0]
	if !slices.Equal(call.instructions, instructions) || !slices.Equal(call.tools, tools) || len(call.messages) != 2 {
		t.Fatalf("unexpected summarize call: instructions=%v tools=%v len(messages)=%d", call.instructions, call.tools, len(call.messages))
	}
	if !call.opts.DisableCacheWrites {
		t.Fatal("expected summarize call to set DisableCacheWrites=true")
	}
}

func TestSummarizeMessagesWithPromptRejectsEmptyOutput(t *testing.T) {
	runner := newRunner(&Agent{
		Model:        newFakeModel(&models.OutputFnCall{CallId: "1", Name: "bash"}),
		Tools:        []*tool.Tool{{Name: "bash"}},
		Instructions: []string{"sys"},
	}, &models.UserPrompt{Text: "hello"})

	if summary, ok := runner.summarize(t.Context(), "summarize now", "start", false); !ok || summary != nil {
		t.Fatalf("summarize = (%v, %v), want (nil, true) for empty output", summary, ok)
	}
}

func TestMaybeCompactMessagesForwardsInstructionsAndTools(t *testing.T) {
	instructions := []string{"inst"}
	tools := []*tool.Tool{{Name: "bash"}}
	history := []models.Message{
		&models.UserPrompt{Text: "task"},
		&models.AgentResponse{Text: "working"},
	}

	tests := []struct {
		name             string
		summaryText      string
		compactRequested bool
		step             int
	}{
		{"requested compact", "# Compacted", true, 1},
		{"max steps checkpoint", "# Progress checkpoint", false, 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := newFakeModel(&models.OutputText{Text: tc.summaryText})
			runner := newRunner(&Agent{
				Model:                   model,
				Tools:                   tools,
				Instructions:            instructions,
				MaxStepsAfterUserPrompt: 5,
			}, history...)
			runner.compactRequested = tc.compactRequested
			runner.step = tc.step

			if !runner.maybeCompactMessages(t.Context()) {
				t.Fatal("maybeCompactMessages returned false")
			}
			if runner.step != 0 {
				t.Fatalf("post-compact step=%d, want 0", runner.step)
			}
			if len(runner.messages) != 2 {
				t.Fatalf("len(runner.messages) = %d, want 2", len(runner.messages))
			}
			if !slices.Equal(model.calls[0].instructions, instructions) || !slices.Equal(model.calls[0].tools, tools) {
				t.Fatal("compact call did not preserve instructions/tools")
			}
			if !model.calls[0].opts.DisableCacheWrites {
				t.Fatal("expected compact call to set DisableCacheWrites=true")
			}
		})
	}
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
	agent := &Agent{
		Model: newFakeModel(
			&models.OutputFnCall{CallId: "c1", Name: "dummy"},
			&models.OutputFnArgs{Args: `{}`},
			&models.OutputErr{Err: streamErr},
		),
		Tools: []*tool.Tool{dummyTool},
	}
	var gotErr string
	agent.Run(t.Context(), "ctx-err", "hi", func(ev models.Event) {
		if oe, ok := ev.(*models.OutputErr); ok {
			gotErr = oe.Err
		}
	})
	if toolCalled {
		t.Fatal("expected tool NOT to be executed after OutputErr")
	}
	if gotErr != streamErr {
		t.Fatalf("gotErr = %q, want %q", gotErr, streamErr)
	}
}

func TestMaybeSummarizeBeforeUserPromptPreservesAnchor(t *testing.T) {
	runner := newRunner(&Agent{
		Model:                       newFakeModel(&models.OutputErr{Err: "summarize failed"}),
		MaxMessagesBeforeUserPrompt: 2,
	},
		&models.UserPrompt{Text: "initial request"},
		&models.AgentResponse{Text: "step 1"},
		&models.AgentResponse{Text: "step 2"},
		&models.AgentResponse{Text: "step 3"},
	)
	if !runner.maybeSummarizeBeforeUserPrompt(t.Context()) {
		t.Fatal("expected fallback trim to succeed on non-cancel error")
	}
	if len(runner.messages) != 3 {
		t.Fatalf("len(runner.messages) = %d, want 3 (anchor + 2 tail messages)", len(runner.messages))
	}
	if up, ok := runner.messages[0].(*models.UserPrompt); !ok || up.Text != "initial request" {
		t.Fatalf("messages[0] = %#v, want initial UserPrompt anchor", runner.messages[0])
	}
}

func TestTurnRunnerEmitRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	count := 0
	r := &turnRunner{onEvent: func(models.Event) { count++ }}
	for range 20 {
		if r.emit(ctx, &models.Spin{}) {
			t.Fatal("emit returned true on already-canceled context")
		}
	}
	if count != 0 {
		t.Fatalf("expected 0 events emitted, got %d", count)
	}
}

func TestMaybeSummarizeBeforeUserPromptTrailingMessageRetention(t *testing.T) {
	trailingResp := &models.AgentResponse{Text: "which option do you prefer?"}
	tests := []struct {
		name         string
		midText      string
		trailing     models.Message
		wantRetained bool
	}{
		{"retains trailing AgentResponse", "ack", trailingResp, true},
		{"drops trailing non-AgentResponse such as ToolCalls", "running tool", &models.ToolCalls{Items: []*models.ToolCall{{CallId: "1", Name: "bash", Result: "ok"}}}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := newRunner(&Agent{
				Model:                       newFakeModel(&models.OutputText{Text: "# Summary"}),
				MaxMessagesBeforeUserPrompt: 2,
			},
				&models.UserPrompt{Text: "first"},
				&models.AgentResponse{Text: tc.midText},
				tc.trailing,
			)
			if !runner.maybeSummarizeBeforeUserPrompt(t.Context()) {
				t.Fatal("expected maybeSummarizeBeforeUserPrompt to succeed")
			}
			wantLen := 1
			if tc.wantRetained {
				wantLen = 2
			}
			if len(runner.messages) != wantLen {
				t.Fatalf("len(runner.messages) = %d, want %d", len(runner.messages), wantLen)
			}
			if sum, ok := runner.messages[0].(*models.Summary); !ok || sum.Text != "# Summary" {
				t.Fatalf("messages[0] = %#v, want Summary", runner.messages[0])
			}
			if tc.wantRetained && runner.messages[1] != tc.trailing {
				t.Fatalf("messages[1] = %#v, want trailing AgentResponse", runner.messages[1])
			}
		})
	}
}

func TestMaybeSummarizeBeforeUserPromptCachesAcrossBranches(t *testing.T) {
	t.Run("reuses cached summary on second branch and preserves raw snapshot", func(t *testing.T) {
		prior := []models.Message{
			&models.UserPrompt{Text: "first"},
			&models.AgentResponse{Text: "middle"},
			&models.AgentResponse{Text: "trailing question?"},
		}
		st := &memStore{contexts: map[string][]models.Message{"ctx-base": slices.Clone(prior)}}
		model := &fakeModel{callEvents: [][]models.Event{
			{&models.OutputText{Text: "# Summary\nCached."}},
			{&models.OutputText{Text: "branch A reply"}},
			{&models.OutputText{Text: "branch B reply"}},
		}}
		agent := &Agent{Model: model, Store: st, MaxMessagesBeforeUserPrompt: 2}

		agent.Run(t.Context(), "ctx-base", "go A", nil)
		var branchBEvents []models.Event
		agent.Run(t.Context(), "ctx-base", "go B", func(ev models.Event) { branchBEvents = append(branchBEvents, ev) })

		if len(model.calls) != 3 {
			t.Fatalf("model calls = %d, want 3 (1 summarize + 2 turns)", len(model.calls))
		}
		if st.summaries["ctx-base"] != "# Summary\nCached." {
			t.Fatalf("cached summary = %q, want %q", st.summaries["ctx-base"], "# Summary\nCached.")
		}
		if len(st.contexts["ctx-base"]) != len(prior) {
			t.Fatalf("raw snapshot len = %d, want %d", len(st.contexts["ctx-base"]), len(prior))
		}
		// Both branch turns see [Summary, trailing AgentResponse, UserPrompt].
		for _, idx := range []int{1, 2} {
			msgs := model.calls[idx].messages
			if len(msgs) != 3 {
				t.Fatalf("call %d len(messages) = %d, want 3", idx, len(msgs))
			}
			if s, ok := msgs[0].(*models.Summary); !ok || s.Text != "# Summary\nCached." {
				t.Fatalf("call %d messages[0] = %#v, want cached Summary", idx, msgs[0])
			}
			if a, ok := msgs[1].(*models.AgentResponse); !ok || a.Text != "trailing question?" {
				t.Fatalf("call %d messages[1] = %#v, want trailing AgentResponse", idx, msgs[1])
			}
		}
		reusedLog := slices.ContainsFunc(branchBEvents, func(ev models.Event) bool {
			l, ok := ev.(*models.Log)
			return ok && strings.Contains(l.Text, "Reusing cached summary")
		})
		if !reusedLog {
			t.Fatal("expected branch B to emit cached summary reuse log")
		}
		if slices.ContainsFunc(branchBEvents, func(ev models.Event) bool { _, ok := ev.(*models.Summary); return ok }) {
			t.Fatal("expected branch B not to re-emit Summary events on cache hit")
		}
		// Higher threshold bypasses cached summary and uses raw history.
		agent.MaxMessagesBeforeUserPrompt = 10
		model.callEvents = append(model.callEvents, []models.Event{&models.OutputText{Text: "branch C reply"}})
		agent.Run(t.Context(), "ctx-base", "go C", nil)
		if got := len(model.calls[3].messages); got != len(prior)+1 {
			t.Fatalf("branch C len(messages) = %d, want %d (raw history + prompt)", got, len(prior)+1)
		}
		// runWithHistory (used by resumed subagents) shares the same cache.
		agent.MaxMessagesBeforeUserPrompt = 2
		model.callEvents = append(model.callEvents, []models.Event{&models.OutputText{Text: "subagent reply"}})
		agent.runWithHistory(t.Context(), "ctx-base", slices.Clone(prior), "go sub", nil)
		if len(model.calls) != 5 {
			t.Fatalf("model calls after runWithHistory = %d, want 5 (cache hit)", len(model.calls))
		}
	})

	t.Run("ignores whitespace-only cached summary", func(t *testing.T) {
		st := &memStore{
			contexts: map[string][]models.Message{
				"ctx-base": {
					&models.UserPrompt{Text: "first"},
					&models.AgentResponse{Text: "second"},
					&models.AgentResponse{Text: "third"},
				},
			},
			summaries: map[string]string{"ctx-base": "   \n\t  "},
		}
		model := &fakeModel{callEvents: [][]models.Event{
			{&models.OutputText{Text: "# Fresh Summary"}},
			{&models.OutputText{Text: "reply"}},
		}}
		agent := &Agent{Model: model, Store: st, MaxMessagesBeforeUserPrompt: 2}
		agent.Run(t.Context(), "ctx-base", "next", nil)
		if len(model.calls) != 2 {
			t.Fatalf("model calls = %d, want 2 (re-summarized)", len(model.calls))
		}
		if s, ok := model.calls[1].messages[0].(*models.Summary); !ok || s.Text != "# Fresh Summary" {
			t.Fatalf("messages[0] = %#v, want fresh summary", model.calls[1].messages[0])
		}
	})

	t.Run("does not cache tail-trim fallback on summarize failure", func(t *testing.T) {
		st := &memStore{contexts: map[string][]models.Message{
			"ctx-base": {
				&models.UserPrompt{Text: "first"},
				&models.AgentResponse{Text: "second"},
				&models.AgentResponse{Text: "third"},
			},
		}}
		model := &fakeModel{callEvents: [][]models.Event{
			{&models.OutputErr{Err: "boom"}},
			{&models.OutputText{Text: "reply"}},
		}}
		agent := &Agent{Model: model, Store: st, MaxMessagesBeforeUserPrompt: 2}
		agent.Run(t.Context(), "ctx-base", "next", nil)
		if len(st.summaries) != 0 {
			t.Fatalf("unexpected cached summaries after failure: %+v", st.summaries)
		}
	})

	t.Run("warns and falls back to model when summary store errors", func(t *testing.T) {
		st := &memStore{
			contexts: map[string][]models.Message{
				"ctx-base": {
					&models.UserPrompt{Text: "first"},
					&models.AgentResponse{Text: "second"},
					&models.AgentResponse{Text: "third"},
				},
			},
			loadSummaryErr: errors.New("read fail"),
			saveSummaryErr: errors.New("write fail"),
		}
		model := &fakeModel{callEvents: [][]models.Event{
			{&models.OutputText{Text: "# Summary"}},
			{&models.OutputText{Text: "reply"}},
		}}
		agent := &Agent{Model: model, Store: st, MaxMessagesBeforeUserPrompt: 2}
		var warns []string
		agent.Run(t.Context(), "ctx-base", "next", func(ev models.Event) {
			if l, ok := ev.(*models.Log); ok && l.Warn {
				warns = append(warns, l.Text)
			}
		})
		if len(model.calls) != 2 {
			t.Fatalf("model calls = %d, want 2", len(model.calls))
		}
		if len(warns) != 2 {
			t.Fatalf("warnings = %v, want 2 (load + save)", warns)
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
			"unrelated": {&models.UserPrompt{Text: "secret"}},
		},
	}

	var checks struct {
		priorAllowed, subPrevAllowed, unrelatedAllowed, mintedAllowed bool
	}
	probeTool := &tool.Tool{
		Name: "probe",
		Call: func(ctx context.Context, _ []byte) ([]byte, error) {
			turn := turnFromContext(ctx)
			checks.priorAllowed = turn.allowsContext("prior-1")
			checks.subPrevAllowed = turn.allowsContext("sub-from-prev-turn")
			checks.unrelatedAllowed = turn.allowsContext("unrelated")
			turn.allowContext("minted-this-turn")
			checks.mintedAllowed = turn.allowsContext("minted-this-turn")
			return []byte("ok"), nil
		},
	}

	agent := &Agent{
		Model: &fakeModel{callEvents: [][]models.Event{
			{&models.OutputFnCall{CallId: "p1", Name: "probe"}},
			{&models.OutputText{Text: "done"}},
		}},
		Store: store,
		Tools: []*tool.Tool{probeTool},
	}
	agent.Run(t.Context(), "prior-1", "turn 2", func(models.Event) {})

	if !checks.priorAllowed || !checks.subPrevAllowed || !checks.mintedAllowed || checks.unrelatedAllowed {
		t.Fatalf("unexpected scope checks: %+v", checks)
	}
	if turnFromContext(t.Context()).allowsContext("prior-1") {
		t.Fatal("expected bare context without active turn not to allow any context")
	}
}

func TestExecuteToolCallRecoversPanic(t *testing.T) {
	tools := []*tool.Tool{{
		Name: "boom",
		Call: func(context.Context, []byte) ([]byte, error) { panic("kaboom") },
	}}
	got := executeToolCall(t.Context(), tools, &models.ToolCall{CallId: "1", Name: "boom", Args: "{}"})
	if !strings.Contains(got, "panic: kaboom") {
		t.Fatalf("executeToolCall = %q, want panic error message", got)
	}
}

func TestRunModelStepCanceledStreamDiscardsPartial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner := newRunner(&Agent{Model: newFakeModel(&models.OutputText{Text: "partial"})}, &models.UserPrompt{Text: "hi"})
	runner.onEvent = func(models.Event) { cancel() }
	if msgs, _, ok := runner.runModelStep(ctx); ok {
		t.Fatalf("runModelStep returned ok=true after cancellation (messages=%+v)", msgs)
	}
}

func TestAgentRunCancelDuringInitialSpinDoesNotPersist(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := &memStore{loadErr: errors.New("not found")}
	model := newFakeModel(&models.OutputText{Text: "unexpected"})
	agent := &Agent{Model: model, Store: store}

	var gotWarn, gotSpin bool
	gotID := agent.Run(ctx, "missing", "hello", func(ev models.Event) {
		switch ev.(type) {
		case *models.Log:
			gotWarn = true
			cancel()
		case *models.Spin:
			gotSpin = true
		}
	})
	if !gotWarn || gotSpin || gotID != "" || len(store.contexts) != 0 || len(model.calls) != 0 {
		t.Fatalf("unexpected state: warn=%v spin=%v id=%q stored=%d calls=%d", gotWarn, gotSpin, gotID, len(store.contexts), len(model.calls))
	}
}

func TestManualCompactFailureAtThresholdBacksOffAutoCompact(t *testing.T) {
	t.Run("maybeCompactMessages backoff", func(t *testing.T) {
		for _, tc := range []struct{ start, want int }{{4, 0}, {2, 2}} {
			var lastEvent models.Event
			r := newRunner(&Agent{
				Model:                   newFakeModel(&models.OutputErr{Err: "compact failed"}),
				MaxStepsAfterUserPrompt: 5,
			}, &models.UserPrompt{Text: "task"})
			r.onEvent = func(ev models.Event) { lastEvent = ev }
			r.compactRequested = true
			r.step = tc.start
			if !r.maybeCompactMessages(t.Context()) || r.step != tc.want {
				t.Fatalf("start=%d: step=%d, want %d", tc.start, r.step, tc.want)
			}
			if _, ok := lastEvent.(*models.Spin); !ok {
				t.Fatalf("start=%d: lastEvent = %T, want *models.Spin", tc.start, lastEvent)
			}
		}
	})

	t.Run("runToolLoop backs off auto-compaction after manual failure at threshold", func(t *testing.T) {
		compactTool := compactTool()
		model := &fakeModel{
			callEvents: [][]models.Event{
				{&models.OutputFnCall{CallId: "c1", Name: "noop"}},
				{&models.OutputFnCall{CallId: "c2", Name: compactTool.Name}},
				{&models.OutputErr{Err: "compact boom"}},
				{&models.OutputFnCall{CallId: "c3", Name: "noop"}},
				{&models.OutputText{Text: "done"}},
			},
		}
		runner := newRunner(&Agent{
			Model:                   model,
			Tools:                   []*tool.Tool{noopTool("noop"), compactTool},
			MaxStepsAfterUserPrompt: 3,
		}, &models.UserPrompt{Text: "go"})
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

func TestRunCanceledBeforeProgressSkipsSave(t *testing.T) {
	t.Run("first-step cancel skips save", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := &memStore{}
		model := &fakeModel{events: []models.Event{&models.OutputText{Text: ""}}}
		a := &Agent{Model: model, Store: store}
		var sawText bool
		id := a.Run(ctx, "", "hi", func(ev models.Event) {
			if _, ok := ev.(*models.Spin); ok {
				cancel()
			}
			if _, ok := ev.(*models.OutputText); ok {
				sawText = true
			}
		})
		if id != "" || len(store.contexts) != 0 || sawText {
			t.Fatalf("expected empty id, no saved context, and no empty OutputText; got id=%q stored=%d sawText=%v", id, len(store.contexts), sawText)
		}
	})

	t.Run("second-step cancel after progress saves", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := &memStore{}
		model := &fakeModel{
			callEvents: [][]models.Event{
				{&models.OutputFnCall{CallId: "c1", Name: "noop"}},
				{&models.OutputText{Text: "after"}},
			},
		}
		a := &Agent{
			Model: model,
			Store: store,
			Tools: []*tool.Tool{noopTool("noop")},
		}
		id := a.Run(ctx, "", "hi", func(ev models.Event) {
			if _, ok := ev.(*models.ToolCalls); ok {
				cancel()
			}
		})
		if id == "" || len(store.contexts) != 1 {
			t.Fatalf("expected saved context after progress; got id=%q stored=%d", id, len(store.contexts))
		}
	})
}

func TestStepReminderEphemeralSuffix(t *testing.T) {
	t.Run("counts down, skips checkpoint call, resets, and is not persisted", func(t *testing.T) {
		store := &memStore{}
		model := &fakeModel{
			callEvents: [][]models.Event{
				{&models.OutputFnCall{CallId: "c1", Name: "noop"}},
				{&models.OutputFnCall{CallId: "c2", Name: "noop"}},
				{&models.OutputFnCall{CallId: "c3", Name: "noop"}},
				{&models.OutputText{Text: "# Progress checkpoint\nok"}},
				{&models.OutputText{Text: "done"}},
			},
		}
		a := &Agent{
			Model:                   model,
			Store:                   store,
			Tools:                   []*tool.Tool{noopTool("noop"), compactTool()},
			MaxStepsAfterUserPrompt: 3,
		}
		ctxID := a.Run(t.Context(), "", "work", nil)
		if len(model.calls) != 5 {
			t.Fatalf("got %d model calls, want 5", len(model.calls))
		}

		wants := []string{
			"Step 1 of 3 (2 steps remaining after this step before automatic progress checkpoint).",
			"Step 2 of 3 (1 step remaining after this step before automatic progress checkpoint).",
			"Step 3 of 3 (0 steps remaining before automatic progress checkpoint).",
			"",
			"Step 1 of 3 (2 steps remaining after this step before automatic progress checkpoint).",
		}
		for i, want := range wants {
			got := model.calls[i].opts.EphemeralSuffix
			if want == "" {
				if got != "" || !model.calls[i].opts.DisableCacheWrites {
					t.Fatalf("call %d (checkpoint): opts=%+v, want DisableCacheWrites=true and empty EphemeralSuffix", i, model.calls[i].opts)
				}
				continue
			}
			if !strings.Contains(got, want) {
				t.Fatalf("call %d suffix = %q, want substring %q", i, got, want)
			}
			if !strings.HasPrefix(got, "<system-reminder>") || !strings.HasSuffix(got, "</system-reminder>") {
				t.Fatalf("call %d suffix = %q, want <system-reminder> wrapper", i, got)
			}
		}
		if !strings.Contains(model.calls[2].opts.EphemeralSuffix, "compact") {
			t.Fatalf("step 3 suffix = %q, want compact mention when compact tool is available", model.calls[2].opts.EphemeralSuffix)
		}

		for i, call := range model.calls {
			raw, err := json.Marshal(call.messages)
			if err != nil {
				t.Fatalf("marshal call %d messages: %v", i, err)
			}
			if strings.Contains(string(raw), "system-reminder") {
				t.Fatalf("call %d messages unexpectedly contain reminder: %s", i, raw)
			}
		}
		rawSaved, err := json.Marshal(store.contexts[ctxID])
		if err != nil {
			t.Fatalf("marshal saved context: %v", err)
		}
		if strings.Contains(string(rawSaved), "system-reminder") {
			t.Fatalf("saved context unexpectedly contains reminder: %s", rawSaved)
		}
	})

	t.Run("omits compact hint when compact tool is unavailable", func(t *testing.T) {
		model := newFakeModel(&models.OutputText{Text: "done"})
		a := &Agent{
			Model:                   model,
			Tools:                   []*tool.Tool{noopTool("noop")},
			MaxStepsAfterUserPrompt: 1,
		}
		a.Run(t.Context(), "", "work", nil)
		got := model.calls[0].opts.EphemeralSuffix
		if !strings.Contains(got, "0 steps remaining") || strings.Contains(got, "compact") {
			t.Fatalf("suffix = %q, want 0-steps notice without compact hint", got)
		}
	})

	t.Run("disabled when MaxStepsAfterUserPrompt <= 0", func(t *testing.T) {
		for _, limit := range []int{0, -1} {
			model := newFakeModel(&models.OutputText{Text: "done"})
			a := &Agent{Model: model, MaxStepsAfterUserPrompt: limit}
			a.Run(t.Context(), "", "work", nil)
			if got := model.calls[0].opts.EphemeralSuffix; got != "" {
				t.Fatalf("limit=%d: suffix = %q, want empty", limit, got)
			}
		}
	})
}
