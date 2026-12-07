package gemini

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/speed2exe/ag/llm/internal/provider"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"google.golang.org/genai/interactions/models/interactions"
)

type unknownMessage struct{ models.Message }

func sseEvent(ev interactions.InteractionSSEEvent) *interactions.InteractionSSEStreamEvent {
	return &interactions.InteractionSSEStreamEvent{Data: ev}
}

func TestThoughtCacheRingBufferEviction(t *testing.T) {
	var c thoughtCache
	step := []interactions.Step{interactions.NewStep(interactions.ThoughtStep{Signature: new("sig")})}

	for i := range provider.MaxCachedThoughts + 5 {
		c.Put(fmt.Sprintf("call-%d", i), step)
	}
	// Updating an existing key must not evict another entry.
	c.Put(fmt.Sprintf("call-%d", provider.MaxCachedThoughts+4), step)

	for i := range 5 {
		if _, ok := c.Get(fmt.Sprintf("call-%d", i)); ok {
			t.Fatalf("expected call-%d to be evicted", i)
		}
	}
	for i := 5; i < provider.MaxCachedThoughts+5; i++ {
		if _, ok := c.Get(fmt.Sprintf("call-%d", i)); !ok {
			t.Fatalf("expected call-%d to remain cached", i)
		}
	}
}

func TestGeminiMultiHopStepStartDeltaAndContinuation(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}

	// Nil event should not panic.
	if ok, err := c.handleSSEEvent(nil, emit, state); !ok || err != nil {
		t.Fatalf("nil event: ok=%v err=%v", ok, err)
	}

	stream := []*interactions.InteractionSSEStreamEvent{
		// Hop 1: index 0 has both start args and arguments_delta.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step: interactions.NewStep(interactions.FunctionCallStep{
				ID:        "c1",
				Name:      "bash",
				Arguments: map[string]any{"cmd": "ignored-by-delta"},
			}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 0,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{
				Arguments: new(`{"cmd":"ls"}`),
			}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 0})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusRequiresContinuation,
				Usage: &interactions.Usage{
					TotalInputTokens:   new(100),
					TotalCachedTokens:  new(20),
					TotalOutputTokens:  new(30),
					TotalThoughtTokens: new(5),
				},
			},
		})),
		// Hop 2: reuses index 0 with start args ONLY (no arguments_delta).
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step: interactions.NewStep(interactions.FunctionCallStep{
				ID:        "c2",
				Name:      "bash",
				Arguments: map[string]any{"cmd": "pwd"},
			}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 0})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusCompleted,
				Usage: &interactions.Usage{
					TotalInputTokens:   new(200),
					TotalCachedTokens:  new(40),
					TotalOutputTokens:  new(50),
					TotalThoughtTokens: new(10),
				},
			},
		})),
	}

	for i, ev := range stream {
		ok, err := c.handleSSEEvent(ev, emit, state)
		if !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}

	if !state.terminalCompleted {
		t.Fatal("expected terminalCompleted=true")
	}
	if len(events) != 4 {
		t.Fatalf("got %d events (%#v), want 4", len(events), events)
	}
	if fc, ok := events[0].(*models.OutputFnCall); !ok || fc.CallId != "c1" || fc.Name != "bash" {
		t.Fatalf("events[0] = %#v, want c1/bash", events[0])
	}
	if args, ok := events[1].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"ls"}` {
		t.Fatalf("events[1] = %#v, want delta args", events[1])
	}
	if fc, ok := events[2].(*models.OutputFnCall); !ok || fc.CallId != "c2" || fc.Name != "bash" {
		t.Fatalf("events[2] = %#v, want c2/bash", events[2])
	}
	if args, ok := events[3].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"pwd"}` {
		t.Fatalf("events[3] = %#v, want hop 2 start args", events[3])
	}

	got := state.totalUsage()
	if got == nil || got.InputTokens != 300 || got.InputTokensCached != 60 || got.OutputTokens != 80 || got.OutputTokensReasoning != 15 {
		t.Fatalf("unexpected accumulated usage: %+v", got)
	}
}

func TestGeminiParallelInterleavedFnCalls(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}

	stream := []*interactions.InteractionSSEStreamEvent{
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "c1", Name: "bash"}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 1,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "c2", Name: "lua"}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 1,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`{"code":`)}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 0,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`{"cmd":"ls"}`)}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 1,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`"1+1"}`)}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 1})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 0})),
	}

	for i, ev := range stream {
		if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}

	if len(events) != 4 {
		t.Fatalf("got %d events (%#v), want 4", len(events), events)
	}
	if fc := events[0].(*models.OutputFnCall); fc.CallId != "c2" {
		t.Fatalf("events[0] = %+v, want c2", fc)
	}
	if args := events[1].(*models.OutputFnArgs); args.Args != `{"code":"1+1"}` {
		t.Fatalf("events[1] = %+v", args)
	}
	if fc := events[2].(*models.OutputFnCall); fc.CallId != "c1" {
		t.Fatalf("events[2] = %+v, want c1", fc)
	}
	if args := events[3].(*models.OutputFnArgs); args.Args != `{"cmd":"ls"}` {
		t.Fatalf("events[3] = %+v", args)
	}
}

func TestGeminiModelOutputStepOnStepStart(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}

	ev := sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
		Index: 0,
		Step: interactions.NewStep(interactions.ModelOutputStep{
			Content: []interactions.Content{
				interactions.NewContent(interactions.TextContent{Text: ""}),
				interactions.NewContent(interactions.TextContent{Text: "hello "}),
				interactions.NewContent(interactions.TextContent{Text: "world"}),
			},
		}),
	}))
	if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
		t.Fatalf("handleSSEEvent: ok=%v err=%v", ok, err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(events), events)
	}
	if events[0].(*models.OutputText).Text != "hello " || events[1].(*models.OutputText).Text != "world" {
		t.Fatalf("unexpected text events: %#v", events)
	}
}

func TestGeminiStatusUpdateRequiresContinuationUsageAndReset(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}

	stream := []*interactions.InteractionSSEStreamEvent{
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "c1", Name: "bash"}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 0,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`{"cmd":"echo 1"}`)}),
		})),
		// Intentionally omit step.stop before status_update continuation to verify flush + reset.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionStatusUpdate{
			InteractionID: "int_1",
			Status:        interactions.InteractionStatusUpdateStatusRequiresContinuation,
			Usage: &interactions.Usage{
				TotalInputTokens:   new(120),
				TotalCachedTokens:  new(10),
				TotalOutputTokens:  new(25),
				TotalThoughtTokens: new(7),
			},
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step: interactions.NewStep(interactions.FunctionCallStep{
				ID:        "c2",
				Name:      "bash",
				Arguments: map[string]any{"cmd": "echo 2"},
			}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 0})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusCompleted,
				Usage: &interactions.Usage{
					TotalInputTokens:   new(80),
					TotalCachedTokens:  new(5),
					TotalOutputTokens:  new(15),
					TotalThoughtTokens: new(3),
				},
			},
		})),
	}

	for i, ev := range stream {
		if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}

	if len(events) != 4 {
		t.Fatalf("got %d events (%#v), want 4", len(events), events)
	}
	if events[0].(*models.OutputFnCall).CallId != "c1" || events[1].(*models.OutputFnArgs).Args != `{"cmd":"echo 1"}` {
		t.Fatalf("unexpected hop 1 events: %#v", events[:2])
	}
	if events[2].(*models.OutputFnCall).CallId != "c2" || events[3].(*models.OutputFnArgs).Args != `{"cmd":"echo 2"}` {
		t.Fatalf("unexpected hop 2 events: %#v", events[2:4])
	}
	usage := state.totalUsage()
	if usage == nil || usage.InputTokens != 200 || usage.InputTokensCached != 15 || usage.OutputTokens != 40 || usage.OutputTokensReasoning != 10 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestGeminiGenerateStreamSSEAndValidation(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		sseEvents := []interactions.InteractionSSEEvent{
			interactions.NewInteractionSSEEvent(interactions.StepStart{
				Index: 0,
				Step: interactions.NewStep(interactions.ModelOutputStep{
					Content: []interactions.Content{
						interactions.NewContent(interactions.TextContent{Text: "starting"}),
					},
				}),
			}),
			interactions.NewInteractionSSEEvent(interactions.StepStart{
				Index: 1,
				Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "c1", Name: "bash"}),
			}),
			interactions.NewInteractionSSEEvent(interactions.StepDelta{
				Index: 1,
				Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`{"cmd":"ls"}`)}),
			}),
			interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 1}),
			interactions.NewInteractionSSEEvent(interactions.InteractionStatusUpdate{
				InteractionID: "int_sse",
				Status:        interactions.InteractionStatusUpdateStatusRequiresContinuation,
				Usage: &interactions.Usage{
					TotalInputTokens:  new(50),
					TotalOutputTokens: new(10),
				},
			}),
			interactions.NewInteractionSSEEvent(interactions.StepStart{
				Index: 1,
				Step: interactions.NewStep(interactions.FunctionCallStep{
					ID:        "c2",
					Name:      "bash",
					Arguments: map[string]any{"cmd": "pwd"},
				}),
			}),
			interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 1}),
			interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
				Interaction: interactions.InteractionSseEventInteraction{
					ID:     "int_sse",
					Status: interactions.InteractionSseEventInteractionStatusCompleted,
					Usage: &interactions.Usage{
						TotalInputTokens:  new(70),
						TotalOutputTokens: new(20),
					},
				},
			}),
		}

		for _, ev := range sseEvents {
			bs, err := json.Marshal(ev)
			if err != nil {
				t.Errorf("marshal SSE event: %v", err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", bs)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	c, err := New(&setting.Settings{
		GeminiApiKey:  "test-key",
		GeminiBaseURL: srv.URL,
		GeminiModel:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Empty input should synchronously return an OutputErr without making an HTTP call.
	emptyCh := c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: ""}})
	var emptyErr *models.OutputErr
	for ev := range emptyCh {
		if e, ok := ev.(*models.OutputErr); ok {
			emptyErr = e
		}
	}
	if emptyErr == nil || hits != 0 {
		t.Fatalf("empty input: err=%v hits=%d, want error and 0 HTTP hits", emptyErr, hits)
	}

	// Synchronous panic checks for ContextId and unknown message type.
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

	ch := c.GenerateStream(t.Context(), []string{"sys"}, nil, []models.Message{
		&models.UserPrompt{Text: "go"},
	})
	var got []models.Event
	for ev := range ch {
		got = append(got, ev)
	}
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
	if len(got) != 6 {
		for i, e := range got {
			t.Logf("got[%d] = %T %+v", i, e, e)
		}
		t.Fatalf("got %d events, want 6", len(got))
	}
	if txt, ok := got[0].(*models.OutputText); !ok || txt.Text != "starting" {
		t.Fatalf("got[0] = %#v, want OutputText(starting)", got[0])
	}
	if fc, ok := got[1].(*models.OutputFnCall); !ok || fc.CallId != "c1" {
		t.Fatalf("got[1] = %#v, want c1", got[1])
	}
	if args, ok := got[2].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"ls"}` {
		t.Fatalf("got[2] = %#v", got[2])
	}
	if fc, ok := got[3].(*models.OutputFnCall); !ok || fc.CallId != "c2" {
		t.Fatalf("got[3] = %#v, want c2", got[3])
	}
	if args, ok := got[4].(*models.OutputFnArgs); !ok || args.Args != `{"cmd":"pwd"}` {
		t.Fatalf("got[4] = %#v", got[4])
	}
	if u, ok := got[5].(*models.TokenUsage); !ok || u.InputTokens != 120 || u.OutputTokens != 30 {
		t.Fatalf("got[5] = %#v, want Input=120 Output=30", got[5])
	}
}

func TestGeminiFunctionCallArgumentsDeterministic(t *testing.T) {
	c := &Client{}
	want := `{"alpha":2,"nested":{"a":1,"b":2,"c":3},"zeta":1}`

	for i := range 50 {
		state := newStreamState()
		var gotArgs string
		emit := func(ev models.Event) bool {
			if a, ok := ev.(*models.OutputFnArgs); ok {
				gotArgs = a.Args
			}
			return true
		}
		start := sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step: interactions.NewStep(interactions.FunctionCallStep{
				ID:   "call-1",
				Name: "tool",
				Arguments: map[string]any{
					"zeta":  1,
					"alpha": 2,
					"nested": map[string]any{
						"c": 3,
						"a": 1,
						"b": 2,
					},
				},
			}),
		}))
		stop := sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 0}))
		if ok, err := c.handleSSEEvent(start, emit, state); !ok || err != nil {
			t.Fatalf("iteration %d: StepStart: ok=%v err=%v", i, ok, err)
		}
		if ok, err := c.handleSSEEvent(stop, emit, state); !ok || err != nil {
			t.Fatalf("iteration %d: StepStop: ok=%v err=%v", i, ok, err)
		}
		if gotArgs != want {
			t.Fatalf("iteration %d: got %s, want %s", i, gotArgs, want)
		}
	}
}

func TestGeminiRequiresContinuationStatusThenCompletedNoDoubleCount(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	emit := func(models.Event) bool { return true }
	hop1Usage := &interactions.Usage{
		TotalInputTokens:   new(100),
		TotalCachedTokens:  new(20),
		TotalOutputTokens:  new(30),
		TotalThoughtTokens: new(5),
	}
	stream := []*interactions.InteractionSSEStreamEvent{
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.ModelOutputStep{Content: textContent("part1")}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionStatusUpdate{
			InteractionID: "int_1",
			Status:        interactions.InteractionStatusUpdateStatusRequiresContinuation,
			Usage:         hop1Usage,
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusRequiresContinuation,
				Usage:  hop1Usage,
			},
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.ModelOutputStep{Content: textContent("part2")}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusCompleted,
				Usage: &interactions.Usage{
					TotalInputTokens:  new(50),
					TotalOutputTokens: new(10),
				},
			},
		})),
	}
	for i, ev := range stream {
		if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}
	got := state.totalUsage()
	if got == nil || got.InputTokens != 150 || got.InputTokensCached != 20 || got.OutputTokens != 40 || got.OutputTokensReasoning != 5 {
		t.Fatalf("got usage %+v, want in=150 cached=20 out=40 reasoning=5", got)
	}
}

func TestGeminiMalformedFunctionCallStepIgnoredAndPreservesThoughts(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	var events []models.Event
	emit := func(ev models.Event) bool {
		events = append(events, ev)
		return true
	}

	stream := []*interactions.InteractionSSEStreamEvent{
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.ThoughtStep{Signature: new("sig-keep")}),
		})),
		// Missing ID.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 1,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "", Name: "bash"}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepDelta{
			Index: 1,
			Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(`{"ignored":1}`)}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 1})),
		// Missing Name.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 2,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "bad", Name: ""}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 2})),
		// Valid call should inherit preserved pendingThoughts.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 3,
			Step:  interactions.NewStep(interactions.FunctionCallStep{ID: "c1", Name: "bash", Arguments: map[string]any{"cmd": "ls"}}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStop{Index: 3})),
	}

	for i, ev := range stream {
		if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}
	if len(events) != 2 {
		t.Fatalf("got %d events (%#v), want 2", len(events), events)
	}
	if fc := events[0].(*models.OutputFnCall); fc.CallId != "c1" || fc.Name != "bash" {
		t.Fatalf("events[0] = %+v, want c1/bash", fc)
	}
	if args := events[1].(*models.OutputFnArgs); args.Args != `{"cmd":"ls"}` {
		t.Fatalf("events[1] = %+v", args)
	}
	if _, ok := c.thoughts.Get(""); ok {
		t.Fatal("unexpected thought cached under empty call ID")
	}
	if _, ok := c.thoughts.Get("bad"); ok {
		t.Fatal("unexpected thought cached under nameless call ID")
	}
	if cached, ok := c.thoughts.Get("c1"); !ok || len(cached) != 1 {
		t.Fatalf("expected preserved thought cached under c1, got ok=%v len=%d", ok, len(cached))
	}
}

func TestGeminiContinuationHopUsageLatestWinsAndSteplessHops(t *testing.T) {
	c := &Client{}
	state := newStreamState()
	emit := func(models.Event) bool { return true }

	if got := state.totalUsage(); got != nil {
		t.Fatalf("initial totalUsage = %+v, want nil", got)
	}

	stream := []*interactions.InteractionSSEStreamEvent{
		// Hop 1: status_update reports partial usage, then completed updates it (latest wins).
		sseEvent(interactions.NewInteractionSSEEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.ModelOutputStep{Content: textContent("hop1")}),
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionStatusUpdate{
			InteractionID: "int_1",
			Status:        interactions.InteractionStatusUpdateStatusRequiresContinuation,
			Usage:         &interactions.Usage{TotalInputTokens: new(10), TotalOutputTokens: new(2)},
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_1",
				Status: interactions.InteractionSseEventInteractionStatusRequiresContinuation,
				Usage:  &interactions.Usage{TotalInputTokens: new(100), TotalOutputTokens: new(20)},
			},
		})),
		// Hop 2: no step.* events, delimited by interaction.created -> requires_continuation.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCreatedEvent{
			Interaction: interactions.InteractionSseEventInteraction{ID: "int_2"},
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_2",
				Status: interactions.InteractionSseEventInteractionStatusRequiresContinuation,
				Usage:  &interactions.Usage{TotalInputTokens: new(60), TotalOutputTokens: new(15)},
			},
		})),
		// Hop 3: terminal completed hop.
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCreatedEvent{
			Interaction: interactions.InteractionSseEventInteraction{ID: "int_3"},
		})),
		sseEvent(interactions.NewInteractionSSEEvent(interactions.InteractionCompletedEvent{
			Interaction: interactions.InteractionSseEventInteraction{
				ID:     "int_3",
				Status: interactions.InteractionSseEventInteractionStatusCompleted,
				Usage:  &interactions.Usage{TotalInputTokens: new(40), TotalOutputTokens: new(5)},
			},
		})),
	}

	for i, ev := range stream {
		if ok, err := c.handleSSEEvent(ev, emit, state); !ok || err != nil {
			t.Fatalf("event %d: ok=%v err=%v", i, ok, err)
		}
	}
	got := state.totalUsage()
	if got == nil || got.InputTokens != 200 || got.OutputTokens != 40 {
		t.Fatalf("got usage %+v, want Input=200 Output=40", got)
	}
}
