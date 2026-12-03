package anthropic

import (
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/speed2exe/ag/models"
)

func TestToAnthropicMessagesToolRolesAndCoalescing(t *testing.T) {
	msgs := toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "hello"},
		&models.SystemReminder{Text: "step 1"},
		&models.AgentResponse{Text: "calling tools"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"command":"echo 1"}`, Result: "1"},
			{CallId: "c2", Name: "bash", Args: "", Result: "2"},
		}},
	})

	// Expect: user(hello + step 1), assistant(text + 2 tool_use), user(2 tool_result).
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3", len(msgs))
	}
	if msgs[0].Role != anthropic.MessageParamRoleUser || len(msgs[0].Content) != 2 {
		t.Fatalf("msgs[0] = role %q len %d, want user len 2", msgs[0].Role, len(msgs[0].Content))
	}
	if msgs[1].Role != anthropic.MessageParamRoleAssistant || len(msgs[1].Content) != 3 {
		t.Fatalf("msgs[1] = role %q len %d, want assistant len 3", msgs[1].Role, len(msgs[1].Content))
	}
	if _, ok := msgs[1].Content[1].OfToolUse.Input.(map[string]any); !ok {
		t.Fatalf("tool_use input type = %T, want map[string]any", msgs[1].Content[1].OfToolUse.Input)
	}
	if msgs[2].Role != anthropic.MessageParamRoleUser || len(msgs[2].Content) != 2 {
		t.Fatalf("msgs[2] = role %q len %d, want user len 2", msgs[2].Role, len(msgs[2].Content))
	}
	if msgs[2].Content[0].OfToolResult == nil || msgs[2].Content[1].OfToolResult == nil {
		t.Fatal("expected tool_result blocks in user message")
	}
}
