package app

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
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
