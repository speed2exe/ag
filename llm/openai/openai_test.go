package openai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/speed2exe/ag/models"
)

type unknownMessage struct{ models.Message }

func newTestClient(baseURL string) *Client {
	return &Client{
		client: openai.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(baseURL),
		),
		model: "gpt-5",
	}
}

func serveSSE(t *testing.T, events []string) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, data := range events {
			fmt.Fprintf(w, "data: %s\n\n", data)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func collectEvents(ch <-chan models.Event) []models.Event {
	var out []models.Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func TestToResponsesInputSanitizesMalformedArgs(t *testing.T) {
	input := toResponsesInput([]models.Message{
		&models.UserPrompt{Text: "hi"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: "   {invalid", Result: "err"},
			{CallId: "c2", Name: "bash", Args: `{"command":"ls"}`, Result: "ok"},
		}},
	})
	if len(input) != 5 {
		t.Fatalf("len(input) = %d, want 5", len(input))
	}
	if input[1].OfFunctionCall == nil || input[1].OfFunctionCall.Arguments != "{}" {
		t.Fatalf("expected sanitized {}, got %+v", input[1].OfFunctionCall)
	}
	if input[2].OfFunctionCall == nil || input[2].OfFunctionCall.Arguments != `{"command":"ls"}` {
		t.Fatalf("expected preserved args, got %+v", input[2].OfFunctionCall)
	}
}

func TestEmitPendingFnCallOrderAndFallback(t *testing.T) {
	c1 := &pendingFnCall{callID: "call_1", name: "bash"}
	c2 := &pendingFnCall{callID: "call_2", name: "lua", addedArgs: `{"script":"return 1"}`}
	c1.deltaArgs.WriteString(`{"command":"ls"}`)

	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}
	emitPendingFnCall(c1, "", emit)
	emitPendingFnCall(c1, `{"ignored":true}`, emit) // idempotent
	emitPendingFnCall(c2, "", emit)

	if len(events) != 4 {
		t.Fatalf("got %d events, want 4", len(events))
	}
	if fc := events[0].(*models.OutputFnCall); fc.CallId != "call_1" {
		t.Fatalf("event[0] = %+v", fc)
	}
	if args := events[1].(*models.OutputFnArgs); args.Args != `{"command":"ls"}` {
		t.Fatalf("event[1] = %+v", args)
	}
	if args := events[3].(*models.OutputFnArgs); args.Args != `{"script":"return 1"}` {
		t.Fatalf("event[3] = %+v", args)
	}
}

func TestGenerateStreamValidationAndSyncPanics(t *testing.T) {
	srv, hits := serveSSE(t, nil)
	c := newTestClient(srv.URL)

	// Empty input should synchronously return an OutputErr with 0 HTTP requests.
	evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.AgentReasoning{Reasoning: "omitted"},
	}))
	if *hits != 0 {
		t.Fatalf("hits = %d, want 0", *hits)
	}
	if len(evs) != 1 {
		t.Fatalf("got %d events (%#v), want 1 OutputErr", len(evs), evs)
	}
	if _, ok := evs[0].(*models.OutputErr); !ok {
		t.Fatalf("evs[0] = %T, want *models.OutputErr", evs[0])
	}

	t.Run("panic on ContextId", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected synchronous panic for ContextId")
			}
		}()
		_ = c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.ContextId{Id: "ctx-1"}})
	})

	t.Run("panic on unknown message", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected synchronous panic for unknown message")
			}
		}()
		_ = c.GenerateStream(t.Context(), nil, nil, []models.Message{&unknownMessage{}})
	})
}

func TestGenerateStreamInterleavedParallelFunctionCalls(t *testing.T) {
	srv, _ := serveSSE(t, []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":""}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"lua","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"{\"code\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"cmd\":\"ls\"}"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"\"1+1\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_2","output_index":1,"arguments":"{\"code\":\"1+1\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"cmd\":\"ls\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"cmd\":\"ls\"}"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"lua","arguments":"{\"code\":\"1+1\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":20},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":5}}}}`,
	})
	c := newTestClient(srv.URL)

	evs := collectEvents(c.GenerateStream(t.Context(), []string{"sys"}, nil, []models.Message{
		&models.UserPrompt{Text: "run both"},
	}))
	if len(evs) != 5 {
		t.Fatalf("got %d events (%#v), want 5", len(evs), evs)
	}
	if fc := evs[0].(*models.OutputFnCall); fc.CallId != "call_2" || fc.Name != "lua" {
		t.Fatalf("evs[0] = %+v", fc)
	}
	if args := evs[1].(*models.OutputFnArgs); args.Args != `{"code":"1+1"}` {
		t.Fatalf("evs[1] = %+v", args)
	}
	if fc := evs[2].(*models.OutputFnCall); fc.CallId != "call_1" || fc.Name != "bash" {
		t.Fatalf("evs[2] = %+v", fc)
	}
	if args := evs[3].(*models.OutputFnArgs); args.Args != `{"cmd":"ls"}` {
		t.Fatalf("evs[3] = %+v", args)
	}
	if u := evs[4].(*models.TokenUsage); u.InputTokens != 100 || u.InputTokensCached != 20 || u.OutputTokens != 40 || u.OutputTokensReasoning != 5 {
		t.Fatalf("evs[4] = %+v", u)
	}
}

func TestGenerateStreamAddedWithoutItemIDReconcilesWithDone(t *testing.T) {
	srv, _ := serveSSE(t, []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"bash","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"cmd\":\"pwd\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"cmd\":\"pwd\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1"}}`,
	})
	c := newTestClient(srv.URL)

	evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.UserPrompt{Text: "pwd"},
	}))
	// Expect exactly 1 FnCall + 1 FnArgs (no duplicate tool call, no zero TokenUsage).
	if len(evs) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
	}
	if fc := evs[0].(*models.OutputFnCall); fc.CallId != "call_1" || fc.Name != "bash" {
		t.Fatalf("evs[0] = %+v", fc)
	}
	if args := evs[1].(*models.OutputFnArgs); args.Args != `{"cmd":"pwd"}` {
		t.Fatalf("evs[1] = %+v", args)
	}
}

func TestGenerateStreamOrphanDeltaBufferedAndBackfilledOnDone(t *testing.T) {
	srv, _ := serveSSE(t, []string{
		`{"type":"response.function_call_arguments.delta","item_id":"fc_orphan","output_index":0,"delta":"{\"cmd\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_orphan","output_index":0,"delta":"\"echo hi\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_orphan","output_index":0,"arguments":"{\"cmd\":\"echo hi\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_orphan","type":"function_call","call_id":"call_orphan","name":"bash","arguments":"{\"cmd\":\"echo hi\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1"}}`,
	})
	c := newTestClient(srv.URL)

	evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.UserPrompt{Text: "hi"},
	}))
	if len(evs) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
	}
	if fc, ok := evs[0].(*models.OutputFnCall); !ok || fc.CallId != "call_orphan" || fc.Name != "bash" {
		t.Fatalf("evs[0] = %#v, want call_orphan/bash", evs[0])
	}
	if args, ok := evs[1].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"echo hi"}` {
		t.Fatalf("evs[1] = %#v, want buffered delta args", evs[1])
	}
}

func TestGenerateStreamZeroUsageNotEmitted(t *testing.T) {
	srv, _ := serveSSE(t, []string{
		`{"type":"response.output_text.delta","delta":"hello"}`,
		`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":0,"output_tokens":0}}}`,
	})
	c := newTestClient(srv.URL)

	evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.UserPrompt{Text: "hi"},
	}))
	if len(evs) != 1 {
		t.Fatalf("got %d events (%#v), want only OutputText without zero TokenUsage", len(evs), evs)
	}
	if txt := evs[0].(*models.OutputText); txt.Text != "hello" {
		t.Fatalf("evs[0] = %+v", txt)
	}
}

func TestGenerateStreamTruncatedIncompleteAndFailed(t *testing.T) {
	t.Run("truncated stream", func(t *testing.T) {
		srv, _ := serveSSE(t, []string{
			`{"type":"response.output_text.delta","delta":"partial"}`,
		})
		c := newTestClient(srv.URL)
		evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&models.UserPrompt{Text: "hi"},
		}))
		if len(evs) != 2 {
			t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
		}
		if errEv, ok := evs[1].(*models.OutputErr); !ok || !strings.Contains(errEv.Err, "truncated") {
			t.Fatalf("evs[1] = %#v, want truncated error", evs[1])
		}
	})

	t.Run("response.incomplete without usage", func(t *testing.T) {
		srv, _ := serveSSE(t, []string{
			`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"}}}`,
		})
		c := newTestClient(srv.URL)
		evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&models.UserPrompt{Text: "hi"},
		}))
		if len(evs) != 1 {
			t.Fatalf("got %d events (%#v), want 1 (no zero TokenUsage)", len(evs), evs)
		}
		if errEv, ok := evs[0].(*models.OutputErr); !ok || !strings.Contains(errEv.Err, "max_output_tokens") {
			t.Fatalf("evs[0] = %#v, want max_output_tokens error", evs[0])
		}
	})

	t.Run("response.incomplete with usage", func(t *testing.T) {
		srv, _ := serveSSE(t, []string{
			`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":15,"output_tokens":5}}}`,
		})
		c := newTestClient(srv.URL)
		evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&models.UserPrompt{Text: "hi"},
		}))
		if len(evs) != 2 {
			t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
		}
		if u, ok := evs[0].(*models.TokenUsage); !ok || u.InputTokens != 15 || u.OutputTokens != 5 {
			t.Fatalf("evs[0] = %#v, want TokenUsage", evs[0])
		}
		if errEv, ok := evs[1].(*models.OutputErr); !ok || !strings.Contains(errEv.Err, "content_filter") {
			t.Fatalf("evs[1] = %#v, want content_filter error", evs[1])
		}
	})

	t.Run("response.failed", func(t *testing.T) {
		srv, _ := serveSSE(t, []string{
			`{"type":"response.failed","response":{"id":"resp_1","error":{"code":"server_error","message":"backend down"},"usage":{"input_tokens":10,"output_tokens":0}}}`,
		})
		c := newTestClient(srv.URL)
		evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
			&models.UserPrompt{Text: "hi"},
		}))
		if len(evs) != 2 {
			t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
		}
		if u, ok := evs[0].(*models.TokenUsage); !ok || u.InputTokens != 10 {
			t.Fatalf("evs[0] = %#v, want TokenUsage", evs[0])
		}
		if errEv, ok := evs[1].(*models.OutputErr); !ok || !strings.Contains(errEv.Err, "backend down") {
			t.Fatalf("evs[1] = %#v, want backend down error", evs[1])
		}
	})
}

func TestOpenAISkipsEmptyMessagesAndIncompleteFnCalls(t *testing.T) {
	if items := toResponsesInput([]models.Message{
		&models.UserPrompt{Text: ""},
		&models.AgentResponse{Text: ""},
		&models.OutputErr{Err: ""},
	}); len(items) != 0 {
		t.Fatalf("expected 0 input items for empty messages, got %d", len(items))
	}

	var emitted []models.Event
	emit := func(ev models.Event) bool {
		emitted = append(emitted, ev)
		return true
	}
	call := &pendingFnCall{callID: "call_only"}
	if !emitPendingFnCall(call, `{}`, emit) {
		t.Fatal("expected emitPendingFnCall to return true")
	}
	if len(emitted) != 0 || call.emitted {
		t.Fatalf("expected incomplete call to be skipped, got emitted=%v flag=%v", emitted, call.emitted)
	}
}

func TestGenerateStreamArgumentsDoneOverridesStaleAddedArgs(t *testing.T) {
	srv, _ := serveSSE(t, []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"","name":"","arguments":"{}"}}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"cmd\":\"ls\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":""}}`,
		`{"type":"response.completed","response":{"id":"resp_1"}}`,
	})
	c := newTestClient(srv.URL)

	evs := collectEvents(c.GenerateStream(t.Context(), nil, nil, []models.Message{
		&models.UserPrompt{Text: "list files"},
	}))
	if len(evs) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(evs), evs)
	}
	if fc, ok := evs[0].(*models.OutputFnCall); !ok || fc.CallId != "call_1" || fc.Name != "bash" {
		t.Fatalf("evs[0] = %#v, want call_1/bash", evs[0])
	}
	if args, ok := evs[1].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"ls"}` {
		t.Fatalf("evs[1] = %#v, want final arguments from arguments.done", evs[1])
	}
}
