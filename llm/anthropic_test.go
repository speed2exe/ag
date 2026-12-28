package llm

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

func newAnthropicTestClient(baseURL string) *anthropicClient {
	return &anthropicClient{
		client: anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(baseURL)),
		model:  "claude-sonnet-4-5",
	}
}

func TestToAnthropicMessagesToolRolesAndCoalescing(t *testing.T) {
	msgs := (&anthropicClient{}).toAnthropicMessages([]models.Message{
		&models.Summary{Text: "prev summary"},
		&models.UserPrompt{Text: "hello"},
		&models.AgentResponse{Text: "calling tools"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"command":"echo 1"}`, Result: "1"},
			{CallId: "c2", Name: "bash", Args: "", Result: "2"},
		}},
	}, true)

	// Expect: user(prev summary + hello), assistant(text + 2 tool_use), user(2 tool_result).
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

func TestToAnthropicMessagesSkipsAssistantAfterEmptyLeadingUser(t *testing.T) {
	msgs := (&anthropicClient{}).toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: ""},
		&models.AgentResponse{Text: "orphan assistant"},
		&models.UserPrompt{Text: "real prompt"},
	}, true)
	if len(msgs) != 1 || msgs[0].Role != anthropic.MessageParamRoleUser {
		t.Fatalf("msgs = %#v, want single user message", msgs)
	}
}

func TestAnthropicEmptyToolResultAndCanEnableThinking(t *testing.T) {
	msgs := (&anthropicClient{}).toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "run"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{}`, Result: ""},
		}},
	}, true)
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3", len(msgs))
	}
	if tr := msgs[2].Content[0].OfToolResult; tr == nil || len(tr.Content) != 0 {
		t.Fatalf("expected empty Content slice on empty tool_result, got %+v", tr)
	}
	if canEnableThinking(msgs) {
		t.Fatal("expected canEnableThinking=false when active-loop tool_use lacks cached thinking block")
	}

	var c anthropicClient
	c.thoughts.put("c1", []anthropicThought{{block: anthropic.NewThinkingBlock("sig1", "thought1")}})
	c.thoughts.put("c2", []anthropicThought{{block: anthropic.NewThinkingBlock("sig2", "thought2")}})
	msgsWithThoughts := c.toAnthropicMessages([]models.Message{
		&models.UserPrompt{Text: "run"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{}`, Result: "ok"},
			{CallId: "c2", Name: "lua", Args: `{}`, Result: "ok"},
		}},
	}, true)
	if !canEnableThinking(msgsWithThoughts) {
		t.Fatal("expected canEnableThinking=true when active-loop tool_use starts with thinking")
	}
	// Verify interleaved order: thinking1 -> tool_use1 -> thinking2 -> tool_use2.
	asst := msgsWithThoughts[1].Content
	if len(asst) != 4 || asst[0].OfThinking == nil || asst[1].OfToolUse == nil || asst[2].OfThinking == nil || asst[3].OfToolUse == nil {
		t.Fatalf("unexpected interleaved block order: %+v", asst)
	}
}

func TestAnthropicReplaysThoughtsAroundText(t *testing.T) {
	tests := []struct {
		name   string
		stream []string // "text" or the thinking content
		want   []string
	}{
		{"think text call", []string{"A", "text"}, []string{"A", "text", "call"}},
		{"think text think call", []string{"A", "text", "B"}, []string{"A", "text", "B", "call"}},
		{"think think text think call", []string{"A", "B", "text", "C"}, []string{"A", "B", "text", "C", "call"}},
		// The turn must begin with a thought for thinking to stay enabled.
		{"text think call", []string{"text", "A"}, []string{"A", "text", "call"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c anthropicClient
			state := anthropicStreamState{thoughts: &c.thoughts, send: func(models.Event) {}}
			handle := func(event string) {
				t.Helper()
				var ev anthropic.MessageStreamEventUnion
				if err := json.Unmarshal([]byte(event), &ev); err != nil {
					t.Fatalf("unmarshal event: %v", err)
				}
				state.handleEvent(ev)
			}
			for _, block := range tt.stream {
				if block == "text" {
					handle(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
					handle(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"text"}}`)
				} else {
					handle(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"` + block + `","signature":"sig"}}`)
				}
				handle(`{"type":"content_block_stop","index":0}`)
			}
			handle(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c1","name":"bash","input":{}}}`)

			msgs := c.toAnthropicMessages([]models.Message{
				&models.UserPrompt{Text: "go"},
				&models.AgentResponse{Text: "text"},
				&models.ToolCalls{Items: []*models.ToolCall{{CallId: "c1", Name: "bash", Args: "{}", Result: "ok"}}},
			}, true)
			var got []string
			for _, b := range msgs[1].Content {
				switch {
				case b.OfThinking != nil:
					got = append(got, b.OfThinking.Thinking)
				case b.OfText != nil:
					got = append(got, b.OfText.Text)
				case b.OfToolUse != nil:
					got = append(got, "call")
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("replayed order = %v, want %v", got, tt.want)
			}
			if !canEnableThinking(msgs) {
				t.Fatal("canEnableThinking = false, want true")
			}
		})
	}
}

func TestCanEnableThinkingWithCoalescedUserTextAfterToolCalls(t *testing.T) {
	history := []models.Message{
		&models.UserPrompt{Text: "run bash"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: `{"cmd":"ls"}`, Result: "file.go"},
		}},
		&models.UserPrompt{Text: "continue"},
	}

	// Without cached thinking block, trailing user text coalesces into the
	// tool_result user message; canEnableThinking must still inspect the active
	// tool-use loop and return false.
	msgsWithoutThinking := (&anthropicClient{}).toAnthropicMessages(history, true)
	if len(msgsWithoutThinking) != 3 || len(msgsWithoutThinking[2].Content) != 2 {
		t.Fatalf("expected 3 messages with 2 blocks in final user message, got %+v", msgsWithoutThinking)
	}
	if canEnableThinking(msgsWithoutThinking) {
		t.Fatal("expected canEnableThinking=false when active tool_use lacks thinking despite trailing user text")
	}

	// With cached thinking block present, canEnableThinking must return true.
	var c anthropicClient
	c.thoughts.put("c1", []anthropicThought{{block: anthropic.NewThinkingBlock("sig1", "planning")}})
	if !canEnableThinking(c.toAnthropicMessages(history, true)) {
		t.Fatal("expected canEnableThinking=true when active tool_use has thinking with trailing user text")
	}
}

func TestGenerateStreamSSE(t *testing.T) {
	srv, hits := serveSSE(t, []sseFrame{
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
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42,"output_tokens_details":{"thinking_tokens":10}}}`},
		{"message_stop", `{"type":"message_stop"}`},
	})
	c := newAnthropicTestClient(srv.URL)

	assertEmptyInputError(t, c, hits, &models.UserPrompt{Text: ""})

	got := collectStream(t, c, []string{"sys"}, &models.UserPrompt{Text: "hello"})
	assertEvents(t, got,
		&models.OutputReasoning{Reasoning: "plan"},
		&models.OutputText{Text: "hi there"},
		&models.OutputFnCall{CallId: "call_1", Name: "bash"},
		&models.OutputFnArgs{Args: `{"cmd":`},
		&models.OutputFnArgs{Args: `"ls"}`},
		&models.TokenUsage{InputTokens: 175, InputTokensCached: 25, OutputTokens: 42, OutputTokensReasoning: 10},
	)
	// Verify thinking block was cached for call_1 so next turn preserves it.
	if cached := c.thoughts.get("call_1"); len(cached) != 1 || cached[0].block.OfThinking == nil {
		t.Fatalf("expected cached thinking block for call_1, got blocks=%+v", cached)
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

	msgs := (&anthropicClient{}).toAnthropicMessages(history, false)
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
	srv, _ := serveSSE(t, []sseFrame{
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
	})

	got := collectStream(t, newAnthropicTestClient(srv.URL), nil, &models.UserPrompt{Text: "hi"})
	assertEvents(t, got,
		&models.OutputFnCall{CallId: "call_1", Name: "bash"},
		&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
	)
}

func TestAnthropicToolSchemaDeterministicAndNormalized(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	tools := []*tool.Tool{{
		Name:        "demo",
		Description: "demo tool",
		InputSchema: []byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","properties":{"z":{"type":"string"},"a":{"type":"number"}},"additionalProperties":false}`),
	}}
	client := newAnthropicTestClient(srv.URL)
	for range 10 {
		client.GenerateStream(t.Context(), nil, tools, []models.Message{&models.UserPrompt{Text: "hi"}}, GenerateOptions{}, func(models.Event) {})
	}
	if len(bodies) != 10 {
		t.Fatalf("captured %d requests, want 10", len(bodies))
	}
	first := bodies[0]
	if strings.Contains(first, "$schema") {
		t.Fatalf("expected $schema stripped, got %s", first)
	}
	if !strings.Contains(first, `"type":"object"`) || !strings.Contains(first, `"additionalProperties":false`) {
		t.Fatalf("expected defaulted type and preserved keywords, got %s", first)
	}
	for i, b := range bodies[1:] {
		if b != first {
			t.Fatalf("request %d non-deterministic:\ngot:  %s\nwant: %s", i+1, b, first)
		}
	}
}

func TestAnthropicPreservesCacheControlWithDisableCacheWrites(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	client := newAnthropicTestClient(srv.URL)
	msgs := []models.Message{&models.UserPrompt{Text: "hi"}}
	client.GenerateStream(t.Context(), nil, nil, msgs, GenerateOptions{}, func(models.Event) {})
	client.GenerateStream(t.Context(), nil, nil, msgs, GenerateOptions{DisableCacheWrites: true}, func(models.Event) {})

	if len(bodies) != 2 {
		t.Fatalf("captured %d requests, want 2", len(bodies))
	}
	for i, body := range bodies {
		if !strings.Contains(body, `"cache_control":{"type":"ephemeral"}`) {
			t.Fatalf("request %d missing ephemeral cache_control: %s", i, body)
		}
	}
}

func TestAnthropicEphemeralSuffixAndCacheBreakpoint(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	client := newAnthropicTestClient(srv.URL)
	opts := GenerateOptions{EphemeralSuffix: "<system-reminder>step 1</system-reminder>"}

	// Empty messages must still fail without sending the suffix alone.
	var emptyEvs []models.Event
	client.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: ""}}, opts, func(ev models.Event) {
		emptyEvs = append(emptyEvs, ev)
	})
	if len(bodies) != 0 || len(emptyEvs) != 1 {
		t.Fatalf("empty input: bodies=%d events=%#v, want 0 bodies and 1 OutputErr", len(bodies), emptyEvs)
	}
	if _, ok := emptyEvs[0].(*models.OutputErr); !ok {
		t.Fatalf("empty input event = %#v, want *models.OutputErr", emptyEvs[0])
	}

	// 1) Trailing user prompt: cache_control moves onto the user block before suffix.
	client.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: "hi"}}, opts, func(models.Event) {})

	// 2) Trailing empty tool_result: cache_control skips empty block to prior non-empty tool_result.
	tools := []*tool.Tool{{Name: "bash", InputSchema: []byte(`{"type":"object"}`)}}
	client.GenerateStream(t.Context(), nil, tools, []models.Message{
		&models.UserPrompt{Text: "run"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: "{}", Result: "ok"},
			{CallId: "c2", Name: "bash", Args: "{}", Result: ""},
		}},
	}, opts, func(models.Event) {})

	// 3) Trailing assistant turn: suffix does not re-enable thinking and appends a new user message.
	client.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.UserPrompt{Text: "hi"},
		&models.AgentResponse{Text: "partial"},
	}, opts, func(models.Event) {})

	if len(bodies) != 3 {
		t.Fatalf("captured %d requests, want 3", len(bodies))
	}

	type block struct {
		Type         string         `json:"type"`
		Text         string         `json:"text"`
		ToolUseID    string         `json:"tool_use_id"`
		CacheControl map[string]any `json:"cache_control"`
	}
	type payload struct {
		CacheControl map[string]any `json:"cache_control"`
		Thinking     map[string]any `json:"thinking"`
		Messages     []struct {
			Role    string  `json:"role"`
			Content []block `json:"content"`
		} `json:"messages"`
	}
	decode := func(raw string) payload {
		t.Helper()
		var p payload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatalf("unmarshal payload: %v\n%s", err, raw)
		}
		if p.CacheControl != nil {
			t.Fatalf("expected top-level cache_control omitted when block breakpoint set: %s", raw)
		}
		return p
	}

	p1 := decode(bodies[0])
	if len(p1.Messages) != 1 || len(p1.Messages[0].Content) != 2 {
		t.Fatalf("p1 messages = %+v, want 1 user message with 2 blocks", p1.Messages)
	}
	if p1.Messages[0].Content[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("p1 prompt block missing ephemeral cache_control: %+v", p1.Messages[0].Content[0])
	}
	if p1.Messages[0].Content[1].Text != opts.EphemeralSuffix || p1.Messages[0].Content[1].CacheControl != nil {
		t.Fatalf("p1 suffix block = %+v, want uncached suffix", p1.Messages[0].Content[1])
	}

	p2 := decode(bodies[1])
	lastBlocks := p2.Messages[len(p2.Messages)-1].Content
	if len(lastBlocks) != 3 {
		t.Fatalf("p2 last blocks = %+v, want 2 tool_result + suffix", lastBlocks)
	}
	if lastBlocks[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("p2 expected cache_control on first non-empty tool_result: %+v", lastBlocks[0])
	}
	if lastBlocks[1].CacheControl != nil {
		t.Fatalf("p2 expected empty tool_result skipped for cache_control: %+v", lastBlocks[1])
	}
	if lastBlocks[2].Text != opts.EphemeralSuffix || lastBlocks[2].CacheControl != nil {
		t.Fatalf("p2 suffix block = %+v, want uncached suffix", lastBlocks[2])
	}

	p3 := decode(bodies[2])
	if p3.Thinking != nil {
		t.Fatalf("p3 expected thinking disabled after trailing assistant turn: %+v", p3.Thinking)
	}
	if len(p3.Messages) != 3 || p3.Messages[2].Role != "user" || len(p3.Messages[2].Content) != 1 || p3.Messages[2].Content[0].Text != opts.EphemeralSuffix {
		t.Fatalf("p3 messages = %+v, want separate trailing user suffix message", p3.Messages)
	}
	if p3.Messages[1].Content[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("p3 assistant block missing ephemeral cache_control: %+v", p3.Messages[1].Content[0])
	}
}
