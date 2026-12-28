package a2aserver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/skill"
)

func authCtx(t *testing.T, name string) context.Context {
	t.Helper()
	ctx, call := a2asrv.NewCallContext(t.Context(), nil)
	call.User = &a2asrv.User{Name: name, Authenticated: true}
	return ctx
}

func TestKeyedLockCancelAndEviction(t *testing.T) {
	var locks keyedLock

	unlock, err := locks.lock(t.Context(), "ctx1")
	if err != nil {
		t.Fatalf("lock: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := locks.lock(waitCtx, "ctx1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded waiting for locked context, got %v", err)
	}

	unlock()
	locks.mu.Lock()
	remaining := len(locks.entries)
	locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected entries to be evicted after unlock, got %d entries", remaining)
	}
}

func TestTaskStoreAuthenticatorAndPagination(t *testing.T) {
	ts := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: newAuthConfig("tok", "", "").taskStoreAuthenticator(),
	})

	unauthCtx := t.Context()
	if _, err := ts.Create(unauthCtx, &a2a.Task{ID: "t1", ContextID: "c1"}); !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("Create unauth = %v, want ErrUnauthenticated", err)
	}

	aliceCtx := authCtx(t, "alice")
	for _, id := range []a2a.TaskID{"t1", "t2", "t3"} {
		if _, err := ts.Create(aliceCtx, &a2a.Task{ID: id, ContextID: "c1"}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	if _, err := ts.Get(unauthCtx, "t1"); !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("Get unauth = %v, want ErrUnauthenticated", err)
	}
	if _, err := ts.Get(authCtx(t, "bob"), "t1"); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("Get other user = %v, want ErrTaskNotFound", err)
	}

	resp1, err := ts.List(aliceCtx, &a2a.ListTasksRequest{PageSize: 2})
	if err != nil || len(resp1.Tasks) != 2 || resp1.NextPageToken == "" {
		t.Fatalf("List page 1 = (%+v, %v), want 2 tasks + NextPageToken", resp1, err)
	}
	resp2, err := ts.List(aliceCtx, &a2a.ListTasksRequest{PageSize: 2, PageToken: resp1.NextPageToken})
	if err != nil || len(resp2.Tasks) != 1 || resp2.NextPageToken != "" {
		t.Fatalf("List page 2 = (%+v, %v), want 1 task + empty NextPageToken", resp2, err)
	}
}

func TestSkillsFromLoaded(t *testing.T) {
	loaded := skill.FromSkills([]*skill.Skill{
		{
			FilePath: "/a/SKILL.md",
			Frontmatter: map[string]any{
				"name":        " foo ",
				"description": " Foo skill ",
				"category":    " dev ",
				"tags":        []any{"go", " ", 123},
				"examples":    []any{"run foo"},
			},
		},
		{FilePath: "/b/SKILL.md", Frontmatter: map[string]any{"name": "foo"}},
		{FilePath: "/c/SKILL.md", Frontmatter: map[string]any{"name": "foo-2"}},
	}, nil)
	got := skillsFromLoaded(loaded)
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	if got[0].Name != "foo" || got[0].Description != "Foo skill" ||
		!slices.Equal(got[0].Tags, []string{"go", "dev"}) ||
		!slices.Equal(got[0].Examples, []string{"run foo"}) {
		t.Fatalf("unexpected first skill: %+v", got[0])
	}
	seen := make(map[string]bool)
	for _, s := range got {
		if seen[s.ID] {
			t.Fatalf("duplicate skill ID %q in %+v", s.ID, got)
		}
		seen[s.ID] = true
	}
}

func TestValidatePushConfigRejectsNonHTTP(t *testing.T) {
	store := &validatedPushConfigStore{InMemoryPushConfigStore: push.NewInMemoryStore()}
	for _, u := range []string{"", "file:///etc/passwd", "gopher://127.0.0.1:70/", "http://", "http://:8080/hook", "javascript:alert(1)"} {
		if _, err := store.Save(t.Context(), "t1", &a2a.PushConfig{URL: u}); !errors.Is(err, a2a.ErrInvalidParams) {
			t.Fatalf("Save(%q) = %v, want ErrInvalidParams", u, err)
		}
	}
	for _, u := range []string{"http://localhost:9000/hook", "https://example.com/cb"} {
		if _, err := store.Save(t.Context(), "t1", &a2a.PushConfig{URL: u}); err != nil {
			t.Fatalf("Save(%q) = %v, want nil", u, err)
		}
	}
}

func TestScopedContextKey(t *testing.T) {
	if got := scopedContextKey(t.Context(), "ctx-1"); got != "ctx-1" {
		t.Fatalf("unauthenticated key = %q, want ctx-1", got)
	}
	keyA := scopedContextKey(authCtx(t, "bearer"), "ctx-1")
	keyB := scopedContextKey(authCtx(t, "apikey"), "ctx-1")
	if keyA == keyB || keyA == "ctx-1" || keyB == "ctx-1" {
		t.Fatalf("expected isolated principal keys, got A=%q B=%q", keyA, keyB)
	}
}

func TestArtifactSinkJSONOverflowReportsError(t *testing.T) {
	streamCtx, cancelStream := context.WithCancel(t.Context())
	defer cancelStream()

	sink := &artifactSink{
		runCtx:          t.Context(),
		cancelStream:    cancelStream,
		outputMediaType: jsonOutputMimeType,
		yield:           func(a2a.Event, error) bool { return true },
	}
	sink.handle(&models.OutputText{Text: strings.Repeat("a", maxJSONBufferBytes+1)})
	if sink.stopped || !errors.Is(sink.err, errJSONResponseTooLarge) || streamCtx.Err() == nil {
		t.Fatalf("unexpected overflow state: stopped=%v err=%v streamCtxErr=%v", sink.stopped, sink.err, streamCtx.Err())
	}
}

func TestSendValidationInterceptorRejectsBeforeExecutionAndPreservesRefs(t *testing.T) {
	v := sendValidator{outputModes: parseOutputModes([]string{"text/plain"})}

	var refs []a2a.TaskID
	for i := range 30 {
		refs = append(refs, a2a.TaskID("dup"), a2a.TaskID(string(rune('a'+i))))
	}
	origLen := len(refs)
	validReq := &a2a.SendMessageRequest{
		Message: &a2a.Message{
			Role:           a2a.MessageRoleUser,
			Parts:          a2a.ContentParts{a2a.NewTextPart("hi")},
			ReferenceTasks: refs,
		},
	}

	tests := []struct {
		name    string
		req     *a2a.SendMessageRequest
		wantErr error
	}{
		{
			name: "unsupported output mode",
			req: &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")),
				Config:  &a2a.SendMessageConfig{AcceptedOutputModes: []string{"application/pdf"}},
			},
			wantErr: a2a.ErrUnsupportedContentType,
		},
		{
			name:    "empty text part",
			req:     &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(""))},
			wantErr: a2a.ErrInvalidParams,
		},
		{
			name: "empty ref only",
			req: &a2a.SendMessageRequest{Message: &a2a.Message{
				Role:           a2a.MessageRoleUser,
				Parts:          a2a.ContentParts{a2a.NewTextPart("")},
				ReferenceTasks: []a2a.TaskID{""},
			}},
			wantErr: a2a.ErrInvalidParams,
		},
		{
			name: "metadata only",
			req: &a2a.SendMessageRequest{Message: &a2a.Message{
				Role:     a2a.MessageRoleUser,
				Metadata: map[string]any{"k": "v"},
			}},
		},
		{
			name: "valid with refs",
			req:  validReq,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := v.Before(t.Context(), nil, &a2asrv.Request{Payload: tc.req})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Before err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	if len(validReq.Message.ReferenceTasks) != origLen {
		t.Fatalf("ReferenceTasks mutated: len = %d, want %d", len(validReq.Message.ReferenceTasks), origLen)
	}
}

func TestExecutorShutdownCancelsAndDrainsActiveRuns(t *testing.T) {
	exec := newAgentExecutor(nil, nil, []string{"text/plain"})
	ctx, cleanup, err := exec.startRun(t.Context(), "t1")
	if err != nil {
		t.Fatalf("startRun failed: %v", err)
	}
	go func() {
		<-ctx.Done()
		cleanup()
	}()
	shutdownCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	exec.shutdown(shutdownCtx)
	if !errors.Is(context.Cause(ctx), errServerShuttingDown) {
		t.Fatalf("context.Cause(ctx) = %v, want errServerShuttingDown", context.Cause(ctx))
	}
	if _, _, err := exec.startRun(t.Context(), "t2"); !errors.Is(err, errServerShuttingDown) {
		t.Fatalf("startRun after shutdown err = %v, want errServerShuttingDown", err)
	}
}

func TestBuildAgentCardsRejectsUnauthenticatedExtendedCard(t *testing.T) {
	cfg := setting.A2AServerSettings{
		Name:             "ag",
		Description:      "desc",
		ExtendedCardPath: "/tmp/extended.json",
	}
	if _, _, err := buildAgentCards(cfg, nil, nil, "http://127.0.0.1:8080", "", authConfig{}); err == nil {
		t.Fatal("expected error when extended card is configured without authentication")
	}
}

func TestNegotiateOutputModeEmptySupported(t *testing.T) {
	got, err := negotiateOutputMode(nil, nil)
	if err != nil || got != defaultOutputMimeType {
		t.Fatalf("negotiateOutputMode(nil, nil) = (%q, %v), want (%q, nil)", got, err, defaultOutputMimeType)
	}
}

func TestKeyedLockUnlockIdempotent(t *testing.T) {
	var locks keyedLock
	unlock1, err := locks.lock(t.Context(), "ctx")
	if err != nil {
		t.Fatalf("lock 1: %v", err)
	}
	unlock1()
	unlock1() // second call must be a no-op
	unlock2, err := locks.lock(t.Context(), "ctx")
	if err != nil {
		t.Fatalf("lock 2: %v", err)
	}
	unlock2()
}

func TestNewWithNilStoreDoesNotSetTypedNilSessionStore(t *testing.T) {
	rt := &app.Runtime{
		Settings: &setting.Settings{
			A2AServer: setting.A2AServerSettings{
				Addr:        "127.0.0.1:0",
				Name:        "test",
				Description: "desc",
				Version:     "1.0.0",
			},
		},
	}
	srv, err := New(rt, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(srv.Close)
	if srv.executor.sessions != nil {
		t.Fatalf("expected nil sessionStore interface when rt.Store is nil, got %T", srv.executor.sessions)
	}
}

func TestStartRunRejectsDuplicateActiveTaskID(t *testing.T) {
	exec := newAgentExecutor(nil, nil, []string{"text/plain"})
	_, cleanup, err := exec.startRun(t.Context(), "dup-task")
	if err != nil {
		t.Fatalf("first startRun failed: %v", err)
	}
	defer cleanup()
	if _, _, err := exec.startRun(t.Context(), "dup-task"); err == nil || errors.Is(err, errServerShuttingDown) {
		t.Fatalf("duplicate startRun err = %v, want non-shutdown error", err)
	}
}
