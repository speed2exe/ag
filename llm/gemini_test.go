package llm

import (
	"encoding/json/v2"
	"net/http/httptest"
	"testing"

	"github.com/speed2exe/ag/models"
	"google.golang.org/genai/interactions/models/interactions"
)

func sseEvent[T interactions.InteractionSSEEventMember](ev T) *interactions.InteractionSSEStreamEvent {
	return &interactions.InteractionSSEStreamEvent{Data: interactions.NewInteractionSSEEvent(ev)}
}

func geminiUsage(in, cached, out, thought int) *interactions.Usage {
	u := &interactions.Usage{TotalInputTokens: new(in), TotalOutputTokens: new(out)}
	if cached != 0 {
		u.TotalCachedTokens = new(cached)
	}
	if thought != 0 {
		u.TotalThoughtTokens = new(thought)
	}
	return u
}

func fnCallStart(idx int, id, name string, args map[string]any) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.StepStart{
		Index: idx,
		Step:  interactions.NewStep(interactions.FunctionCallStep{ID: id, Name: name, Arguments: args}),
	})
}

func fnArgsDelta(idx int, args string) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.StepDelta{
		Index: idx,
		Delta: interactions.NewStepDeltaData(interactions.ArgumentsDelta{Arguments: new(args)}),
	})
}

func stepStop(idx int) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.StepStop{Index: idx})
}

func textStepStart(idx int, texts ...string) *interactions.InteractionSSEStreamEvent {
	content := make([]interactions.Content, len(texts))
	for i, s := range texts {
		content[i] = interactions.NewContent(interactions.TextContent{Text: s})
	}
	return sseEvent(interactions.StepStart{
		Index: idx,
		Step:  interactions.NewStep(interactions.ModelOutputStep{Content: content}),
	})
}

func interactionCompleted(id string, status interactions.InteractionSseEventInteractionStatus, u *interactions.Usage) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.InteractionCompletedEvent{
		Interaction: interactions.InteractionSseEventInteraction{ID: id, Status: status, Usage: u},
	})
}

func statusUpdate(id string, status interactions.InteractionStatusUpdateStatus, u *interactions.Usage) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.InteractionStatusUpdate{InteractionID: id, Status: status, Usage: u})
}

func interactionCreated(id string) *interactions.InteractionSSEStreamEvent {
	return sseEvent(interactions.InteractionCreatedEvent{
		Interaction: interactions.InteractionSseEventInteraction{ID: id},
	})
}

func runSSE(t *testing.T, c *geminiClient, stream []*interactions.InteractionSSEStreamEvent) ([]models.Event, *geminiStreamState) {
	t.Helper()
	var events []models.Event
	state := geminiStreamState{
		thoughts: &c.thoughts,
		send:     func(ev models.Event) { events = append(events, ev) },
	}
	for i, ev := range stream {
		if err := state.handleSSEEvent(ev); err != nil {
			t.Fatalf("event %d: err=%v", i, err)
		}
	}
	return events, &state
}

func serveGeminiSSE(t *testing.T, stream []*interactions.InteractionSSEStreamEvent) (*httptest.Server, *int) {
	t.Helper()
	raw := make([]string, 0, len(stream)+1)
	for i, ev := range stream {
		bs, err := json.Marshal(ev.Data)
		if err != nil {
			t.Fatalf("marshal SSE event %d: %v", i, err)
		}
		raw = append(raw, string(bs))
	}
	raw = append(raw, "[DONE]")
	return serveSSEData(t, raw)
}

func TestGeminiSSEStateMachine(t *testing.T) {
	const (
		doneCont   = interactions.InteractionSseEventInteractionStatusRequiresContinuation
		doneOK     = interactions.InteractionSseEventInteractionStatusCompleted
		updateCont = interactions.InteractionStatusUpdateStatusRequiresContinuation
	)

	hop1Usage := geminiUsage(100, 20, 30, 5)
	tests := []struct {
		name         string
		stream       []*interactions.InteractionSSEStreamEvent
		wantEvents   []models.Event
		wantUsage    models.TokenUsage
		wantTerminal bool
	}{
		{
			name: "empty stream zero usage",
		},
		{
			name: "multi-hop step start delta and continuation",
			stream: []*interactions.InteractionSSEStreamEvent{
				nil, // Nil event should not panic.
				// Hop 1: index 0 has both start args and arguments_delta.
				fnCallStart(0, "c1", "bash", map[string]any{"cmd": "ignored-by-delta"}),
				fnArgsDelta(0, `{"cmd":"ls"}`),
				stepStop(0),
				interactionCompleted("int_1", doneCont, hop1Usage),
				// Hop 2: reuses index 0 with start args only (no arguments_delta).
				fnCallStart(0, "c2", "bash", map[string]any{"cmd": "pwd"}),
				stepStop(0),
				interactionCompleted("int_1", doneOK, geminiUsage(200, 40, 50, 10)),
			},
			wantEvents: []models.Event{
				&models.OutputFnCall{CallId: "c1", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
				&models.OutputFnCall{CallId: "c2", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"pwd"}`},
			},
			wantUsage:    models.TokenUsage{InputTokens: 300, InputTokensCached: 60, OutputTokens: 80, OutputTokensReasoning: 15},
			wantTerminal: true,
		},
		{
			name: "parallel interleaved function calls",
			stream: []*interactions.InteractionSSEStreamEvent{
				fnCallStart(0, "c1", "bash", nil),
				fnCallStart(1, "c2", "lua", nil),
				fnArgsDelta(1, `{"code":`),
				fnArgsDelta(0, `{"cmd":"ls"}`),
				fnArgsDelta(1, `"1+1"}`),
				stepStop(1),
				stepStop(0),
			},
			wantEvents: []models.Event{
				&models.OutputFnCall{CallId: "c2", Name: "lua"},
				&models.OutputFnArgs{Args: `{"code":"1+1"}`},
				&models.OutputFnCall{CallId: "c1", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
			},
		},
		{
			name:   "model output step on step start skips empty text",
			stream: []*interactions.InteractionSSEStreamEvent{textStepStart(0, "", "hello ", "world")},
			wantEvents: []models.Event{
				&models.OutputText{Text: "hello "},
				&models.OutputText{Text: "world"},
			},
		},
		{
			name: "status_update requires_continuation flushes calls and resets hop usage",
			stream: []*interactions.InteractionSSEStreamEvent{
				fnCallStart(0, "c1", "bash", nil),
				fnArgsDelta(0, `{"cmd":"echo 1"}`),
				// Intentionally omit step.stop before status_update continuation to verify flush + reset.
				statusUpdate("int_1", updateCont, geminiUsage(120, 10, 25, 7)),
				fnCallStart(0, "c2", "bash", map[string]any{"cmd": "echo 2"}),
				stepStop(0),
				interactionCompleted("int_1", doneOK, geminiUsage(80, 5, 15, 3)),
			},
			wantEvents: []models.Event{
				&models.OutputFnCall{CallId: "c1", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"echo 1"}`},
				&models.OutputFnCall{CallId: "c2", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"echo 2"}`},
			},
			wantUsage:    models.TokenUsage{InputTokens: 200, InputTokensCached: 15, OutputTokens: 40, OutputTokensReasoning: 10},
			wantTerminal: true,
		},
		{
			name: "requires_continuation status then completed does not double count",
			stream: []*interactions.InteractionSSEStreamEvent{
				textStepStart(0, "part1"),
				statusUpdate("int_1", updateCont, hop1Usage),
				interactionCompleted("int_1", doneCont, hop1Usage),
				textStepStart(0, "part2"),
				interactionCompleted("int_1", doneOK, geminiUsage(50, 0, 10, 0)),
			},
			wantEvents: []models.Event{
				&models.OutputText{Text: "part1"},
				&models.OutputText{Text: "part2"},
			},
			wantUsage:    models.TokenUsage{InputTokens: 150, InputTokensCached: 20, OutputTokens: 40, OutputTokensReasoning: 5},
			wantTerminal: true,
		},
		{
			name: "continuation hop usage latest wins and stepless hops",
			stream: []*interactions.InteractionSSEStreamEvent{
				// Hop 1: status_update reports partial usage, then completed updates it (latest wins).
				textStepStart(0, "hop1"),
				statusUpdate("int_1", updateCont, geminiUsage(10, 0, 2, 0)),
				interactionCompleted("int_1", doneCont, geminiUsage(100, 0, 20, 0)),
				// Hop 2: no step.* events, delimited by interaction.created -> requires_continuation.
				interactionCreated("int_2"),
				interactionCompleted("int_2", doneCont, geminiUsage(60, 0, 15, 0)),
				// Hop 3: terminal completed hop.
				interactionCreated("int_3"),
				interactionCompleted("int_3", doneOK, geminiUsage(40, 0, 5, 0)),
			},
			wantEvents:   []models.Event{&models.OutputText{Text: "hop1"}},
			wantUsage:    models.TokenUsage{InputTokens: 200, OutputTokens: 40},
			wantTerminal: true,
		},
		{
			name: "status_update requires_continuation followed directly by completed commits prior hop",
			stream: []*interactions.InteractionSSEStreamEvent{
				statusUpdate("int_1", updateCont, geminiUsage(100, 10, 20, 5)),
				interactionCompleted("int_2", doneOK, geminiUsage(50, 5, 10, 2)),
			},
			wantUsage:    models.TokenUsage{InputTokens: 150, InputTokensCached: 15, OutputTokens: 30, OutputTokensReasoning: 7},
			wantTerminal: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events, state := runSSE(t, &geminiClient{}, tc.stream)
			assertEvents(t, events, tc.wantEvents...)
			if got := state.totalUsage(); got != tc.wantUsage {
				t.Fatalf("totalUsage = %+v, want %+v", got, tc.wantUsage)
			}
			if state.terminalCompleted != tc.wantTerminal {
				t.Fatalf("terminalCompleted = %v, want %v", state.terminalCompleted, tc.wantTerminal)
			}
		})
	}
}

func TestGeminiGenerateStreamSSEAndValidation(t *testing.T) {
	srv, hits := serveGeminiSSE(t, []*interactions.InteractionSSEStreamEvent{
		textStepStart(0, "starting"),
		fnCallStart(1, "c1", "bash", nil),
		fnArgsDelta(1, `{"cmd":"ls"}`),
		stepStop(1),
		statusUpdate("int_sse", interactions.InteractionStatusUpdateStatusRequiresContinuation, geminiUsage(50, 0, 10, 0)),
		fnCallStart(1, "c2", "bash", map[string]any{"cmd": "pwd"}),
		stepStop(1),
		interactionCompleted("int_sse", interactions.InteractionSseEventInteractionStatusCompleted, geminiUsage(70, 0, 20, 0)),
	})

	c, err := NewGemini("test-key", srv.URL, "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	assertEmptyInputError(t, c, hits, &models.UserPrompt{Text: ""})

	got := collectStream(t, c, []string{"sys"}, &models.UserPrompt{Text: "go"})
	if *hits != 1 {
		t.Fatalf("hits = %d, want 1", *hits)
	}
	assertEvents(t, got,
		&models.OutputText{Text: "starting"},
		&models.OutputFnCall{CallId: "c1", Name: "bash"},
		&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
		&models.OutputFnCall{CallId: "c2", Name: "bash"},
		&models.OutputFnArgs{Args: `{"cmd":"pwd"}`},
		&models.TokenUsage{InputTokens: 120, OutputTokens: 30},
	)
}

func TestGeminiFunctionCallArgumentsDeterministic(t *testing.T) {
	c := &geminiClient{}
	want := `{"alpha":2,"nested":{"a":1,"b":2,"c":3},"zeta":1}`
	stream := []*interactions.InteractionSSEStreamEvent{
		fnCallStart(0, "call-1", "tool", map[string]any{
			"zeta":   1,
			"alpha":  2,
			"nested": map[string]any{"c": 3, "a": 1, "b": 2},
		}),
		stepStop(0),
	}

	for range 50 {
		events, _ := runSSE(t, c, stream)
		assertEvents(t, events,
			&models.OutputFnCall{CallId: "call-1", Name: "tool"},
			&models.OutputFnArgs{Args: want},
		)
	}
}

func TestGeminiMalformedFunctionCallStepIgnoredAndPreservesThoughts(t *testing.T) {
	c := &geminiClient{}
	events, _ := runSSE(t, c, []*interactions.InteractionSSEStreamEvent{
		sseEvent(interactions.StepStart{
			Index: 0,
			Step:  interactions.NewStep(interactions.ThoughtStep{Signature: new("sig-keep")}),
		}),
		// Missing ID.
		fnCallStart(1, "", "bash", nil),
		fnArgsDelta(1, `{"ignored":1}`),
		stepStop(1),
		// Missing Name.
		fnCallStart(2, "bad", "", nil),
		stepStop(2),
		// Valid call should inherit preserved pendingThoughts.
		fnCallStart(3, "c1", "bash", map[string]any{"cmd": "ls"}),
		stepStop(3),
	})

	assertEvents(t, events,
		&models.OutputFnCall{CallId: "c1", Name: "bash"},
		&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
	)
	if len(c.thoughts.get("")) > 0 || len(c.thoughts.get("bad")) > 0 {
		t.Fatal("unexpected thought cached under invalid call ID")
	}
	if cached := c.thoughts.get("c1"); len(cached) != 1 {
		t.Fatalf("expected preserved thought cached under c1, got len=%d", len(cached))
	}
}

func TestGeminiMultiHopUsageMergesAndCommitsPerHop(t *testing.T) {
	const (
		doneCont = interactions.InteractionSseEventInteractionStatusRequiresContinuation
		doneOK   = interactions.InteractionSseEventInteractionStatusCompleted
	)
	c := &geminiClient{}
	_, state := runSSE(t, c, []*interactions.InteractionSSEStreamEvent{
		interactionCreated("hop-1"),
		statusUpdate("hop-1", interactions.InteractionStatusUpdateStatusInProgress, &interactions.Usage{
			TotalInputTokens:  new(100),
			TotalCachedTokens: new(25),
		}),
		interactionCompleted("hop-1", doneCont, &interactions.Usage{
			TotalOutputTokens:  new(40),
			TotalThoughtTokens: new(10),
		}),
		interactionCreated("hop-2"),
		interactionCompleted("hop-2", doneOK, geminiUsage(50, 5, 20, 3)),
	})
	state.commitHopUsage()
	want := models.TokenUsage{
		InputTokens:           150,
		InputTokensCached:     30,
		OutputTokens:          60,
		OutputTokensReasoning: 13,
	}
	if state.totalUsage() != want {
		t.Fatalf("totalUsage = %+v, want %+v", state.totalUsage(), want)
	}
}
