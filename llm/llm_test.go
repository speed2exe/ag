package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

func TestStreamSkipsEmitWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())

	runStream(ctx, func(ev models.Event) {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}, func(emit eventSender) error {
		cancel()
		for range 20 {
			emit(&models.OutputText{Text: "x"})
		}
		return nil
	})
}

func TestStreamEmitsErrorOnlyWhenActive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	runStream(ctx, func(ev models.Event) {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}, func(_ eventSender) error {
		cancel()
		return errors.New("boom")
	})

	var got []models.Event
	runStream(t.Context(), func(ev models.Event) {
		got = append(got, ev)
	}, func(_ eventSender) error {
		return errors.New("boom")
	})
	assertEvents(t, got, &models.OutputErr{Err: "boom"})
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
		if got == nil || len(got) != 0 {
			t.Fatalf("parseToolArgsMap(%q) = %#v, want non-nil empty map", raw, got)
		}
	}
	if got := parseToolArgsMap(`{"cmd":"ls"}`); got["cmd"] != "ls" {
		t.Fatalf("parseToolArgsMap object = %v, want cmd=ls", got)
	}
}

func collectWalk(msgs []models.Message, requireLeadingUser bool) (users, assistants []string, batches [][]*models.ToolCall) {
	walkMessages(msgs, messageHandler{
		requireLeadingUser: requireLeadingUser,
		user:               func(s string) { users = append(users, s) },
		assistant:          func(s string) { assistants = append(assistants, s) },
		toolCalls:          func(items []*models.ToolCall) { batches = append(batches, items) },
	})
	return users, assistants, batches
}

func TestWalkMessagesDedupAndRoles(t *testing.T) {
	users, assistants, batches := collectWalk([]models.Message{
		&models.UserPrompt{Text: "u1"},
		&models.Summary{Text: "s1"},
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
	}, false)

	if !slices.Equal(users, []string{"u1", "s1"}) {
		t.Fatalf("users = %v, want [u1 s1]", users)
	}
	if !slices.Equal(assistants, []string{"a1", "e1"}) {
		t.Fatalf("assistants = %v, want [a1 e1]", assistants)
	}
	if len(batches) != 1 || len(batches[0]) != 2 || batches[0][0].CallId != "c1" || batches[0][1].CallId != "c2" {
		t.Fatalf("batches = %v, want 1 batch of [c1, c2]", batches)
	}
}

func TestUnmarshalToolSchemaReturnsError(t *testing.T) {
	cases := []struct {
		name string
		tool *tool.Tool
	}{
		{"nil tool", nil},
		{"empty schema", &tool.Tool{Name: "empty"}},
		{"whitespace schema", &tool.Tool{Name: "ws", InputSchema: []byte("   \t\n ")}},
		{"invalid json", &tool.Tool{Name: "bad", InputSchema: []byte("{invalid")}},
		{"null json", &tool.Tool{Name: "null", InputSchema: []byte("null")}},
		{"padded null json", &tool.Tool{Name: "padded_null", InputSchema: []byte("  null  ")}},
		{"array json", &tool.Tool{Name: "arr", InputSchema: []byte("[]")}},
		{"string json", &tool.Tool{Name: "str", InputSchema: []byte(`"object"`)}},
		{"number json", &tool.Tool{Name: "num", InputSchema: []byte("123")}},
	}
	identity := func(_ *tool.Tool, schema map[string]any) map[string]any { return schema }
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mapTools([]*tool.Tool{tc.tool}, identity); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	got, err := mapTools([]*tool.Tool{{Name: "ok", InputSchema: []byte(`  {"type":"object"}  `)}}, identity)
	if err != nil {
		t.Fatalf("unexpected error for valid schema: %v", err)
	}
	if got[0]["type"] != "object" {
		t.Fatalf("got schema %v, want type=object", got[0])
	}

	unsorted := []*tool.Tool{
		{Name: "z", InputSchema: []byte(`{"type":"object"}`)},
		{Name: "a", InputSchema: []byte(`{"type":"object"}`)},
	}
	names, err := mapTools(unsorted, func(tl *tool.Tool, _ map[string]any) string { return tl.Name })
	if err != nil || names[0] != "a" || names[1] != "z" {
		t.Fatalf("mapTools order = (%v, %v), want [a z]", names, err)
	}
	if unsorted[0].Name != "z" {
		t.Fatalf("mapTools mutated caller slice: %v", unsorted[0].Name)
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
	users, assistants, batches := collectWalk([]models.Message{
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
	}, true)
	if !slices.Equal(users, []string{"hi"}) {
		t.Fatalf("users = %v, want [hi]", users)
	}
	if len(assistants) != 0 {
		t.Fatalf("expected orphan assistant skipped after empty user prompt, got %v", assistants)
	}
	if len(batches) != 1 || len(batches[0]) != 1 || batches[0][0].CallId != "c2" {
		t.Fatalf("unexpected batches: %+v", batches)
	}
}

func TestWalkMessagesUserPromptTime(t *testing.T) {
	at := time.Date(2025, 1, 2, 10, 0, 0, 0, time.FixedZone("", 8*60*60))
	users, _, _ := collectWalk([]models.Message{
		&models.UserPrompt{Text: "hi", Time: at},
		&models.UserPrompt{Text: "", Time: at},
		&models.UserPrompt{Text: "untimed"},
	}, false)
	want := []string{"<system-reminder>Message sent at 2025-01-02T10:00:00+08:00</system-reminder>\n\nhi", "untimed"}
	if !slices.Equal(users, want) {
		t.Fatalf("users = %q, want %q", users, want)
	}
}

type unknownMessage struct{ models.Message }

func TestWalkMessagesPanicsOnInvalidMessages(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for unknown message type")
		}
	}()
	walkMessages([]models.Message{&unknownMessage{}}, messageHandler{})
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

func collectStream(t *testing.T, c Model, instructions []string, msgs ...models.Message) []models.Event {
	t.Helper()
	var got []models.Event
	c.GenerateStream(t.Context(), instructions, nil, msgs, GenerateOptions{}, func(ev models.Event) {
		got = append(got, ev)
	})
	return got
}

func assertEvents(t *testing.T, got []models.Event, want ...models.Event) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d events (%#v), want %d (%#v)", len(got), got, len(want), want)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("events[%d] = %#v, want %#v", i, got[i], want[i])
		}
	}
}

func assertEmptyInputError(t *testing.T, c Model, hits *int, msgs ...models.Message) {
	t.Helper()
	evs := collectStream(t, c, nil, msgs...)
	if *hits != 0 || len(evs) != 1 {
		t.Fatalf("empty input: events=%#v hits=%d, want 1 OutputErr and 0 HTTP hits", evs, *hits)
	}
	if _, ok := evs[0].(*models.OutputErr); !ok {
		t.Fatalf("empty input event = %T, want *models.OutputErr", evs[0])
	}
}

func TestThoughtCacheFIFOEviction(t *testing.T) {
	var cache thoughtCache[int]
	const extra = 5
	for i := range maxCachedThoughts + extra {
		cache.put(fmt.Sprintf("k%d", i), []int{i})
	}
	for i := range extra {
		if got := cache.get(fmt.Sprintf("k%d", i)); got != nil {
			t.Fatalf("expected oldest key k%d evicted, got %v", i, got)
		}
	}
	for i := extra; i < maxCachedThoughts+extra; i++ {
		if got := cache.get(fmt.Sprintf("k%d", i)); len(got) != 1 || got[0] != i {
			t.Fatalf("key k%d = %v, want [%d]", i, got, i)
		}
	}
}

func TestRunStreamPropagatesEmitPanicAndSkipsCanceledFn(t *testing.T) {
	t.Run("already canceled context skips fn", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		called := false
		runStream(ctx, func(ev models.Event) {
			t.Fatalf("unexpected event: %#v", ev)
		}, func(eventSender) error {
			called = true
			return nil
		})
		if called {
			t.Fatal("expected fn not to run when ctx is already canceled")
		}
	})

	t.Run("panic inside caller emit propagates without re-invoking emit", func(t *testing.T) {
		var caught any
		calls := 0
		func() {
			defer func() { caught = recover() }()
			runStream(t.Context(), func(models.Event) {
				calls++
				if calls == 1 {
					panic("caller boom")
				}
			}, func(emit eventSender) error {
				defer emit.usage(models.TokenUsage{InputTokens: 1})
				emit(&models.OutputText{Text: "hi"})
				return nil
			})
		}()
		if caught != "caller boom" || calls != 1 {
			t.Fatalf("recovered = %v (calls=%d), want %q (calls=1)", caught, calls, "caller boom")
		}
	})
}
