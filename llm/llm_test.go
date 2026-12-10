package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

func TestStreamSkipsEmitWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	runStream(ctx, func(ev models.Event) {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}, func(emit func(models.Event)) error {
		for range 20 {
			emit(&models.OutputText{Text: "x"})
		}
		return nil
	})
}

func TestStreamEmitsErrorOnlyWhenActive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runStream(ctx, func(ev models.Event) {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}, func(_ func(models.Event)) error {
		return errors.New("boom")
	})

	var gotErr *models.OutputErr
	runStream(t.Context(), func(ev models.Event) {
		if e, ok := ev.(*models.OutputErr); ok {
			gotErr = e
		}
	}, func(_ func(models.Event)) error {
		return errors.New("boom")
	})
	if gotErr == nil || gotErr.Err != "boom" {
		t.Fatalf("got OutputErr=%v, want boom", gotErr)
	}
}

func TestParseToolArgsMapAlwaysNonNilAndDropsTruncatedJSON(t *testing.T) {
	for _, raw := range []string{
		"",
		"null",
		"  null  ",
		"invalid",
		"[]",
		`{"cmd":"ls","truncated":`,
		`{"a":1,"b":"unterminated`,
	} {
		got := parseToolArgsMap(raw)
		if got == nil {
			t.Fatalf("parseToolArgsMap(%q) = nil, want non-nil map", raw)
		}
		if len(got) != 0 {
			t.Fatalf("parseToolArgsMap(%q) = %v, want empty map", raw, got)
		}
	}
	got := parseToolArgsMap(`{"cmd":"ls"}`)
	if got["cmd"] != "ls" {
		t.Fatalf("ParseToolArgsMap object = %v, want cmd=ls", got)
	}
}

func TestWalkMessagesDedupAndRoles(t *testing.T) {
	var users, assistants []string
	var callBatches [][]*models.ToolCall

	walkMessages([]models.Message{
		&models.UserPrompt{Text: "u1"},
		&models.Summary{Text: "s1"},
		&models.AgentReasoning{Reasoning: "secret"},
		&models.AgentResponse{Text: "a1"},
		&models.OutputErr{Err: "e1"},
		&models.ToolCalls{},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash"},
			{CallId: "c1", Name: "bash"},
			{CallId: "c2", Name: "lua"},
		}},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c2", Name: "lua"},
		}},
	}, messageHandler{
		user:      func(s string) { users = append(users, s) },
		assistant: func(s string) { assistants = append(assistants, s) },
		toolCalls: func(items []*models.ToolCall) { callBatches = append(callBatches, items) },
	})

	if len(users) != 2 || users[0] != "u1" || users[1] != "s1" {
		t.Fatalf("users = %v, want [u1 s1]", users)
	}
	if len(assistants) != 2 || assistants[0] != "a1" || assistants[1] != "e1" {
		t.Fatalf("assistants = %v, want [a1 e1]", assistants)
	}
	if len(callBatches) != 1 || len(callBatches[0]) != 2 || callBatches[0][0].CallId != "c1" || callBatches[0][1].CallId != "c2" {
		t.Fatalf("callBatches = %v, want 1 batch of [c1, c2]", callBatches)
	}
}

func TestUnmarshalToolSchemaReturnsError(t *testing.T) {
	cases := []struct {
		name string
		tool *tool.Tool
	}{
		{name: "nil tool", tool: nil},
		{name: "empty schema", tool: &tool.Tool{Name: "empty"}},
		{name: "whitespace schema", tool: &tool.Tool{Name: "ws", InputSchema: []byte("   \t\n ")}},
		{name: "invalid json", tool: &tool.Tool{Name: "bad", InputSchema: []byte("{invalid")}},
		{name: "null json", tool: &tool.Tool{Name: "null", InputSchema: []byte("null")}},
		{name: "padded null json", tool: &tool.Tool{Name: "padded_null", InputSchema: []byte("  null  ")}},
		{name: "array json", tool: &tool.Tool{Name: "arr", InputSchema: []byte("[]")}},
		{name: "string json", tool: &tool.Tool{Name: "str", InputSchema: []byte(`"object"`)}},
		{name: "number json", tool: &tool.Tool{Name: "num", InputSchema: []byte("123")}},
	}
	identity := func(_ *tool.Tool, schema map[string]any) map[string]any { return schema }
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mapTools([]*tool.Tool{tc.tool}, identity); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	got, err := mapTools([]*tool.Tool{{
		Name:        "ok",
		InputSchema: []byte(`  {"type":"object"}  `),
	}}, identity)
	if err != nil {
		t.Fatalf("unexpected error for valid schema: %v", err)
	}
	if got[0]["type"] != "object" {
		t.Fatalf("got schema %v, want type=object", got[0])
	}
}

func TestNormalizeToolArgsJSON(t *testing.T) {
	for _, raw := range []string{"", "  ", "null", "[]", "{bad"} {
		if got := normalizeToolArgsJSON(raw); got != "{}" {
			t.Fatalf("normalizeToolArgsJSON(%q) = %q, want {}", raw, got)
		}
	}
	if got := normalizeToolArgsJSON(` {"a":1} `); got != `{"a":1}` {
		t.Fatalf("got %q", got)
	}
}

func TestWalkMessagesSkipsNilAndEmptyToolCallFields(t *testing.T) {
	var users, assistants []string
	var batches [][]*models.ToolCall
	walkMessages([]models.Message{
		nil,
		(*models.UserPrompt)(nil),
		&models.UserPrompt{Text: ""},
		&models.AgentResponse{Text: "orphan"},
		&models.UserPrompt{Text: "hi"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "", Name: "bash"},
			{CallId: "c1", Name: ""},
			{CallId: "c2", Name: "bash"},
		}},
	}, messageHandler{
		requireLeadingUser: true,
		user:               func(s string) { users = append(users, s) },
		assistant:          func(s string) { assistants = append(assistants, s) },
		toolCalls:          func(items []*models.ToolCall) { batches = append(batches, items) },
	})
	if len(assistants) != 0 {
		t.Fatalf("expected orphan assistant skipped after empty user prompt, got %v", assistants)
	}
	if len(batches) != 1 || len(batches[0]) != 1 || batches[0][0].CallId != "c2" {
		t.Fatalf("unexpected batches: %+v", batches)
	}
}

type unknownMessage struct{ models.Message }

func TestWalkMessagesPanicsOnInvalidMessages(t *testing.T) {
	cases := []struct {
		name string
		msg  models.Message
	}{
		{name: "unknown message type", msg: &unknownMessage{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
			}()
			walkMessages([]models.Message{tc.msg}, messageHandler{})
		})
	}
}

func TestThoughtCacheBoundsSize(t *testing.T) {
	var c thoughtCache[string]
	items := []string{"sig"}

	for i := range maxCachedThoughts {
		c.put(fmt.Sprintf("call-%d", i), items)
	}
	// Adding one past the cap clears older entries and retains the newest.
	c.put("call-overflow", items)
	if len(c.get("call-0")) != 0 {
		t.Fatal("expected old entries to be cleared past cap")
	}
	if len(c.get("call-overflow")) != 1 {
		t.Fatal("expected newest entry to remain cached")
	}
}

type sseFrame struct{ name, data string }

func serveSSE(t *testing.T, frames []sseFrame) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, f := range frames {
			if f.name != "" {
				fmt.Fprintf(w, "event: %s\n", f.name)
			}
			fmt.Fprintf(w, "data: %s\n\n", f.data)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func serveSSEData(t *testing.T, events []string) (*httptest.Server, *int) {
	t.Helper()
	frames := make([]sseFrame, len(events))
	for i, data := range events {
		frames[i] = sseFrame{data: data}
	}
	return serveSSE(t, frames)
}

func collectStream(c Model, ctx context.Context, instructions []string, tools []*tool.Tool, messages []models.Message) []models.Event {
	var got []models.Event
	c.GenerateStream(ctx, instructions, tools, messages, func(ev models.Event) {
		got = append(got, ev)
	})
	return got
}
