package app

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/skill"
)

type stubModel func(instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event

func (m stubModel) GenerateStream(_ context.Context, instructions []string, tools []*tool.Tool, messages []models.Message, emit func(models.Event)) {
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
		Model:    model,
		Store:    st,
	}
	return findAgentTool(t, rt.NewAgent(opts).Tools)
}

func callAgentRaw(t *testing.T, ctx context.Context, tl *tool.Tool, in models.AgentInput) ([]byte, error) {
	t.Helper()
	args, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal AgentInput: %v", err)
	}
	return tl.Call(ctx, args)
}

func callAgent(t *testing.T, tl *tool.Tool, in models.AgentInput) models.AgentOutput {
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

func callAgentEvents(id string, in models.AgentInput) []models.Event {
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
			return callAgentEvents("c1", models.AgentInput{
				ToolNames: []string{models.LuaToolName},
				Prompts:   "try escalate",
			})
		}
		return []models.Event{&models.OutputText{Text: "nested=" + lastToolResult(messages)}}
	})

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model:    model,
		Skills: &skill.Skills{
			SkillByFilePath: map[string]*skill.Skill{
				"/skills/a/SKILL.md": {FilePath: "/skills/a/SKILL.md", Frontmatter: map[string]any{"name": "a"}},
			},
		},
		Instructions: []string{"base-inst"},
	}

	agent := rt.NewAgent(AgentOptions{
		ExtraTools:        []*tool.Tool{noopTool("custom_extra")},
		ExtraInstructions: []string{"extra-inst"},
	})
	if !slices.Equal(agent.Instructions, []string{"base-inst", "extra-inst"}) {
		t.Fatalf("Instructions = %v, want [base-inst extra-inst]", agent.Instructions)
	}

	out := callAgent(t, findAgentTool(t, agent.Tools), models.AgentInput{
		ToolNames:  []string{models.AgentToolName, "custom_extra"},
		SkillPaths: []string{"/skills/a/SKILL.md"},
		Prompts:    "delegate",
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
				rt.Model = stubModel(func(_ []string, tools []*tool.Tool, _ []models.Message) []models.Event {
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
			if _, err := callAgentRaw(t, t.Context(), agentTool, models.AgentInput{
				Prompts:   "hi",
				ToolNames: []string{tc.excludeName},
			}); err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("expected error excluding %q (substr %q), got %v", tc.excludeName, tc.wantErrSub, err)
			}
			if tc.allowedTool != "" {
				if _, err := callAgentRaw(t, t.Context(), agentTool, models.AgentInput{
					Prompts:   "hi",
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
	if _, err := callAgentRaw(t, ctx, agentTool, models.AgentInput{Prompts: "hi"}); err == nil {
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
	out1 := callAgent(t, agentTool, models.AgentInput{Prompts: "step one"})
	if out1.ContextId == "" || out1.LastResponseText != "reply:step one" {
		t.Fatalf("out1 = %+v, want non-empty ContextId and reply:step one", out1)
	}

	// 2. Second call passing context_id continues the prior subagent conversation.
	out2 := callAgent(t, agentTool, models.AgentInput{ContextId: out1.ContextId, Prompts: "step two"})
	if out2.ContextId == "" || out2.ContextId == out1.ContextId || out2.LastResponseText != "reply:step one|step two" {
		t.Fatalf("out2 = %+v (prev %q)", out2, out1.ContextId)
	}

	// 3. Third call without context_id starts a fresh subagent context.
	out3 := callAgent(t, agentTool, models.AgentInput{Prompts: "fresh"})
	if out3.LastResponseText != "reply:fresh" {
		t.Fatalf("out3.LastResponseText = %q, want reply:fresh", out3.LastResponseText)
	}

	// 4. Unknown context_id returns an error without invoking the model.
	callsBefore := len(seenPrompts)
	if _, err := callAgentRaw(t, t.Context(), agentTool, models.AgentInput{ContextId: "does-not-exist", Prompts: "hi"}); err == nil || !strings.Contains(err.Error(), `context "does-not-exist" not found`) {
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
		input       models.AgentInput
		wantErrSub  string
	}{
		{
			name:       "context_id without store errors",
			input:      models.AgentInput{ContextId: "ctx-1", Prompts: "hi"},
			wantErrSub: "context store is not configured",
		},
		{
			name:  "without store omits context_id",
			input: models.AgentInput{Prompts: "hi"},
		},
		{
			name:        "save failure omits context_id",
			closedStore: true,
			input:       models.AgentInput{Prompts: "hi"},
		},
		{
			name:        "load context error fails fast",
			closedStore: true,
			input:       models.AgentInput{ContextId: "broken-child", Prompts: "continue"},
			wantErrSub:  "failed to load context",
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
			raw, err := callAgentRaw(t, t.Context(), newTestAgentTool(t, model, st, AgentOptions{}), tc.input)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(string(raw), `"context_id"`) {
				t.Fatalf("expected context_id omitted, got %s", raw)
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
			return callAgentEvents("c1", models.AgentInput{ContextId: "other-tenant-ctx", Prompts: "sub:steal"})
		case 2:
			restrictedErr = lastToolResult(messages)
			return callAgentEvents("c2", models.AgentInput{Prompts: "sub:one"})
		case 3:
			firstSubCtxID = lastAgentOutput(messages).ContextId
			return callAgentEvents("c3", models.AgentInput{ContextId: firstSubCtxID, Prompts: "sub:two"})
		case 4:
			continuedSubReply = lastAgentOutput(messages).LastResponseText
			return []models.Event{&models.OutputText{Text: "turn1-done"}}
		case 5:
			return callAgentEvents("c4", models.AgentInput{ContextId: firstSubCtxID, Prompts: "sub:three"})
		default:
			nextTurnSubReply = lastAgentOutput(messages).LastResponseText
			return []models.Event{&models.OutputText{Text: "turn2-done"}}
		}
	})

	rt := &Runtime{Settings: &setting.Settings{MaxStepsAfterUserPrompt: 10}, Model: model, Store: st}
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
			return callAgentEvents("n1", models.AgentInput{ContextId: "other-tenant-ctx", Prompts: "steal"})
		}
		nestedErr = lastToolResult(messages)
		return []models.Event{&models.OutputText{Text: "child-done"}}
	})
	openAgentTool := newTestAgentTool(t, nestedModel, st, AgentOptions{RestrictSubagentContexts: false})
	callAgent(t, openAgentTool, models.AgentInput{
		ToolNames: []string{models.AgentToolName},
		Prompts:   "try reading another context",
	})
	if !strings.Contains(nestedErr, "not found or not accessible") {
		t.Fatalf("expected nested subagent context access to be denied, got %q", nestedErr)
	}
}
