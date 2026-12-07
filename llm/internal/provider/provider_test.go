package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

func TestEmitSkipsWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ch := make(chan models.Event, 4)
	for range 20 {
		if emit(ctx, ch, &models.OutputText{Text: "x"}) {
			t.Fatal("emit returned true on already-canceled context")
		}
	}
	if len(ch) != 0 {
		t.Fatalf("expected 0 events emitted, got %d", len(ch))
	}
}

func TestStreamEmitsErrorOnlyWhenActive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ch := Stream(ctx, func(_ func(models.Event) bool) error {
		return errors.New("boom")
	})
	for ev := range ch {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}

	ch2 := Stream(t.Context(), func(_ func(models.Event) bool) error {
		return errors.New("boom")
	})
	var gotErr *models.OutputErr
	for ev := range ch2 {
		if e, ok := ev.(*models.OutputErr); ok {
			gotErr = e
		}
	}
	if gotErr == nil || gotErr.Err != "boom" {
		t.Fatalf("got OutputErr=%v, want boom", gotErr)
	}
}

func TestErrorStream(t *testing.T) {
	ch := ErrorStream(errors.New("sync error"))
	ev, ok := <-ch
	if !ok {
		t.Fatal("expected OutputErr event before close")
	}
	outErr, ok := ev.(*models.OutputErr)
	if !ok || outErr.Err != "sync error" {
		t.Fatalf("got %#v, want OutputErr{Err: sync error}", ev)
	}
	if _, stillOpen := <-ch; stillOpen {
		t.Fatal("expected channel to be closed after error event")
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
		got := ParseToolArgsMap(raw)
		if got == nil {
			t.Fatalf("ParseToolArgsMap(%q) = nil, want non-nil map", raw)
		}
		if len(got) != 0 {
			t.Fatalf("ParseToolArgsMap(%q) = %v, want empty map", raw, got)
		}
	}
	got := ParseToolArgsMap(`{"cmd":"ls"}`)
	if got["cmd"] != "ls" {
		t.Fatalf("ParseToolArgsMap object = %v, want cmd=ls", got)
	}
}

func TestWalkMessagesDedupAndRoles(t *testing.T) {
	var users, reminders, assistants []string
	var callBatches [][]*models.ToolCall

	WalkMessages("Test", []models.Message{
		&models.UserPrompt{Text: "u1"},
		&models.Summary{Text: "s1"},
		&models.SystemReminder{Text: "r1"},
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
	}, MessageHandler{
		User:           func(s string) { users = append(users, s) },
		SystemReminder: func(s string) { reminders = append(reminders, s) },
		Assistant:      func(s string) { assistants = append(assistants, s) },
		ToolCalls:      func(items []*models.ToolCall) { callBatches = append(callBatches, items) },
	})

	if len(users) != 2 || users[0] != "u1" || users[1] != "s1" {
		t.Fatalf("users = %v, want [u1 s1]", users)
	}
	if len(reminders) != 1 || reminders[0] != "r1" {
		t.Fatalf("reminders = %v, want [r1]", reminders)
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := UnmarshalToolSchema[map[string]any](tc.tool); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	got, err := UnmarshalToolSchema[map[string]any](&tool.Tool{
		Name:        "ok",
		InputSchema: []byte(`  {"type":"object"}  `),
	})
	if err != nil {
		t.Fatalf("unexpected error for valid schema: %v", err)
	}
	if got["type"] != "object" {
		t.Fatalf("got schema %v, want type=object", got)
	}
}

func TestNormalizeToolArgsJSON(t *testing.T) {
	for _, raw := range []string{"", "  ", "null", "[]", "{bad"} {
		if got := NormalizeToolArgsJSON(raw); got != "{}" {
			t.Fatalf("NormalizeToolArgsJSON(%q) = %q, want {}", raw, got)
		}
	}
	if got := NormalizeToolArgsJSON(` {"a":1} `); got != `{"a":1}` {
		t.Fatalf("got %q", got)
	}
}

func TestWalkMessagesSkipsNilAndEmptyToolCallFields(t *testing.T) {
	var users, assistants []string
	var batches [][]*models.ToolCall
	WalkMessages("Test", []models.Message{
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
	}, MessageHandler{
		RequireLeadingUser: true,
		User:               func(s string) { users = append(users, s) },
		Assistant:          func(s string) { assistants = append(assistants, s) },
		ToolCalls:          func(items []*models.ToolCall) { batches = append(batches, items) },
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
		{name: "unexpanded ContextId", msg: &models.ContextId{Id: "ctx-1"}},
		{name: "unknown message type", msg: &unknownMessage{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
			}()
			WalkMessages("Test", []models.Message{tc.msg}, MessageHandler{})
		})
	}
}

func TestThoughtCacheRingBufferEviction(t *testing.T) {
	var c ThoughtCache[string]
	items := []string{"sig"}

	for i := range maxCachedThoughts + 5 {
		c.Put(fmt.Sprintf("call-%d", i), items)
	}
	// Updating an existing key must not evict another entry.
	c.Put(fmt.Sprintf("call-%d", maxCachedThoughts+4), items)

	for i := range 5 {
		if _, ok := c.Get(fmt.Sprintf("call-%d", i)); ok {
			t.Fatalf("expected call-%d to be evicted", i)
		}
	}
	for i := 5; i < maxCachedThoughts+5; i++ {
		if _, ok := c.Get(fmt.Sprintf("call-%d", i)); !ok {
			t.Fatalf("expected call-%d to remain cached", i)
		}
	}
}
