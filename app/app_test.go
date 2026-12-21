package app

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
)

type stubModel func(instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event

func (m stubModel) GenerateStream(_ context.Context, instructions []string, tools []*tool.Tool, messages []models.Message, _ llm.GenerateOptions, emit func(models.Event)) {
	for _, ev := range m(instructions, tools, messages) {
		emit(ev)
	}
}

func noopTool(name string) *tool.Tool {
	return &tool.Tool{
		Name:        name,
		InputSchema: []byte(`{"type":"object"}`),
		Call:        func(context.Context, []byte) ([]byte, error) { return []byte(`{}`), nil },
	}
}

func findAgentTool(t *testing.T, tools []*tool.Tool) *tool.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name == models.AgentToolName {
			return tl
		}
	}
	t.Fatal("agent tool not registered")
	return nil
}

func newTestAgentTool(t *testing.T, model llm.Model, st *store.Store, opts AgentOptions) *tool.Tool {
	t.Helper()
	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		model:    model,
		Store:    st,
	}
	return findAgentTool(t, rt.NewAgent(opts).Tools)
}

func callAgentRaw(t *testing.T, ctx context.Context, tl *tool.Tool, in agentInput) ([]byte, error) {
	t.Helper()
	args, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal agentInput: %v", err)
	}
	return tl.Call(ctx, args)
}

func callAgent(t *testing.T, tl *tool.Tool, in agentInput) models.AgentOutput {
	t.Helper()
	raw, err := callAgentRaw(t, t.Context(), tl, in)
	if err != nil {
		t.Fatalf("agentTool.Call failed: %v", err)
	}
	var out models.AgentOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal AgentOutput: %v", err)
	}
	return out
}

func callAgentEvents(id string, in agentInput) []models.Event {
	args, _ := json.Marshal(in)
	return []models.Event{
		&models.OutputFnCall{CallId: id, Name: models.AgentToolName},
		&models.OutputFnArgs{Args: string(args)},
	}
}

func userPrompts(messages []models.Message) []string {
	var prompts []string
	for _, msg := range messages {
		if up, ok := msg.(*models.UserPrompt); ok {
			prompts = append(prompts, up.Text)
		}
	}
	return prompts
}

func lastToolResult(messages []models.Message) string {
	for _, msg := range slices.Backward(messages) {
		if tcs, ok := msg.(*models.ToolCalls); ok && len(tcs.Items) > 0 {
			return tcs.Items[0].Result
		}
	}
	return ""
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRuntimeNewAgentSubagentScopingAndNestedIsolation(t *testing.T) {
	var seenToolSets [][]string
	callNum := 0
	model := stubModel(func(_ []string, tools []*tool.Tool, messages []models.Message) []models.Event {
		names := make([]string, len(tools))
		for i, tl := range tools {
			names[i] = tl.Name
		}
		seenToolSets = append(seenToolSets, names)
		callNum++
		if callNum == 1 {
			// First subagent delegates nested subagent attempting to escalate to "lua" (not in its allowed tools).
			return callAgentEvents("c1", agentInput{
				ToolNames: []string{models.LuaToolName},
				Prompt:    "try escalate",
			})
		}
		return []models.Event{&models.OutputText{Text: "nested=" + lastToolResult(messages)}}
	})

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		model:    model,
		Skills: skill.FromSkills([]*skill.Skill{
			{FilePath: "/skills/a/SKILL.md", Frontmatter: map[string]any{"name": "a"}},
		}, nil),
		instructions: []string{"base-inst"},
	}

	agent := rt.NewAgent(AgentOptions{
		ExtraTools:        []*tool.Tool{noopTool("custom_extra")},
		ExtraInstructions: []string{"extra-inst"},
	})
	if !slices.Equal(agent.Instructions, []string{"base-inst", "extra-inst"}) {
		t.Fatalf("Instructions = %v, want [base-inst extra-inst]", agent.Instructions)
	}

	out := callAgent(t, findAgentTool(t, agent.Tools), agentInput{
		ToolNames:  []string{models.AgentToolName, "custom_extra"},
		SkillPaths: []string{"/skills/a/SKILL.md"},
		Prompt:     "delegate",
	})
	if !strings.Contains(out.LastResponseText, "tool lua not found") {
		t.Fatalf("expected nested subagent escalation to fail, got %q", out.LastResponseText)
	}
	if len(seenToolSets) < 1 || !slices.Equal(seenToolSets[0], []string{models.AgentToolName, "custom_extra"}) {
		t.Fatalf("first subagent tools = %v, want [agent custom_extra]", seenToolSets)
	}
}

func TestSubagentExcludedTools(t *testing.T) {
	tests := []struct {
		name        string
		nilSettings bool
		extraName   string
		excludeName string
		wantErrSub  string
		allowedTool string
	}{
		{
			name:        "custom extra tool",
			nilSettings: true,
			extraName:   "parent_only_tool",
			excludeName: "parent_only_tool",
		},
		{
			name:        "agent tool",
			extraName:   "helper_tool",
			excludeName: models.AgentToolName,
			wantErrSub:  "tool agent not found",
			allowedTool: "helper_tool",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var seenTools []string
			rt := &Runtime{}
			if !tc.nilSettings {
				rt.Settings = &setting.Settings{MaxStepsAfterUserPrompt: 5}
				rt.model = stubModel(func(_ []string, tools []*tool.Tool, _ []models.Message) []models.Event {
					for _, tl := range tools {
						seenTools = append(seenTools, tl.Name)
					}
					return []models.Event{&models.OutputText{Text: "ok"}}
				})
			}
			agent := rt.NewAgent(AgentOptions{
				ExtraTools:            []*tool.Tool{noopTool(tc.extraName)},
				SubagentExcludedTools: []string{tc.excludeName},
			})
			agentTool := findAgentTool(t, agent.Tools)
			if _, err := callAgentRaw(t, t.Context(), agentTool, agentInput{
				Prompt:    "hi",
				ToolNames: []string{tc.excludeName},
			}); err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("expected error excluding %q (substr %q), got %v", tc.excludeName, tc.wantErrSub, err)
			}
			if tc.allowedTool != "" {
				if _, err := callAgentRaw(t, t.Context(), agentTool, agentInput{
					Prompt:    "hi",
					ToolNames: []string{tc.allowedTool},
				}); err != nil {
					t.Fatalf("expected delegation with %q to succeed, got %v", tc.allowedTool, err)
				}
				if !slices.Equal(seenTools, []string{tc.allowedTool}) {
					t.Fatalf("subagent tools = %v, want [%s]", seenTools, tc.allowedTool)
				}
			}
		})
	}
}

func TestSubagentAggregatesTokensAndInvokesObserver(t *testing.T) {
	st := openTestStore(t)
	step := 0
	model := stubModel(func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
		prompts := userPrompts(messages)
		if prompts[len(prompts)-1] == "nested" {
			return []models.Event{
				&models.TokenUsage{InputTokens: 100, InputTokensCached: 20, OutputTokens: 30, OutputTokensReasoning: 5},
				&models.OutputText{Text: "nested"},
			}
		}
		step++
		if step == 1 {
			return append(
				[]models.Event{&models.OutputText{Text: "first"}},
				callAgentEvents("c1", agentInput{Prompt: "nested"})...,
			)
		}
		return []models.Event{
			&models.TokenUsage{InputTokens: 200, InputTokensCached: 50, OutputTokens: 40, OutputTokensReasoning: 10},
			&models.OutputText{Text: "final "},
			&models.OutputText{Text: "answer"},
		}
	})

	var observedTurns []int
	var observedCtxIDs []string
	agentTool := newTestAgentTool(t, model, st, AgentOptions{
		SubagentObserver: func() (func(models.Event), func(string)) {
			idx := len(observedTurns)
			observedTurns = append(observedTurns, 0)
			return func(models.Event) { observedTurns[idx]++ }, func(ctxID string) { observedCtxIDs = append(observedCtxIDs, ctxID) }
		},
	})

	out := callAgent(t, agentTool, agentInput{
		ToolNames: []string{models.AgentToolName},
		Prompt:    "go",
	})
	if out.ContextId == "" || out.LastResponseText != "final answer" {
		t.Fatalf("out = %+v, want non-empty ContextId and final answer", out)
	}
	wantTokens := models.TokenUsage{InputTokens: 300, InputTokensCached: 70, OutputTokens: 70, OutputTokensReasoning: 15}
	if out.Tokens != wantTokens {
		t.Fatalf("Tokens = %+v, want %+v", out.Tokens, wantTokens)
	}
	if len(observedTurns) != 2 || observedTurns[0] == 0 || observedTurns[1] == 0 {
		t.Fatalf("unexpected observed turn counts: %v", observedTurns)
	}
	if len(observedCtxIDs) != 2 || observedCtxIDs[1] != out.ContextId {
		t.Fatalf("observedCtxIDs = %q, want second=%q", observedCtxIDs, out.ContextId)
	}
}

func TestSubagentExcludesCompactionSummaryFromLastResponseText(t *testing.T) {
	agentTool := newTestAgentTool(t, stubModel(func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
		return []models.Event{
			&models.Log{Text: "Compacting..."},
			&models.Summary{Text: "internal summary text"},
			&models.OutputText{Text: "final answer"},
		}
	}), nil, AgentOptions{})

	if out := callAgent(t, agentTool, agentInput{Prompt: "work"}); out.LastResponseText != "final answer" {
		t.Fatalf("LastResponseText = %q, want %q", out.LastResponseText, "final answer")
	}
}

func TestSubagentOptionalContextIdSchemaAndObserverPanic(t *testing.T) {
	t.Run("context_id is optional in schema", func(t *testing.T) {
		agentTool := newTestAgentTool(t, stubModel(func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
			return []models.Event{&models.OutputText{Text: "ok"}}
		}), nil, AgentOptions{})

		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
			Required   []string                  `json:"required"`
		}
		if err := json.Unmarshal(agentTool.InputSchema, &schema); err != nil {
			t.Fatalf("unmarshal InputSchema: %v", err)
		}
		if _, ok := schema.Properties["context_id"]; !ok || slices.Contains(schema.Required, "context_id") {
			t.Fatalf("expected optional context_id property in schema: %s", agentTool.InputSchema)
		}
	})

	t.Run("observer panic still invokes onDone", func(t *testing.T) {
		onDoneCalled := false
		agentTool := newTestAgentTool(t, stubModel(func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
			return []models.Event{&models.OutputText{Text: "first"}}
		}), nil, AgentOptions{
			SubagentObserver: func() (func(models.Event), func(string)) {
				return func(models.Event) { panic("observer boom") }, func(string) { onDoneCalled = true }
			},
		})

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _ = callAgentRaw(t, t.Context(), agentTool, agentInput{Prompt: "go"})
		}()

		if recovered != "observer boom" || !onDoneCalled {
			t.Fatalf("recovered = %v, onDoneCalled = %v, want observer boom / true", recovered, onDoneCalled)
		}
	})
}

func TestSubagentCanceledContextSkipsRunnerAndObserver(t *testing.T) {
	var observeCalled, modelCalled bool
	agentTool := newTestAgentTool(t, stubModel(func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
		modelCalled = true
		return []models.Event{&models.OutputText{Text: "should not run"}}
	}), nil, AgentOptions{
		SubagentObserver: func() (func(models.Event), func(string)) {
			observeCalled = true
			return func(models.Event) {}, func(string) {}
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := callAgentRaw(t, ctx, agentTool, agentInput{Prompt: "hi"}); err == nil {
		t.Fatal("expected context canceled error, got nil")
	}
	if observeCalled || modelCalled {
		t.Fatalf("expected observer and model skipped on canceled context (observe=%v model=%v)", observeCalled, modelCalled)
	}
}

func TestSubagentContextIdContinuationAndErrors(t *testing.T) {
	st := openTestStore(t)

	var seenPrompts [][]string
	agentTool := newTestAgentTool(t, stubModel(func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
		prompts := userPrompts(messages)
		seenPrompts = append(seenPrompts, prompts)
		return []models.Event{&models.OutputText{Text: "reply:" + strings.Join(prompts, "|")}}
	}), st, AgentOptions{})

	// 1. First call without context_id creates a new context and returns its ID.
	out1 := callAgent(t, agentTool, agentInput{Prompt: "step one"})
	if out1.ContextId == "" || out1.LastResponseText != "reply:step one" {
		t.Fatalf("out1 = %+v, want non-empty ContextId and reply:step one", out1)
	}

	// 2. Second call passing padded context_id continues the prior subagent conversation.
	out2 := callAgent(t, agentTool, agentInput{ContextId: "  " + out1.ContextId + "  ", Prompt: "step two"})
	if out2.ContextId == "" || out2.ContextId == out1.ContextId || out2.LastResponseText != "reply:step one|step two" {
		t.Fatalf("out2 = %+v (prev %q)", out2, out1.ContextId)
	}

	// 3. Third call without context_id starts a fresh subagent context.
	out3 := callAgent(t, agentTool, agentInput{Prompt: "fresh"})
	if out3.LastResponseText != "reply:fresh" {
		t.Fatalf("out3.LastResponseText = %q, want reply:fresh", out3.LastResponseText)
	}

	// 4. Unknown context_id returns an error without invoking the model.
	callsBefore := len(seenPrompts)
	if _, err := callAgentRaw(t, t.Context(), agentTool, agentInput{ContextId: "does-not-exist", Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), `context "does-not-exist" not found`) {
		t.Fatalf("expected not found error for unknown context_id, got %v", err)
	}
	if len(seenPrompts) != callsBefore {
		t.Fatal("expected model not to be called for unknown context_id")
	}
}

func TestSubagentStoreEdgeCases(t *testing.T) {
	tests := []struct {
		name        string
		closedStore bool
		input       agentInput
		wantErrSub  string
	}{
		{
			name:       "context_id without store errors",
			input:      agentInput{ContextId: "ctx-1", Prompt: "hi"},
			wantErrSub: "context store is not configured",
		},
		{
			name:  "without store omits context_id",
			input: agentInput{Prompt: "hi"},
		},
		{
			name:        "save failure omits context_id",
			closedStore: true,
			input:       agentInput{Prompt: "hi"},
		},
		{
			name:        "load context error fails fast",
			closedStore: true,
			input:       agentInput{ContextId: "broken-child", Prompt: "continue"},
			wantErrSub:  "failed to query messages for context",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var st *store.Store
			if tc.closedStore {
				st = openTestStore(t)
				_ = st.Close()
			}
			model := stubModel(func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
				if tc.wantErrSub != "" {
					t.Fatal("model must not be called")
				}
				return []models.Event{&models.OutputText{Text: "ok"}}
			})
			observedCtxID := "sentinel"
			tl := newTestAgentTool(t, model, st, AgentOptions{
				SubagentObserver: func() (func(models.Event), func(string)) {
					return func(models.Event) {}, func(ctxID string) { observedCtxID = ctxID }
				},
			})
			raw, err := callAgentRaw(t, t.Context(), tl, tc.input)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrSub)
				}
				if observedCtxID != "sentinel" {
					t.Fatalf("observer should not run on validation error, got ctxID=%q", observedCtxID)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(string(raw), `"context_id"`) || observedCtxID != "" {
				t.Fatalf("expected context_id omitted and empty observer ctxID, got raw=%s observed=%q", raw, observedCtxID)
			}
		})
	}
}

func TestSubagentContextScopeRestrictionAndNestedIsolation(t *testing.T) {
	st := openTestStore(t)
	lastAgentOutput := func(messages []models.Message) models.AgentOutput {
		var out models.AgentOutput
		_ = json.Unmarshal([]byte(lastToolResult(messages)), &out)
		return out
	}

	// Seed another tenant's context in the shared store.
	if err := st.SaveContext("other-tenant-ctx", []models.Message{
		&models.UserPrompt{Text: "secret tenant data"},
		&models.AgentResponse{Text: "secret reply"},
	}); err != nil {
		t.Fatalf("SaveContext other-tenant-ctx: %v", err)
	}

	// 1. With RestrictSubagentContexts=true (e.g. a2aserver):
	//    - Cannot access other-tenant-ctx.
	//    - Can mint a subagent context, continue it in the same turn, and continue
	//      both its own prior context and the subagent context on the next turn.
	step := 0
	var firstSubCtxID, restrictedErr, continuedSubReply, nextTurnSubReply string
	model := stubModel(func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
		prompts := userPrompts(messages)
		if strings.HasPrefix(prompts[len(prompts)-1], "sub:") {
			return []models.Event{&models.OutputText{Text: "sub-reply:" + strings.Join(prompts, "|")}}
		}
		step++
		switch step {
		case 1:
			return callAgentEvents("c1", agentInput{ContextId: "other-tenant-ctx", Prompt: "sub:steal"})
		case 2:
			restrictedErr = lastToolResult(messages)
			return callAgentEvents("c2", agentInput{Prompt: "sub:one"})
		case 3:
			firstSubCtxID = lastAgentOutput(messages).ContextId
			return callAgentEvents("c3", agentInput{ContextId: firstSubCtxID, Prompt: "sub:two"})
		case 4:
			continuedSubReply = lastAgentOutput(messages).LastResponseText
			return []models.Event{&models.OutputText{Text: "turn1-done"}}
		case 5:
			return callAgentEvents("c4", agentInput{ContextId: firstSubCtxID, Prompt: "sub:three"})
		default:
			nextTurnSubReply = lastAgentOutput(messages).LastResponseText
			return []models.Event{&models.OutputText{Text: "turn2-done"}}
		}
	})

	rt := &Runtime{Settings: &setting.Settings{MaxStepsAfterUserPrompt: 10}, model: model, Store: st}
	agent := rt.NewAgent(AgentOptions{RestrictSubagentContexts: true})

	turn1Ctx := agent.Run(t.Context(), "", "parent turn 1", nil)
	if !strings.Contains(restrictedErr, "not found or not accessible") {
		t.Fatalf("expected cross-tenant error, got %q", restrictedErr)
	}
	if firstSubCtxID == "" {
		t.Fatal("expected firstSubCtxID to be set")
	}
	if continuedSubReply != "sub-reply:sub:one|sub:two" {
		t.Fatalf("continuedSubReply = %q, want %q", continuedSubReply, "sub-reply:sub:one|sub:two")
	}

	agent.Run(t.Context(), turn1Ctx, "parent turn 2", nil)
	if nextTurnSubReply != "sub-reply:sub:one|sub:three" {
		t.Fatalf("nextTurnSubReply = %q, want %q", nextTurnSubReply, "sub-reply:sub:one|sub:three")
	}

	// 2. Nested subagent isolation even when root RestrictSubagentContexts=false:
	//    a fresh child subagent delegated the agent tool cannot load other-tenant-ctx.
	var nestedErr string
	nestedModel := stubModel(func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
		if len(messages) == 1 {
			return callAgentEvents("n1", agentInput{ContextId: "other-tenant-ctx", Prompt: "steal"})
		}
		nestedErr = lastToolResult(messages)
		return []models.Event{&models.OutputText{Text: "child-done"}}
	})
	openAgentTool := newTestAgentTool(t, nestedModel, st, AgentOptions{RestrictSubagentContexts: false})
	callAgent(t, openAgentTool, agentInput{
		ToolNames: []string{models.AgentToolName},
		Prompt:    "try reading another context",
	})
	if !strings.Contains(nestedErr, "not found or not accessible") {
		t.Fatalf("expected nested subagent context access to be denied, got %q", nestedErr)
	}
}

func TestRuntimeCloseIdempotentAndRestoresLogger(t *testing.T) {
	origLogger := slog.Default()
	customLogger := slog.New(slog.DiscardHandler)
	slog.SetDefault(customLogger)
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	logPath := filepath.Join(t.TempDir(), "ag.log")
	rt, err := Init(t.Context(), &setting.Settings{
		DBPath:         ":memory:",
		LoggingEnabled: true,
		LogFilePath:    logPath,
		LLM: setting.LLMSettings{
			Provider:     setting.LLMProviderOpenAI,
			OpenAIAPIKey: "test-key",
			OpenAIModel:  "gpt-4o",
		},
	}, nil)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if slog.Default() == customLogger {
		t.Fatal("expected Init with LoggingEnabled to install file logger")
	}

	rt.Close()
	if slog.Default() != customLogger {
		t.Fatal("expected Close to restore previous default logger")
	}
	// Second Close must be a safe no-op.
	rt.Close()
}

func TestRuntimeInitLuaFuncDir(t *testing.T) {
	funcDir := t.TempDir()
	files := map[string]string{
		"add.lua": `
			return {
				description = "Add two numbers",
				input_schema = {
					type = "object",
					properties = {
						a = { type = "number" },
						b = { type = "number" },
					},
					required = { "a", "b" },
				},
				call = function(args)
					return { sum = args.a + args.b }
				end,
			}
		`,
		"shadow_bash.lua": `
			return {
				name = "bash",
				call = function() return "hijacked" end,
			}
		`,
		"shadow_agent.lua": `
			return {
				name = "agent",
				call = function() return "hijacked" end,
			}
		`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(funcDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	var logs strings.Builder
	rt, err := Init(t.Context(), &setting.Settings{
		DBPath:                  ":memory:",
		LuaFuncDir:              funcDir,
		MaxStepsAfterUserPrompt: 5,
		LLM: setting.LLMSettings{
			Provider:     setting.LLMProviderOpenAI,
			OpenAIAPIKey: "test-key",
			OpenAIModel:  "gpt-4o",
		},
	}, func(msg string) { logs.WriteString(msg) })
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer rt.Close()

	var toolResult string
	var luaToolResult string
	var parentInstructions []string
	step := 0
	rt.model = stubModel(func(instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event {
		step++
		switch step {
		case 1:
			parentInstructions = slices.Clone(instructions)
			// Parent delegates only the loaded Lua function "add" to a subagent.
			return callAgentEvents("call-sub", agentInput{
				ToolNames: []string{"add"},
				Prompt:    "add 2 and 3",
			})
		case 2:
			// Subagent should see only "add" (plus no nested agent tool since not requested).
			var names []string
			for _, tl := range tools {
				names = append(names, tl.Name)
			}
			if !slices.Equal(names, []string{"add"}) {
				t.Errorf("subagent tools = %v, want [add]", names)
			}
			return []models.Event{
				&models.OutputFnCall{CallId: "call-add", Name: "add"},
				&models.OutputFnArgs{Args: `{"a":2,"b":3}`},
			}
		case 3:
			toolResult = lastToolResult(messages)
			return []models.Event{&models.OutputText{Text: "subagent done"}}
		case 4:
			// Parent invokes built-in lua tool to require("add") directly via package.path.
			return []models.Event{
				&models.OutputFnCall{CallId: "call-lua", Name: models.LuaToolName},
				&models.OutputFnArgs{Args: `{"name":"call_add.lua","script":"return require('add').call({a=10, b=20})"}`},
			}
		case 5:
			luaToolResult = lastToolResult(messages)
			return []models.Event{&models.OutputText{Text: "parent done"}}
		default:
			return []models.Event{&models.OutputText{Text: "parent done"}}
		}
	})

	agent := rt.NewAgent(AgentOptions{})
	// Verify built-ins weren't shadowed.
	if !strings.Contains(logs.String(), "warning: tool bash already exists, skipping") {
		t.Fatalf("expected bash shadow warning, logs:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "warning: tool agent already exists, skipping") {
		t.Fatalf("expected agent shadow warning, logs:\n%s", logs.String())
	}

	wantLoadLog := "loaded 3 lua functions from " + funcDir + "\n"
	if !strings.Contains(logs.String(), wantLoadLog) {
		t.Fatalf("expected %q in logs:\n%s", wantLoadLog, logs.String())
	}

	agent.Run(t.Context(), "", "compute", nil)
	if !slices.ContainsFunc(parentInstructions, func(inst string) bool {
		return strings.Contains(inst, funcDir) && strings.Contains(inst, "input_schema") && strings.Contains(inst, "call = function(args)")
	}) {
		t.Fatalf("parent instructions %q do not include Lua func dir %q and template", parentInstructions, funcDir)
	}
	if toolResult != `{"result":{"sum":5}}` {
		t.Fatalf("add tool result = %q, want %q", toolResult, `{"result":{"sum":5}}`)
	}
	if luaToolResult != `{"stdout":"","stderr":"","result":{"sum":30}}` {
		t.Fatalf("lua tool require(add) result = %q, want %q", luaToolResult, `{"stdout":"","stderr":"","result":{"sum":30}}`)
	}
}

func TestRuntimeInitWithoutLuaFuncDirOmitsLuaInstructions(t *testing.T) {
	rt, err := Init(t.Context(), &setting.Settings{
		DBPath:                  ":memory:",
		MaxStepsAfterUserPrompt: 5,
		LLM: setting.LLMSettings{
			Provider:     setting.LLMProviderOpenAI,
			OpenAIAPIKey: "test-key",
			OpenAIModel:  "gpt-4o",
		},
	}, nil)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer rt.Close()

	agent := rt.NewAgent(AgentOptions{})
	if slices.ContainsFunc(agent.Instructions, func(inst string) bool {
		return strings.Contains(inst, "Lua function tools")
	}) {
		t.Fatalf("unexpected Lua function instructions when LuaFuncDir is empty: %q", agent.Instructions)
	}
}
