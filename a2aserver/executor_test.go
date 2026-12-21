package a2aserver

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
)

type stubModel func(ctx context.Context, emit func(models.Event))

func (m stubModel) GenerateStream(ctx context.Context, _ []string, _ []*tool.Tool, _ []models.Message, _ llm.GenerateOptions, emit func(models.Event)) {
	m(ctx, emit)
}

func newTestStores(t *testing.T) (*taskstore.InMemory, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: authConfig{}.taskStoreAuthenticator(),
	}), st
}

func newTestServer(t *testing.T, handler http.Handler, exec *agentExecutor) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return &Server{
		httpListener: ln,
		httpServer:   &http.Server{Handler: handler},
		executor:     exec,
	}
}

func TestServerCloseWhileBlockingAndStreamingTurnsActive(t *testing.T) {
	started := make(chan struct{}, 2)
	var drained atomic.Int32
	model := stubModel(func(ctx context.Context, _ func(models.Event)) {
		started <- struct{}{}
		<-ctx.Done()
		time.Sleep(25 * time.Millisecond)
		drained.Add(1)
	})

	taskStore, contextMap := newTestStores(t)
	exec := newAgentExecutor(&app.Agent{Model: model}, contextMap, []string{"text/plain"})
	reqHandler := a2asrv.NewHandler(exec, a2asrv.WithTaskStore(taskStore))
	srv := newTestServer(t, buildHTTPMux(&a2a.AgentCard{Name: "test"}, reqHandler, false), exec)

	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(t.Context()) }()

	baseURL := "http://" + srv.httpListener.Addr().String()
	postA2A := func(path, text string) error {
		body, err := json.Marshal(&a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text)),
		})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s status = %d: %s", path, resp.StatusCode, string(respBody))
		}
		if !strings.Contains(strings.ToLower(string(respBody)), "canceled") {
			return fmt.Errorf("%s response did not contain canceled state: %s", path, string(respBody))
		}
		return nil
	}

	blockingDone := make(chan error, 1)
	go func() { blockingDone <- postA2A("/message:send", "hello") }()
	streamingDone := make(chan error, 1)
	go func() { streamingDone <- postA2A("/message:stream", "stream") }()

	for range 2 {
		select {
		case <-started:
		case err := <-blockingDone:
			t.Fatalf("blocking request exited early: %v", err)
		case err := <-streamingDone:
			t.Fatalf("streaming request exited early: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for active turns to start")
		}
	}

	closeStart := time.Now()
	srv.Close()
	if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
		t.Fatalf("srv.Close took %v, want fast graceful shutdown", elapsed)
	}
	if got := drained.Load(); got != 2 {
		t.Fatalf("drained active turns = %d, want 2 before Close returns", got)
	}
	if err := <-blockingDone; err != nil {
		t.Fatalf("blocking request failed: %v", err)
	}
	if err := <-streamingDone; err != nil {
		t.Fatalf("streaming request failed: %v", err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("srv.Serve: %v", err)
	}

	listed, err := taskStore.List(t.Context(), &a2a.ListTasksRequest{})
	if err != nil {
		t.Fatalf("taskStore.List: %v", err)
	}
	if len(listed.Tasks) != 2 {
		t.Fatalf("persisted tasks = %d, want 2", len(listed.Tasks))
	}
	for _, task := range listed.Tasks {
		if task.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("task %s state = %s, want %s", task.ID, task.Status.State, a2a.TaskStateCanceled)
		}
	}
}

func TestAgentInactivityTimeoutFiresOnStalledStream(t *testing.T) {
	model := stubModel(func(ctx context.Context, _ func(models.Event)) { <-ctx.Done() })
	taskStore, contextMap := newTestStores(t)
	exec := newAgentExecutor(&app.Agent{Model: model}, contextMap, []string{"text/plain"})
	handler := a2asrv.NewHandler(
		exec,
		a2asrv.WithTaskStore(taskStore),
		a2asrv.WithAgentInactivityTimeout(150*time.Millisecond),
	)

	start := time.Now()
	res, err := handler.SendMessage(t.Context(), &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("stall forever")),
	})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("inactivity timeout took %v, expected ~150ms", elapsed)
	}
	if err != nil {
		t.Fatalf("SendMessage err = %v, want failed task result", err)
	}
	task, ok := res.(*a2a.Task)
	if !ok || task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("result = %#v, want failed *a2a.Task", res)
	}
	stored, err := taskStore.Get(t.Context(), task.ID)
	if err != nil || stored.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("taskStore.Get = (%+v, %v), want TaskStateFailed", stored, err)
	}
}

func newRecordingArtifactSink(mediaType string) (*artifactSink, *[]*a2a.TaskArtifactUpdateEvent) {
	var emitted []*a2a.TaskArtifactUpdateEvent
	sink := &artifactSink{
		execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
		outputMediaType: mediaType,
		yield: func(ev a2a.Event, _ error) bool {
			if aev, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
				emitted = append(emitted, aev)
			}
			return true
		},
	}
	return sink, &emitted
}

func TestArtifactSinkStreamsWithFinalChunkFlag(t *testing.T) {
	sink, emittedPtr := newRecordingArtifactSink(defaultOutputMimeType)

	sink.handle(&models.OutputText{Text: "hello "})
	if sink.err != nil || sink.stopped || len(*emittedPtr) != 0 {
		t.Fatalf("after first write: err=%v stopped=%v emitted=%d, want 0 (1-chunk lookahead)", sink.err, sink.stopped, len(*emittedPtr))
	}
	sink.handle(&models.OutputText{Text: "world"})
	if sink.err != nil || sink.stopped || !sink.flush() {
		t.Fatalf("finish failed: err=%v stopped=%v", sink.err, sink.stopped)
	}
	emitted := *emittedPtr
	if len(emitted) != 2 || emitted[0].LastChunk || !emitted[1].LastChunk || !emitted[1].Append {
		t.Fatalf("emitted = %+v, want 2 chunks with Append+LastChunk on final", emitted)
	}
	if got := string(emitted[0].Artifact.Parts[0].Content.(a2a.Text)) + string(emitted[1].Artifact.Parts[0].Content.(a2a.Text)); got != "hello world" {
		t.Fatalf("combined text = %q, want %q", got, "hello world")
	}
}

func TestArtifactSinkJSONMode(t *testing.T) {
	tests := []struct {
		name   string
		events []models.Event
		want   map[string]any
	}{
		{
			name: "ignores whitespace fallback on tool calls",
			events: []models.Event{
				&models.OutputText{Text: `{"answer":42}`},
				&models.ToolCalls{},
				&models.OutputText{Text: "  \n\t "},
				&models.ToolCalls{},
			},
			want: map[string]any{"answer": float64(42)},
		},
		{
			name: "discards tool loop preamble",
			events: []models.Event{
				&models.OutputText{Text: "Checking files..."},
				&models.ToolCalls{Items: []*models.ToolCall{{CallId: "c1", Name: "bash"}}},
				&models.OutputText{Text: `{"ok":true}`},
			},
			want: map[string]any{"ok": true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sink, artifactsPtr := newRecordingArtifactSink(jsonOutputMimeType)
			for _, ev := range tc.events {
				sink.handle(ev)
			}
			if sink.err != nil || sink.stopped || !sink.flush() {
				t.Fatalf("err=%v stopped=%v", sink.err, sink.stopped)
			}
			artifacts := *artifactsPtr
			if len(artifacts) != 1 || len(artifacts[0].Artifact.Parts) != 1 {
				t.Fatalf("unexpected artifacts: %+v", artifacts)
			}
			data, ok := artifacts[0].Artifact.Parts[0].Content.(a2a.Data)
			if !ok {
				t.Fatalf("part content = %T, want a2a.Data", artifacts[0].Artifact.Parts[0].Content)
			}
			m, ok := data.Value.(map[string]any)
			if !ok || !maps.Equal(m, tc.want) {
				t.Fatalf("JSON payload = %#v, want %#v", data.Value, tc.want)
			}
		})
	}
}

func TestWriteCappedPreservesValidUTF8(t *testing.T) {
	input := "aé中😀b"
	for limit := range len(input) + 3 {
		var sb strings.Builder
		writeCapped(&sb, input, limit)
		got := sb.String()
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d produced invalid UTF-8: %q", limit, got)
		}
		if limit > 0 && limit < len(input) && !strings.HasSuffix(got, "... (truncated)") {
			t.Fatalf("limit=%d expected truncation suffix, got %q", limit, got)
		}
		if limit >= len(input) && got != input {
			t.Fatalf("limit=%d got %q, want %q", limit, got, input)
		}
	}
}

func TestExecutorShutdownBeforeSubmitYieldsError(t *testing.T) {
	exec := newAgentExecutor(nil, nil, []string{"text/plain"})
	exec.shuttingDown = true

	var gotEvent a2a.Event
	var gotErr error
	execCtx := &a2asrv.ExecutorContext{
		TaskID:    "t-pre-submit",
		ContextID: "c-pre-submit",
		Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")),
	}
	for ev, err := range exec.Execute(t.Context(), execCtx) {
		gotEvent, gotErr = ev, err
	}
	if gotEvent != nil || !errors.Is(gotErr, errServerShuttingDown) {
		t.Fatalf("Execute after shutdown = (%v, %v), want (nil, errServerShuttingDown)", gotEvent, gotErr)
	}
}

func TestServeAndCloseDoNotDeadlock(t *testing.T) {
	for _, closeBeforeServe := range []bool{true, false} {
		name := "close during serve"
		if closeBeforeServe {
			name = "close before serve"
		}
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, http.NewServeMux(), nil)
			if closeBeforeServe {
				srv.Close()
			}
			done := make(chan error, 1)
			go func() { done <- srv.Serve(t.Context()) }()
			if !closeBeforeServe {
				time.Sleep(20 * time.Millisecond)
				srv.Close()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Serve: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("Serve deadlocked on %s", name)
			}
		})
	}
}

func TestInputRequiredSkipsTextAndJSONBuffering(t *testing.T) {
	for _, mediaType := range []string{defaultOutputMimeType, jsonOutputMimeType} {
		t.Run(mediaType, func(t *testing.T) {
			sink, artifacts := newRecordingArtifactSink(mediaType)
			sink.runCtx = t.Context()
			sink.inputReq = &requestInputInput{Prompt: "Need confirmation"}
			sink.handle(&models.OutputText{Text: `{"ignored": true}`})
			sink.handle(&models.OutputText{Text: "more ignored text"})
			if sink.err != nil || sink.stopped || len(*artifacts) != 0 || sink.artifactID != "" || sink.buf.Len() != 0 {
				t.Fatalf("unexpected sink state: err=%v stopped=%v artifacts=%d artifactID=%q buf=%d",
					sink.err, sink.stopped, len(*artifacts), sink.artifactID, sink.buf.Len())
			}
		})
	}
}

func TestRequestInputStopsAgentLoopImmediately(t *testing.T) {
	var modelCalls atomic.Int32
	model := stubModel(func(_ context.Context, emit func(models.Event)) {
		call := modelCalls.Add(1)
		if call > 1 {
			emit(&models.OutputText{Text: "unexpected second turn"})
			return
		}
		emit(&models.OutputFnCall{CallId: "call-1", Name: requestInputToolName})
		emit(&models.OutputFnArgs{Args: `{"prompt":"Which environment?"}`})
	})

	_, st := newTestStores(t)
	ag := &app.Agent{
		Model: model,
		Store: st,
		Tools: []*tool.Tool{requestInputTool()},
	}
	exec := newAgentExecutor(ag, st, []string{defaultOutputMimeType})

	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("deploy it"))
	execCtx := &a2asrv.ExecutorContext{
		TaskID:              "task-1",
		ContextID:           "ctx-1",
		Message:             msg,
		AcceptedOutputModes: []string{defaultOutputMimeType},
	}
	var finalStatus *a2a.TaskStatusUpdateEvent
	for ev, err := range exec.Execute(t.Context(), execCtx) {
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
			finalStatus = su
		}
	}

	if got := modelCalls.Load(); got != 1 {
		t.Fatalf("modelCalls = %d, want 1", got)
	}
	if finalStatus == nil || finalStatus.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("final status = %#v, want TaskStateInputRequired", finalStatus)
	}
	ctxID, err := st.GetSession(a2aSessionPrefix + scopedContextKey(t.Context(), "ctx-1"))
	if err != nil || ctxID == "" {
		t.Fatalf("expected persisted session mapping, got (%q, %v)", ctxID, err)
	}
	msgs, err := st.LoadContext(ctxID)
	if err != nil {
		t.Fatalf("LoadContext: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("saved messages len = %d, want 2 (UserPrompt + ToolCalls)", len(msgs))
	}
	if _, ok := msgs[1].(*models.ToolCalls); !ok {
		t.Fatalf("msgs[1] = %T, want *models.ToolCalls", msgs[1])
	}
}

func TestArtifactSinkFailureDropsUnstartedTextBuffer(t *testing.T) {
	var events []a2a.Event
	sink := &artifactSink{
		execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
		outputMediaType: defaultOutputMimeType,
		yield: func(ev a2a.Event, _ error) bool {
			events = append(events, ev)
			return true
		},
	}
	sink.handle(&models.OutputText{Text: "partial"})
	sink.handle(&models.OutputErr{Err: "boom"})
	sink.conclude()

	if len(events) != 1 {
		t.Fatalf("events = %#v, want only TaskStateFailed (no unstarted artifact)", events)
	}
	if su, ok := events[0].(*a2a.TaskStatusUpdateEvent); !ok || su.Status.State != a2a.TaskStateFailed {
		t.Fatalf("events[0] = %#v, want TaskStateFailed", events[0])
	}
}
