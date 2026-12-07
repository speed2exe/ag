package anthropic

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/speed2exe/ag/models"
)

type unknownMessage struct{ models.Message }

func TestToAnthropicMessagesToolRolesAndCoalescing(t *testing.T) {
	msgs := toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "hello"},
		&models.SystemReminder{Text: "step 1"},
		&models.AgentResponse{Text: "calling tools"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"command":"echo 1"}`, Result: "1"},
			{CallId: "c2", Name: "bash", Args: "", Result: "2"},
		}},
	}, nil, true)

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

func TestUsageAccumulatorIncludesCacheTokens(t *testing.T) {
	var u usageAccumulator
	u.updateInput(100, 200, 300)
	// Simulate message_delta with 0 input counters and updated output tokens.
	u.updateInput(0, 0, 0)
	u.outputTokens = 50
	u.outputTokensReasoning = 10

	got := u.toModel()
	if got.InputTokens != 600 || got.InputTokensCached != 300 || got.OutputTokens != 50 || got.OutputTokensReasoning != 10 {
		t.Fatalf("got %+v, want Input=600 Cached=300 Out=50 Reasoning=10", got)
	}
}

func TestToAnthropicMessagesSkipsAssistantAfterEmptyLeadingUser(t *testing.T) {
	msgs := toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: ""},
		&models.AgentResponse{Text: "orphan assistant"},
		&models.UserPrompt{Text: "real prompt"},
	}, nil, true)
	if len(msgs) != 1 || msgs[0].Role != anthropic.MessageParamRoleUser {
		t.Fatalf("msgs = %#v, want single user message", msgs)
	}
}

func TestAnthropicEmptyToolResultAndCanEnableThinking(t *testing.T) {
	msgs := toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "run"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{}`, Result: ""},
		}},
	}, nil, true)
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3", len(msgs))
	}
	tr := msgs[2].Content[0].OfToolResult
	if tr == nil || len(tr.Content) != 0 {
		t.Fatalf("expected empty Content slice on empty tool_result, got %+v", tr)
	}
	if canEnableThinking(msgs) {
		t.Fatal("expected canEnableThinking=false when active-loop tool_use lacks cached thinking block")
	}

	var tc thoughtCache
	tc.Put("c1", []anthropic.ContentBlockParamUnion{anthropic.NewThinkingBlock("sig1", "thought1")})
	tc.Put("c2", []anthropic.ContentBlockParamUnion{anthropic.NewThinkingBlock("sig2", "thought2")})
	msgsWithThoughts := toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "run"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{}`, Result: "ok"},
			{CallId: "c2", Name: "lua", Args: `{}`, Result: "ok"},
		}},
	}, &tc, true)
	if !canEnableThinking(msgsWithThoughts) {
		t.Fatal("expected canEnableThinking=true when active-loop tool_use starts with thinking")
	}
	// Verify interleaved order: thinking1 -> tool_use1 -> thinking2 -> tool_use2
	asst := msgsWithThoughts[1].Content
	if len(asst) != 4 || asst[0].OfThinking == nil || asst[1].OfToolUse == nil || asst[2].OfThinking == nil || asst[3].OfToolUse == nil {
		t.Fatalf("unexpected interleaved block order: %+v", asst)
	}
}

func TestCanEnableThinkingWithTrailingSystemReminderAfterToolCalls(t *testing.T) {
	history := []models.Message{
		&models.UserPrompt{Text: "run bash"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"cmd":"ls"}`, Result: "file.go"},
		}},
		&models.SystemReminder{Text: "Agent loop step 2/32."},
	}

	// Without cached thinking block, trailing SystemReminder coalesces into the
	// tool_result user message; canEnableThinking must still inspect the active
	// tool-use loop and return false.
	msgsWithoutThinking := toAnthropicMessages(history, nil, true)
	if len(msgsWithoutThinking) != 3 {
		t.Fatalf("len(msgs) = %d, want 3", len(msgsWithoutThinking))
	}
	if len(msgsWithoutThinking[2].Content) != 2 {
		t.Fatalf("expected coalesced tool_result + reminder text, got %d blocks", len(msgsWithoutThinking[2].Content))
	}
	if canEnableThinking(msgsWithoutThinking) {
		t.Fatal("expected canEnableThinking=false when active tool_use lacks thinking despite trailing SystemReminder")
	}

	// With cached thinking block present, canEnableThinking must return true.
	var tc thoughtCache
	tc.Put("c1", []anthropic.ContentBlockParamUnion{anthropic.NewThinkingBlock("sig1", "planning")})
	msgsWithThinking := toAnthropicMessages(history, &tc, true)
	if !canEnableThinking(msgsWithThinking) {
		t.Fatal("expected canEnableThinking=true when active tool_use has thinking with trailing SystemReminder")
	}
}

func TestGenerateStreamPanicsSynchronouslyOnInvalidMessages(t *testing.T) {
	c := &Client{model: "claude-sonnet-4-5"}

	t.Run("unexpanded ContextId", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected synchronous panic for ContextId")
			}
		}()
		_ = c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&models.ContextId{Id: "ctx-1"},
		})
	})

	t.Run("unknown message type", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected synchronous panic for unknown message type")
			}
		}()
		_ = c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&unknownMessage{},
		})
	})
}

func TestGenerateStreamSSE(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []struct{ name, data string }{
			{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":25,"output_tokens":1}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hi there"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_1","name":"bash","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":2}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
		for _, ev := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	c := &Client{
		client: anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(srv.URL)),
		model:  "claude-sonnet-4-5",
	}

	// Empty messages should return a synchronous error without making an HTTP call.
	emptyCh := c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: ""}})
	var emptyErr *models.OutputErr
	for ev := range emptyCh {
		if e, ok := ev.(*models.OutputErr); ok {
			emptyErr = e
		}
	}
	if emptyErr == nil || hits != 0 {
		t.Fatalf("empty messages: err=%v hits=%d, want error and 0 HTTP hits", emptyErr, hits)
	}

	ch := c.GenerateStream(t.Context(), []string{"sys"}, nil, []models.Message{
		&models.UserPrompt{Text: "hello"},
	})
	var (
		reasoning strings.Builder
		text      strings.Builder
		fnCalls   []*models.OutputFnCall
		fnArgs    strings.Builder
		usage     *models.TokenUsage
		outErr    *models.OutputErr
	)
	for ev := range ch {
		switch e := ev.(type) {
		case *models.OutputReasoning:
			reasoning.WriteString(e.Reasoning)
		case *models.OutputText:
			text.WriteString(e.Text)
		case *models.OutputFnCall:
			fnCalls = append(fnCalls, e)
		case *models.OutputFnArgs:
			fnArgs.WriteString(e.Args)
		case *models.TokenUsage:
			usage = e
		case *models.OutputErr:
			outErr = e
		}
	}
	if outErr != nil {
		t.Fatalf("unexpected OutputErr: %v", outErr.Err)
	}
	if reasoning.String() != "plan" {
		t.Fatalf("reasoning = %q, want plan", reasoning.String())
	}
	if text.String() != "hi there" {
		t.Fatalf("text = %q, want 'hi there'", text.String())
	}
	if len(fnCalls) != 1 || fnCalls[0].CallId != "call_1" || fnCalls[0].Name != "bash" {
		t.Fatalf("fnCalls = %+v", fnCalls)
	}
	if fnArgs.String() != `{"cmd":"ls"}` {
		t.Fatalf("fnArgs = %q, want {\"cmd\":\"ls\"}", fnArgs.String())
	}
	if usage == nil || usage.InputTokens != 175 || usage.InputTokensCached != 25 || usage.OutputTokens != 42 {
		t.Fatalf("usage = %+v, want Input=175 Cached=25 Output=42", usage)
	}
	// Verify thinking block was cached for call_1 so next turn preserves it.
	if cached, ok := c.thoughts.Get("call_1"); !ok || len(cached) != 1 || cached[0].OfThinking == nil {
		t.Fatalf("expected cached thinking block for call_1, got ok=%v blocks=%+v", ok, cached)
	}
}

func TestToAnthropicMessagesFlattensToolCallsWhenNoToolsDeclared(t *testing.T) {
	history := []models.Message{
		&models.UserPrompt{Text: "check repo"},
		&models.AgentResponse{Text: "running bash"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"command":"ls"}`, Result: "main.go"},
			{CallId: "c2", Name: "bash", Args: "", Result: ""},
		}},
		&models.AgentResponse{Text: "saw main.go"},
		&models.UserPrompt{Text: "summarize without tools"},
	}

	msgs := toAnthropicMessages(history, nil, false)
	// Expect alternating user / assistant / user / assistant / user with no tool_use or tool_result blocks.
	if len(msgs) != 5 {
		t.Fatalf("len(msgs) = %d, want 5", len(msgs))
	}
	for i, msg := range msgs {
		wantRole := anthropic.MessageParamRoleUser
		if i%2 == 1 {
			wantRole = anthropic.MessageParamRoleAssistant
		}
		if msg.Role != wantRole {
			t.Fatalf("msgs[%d].Role = %q, want %q", i, msg.Role, wantRole)
		}
		for j, blk := range msg.Content {
			if blk.OfToolUse != nil || blk.OfToolResult != nil {
				t.Fatalf("msgs[%d].Content[%d] unexpectedly contains tool block when tools are absent", i, j)
			}
			if blk.OfText == nil || blk.OfText.Text == "" {
				t.Fatalf("msgs[%d].Content[%d] expected non-empty text block", i, j)
			}
		}
	}
	if !strings.Contains(msgs[1].Content[1].OfText.Text, `[Tool call: bash({"command":"ls"})]`) {
		t.Fatalf("unexpected flattened tool call text: %q", msgs[1].Content[1].OfText.Text)
	}
	if !strings.Contains(msgs[2].Content[0].OfText.Text, "main.go") {
		t.Fatalf("unexpected flattened tool result text: %q", msgs[2].Content[0].OfText.Text)
	}
	if !strings.Contains(msgs[2].Content[1].OfText.Text, "(empty)") {
		t.Fatalf("expected (empty) placeholder for empty tool result, got %q", msgs[2].Content[1].OfText.Text)
	}
	if !canEnableThinking(msgs) {
		t.Fatal("expected canEnableThinking=true when tool calls are flattened to text")
	}
}

func TestGenerateStreamIgnoresOrphanInputJSONDelta(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		events := []struct{ name, data string }{
			{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","usage":{"input_tokens":0,"output_tokens":0}}}`},
			// Orphan delta with no active tool_use block.
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"orphan\":1}"}}`},
			// Invalid tool_use (empty id) followed by delta.
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"","name":"bash","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"bad\":true}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			// Valid tool_use: delta emitted while active, ignored after stop.
			{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_1","name":"bash","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":2}`},
			{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"stale\":true}"}}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":0}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
		for _, ev := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
		}
	}))
	defer srv.Close()

	c := &Client{
		client: anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(srv.URL)),
		model:  "claude-sonnet-4-5",
	}

	var got []models.Event
	for ev := range c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: "hi"}}) {
		got = append(got, ev)
	}
	// Expect only OutputFnCall + OutputFnArgs for call_1 (no orphan args, no zero TokenUsage).
	if len(got) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(got), got)
	}
	if fc, ok := got[0].(*models.OutputFnCall); !ok || fc.CallId != "call_1" || fc.Name != "bash" {
		t.Fatalf("got[0] = %#v, want call_1/bash", got[0])
	}
	if args, ok := got[1].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"ls"}` {
		t.Fatalf("got[1] = %#v, want valid tool args", got[1])
	}
}
