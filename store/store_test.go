//go:build cgo

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/speed2exe/ag/models"
)

func openTestStore(t *testing.T, dbPath string) *Store {
	t.Helper()
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func openTempStore(t *testing.T) *Store {
	t.Helper()
	return openTestStore(t, filepath.Join(t.TempDir(), "sqlite3.db"))
}

func mustSaveContext(t *testing.T, s *Store, id string, msgs ...models.Message) {
	t.Helper()
	if err := s.SaveContext(id, msgs); err != nil {
		t.Fatalf("SaveContext(%q): %v", id, err)
	}
}

func mustLoadContext(t *testing.T, s *Store, id string) []models.Message {
	t.Helper()
	msgs, err := s.LoadContext(id)
	if err != nil {
		t.Fatalf("LoadContext(%q): %v", id, err)
	}
	return msgs
}

func TestStoreUserPromptTime(t *testing.T) {
	s := openTempStore(t)
	at := time.Date(2025, 1, 2, 10, 0, 0, 0, time.FixedZone("", 8*60*60))
	mustSaveContext(t, s, "ctx", &models.UserPrompt{Text: "hi", Time: at}, &models.UserPrompt{Text: "untimed"})

	msgs := mustLoadContext(t, s, "ctx")
	// The offset must survive too, or the replayed prompt text would change.
	if got := msgs[0].(*models.UserPrompt).Time.Format(time.RFC3339); got != "2025-01-02T10:00:00+08:00" {
		t.Errorf("time = %s, want 2025-01-02T10:00:00+08:00", got)
	}
	if got := msgs[1].(*models.UserPrompt).Time; !got.IsZero() {
		t.Errorf("untimed prompt loaded with time %v", got)
	}
}

func TestStoreContextSaveLoadAndAtomicFailure(t *testing.T) {
	s := openTempStore(t)

	mustSaveContext(t, s, "ctx1",
		&models.Summary{Text: "prev summary"},
		&models.UserPrompt{Text: "hi"},
		&models.ToolCalls{Items: []*models.ToolCall{{CallId: "1", Name: "bash", Args: "{}", Result: "ok"}}},
		&models.AgentResponse{Text: "hello"},
		&models.OutputErr{Err: "warn"},
	)

	msgs := mustLoadContext(t, s, "ctx1")
	if len(msgs) != 5 {
		t.Fatalf("len(msgs) = %d, want 5", len(msgs))
	}
	if got, ok := msgs[0].(*models.Summary); !ok || got.Text != "prev summary" {
		t.Fatalf("msgs[0] = %#v, want Summary(prev summary)", msgs[0])
	}
	if got, ok := msgs[4].(*models.OutputErr); !ok || got.Err != "warn" {
		t.Fatalf("msgs[4] = %#v, want OutputErr(warn)", msgs[4])
	}
	// Legacy agent_reasoning rows in existing databases are skipped on load.
	if _, err := s.db.Exec(`INSERT INTO context_messages (context_id, seq, kind, payload) VALUES ('ctx1', 99, 'agent_reasoning', '{"Reasoning":"old"}')`); err != nil {
		t.Fatalf("insert legacy agent_reasoning: %v", err)
	}
	if len(mustLoadContext(t, s, "ctx1")) != 5 {
		t.Fatalf("legacy agent_reasoning row was not skipped")
	}

	// Empty context is valid and loads as empty slice.
	mustSaveContext(t, s, "ctx-empty")
	if emptyMsgs := mustLoadContext(t, s, "ctx-empty"); len(emptyMsgs) != 0 {
		t.Fatalf("len(emptyMsgs) = %d, want 0", len(emptyMsgs))
	}

	// Missing context returns ErrContextNotFound.
	if _, err := s.LoadContext("does-not-exist"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("LoadContext missing err = %v, want ErrContextNotFound", err)
	}

	// Untyped and typed nil messages should fail without creating a partial context.
	for _, bad := range []models.Message{nil, (*models.UserPrompt)(nil)} {
		if err := s.SaveContext("ctx-bad", []models.Message{&models.UserPrompt{Text: "ok"}, bad}); err == nil {
			t.Fatalf("expected error saving %T nil message, got nil", bad)
		}
	}
	if _, err := s.LoadContext("ctx-bad"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("expected ctx-bad not to exist after failed SaveContext, got err=%v", err)
	}
}

func TestStoreSessionsSaveGetAndConcurrent(t *testing.T) {
	s := openTempStore(t)

	if got, err := s.GetSession("missing"); err != nil || got != "" {
		t.Fatalf("GetSession(missing) = (%q, %v), want (\"\", nil)", got, err)
	}
	if err := s.SaveSession("work", "ctx-1"); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if err := s.SaveSession("work", "ctx-2"); err != nil {
		t.Fatalf("SaveSession overwrite: %v", err)
	}
	if got, err := s.GetSession("work"); err != nil || got != "ctx-2" {
		t.Fatalf("GetSession(work) = (%q, %v), want (\"ctx-2\", nil)", got, err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			errs[i] = s.SaveSession(fmt.Sprintf("key-%d", i), fmt.Sprintf("ctx-%d", i))
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d SaveSession error: %v", i, err)
		}
		want := fmt.Sprintf("ctx-%d", i)
		if got, err := s.GetSession(fmt.Sprintf("key-%d", i)); err != nil || got != want {
			t.Fatalf("GetSession(key-%d) = (%q, %v), want (%q, nil)", i, got, err, want)
		}
	}
}

func TestStoreRemoveOldContextsCascadesMessages(t *testing.T) {
	s := openTempStore(t)

	mustSaveContext(t, s, "old-ctx", &models.UserPrompt{Text: "old"})
	mustSaveContext(t, s, "new-ctx", &models.UserPrompt{Text: "new"})

	oldTime := time.Now().Add(-2 * time.Hour).UnixNano()
	if _, err := s.db.Exec(`UPDATE contexts SET created_at = ? WHERE id = ?`, oldTime, "old-ctx"); err != nil {
		t.Fatalf("backdate old-ctx: %v", err)
	}

	// Non-positive TTL is a no-op.
	if removed, err := s.RemoveOldContexts(0); err != nil || removed != 0 {
		t.Fatalf("RemoveOldContexts(0) = (%d, %v), want (0, nil)", removed, err)
	}
	if removed, err := s.RemoveOldContexts(time.Hour); err != nil || removed != 1 {
		t.Fatalf("RemoveOldContexts(1h) = (%d, %v), want (1, nil)", removed, err)
	}

	if _, err := s.LoadContext("old-ctx"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("expected old-ctx deleted, got err=%v", err)
	}
	mustLoadContext(t, s, "new-ctx")

	// Verify foreign key cascade removed old-ctx's items, and its message with them.
	if got := countRows(t, s, `context_items WHERE context_id = 'old-ctx'`); got != 0 {
		t.Fatalf("expected 0 orphan context_items for old-ctx, got %d", got)
	}
	if got := countRows(t, s, "messages"); got != 1 {
		t.Fatalf("messages = %d, want only the one of new-ctx", got)
	}
}

func countRows(t *testing.T, s *Store, from string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + from).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", from, err)
	}
	return n
}

func TestStoreSharesMessagesBetweenContexts(t *testing.T) {
	s := openTempStore(t)
	hi, yes := &models.UserPrompt{Text: "hi"}, &models.AgentResponse{Text: "yes"}
	first := []models.Message{hi, yes}
	// A message may repeat within a context, and the same payload may occur
	// with a different kind.
	second := []models.Message{hi, yes, &models.UserPrompt{Text: "yes"}, yes}
	mustSaveContext(t, s, "first", first...)
	mustSaveContext(t, s, "second", second...)

	if got := countRows(t, s, "messages"); got != 3 {
		t.Errorf("messages = %d, want 3", got)
	}
	if got := countRows(t, s, "context_messages"); got != 0 {
		t.Errorf("context_messages = %d, want 0", got)
	}

	// Expiring one context keeps the messages the other still uses.
	if _, err := s.db.Exec(`UPDATE contexts SET created_at = 0 WHERE id = 'first'`); err != nil {
		t.Fatalf("backdate first: %v", err)
	}
	if removed, err := s.RemoveOldContexts(time.Hour); err != nil || removed != 1 {
		t.Fatalf("RemoveOldContexts = (%d, %v), want (1, nil)", removed, err)
	}
	if got := mustLoadContext(t, s, "second"); !reflect.DeepEqual(got, second) {
		t.Errorf("second = %v, want %v", got, second)
	}

	// Contexts deleted by an older version leave messages for the next cleanup.
	if _, err := s.db.Exec(`DELETE FROM contexts`); err != nil {
		t.Fatalf("delete contexts: %v", err)
	}
	if removed, err := s.RemoveOldContexts(time.Hour); err != nil || removed != 0 {
		t.Fatalf("RemoveOldContexts = (%d, %v), want (0, nil)", removed, err)
	}
	if got := countRows(t, s, "messages"); got != 0 {
		t.Errorf("messages = %d, want 0", got)
	}
}

func TestStoreLoadsContextsOfOlderVersions(t *testing.T) {
	s := openTempStore(t)
	if _, err := s.db.Exec(`
		INSERT INTO contexts (id, created_at) VALUES ('legacy', 0);
		INSERT INTO context_messages (context_id, seq, kind, payload) VALUES
			('legacy', 1, 'agent_response', '{"Text":"hello"}'),
			('legacy', 0, 'user', '{"Text":"hi"}')`); err != nil {
		t.Fatalf("insert legacy context: %v", err)
	}
	want := []models.Message{&models.UserPrompt{Text: "hi"}, &models.AgentResponse{Text: "hello"}}
	if got := mustLoadContext(t, s, "legacy"); !reflect.DeepEqual(got, want) {
		t.Errorf("legacy = %v, want %v", got, want)
	}

	if removed, err := s.RemoveOldContexts(time.Hour); err != nil || removed != 1 {
		t.Fatalf("RemoveOldContexts = (%d, %v), want (1, nil)", removed, err)
	}
	if got := countRows(t, s, "context_messages"); got != 0 {
		t.Errorf("context_messages = %d, want 0", got)
	}
}

func TestStoreHistoryAddLoadAndPrune(t *testing.T) {
	s := openTempStore(t)

	assertHistory := func(limit int, want ...string) {
		t.Helper()
		got, err := s.LoadHistory(limit)
		if err != nil {
			t.Fatalf("LoadHistory(%d): %v", limit, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("LoadHistory(%d) = %v, want %v", limit, got, want)
		}
	}

	for _, p := range []string{"first", "second", "third", "fourth"} {
		if err := s.AddHistory(p, 3); err != nil {
			t.Fatalf("AddHistory(%q): %v", p, err)
		}
	}
	assertHistory(3, "second", "third", "fourth")
	// LoadHistory with smaller limit returns latest N in chronological order.
	assertHistory(2, "third", "fourth")

	// Negative maxCount disables pruning and loads all entries.
	if err := s.AddHistory("fifth", -1); err != nil {
		t.Fatalf("AddHistory unlimited: %v", err)
	}
	assertHistory(-1, "second", "third", "fourth", "fifth")

	// maxCount == 0 clears history and LoadHistory(0) returns nil.
	if err := s.AddHistory("ignored", 0); err != nil {
		t.Fatalf("AddHistory(0): %v", err)
	}
	assertHistory(-1)
	assertHistory(0)
}

func TestStorePersistsAcrossReopenAndSpecialPathChars(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dir with space #1", "sqlite3.db")

	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	mustSaveContext(t, s1, "ctx1", &models.UserPrompt{Text: "persisted"})
	if err := s1.SaveSession("sess1", "ctx1"); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if err := s1.AddHistory("hello world", 10); err != nil {
		t.Fatalf("AddHistory: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}

	s2 := openTestStore(t, dbPath)
	msgs := mustLoadContext(t, s2, "ctx1")
	if len(msgs) != 1 || msgs[0].(*models.UserPrompt).Text != "persisted" {
		t.Fatalf("msgs after reopen = %#v", msgs)
	}
	if sessCtx, err := s2.GetSession("sess1"); err != nil || sessCtx != "ctx1" {
		t.Fatalf("GetSession after reopen = (%q, %v), want (\"ctx1\", nil)", sessCtx, err)
	}
	if hist, err := s2.LoadHistory(10); err != nil || !slices.Equal(hist, []string{"hello world"}) {
		t.Fatalf("LoadHistory after reopen = (%v, %v), want ([hello world], nil)", hist, err)
	}
}

func TestStoreDatabaseAndSidecarPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	dbPath := filepath.Join(t.TempDir(), "sqlite3.db")
	s := openTestStore(t, dbPath)
	// Write a context so SQLite actively creates -wal and -shm sidecar files.
	mustSaveContext(t, s, "ctx1", &models.UserPrompt{Text: "hello"})

	files := []string{dbPath, dbPath + "-wal", dbPath + "-shm"}
	assertPerm0600 := func(label string) {
		t.Helper()
		for _, p := range files {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("%s stat %s: %v", label, p, err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s perm on %s = %04o, want 0600", label, p, perm)
			}
		}
	}

	assertPerm0600("new")

	// Loosen permissions on existing DB and sidecars, then reopen and verify tightening.
	for _, p := range files {
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatalf("chmod 0644 %s: %v", p, err)
		}
	}
	// Open a second handle while -wal/-shm exist so Open sees and tightens all three.
	_ = openTestStore(t, dbPath)
	assertPerm0600("tightened")
}

func TestSaveAndLoadContextInvalidUTF8(t *testing.T) {
	s := openTempStore(t)
	mustSaveContext(t, s, "utf8-ctx", &models.UserPrompt{Text: "prefix\xff\xfe-suffix"})
	if msgs := mustLoadContext(t, s, "utf8-ctx"); len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
}

func TestRemoveOldContextsPrunesOrphanedSessions(t *testing.T) {
	s := openTempStore(t)
	mustSaveContext(t, s, "old-ctx", &models.UserPrompt{Text: "old"})
	mustSaveContext(t, s, "new-ctx", &models.UserPrompt{Text: "new"})
	if err := s.SaveSession("sess-old", "old-ctx"); err != nil {
		t.Fatalf("SaveSession old: %v", err)
	}
	if err := s.SaveSession("sess-new", "new-ctx"); err != nil {
		t.Fatalf("SaveSession new: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE contexts SET created_at = ? WHERE id = ?`, time.Now().Add(-48*time.Hour).Unix(), "old-ctx"); err != nil {
		t.Fatalf("backdate context: %v", err)
	}
	removed, err := s.RemoveOldContexts(24 * time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("RemoveOldContexts = (%d, %v), want (1, nil)", removed, err)
	}
	if got, err := s.GetSession("sess-old"); err != nil || got != "" {
		t.Fatalf("GetSession(sess-old) = (%q, %v), want empty", got, err)
	}
	if got, err := s.GetSession("sess-new"); err != nil || got != "new-ctx" {
		t.Fatalf("GetSession(sess-new) = (%q, %v), want new-ctx", got, err)
	}
}

func TestContextSummariesCacheAndCascadeDelete(t *testing.T) {
	s := openTempStore(t)

	if _, err := s.LoadContextSummary(""); err == nil {
		t.Fatal(`LoadContextSummary("") succeeded, want error`)
	}
	if err := s.SaveContextSummary("", "sum"); err == nil {
		t.Fatal(`SaveContextSummary("") succeeded, want error`)
	}
	if got, err := s.LoadContextSummary("missing"); err != nil || got != "" {
		t.Fatalf("LoadContextSummary(missing) = (%q, %v), want (\"\", nil)", got, err)
	}
	if err := s.SaveContextSummary("missing", "sum"); err == nil {
		t.Fatal("SaveContextSummary for missing context succeeded, want foreign key error")
	}

	mustSaveContext(t, s, "ctx-1", &models.UserPrompt{Text: "hi"})
	if err := s.SaveContextSummary("ctx-1", "   "); err == nil {
		t.Fatal("SaveContextSummary with whitespace succeeded, want error")
	}
	if err := s.SaveContextSummary("ctx-1", "first summary"); err != nil {
		t.Fatalf("SaveContextSummary first: %v", err)
	}
	// Second save must not overwrite the existing cached summary.
	if err := s.SaveContextSummary("ctx-1", "second summary"); err != nil {
		t.Fatalf("SaveContextSummary second: %v", err)
	}
	if got, err := s.LoadContextSummary("ctx-1"); err != nil || got != "first summary" {
		t.Fatalf("LoadContextSummary(ctx-1) = (%q, %v), want (\"first summary\", nil)", got, err)
	}

	if _, err := s.db.Exec(`UPDATE contexts SET created_at = ? WHERE id = ?`, time.Now().Add(-48*time.Hour).UnixNano(), "ctx-1"); err != nil {
		t.Fatalf("backdate context: %v", err)
	}
	if removed, err := s.RemoveOldContexts(24 * time.Hour); err != nil || removed != 1 {
		t.Fatalf("RemoveOldContexts = (%d, %v), want (1, nil)", removed, err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM context_summaries WHERE context_id = ?`, "ctx-1").Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining summaries = (%d, %v), want (0, nil)", count, err)
	}
}
