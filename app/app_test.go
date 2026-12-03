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
