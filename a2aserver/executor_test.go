package a2aserver

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

type stubModel struct {
	fn func(ctx context.Context) <-chan models.Event
}

func (m *stubModel) GenerateStream(
	ctx context.Context,
	_ []string,
	_ []*tool.Tool,
	_ []models.Message,
) <-chan models.Event {
	return m.fn(ctx)
}

func TestServerCloseWhileBlockingAndStreamingTurnsActive(t *testing.T) {
	started := make(chan struct{}, 2)
	var drained atomic.Int32

	model := &stubModel{
		fn: func(ctx context.Context) <-chan models.Event {
			ch := make(chan models.Event)
			go func() {
				defer close(ch)
				started <- struct{}{}
				<-ctx.Done()
				time.Sleep(25 * time.Millisecond)
				drained.Add(1)
			}()
			return ch
		},
	}

	dir := t.TempDir()
	taskStore, err := newFileTaskStore(filepath.Join(dir, "tasks"), nil)
	if err != nil {
		t.Fatalf("newFileTaskStore: %v", err)
	}
	contextMap, err := newContextMapStore(filepath.Join(dir, "contexts.json"))
	if err != nil {
		t.Fatalf("newContextMapStore: %v", err)
	}

	agent := &core.Agent{Model: model}
	exec := newAgentExecutor(agent, contextMap, []string{"text/plain"}, nil)
	reqHandler := a2asrv.NewHandler(
		exec,
		a2asrv.WithTaskStore(taskStore),
	)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	card := &a2a.AgentCard{Name: "test"}
	httpSrv := &http.Server{
		Handler: buildHTTPMux(card, reqHandler, false),
	}
	srv := &Server{
		publicCard:   card,
		httpListener: ln,
		httpServer:   httpSrv,
		executor:     exec,
		closed:       make(chan struct{}),
	}

	serveCtx, cancelServe := context.WithCancel(t.Context())
	defer cancelServe()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(serveCtx)
	}()

	baseURL := "http://" + ln.Addr().String()
	sendBody, err := stdjson.Marshal(&a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
	})
	if err != nil {
		t.Fatalf("marshal sendBody: %v", err)
	}
	streamBody, err := stdjson.Marshal(&a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("stream")),
	})
	if err != nil {
		t.Fatalf("marshal streamBody: %v", err)
	}

	postA2A := func(path string, body []byte) error {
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
		if !strings.Contains(string(respBody), "CANCELED") && !strings.Contains(string(respBody), "canceled") {
			return fmt.Errorf("%s response did not contain canceled state: %s", path, string(respBody))
		}
		return nil
	}

	blockingDone := make(chan error, 1)
	go func() {
		blockingDone <- postA2A("/message:send", sendBody)
	}()

	streamingDone := make(chan error, 1)
	go func() {
		streamingDone <- postA2A("/message:stream", streamBody)
	}()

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
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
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

	cancelServe()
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

func TestFileTaskStoreCreateAndUpdateWithCanceledContext(t *testing.T) {
	store, err := newFileTaskStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("newFileTaskStore: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	task := &a2a.Task{
		ID:        "task-canceled-ctx",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
	}
	ver, err := store.Create(canceledCtx, task)
	if err != nil {
		t.Fatalf("Create with canceled ctx failed: %v", err)
	}

	updated := &a2a.Task{
		ID:        task.ID,
		ContextID: task.ContextID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateFailed},
	}
	if _, err := store.Update(canceledCtx, &taskstore.UpdateRequest{
		Task:        updated,
		PrevVersion: ver,
	}); err != nil {
		t.Fatalf("Update with canceled ctx failed: %v", err)
	}

	got, err := store.Get(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("stored state = %s, want %s", got.Task.Status.State, a2a.TaskStateFailed)
	}
}

func TestAgentInactivityTimeoutFiresOnStalledStream(t *testing.T) {
	model := &stubModel{
		fn: func(ctx context.Context) <-chan models.Event {
			ch := make(chan models.Event)
			go func() {
				defer close(ch)
				<-ctx.Done()
			}()
			return ch
		},
	}

	dir := t.TempDir()
	taskStore, err := newFileTaskStore(filepath.Join(dir, "tasks"), nil)
	if err != nil {
		t.Fatalf("newFileTaskStore: %v", err)
	}
	contextMap, err := newContextMapStore(filepath.Join(dir, "contexts.json"))
	if err != nil {
		t.Fatalf("newContextMapStore: %v", err)
	}

	exec := newAgentExecutor(&core.Agent{Model: model}, contextMap, []string{"text/plain"}, nil)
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
	if !ok {
		t.Fatalf("result type = %T, want *a2a.Task", res)
	}
	if task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateFailed)
	}

	stored, err := taskStore.Get(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("taskStore.Get: %v", err)
	}
	if stored.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("persisted state = %s, want %s", stored.Task.Status.State, a2a.TaskStateFailed)
	}
}

func TestArtifactSinkCoalescesAfterLongTTFT(t *testing.T) {
	var emitted []*a2a.TaskArtifactUpdateEvent
	sink := &artifactSink{
		execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
		outputMediaType: defaultOutputMimeType,
		yield: func(ev a2a.Event, _ error) bool {
			if aev, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
				emitted = append(emitted, aev)
			}
			return true
		},
	}

	// Simulate long TTFT exceeding artifactFlushInterval before first token arrives.
	time.Sleep(artifactFlushInterval + 25*time.Millisecond)

	if !sink.writeText("hello ") {
		t.Fatal("writeText 1 returned false")
	}
	if !sink.writeText("world") {
		t.Fatal("writeText 2 returned false")
	}
	if len(emitted) != 0 {
		t.Fatalf("emitted %d chunks before flush window elapsed, want 0 (coalesced)", len(emitted))
	}
	if !sink.finish(false) {
		t.Fatal("finish returned false")
	}
	if len(emitted) != 1 || !emitted[0].LastChunk {
		t.Fatalf("emitted = %+v, want 1 final chunk", emitted)
	}
	gotText, ok := emitted[0].Artifact.Parts[0].Content.(a2a.Text)
	if !ok || string(gotText) != "hello world" {
		t.Fatalf("chunk text = %q, want %q", gotText, "hello world")
	}
}

func TestInputRequiredDoesNotDuplicateSlowStreamingArtifact(t *testing.T) {
	inputReq := &inputRequest{}
	inputReq.set("Which environment?", nil)

	ch := make(chan models.Event)
	go func() {
		defer close(ch)
		ch <- &models.OutputText{Text: "Could you clarify "}
		time.Sleep(artifactFlushInterval + 25*time.Millisecond)
		ch <- &models.OutputText{Text: "which environment?"}
	}()

	var artifacts []*a2a.TaskArtifactUpdateEvent
	sink := &artifactSink{
		execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
		outputMediaType: defaultOutputMimeType,
		yield: func(ev a2a.Event, _ error) bool {
			if aev, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
				artifacts = append(artifacts, aev)
			}
			return true
		},
	}

	lastErr, _, stopped := consumeEventStream(t.Context(), func() {}, ch, sink, inputReq)
	if lastErr != "" || stopped {
		t.Fatalf("lastErr=%q stopped=%v", lastErr, stopped)
	}
	if len(artifacts) != 0 || sink.artifactID != "" {
		t.Fatalf("expected no early response artifact after inputReq, got len=%d id=%q", len(artifacts), sink.artifactID)
	}
}

func TestJSONOnToolCallsIgnoresWhitespaceFallback(t *testing.T) {
	var artifacts []*a2a.TaskArtifactUpdateEvent
	sink := &artifactSink{
		execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
		outputMediaType: jsonOutputMimeType,
		yield: func(ev a2a.Event, _ error) bool {
			if aev, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
				artifacts = append(artifacts, aev)
			}
			return true
		},
	}

	sink.writeText(`{"answer":42}`)
	sink.onToolCalls()
	sink.writeText("  \n\t ")
	sink.onToolCalls()
	if !sink.finish(false) {
		t.Fatal("finish returned false")
	}
	if len(artifacts) != 1 {
		t.Fatalf("artifacts = %d, want 1", len(artifacts))
	}
	data, ok := artifacts[0].Artifact.Parts[0].Content.(a2a.Data)
	if !ok {
		t.Fatalf("part content = %T, want a2a.Data", artifacts[0].Artifact.Parts[0].Content)
	}
	m, ok := data.Value.(map[string]any)
	if !ok || m["answer"] != float64(42) {
		t.Fatalf("JSON payload = %#v, want {answer:42}", data.Value)
	}
}

func TestWriteCappedPreservesValidUTF8(t *testing.T) {
	input := "aé中😀b"
	for limit := 0; limit <= len(input)+2; limit++ {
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

func TestCappedReferencedTasksLoaderDoesNotMutateMessage(t *testing.T) {
	store, err := newFileTaskStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("newFileTaskStore: %v", err)
	}

	var refs []a2a.TaskID
	for i := range maxReferenceTasks + 5 {
		id := a2a.TaskID(fmt.Sprintf("ref-%02d", i))
		if _, err := store.Create(t.Context(), &a2a.Task{
			ID:        id,
			ContextID: "c1",
			Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
		refs = append(refs, "", id, id)
	}
	origRefs := slices.Clone(refs)

	loader := &cappedReferencedTasksLoader{
		store: store,
		limit: maxReferenceTasks,
	}
	execCtx := &a2asrv.ExecutorContext{
		Message: &a2a.Message{
			Role:           a2a.MessageRoleUser,
			Parts:          a2a.ContentParts{a2a.NewTextPart("hi")},
			ReferenceTasks: refs,
		},
	}

	if _, err := loader.Intercept(t.Context(), execCtx); err != nil {
		t.Fatalf("Intercept: %v", err)
	}
	if !slices.Equal(execCtx.Message.ReferenceTasks, origRefs) {
		t.Fatalf("ReferenceTasks mutated: got %v, want %v", execCtx.Message.ReferenceTasks, origRefs)
	}
	if len(execCtx.RelatedTasks) != maxReferenceTasks {
		t.Fatalf("RelatedTasks len = %d, want %d", len(execCtx.RelatedTasks), maxReferenceTasks)
	}
}

func TestExecutorShutdownBeforeSubmitYieldsError(t *testing.T) {
	exec := newAgentExecutor(nil, nil, []string{"text/plain"}, nil)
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
	newMinimalServer := func(t *testing.T) *Server {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		return &Server{
			httpListener: ln,
			httpServer:   &http.Server{Handler: http.NewServeMux()},
			closed:       make(chan struct{}),
		}
	}

	t.Run("close before serve", func(t *testing.T) {
		srv := newMinimalServer(t)
		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(t.Context()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve deadlocked when Close was called before Serve")
		}
	})

	t.Run("close during serve", func(t *testing.T) {
		srv := newMinimalServer(t)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(t.Context()) }()
		time.Sleep(20 * time.Millisecond)
		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve deadlocked when Close was called during Serve")
		}
	})
}

func TestInputRequiredSkipsTextAndJSONBuffering(t *testing.T) {
	for _, mediaType := range []string{defaultOutputMimeType, jsonOutputMimeType} {
		t.Run(mediaType, func(t *testing.T) {
			inputReq := &inputRequest{}
			inputReq.set("Need confirmation", nil)

			ch := make(chan models.Event, 2)
			ch <- &models.OutputText{Text: `{"ignored": true}`}
			ch <- &models.OutputText{Text: "more ignored text"}
			close(ch)

			var artifacts []*a2a.TaskArtifactUpdateEvent
			sink := &artifactSink{
				execCtx:         &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"},
				outputMediaType: mediaType,
				yield: func(ev a2a.Event, _ error) bool {
					if aev, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
						artifacts = append(artifacts, aev)
					}
					return true
				},
			}

			lastErr, _, stopped := consumeEventStream(t.Context(), func() {}, ch, sink, inputReq)
			if lastErr != "" || stopped {
				t.Fatalf("lastErr=%q stopped=%v", lastErr, stopped)
			}
			if len(artifacts) != 0 || sink.artifactID != "" {
				t.Fatalf("unexpected artifacts=%d artifactID=%q", len(artifacts), sink.artifactID)
			}
			if sink.pendingBuf.Len() != 0 || sink.fullText.Len() != 0 {
				t.Fatalf("expected zero buffered text after inputReq, got pendingBuf=%d fullText=%d",
					sink.pendingBuf.Len(), sink.fullText.Len())
			}
		})
	}
}
