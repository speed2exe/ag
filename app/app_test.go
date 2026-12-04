package app

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/skill"
)

type stubModel struct {
	handler func(instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event
}

func (m *stubModel) GenerateStream(_ context.Context, instructions []string, tools []*tool.Tool, messages []models.Message) <-chan models.Event {
	evs := m.handler(instructions, tools, messages)
	ch := make(chan models.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestRuntimeNewAgentSubagentScopingAndNestedIsolation(t *testing.T) {
	var seenToolSets [][]string
	callNum := 0
	model := &stubModel{
		handler: func(instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event {
			names := make([]string, len(tools))
			for i, tl := range tools {
				names[i] = tl.Name
			}
			seenToolSets = append(seenToolSets, names)
			callNum++
			switch callNum {
			case 1:
				// First subagent delegates nested subagent attempting to escalate to "lua" (not in its allowed tools).
				args, _ := json.Marshal(models.AgentInput{
					ToolNames: []string{models.LuaToolName},
					Prompts:   "try escalate",
				})
				return []models.Event{
					&models.OutputFnCall{CallId: "c1", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			default:
				// Verify tool error was reported back to first subagent.
				lastToolErr := ""
				for _, msg := range messages {
					if tc, ok := msg.(*models.ToolCalls); ok && len(tc.Items) > 0 {
						lastToolErr = tc.Items[0].Result
					}
				}
				return []models.Event{&models.OutputText{Text: "nested=" + lastToolErr}}
			}
		},
	}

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

	extra := &tool.Tool{
		Name: "custom_extra",
		Call: func(context.Context, []byte) ([]byte, error) { return []byte("ok"), nil },
	}
	agent := rt.NewAgent(AgentOptions{
		ExtraTools:        []*tool.Tool{extra},
		ExtraInstructions: []string{"extra-inst"},
	})

	if !slices.Equal(agent.Instructions, []string{"base-inst", "extra-inst"}) {
		t.Fatalf("Instructions = %v, want [base-inst extra-inst]", agent.Instructions)
	}

	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	if agentTool == nil {
		t.Fatal("agent tool not registered")
	}

	args, _ := json.Marshal(models.AgentInput{
		ToolNames:  []string{models.AgentToolName, "custom_extra"},
		SkillPaths: []string{"/skills/a/SKILL.md"},
		Prompts:    "delegate",
	})
	rawOut, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agentTool.Call failed: %v", err)
	}
	var out models.AgentOutput
	if err := json.Unmarshal(rawOut, &out); err != nil {
		t.Fatalf("unmarshal AgentOutput: %v", err)
	}
	if !strings.Contains(out.LastResponseText, "tool lua not found") {
		t.Fatalf("expected nested subagent escalation to fail, got %q", out.LastResponseText)
	}
	if len(seenToolSets) < 1 || !slices.Equal(seenToolSets[0], []string{models.AgentToolName, "custom_extra"}) {
		t.Fatalf("first subagent tools = %v, want [agent custom_extra]", seenToolSets)
	}
}

func TestSubagentExcludedToolsCannotBeDelegated(t *testing.T) {
	rt := &Runtime{}
	secret := &tool.Tool{
		Name:        "parent_only_tool",
		InputSchema: []byte(`{"type":"object"}`),
		Call:        func(context.Context, []byte) ([]byte, error) { return []byte(`{}`), nil },
	}
	agent := rt.NewAgent(AgentOptions{
		ExtraTools:            []*tool.Tool{secret},
		SubagentExcludedTools: []string{"parent_only_tool"},
	})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	if agentTool == nil {
		t.Fatal("agent tool not registered")
	}
	_, err := agentTool.Call(t.Context(), []byte(`{"prompt":"hi","tool_names":["parent_only_tool"]}`))
	if err == nil {
		t.Fatal("expected error when subagent requests excluded parent_only_tool")
	}
}

func TestSubagentExcludedToolsExcludesAgentTool(t *testing.T) {
	var seenTools []string
	model := &stubModel{
		handler: func(_ []string, tools []*tool.Tool, _ []models.Message) []models.Event {
			for _, tl := range tools {
				seenTools = append(seenTools, tl.Name)
			}
			return []models.Event{&models.OutputText{Text: "ok"}}
		},
	}
	extra := &tool.Tool{
		Name:        "helper_tool",
		InputSchema: []byte(`{"type":"object"}`),
		Call:        func(context.Context, []byte) ([]byte, error) { return []byte(`{}`), nil },
	}
	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model:    model,
	}
	agent := rt.NewAgent(AgentOptions{
		ExtraTools:            []*tool.Tool{extra},
		SubagentExcludedTools: []string{models.AgentToolName},
	})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	if agentTool == nil {
		t.Fatal("parent agent should still have the agent tool registered")
	}
	// Subagent must not be allowed to request the excluded "agent" tool.
	if _, err := agentTool.Call(t.Context(), []byte(`{"prompt":"hi","tool_names":["agent"]}`)); err == nil || !strings.Contains(err.Error(), "tool agent not found") {
		t.Fatalf("expected error excluding agent tool from subagent, got %v", err)
	}
	// Non-excluded tools remain delegatable.
	if _, err := agentTool.Call(t.Context(), []byte(`{"prompt":"hi","tool_names":["helper_tool"]}`)); err != nil {
		t.Fatalf("expected delegation with helper_tool to succeed, got %v", err)
	}
	if !slices.Equal(seenTools, []string{"helper_tool"}) {
		t.Fatalf("subagent tools = %v, want [helper_tool]", seenTools)
	}
}

func TestSubagentCanceledContextSkipsRunnerAndObserver(t *testing.T) {
	observeCalled := false
	modelCalled := false
	model := &stubModel{
		handler: func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
			modelCalled = true
			return []models.Event{&models.OutputText{Text: "should not run"}}
		},
	}
	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model:    model,
	}
	agent := rt.NewAgent(AgentOptions{
		SubagentObserver: func() (func(models.Event), func(string)) {
			observeCalled = true
			return func(models.Event) {}, func(string) {}
		},
	})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := agentTool.Call(ctx, []byte(`{"prompt":"hi"}`)); err == nil {
		t.Fatal("expected context canceled error, got nil")
	}
	if observeCalled {
		t.Fatal("expected SubagentObserver NOT to be called on canceled context")
	}
	if modelCalled {
		t.Fatal("expected subagent model NOT to be called on canceled context")
	}
}

func TestSubagentContextIdContinuationAndErrors(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var seenPrompts [][]string
	model := &stubModel{
		handler: func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
			var prompts []string
			for _, msg := range messages {
				if up, ok := msg.(*models.UserPrompt); ok {
					prompts = append(prompts, up.Text)
				}
			}
			seenPrompts = append(seenPrompts, prompts)
			return []models.Event{&models.OutputText{Text: "reply:" + strings.Join(prompts, "|")}}
		},
	}

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model:    model,
		Store:    st,
	}
	agent := rt.NewAgent(AgentOptions{})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	if agentTool == nil {
		t.Fatal("agent tool not registered")
	}

	// 1. First call without context_id creates a new context and returns its ID.
	args1, _ := json.Marshal(models.AgentInput{Prompts: "step one"})
	raw1, err := agentTool.Call(t.Context(), args1)
	if err != nil {
		t.Fatalf("first agent call failed: %v", err)
	}
	var out1 models.AgentOutput
	if err := json.Unmarshal(raw1, &out1); err != nil {
		t.Fatalf("unmarshal out1: %v", err)
	}
	if out1.ContextId == "" {
		t.Fatal("expected non-empty ContextId in AgentOutput")
	}
	if out1.LastResponseText != "reply:step one" {
		t.Fatalf("out1.LastResponseText = %q, want %q", out1.LastResponseText, "reply:step one")
	}

	// 2. Second call passing context_id continues the prior subagent conversation.
	args2, _ := json.Marshal(models.AgentInput{ContextId: out1.ContextId, Prompts: "step two"})
	raw2, err := agentTool.Call(t.Context(), args2)
	if err != nil {
		t.Fatalf("second agent call failed: %v", err)
	}
	var out2 models.AgentOutput
	if err := json.Unmarshal(raw2, &out2); err != nil {
		t.Fatalf("unmarshal out2: %v", err)
	}
	if out2.ContextId == "" || out2.ContextId == out1.ContextId {
		t.Fatalf("expected new ContextId, got %q (prev %q)", out2.ContextId, out1.ContextId)
	}
	if out2.LastResponseText != "reply:step one|step two" {
		t.Fatalf("out2.LastResponseText = %q, want %q", out2.LastResponseText, "reply:step one|step two")
	}

	// 3. Third call without context_id starts a fresh subagent context.
	args3, _ := json.Marshal(models.AgentInput{Prompts: "fresh"})
	raw3, err := agentTool.Call(t.Context(), args3)
	if err != nil {
		t.Fatalf("third agent call failed: %v", err)
	}
	var out3 models.AgentOutput
	if err := json.Unmarshal(raw3, &out3); err != nil {
		t.Fatalf("unmarshal out3: %v", err)
	}
	if out3.LastResponseText != "reply:fresh" {
		t.Fatalf("out3.LastResponseText = %q, want %q", out3.LastResponseText, "reply:fresh")
	}

	// 4. Unknown context_id returns an error without invoking the model.
	callsBefore := len(seenPrompts)
	argsBad, _ := json.Marshal(models.AgentInput{ContextId: "does-not-exist", Prompts: "hi"})
	if _, err := agentTool.Call(t.Context(), argsBad); err == nil || !strings.Contains(err.Error(), `context "does-not-exist" not found`) {
		t.Fatalf("expected not found error for unknown context_id, got %v", err)
	}
	if len(seenPrompts) != callsBefore {
		t.Fatalf("expected model not to be called for unknown context_id")
	}
}

func TestSubagentContextIdWithoutStoreErrors(t *testing.T) {
	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model: &stubModel{
			handler: func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
				t.Fatal("model should not be called when store is nil and context_id is provided")
				return nil
			},
		},
	}
	agent := rt.NewAgent(AgentOptions{})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	args, _ := json.Marshal(models.AgentInput{ContextId: "ctx-1", Prompts: "hi"})
	if _, err := agentTool.Call(t.Context(), args); err == nil || !strings.Contains(err.Error(), "context store is not configured") {
		t.Fatalf("expected store not configured error, got %v", err)
	}
}

func TestSubagentWithoutStoreOmitsContextId(t *testing.T) {
	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model: &stubModel{
			handler: func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
				return []models.Event{&models.OutputText{Text: "ok"}}
			},
		},
	}
	agent := rt.NewAgent(AgentOptions{})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	args, _ := json.Marshal(models.AgentInput{Prompts: "hi"})
	raw, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agent call without store failed: %v", err)
	}
	if strings.Contains(string(raw), `"context_id"`) {
		t.Fatalf("expected context_id omitted when store is nil, got %s", string(raw))
	}
}

func TestSubagentSaveFailureOmitsContextId(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Close store so SaveContext fails while Store != nil.
	_ = st.Close()

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model: &stubModel{
			handler: func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
				return []models.Event{&models.OutputText{Text: "ok"}}
			},
		},
		Store: st,
	}
	agent := rt.NewAgent(AgentOptions{})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	args, _ := json.Marshal(models.AgentInput{Prompts: "hi"})
	raw, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agent call failed: %v", err)
	}
	if strings.Contains(string(raw), `"context_id"`) {
		t.Fatalf("expected context_id omitted when SaveContext fails, got %s", string(raw))
	}
}

func TestSubagentBrokenContextChainFailsFast(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Save a child context pointing to a missing parent context.
	if err := st.SaveContext("broken-child", []models.Message{
		&models.ContextId{Id: "missing-parent"},
		&models.UserPrompt{Text: "hello"},
	}); err != nil {
		t.Fatalf("SaveContext: %v", err)
	}

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model: &stubModel{
			handler: func(_ []string, _ []*tool.Tool, _ []models.Message) []models.Event {
				t.Fatal("model must not be called when LoadContext fails")
				return nil
			},
		},
		Store: st,
	}
	agent := rt.NewAgent(AgentOptions{})
	var agentTool *tool.Tool
	for _, tl := range agent.Tools {
		if tl.Name == models.AgentToolName {
			agentTool = tl
		}
	}
	args, _ := json.Marshal(models.AgentInput{ContextId: "broken-child", Prompts: "continue"})
	if _, err := agentTool.Call(t.Context(), args); err == nil || !strings.Contains(err.Error(), "failed to load context") {
		t.Fatalf("expected load error for broken context chain, got %v", err)
	}
}

func TestSubagentContextScopeRestrictionAndNestedIsolation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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
	var firstSubCtxID string
	var restrictedErr string
	var continuedSubReply string
	var nextTurnSubReply string
	model := &stubModel{
		handler: func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
			// Check if this is a subagent call by inspecting UserPrompt text.
			var prompts []string
			for _, m := range messages {
				if up, ok := m.(*models.UserPrompt); ok {
					prompts = append(prompts, up.Text)
				}
			}
			lastPrompt := prompts[len(prompts)-1]
			if strings.HasPrefix(lastPrompt, "sub:") {
				return []models.Event{&models.OutputText{Text: "sub-reply:" + strings.Join(prompts, "|")}}
			}

			// Parent turns.
			step++
			switch step {
			case 1:
				// Attempt cross-tenant access (must fail).
				args, _ := json.Marshal(models.AgentInput{ContextId: "other-tenant-ctx", Prompts: "sub:steal"})
				return []models.Event{
					&models.OutputFnCall{CallId: "c1", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			case 2:
				// Record error from step 1, then spawn a fresh subagent.
				if tcs, ok := messages[len(messages)-2].(*models.ToolCalls); ok && len(tcs.Items) == 1 {
					restrictedErr = tcs.Items[0].Result
				}
				args, _ := json.Marshal(models.AgentInput{Prompts: "sub:one"})
				return []models.Event{
					&models.OutputFnCall{CallId: "c2", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			case 3:
				// Continue the freshly minted subagent within the same turn.
				if tcs, ok := messages[len(messages)-2].(*models.ToolCalls); ok && len(tcs.Items) == 1 {
					var out models.AgentOutput
					_ = json.Unmarshal([]byte(tcs.Items[0].Result), &out)
					firstSubCtxID = out.ContextId
				}
				args, _ := json.Marshal(models.AgentInput{ContextId: firstSubCtxID, Prompts: "sub:two"})
				return []models.Event{
					&models.OutputFnCall{CallId: "c3", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			case 4:
				if tcs, ok := messages[len(messages)-2].(*models.ToolCalls); ok && len(tcs.Items) == 1 {
					var out models.AgentOutput
					_ = json.Unmarshal([]byte(tcs.Items[0].Result), &out)
					continuedSubReply = out.LastResponseText
				}
				return []models.Event{&models.OutputText{Text: "turn1-done"}}
			case 5:
				// Turn 2: continue firstSubCtxID from loaded history.
				args, _ := json.Marshal(models.AgentInput{ContextId: firstSubCtxID, Prompts: "sub:three"})
				return []models.Event{
					&models.OutputFnCall{CallId: "c4", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			default:
				if tcs, ok := messages[len(messages)-2].(*models.ToolCalls); ok && len(tcs.Items) == 1 {
					var out models.AgentOutput
					_ = json.Unmarshal([]byte(tcs.Items[0].Result), &out)
					nextTurnSubReply = out.LastResponseText
				}
				return []models.Event{&models.OutputText{Text: "turn2-done"}}
			}
		},
	}

	rt := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 10},
		Model:    model,
		Store:    st,
	}
	agent := rt.NewAgent(AgentOptions{RestrictSubagentContexts: true})

	turn1Ctx, s1 := agent.Run(t.Context(), "", "parent turn 1")
	for range s1 {
	}
	if !strings.Contains(restrictedErr, "not found or not accessible") {
		t.Fatalf("expected cross-tenant error, got %q", restrictedErr)
	}
	if firstSubCtxID == "" {
		t.Fatal("expected firstSubCtxID to be set")
	}
	if continuedSubReply != "sub-reply:sub:one|sub:two" {
		t.Fatalf("continuedSubReply = %q, want %q", continuedSubReply, "sub-reply:sub:one|sub:two")
	}

	_, s2 := agent.Run(t.Context(), turn1Ctx, "parent turn 2")
	for range s2 {
	}
	if nextTurnSubReply != "sub-reply:sub:one|sub:three" {
		t.Fatalf("nextTurnSubReply = %q, want %q", nextTurnSubReply, "sub-reply:sub:one|sub:three")
	}

	// 2. Nested subagent isolation even when root RestrictSubagentContexts=false:
	//    a fresh child subagent delegated the agent tool cannot load other-tenant-ctx.
	var nestedErr string
	nestedModel := &stubModel{
		handler: func(_ []string, _ []*tool.Tool, messages []models.Message) []models.Event {
			// Child subagent tries to read other-tenant-ctx via its own agent tool.
			if len(messages) == 2 { // UserPrompt + SystemReminder
				args, _ := json.Marshal(models.AgentInput{ContextId: "other-tenant-ctx", Prompts: "steal"})
				return []models.Event{
					&models.OutputFnCall{CallId: "n1", Name: models.AgentToolName},
					&models.OutputFnArgs{Args: string(args)},
				}
			}
			if tcs, ok := messages[len(messages)-2].(*models.ToolCalls); ok && len(tcs.Items) == 1 {
				nestedErr = tcs.Items[0].Result
			}
			return []models.Event{&models.OutputText{Text: "child-done"}}
		},
	}
	rtOpen := &Runtime{
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
		Model:    nestedModel,
		Store:    st,
	}
	openAgent := rtOpen.NewAgent(AgentOptions{RestrictSubagentContexts: false})
	var openAgentTool *tool.Tool
	for _, tl := range openAgent.Tools {
		if tl.Name == models.AgentToolName {
			openAgentTool = tl
		}
	}
	args, _ := json.Marshal(models.AgentInput{
		ToolNames: []string{models.AgentToolName},
		Prompts:   "try reading another context",
	})
	if _, err := openAgentTool.Call(t.Context(), args); err != nil {
		t.Fatalf("child agent call failed: %v", err)
	}
	if !strings.Contains(nestedErr, "not found or not accessible") {
		t.Fatalf("expected nested subagent context access to be denied, got %q", nestedErr)
	}
}
