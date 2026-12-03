package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/speed2exe/ag/models"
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

func TestParseToolArgsMapAlwaysNonNil(t *testing.T) {
	for _, raw := range []string{"", "null", "  null  ", "invalid", "[]"} {
		got := ParseToolArgsMap(raw)
		if got == nil {
			t.Fatalf("ParseToolArgsMap(%q) = nil, want non-nil map", raw)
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
