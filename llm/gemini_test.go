package llm

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"google.golang.org/genai"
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

func TestGeminiDisableCacheWritesOption(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		ev := interactionCompleted("int_cc", interactions.InteractionSseEventInteractionStatusCompleted, nil)
		data, err := json.Marshal(ev.Data)
		if err != nil {
			t.Errorf("marshal SSE event: %v", err)
			return
		}
		_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
	}))
	defer srv.Close()

	// Ensure env doesn't switch NewGemini to Vertex AI during the Gemini API sub-check.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	c, err := NewGemini("test-key", srv.URL, "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("NewGemini: %v", err)
	}
	msgs := []models.Message{&models.UserPrompt{Text: "hi"}}
	c.GenerateStream(t.Context(), nil, nil, msgs, GenerateOptions{}, func(models.Event) {})
	c.GenerateStream(t.Context(), nil, nil, msgs, GenerateOptions{DisableCacheWrites: true}, func(models.Event) {})

	// On Vertex AI, RequestCacheControl is not yet publicly exposed; omit cache_control.
	vertexRaw, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendVertexAI,
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatalf("NewClient(VertexAI): %v", err)
	}
	vertexClient := &geminiClient{client: vertexRaw, model: "gemini-2.5-flash"}
	vertexClient.GenerateStream(t.Context(), nil, nil, msgs, GenerateOptions{DisableCacheWrites: true}, func(models.Event) {})

	if len(bodies) != 3 {
		t.Fatalf("captured %d requests, want 3", len(bodies))
	}
	if strings.Contains(bodies[0], `"cache_control"`) {
		t.Fatalf("default request unexpectedly set cache_control: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"cache_control":{"mode":"off"}`) {
		t.Fatalf("DisableCacheWrites request missing cache_control mode off: %s", bodies[1])
	}
	if strings.Contains(bodies[2], `"cache_control"`) {
		t.Fatalf("Vertex AI request unexpectedly set cache_control: %s", bodies[2])
	}
}

func TestGeminiEphemeralSuffix(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		ev := interactionCompleted("int_suf", interactions.InteractionSseEventInteractionStatusCompleted, nil)
		data, err := json.Marshal(ev.Data)
		if err != nil {
			t.Errorf("marshal SSE event: %v", err)
			return
		}
		_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
	}))
	defer srv.Close()

	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	c, err := NewGemini("test-key", srv.URL, "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("NewGemini: %v", err)
	}
	opts := GenerateOptions{EphemeralSuffix: "<system-reminder>step 2</system-reminder>"}

	var emptyEvs []models.Event
	c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: ""}}, opts, func(ev models.Event) {
		emptyEvs = append(emptyEvs, ev)
	})
	if len(bodies) != 0 || len(emptyEvs) != 1 {
		t.Fatalf("empty input: bodies=%d events=%#v, want 0 bodies and 1 OutputErr", len(bodies), emptyEvs)
	}
	if _, ok := emptyEvs[0].(*models.OutputErr); !ok {
		t.Fatalf("empty input event = %#v, want *models.OutputErr", emptyEvs[0])
	}

	c.GenerateStream(t.Context(), nil, nil, []models.Message{&models.UserPrompt{Text: "hi"}}, opts, func(models.Event) {})
	if len(bodies) != 1 {
		t.Fatalf("captured %d requests, want 1", len(bodies))
	}
	var payload struct {
		Input []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v\n%s", err, bodies[0])
	}
	if len(payload.Input) != 2 || len(payload.Input[1].Content) != 1 || payload.Input[1].Content[0].Text != opts.EphemeralSuffix {
		t.Fatalf("input = %+v, want trailing user step with suffix %q", payload.Input, opts.EphemeralSuffix)
	}
}
