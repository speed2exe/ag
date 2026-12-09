//go:build cgo

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

func TestStoreContextSaveLoadAndAtomicFailure(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "sqlite3.db"))

	if err := s.SaveContext("ctx1", []models.Message{
		&models.Summary{Text: "prev summary"},
		&models.UserPrompt{Text: "hi"},
		&models.AgentReasoning{Reasoning: "thinking"},
		&models.ToolCalls{Items: []*models.ToolCall{{CallId: "1", Name: "bash", Args: "{}", Result: "ok"}}},
		&models.AgentResponse{Text: "hello"},
		&models.OutputErr{Err: "warn"},
	}); err != nil {
		t.Fatalf("SaveContext ctx1: %v", err)
	}

	msgs, err := s.LoadContext("ctx1")
	if err != nil {
		t.Fatalf("LoadContext ctx1: %v", err)
	}
	if len(msgs) != 6 {
		t.Fatalf("len(msgs) = %d, want 6", len(msgs))
	}
	if got, ok := msgs[0].(*models.Summary); !ok || got.Text != "prev summary" {
		t.Fatalf("msgs[0] = %#v, want Summary(prev summary)", msgs[0])
	}
	if got, ok := msgs[5].(*models.OutputErr); !ok || got.Err != "warn" {
		t.Fatalf("msgs[5] = %#v, want OutputErr(warn)", msgs[5])
	}

	// Empty context is valid and loads as empty slice.
	if err := s.SaveContext("ctx-empty", nil); err != nil {
		t.Fatalf("SaveContext ctx-empty: %v", err)
	}
	emptyMsgs, err := s.LoadContext("ctx-empty")
	if err != nil {
		t.Fatalf("LoadContext ctx-empty: %v", err)
	}
	if len(emptyMsgs) != 0 {
		t.Fatalf("len(emptyMsgs) = %d, want 0", len(emptyMsgs))
	}

	// Missing context returns ErrContextNotFound.
	if _, err := s.LoadContext("does-not-exist"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("LoadContext missing err = %v, want ErrContextNotFound", err)
	}

	// Nil message should fail without creating a partial context.
	if err := s.SaveContext("ctx-bad", []models.Message{
		&models.UserPrompt{Text: "ok"},
		nil,
	}); err == nil {
		t.Fatal("expected error saving nil message, got nil")
	}
	if _, err := s.LoadContext("ctx-bad"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("expected ctx-bad not to exist after failed SaveContext, got err=%v", err)
	}
}

func TestStoreSessionsSaveGetAndConcurrent(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "sqlite3.db"))

	got, err := s.GetSession("missing")
	if err != nil || got != "" {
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
		got, err := s.GetSession(fmt.Sprintf("key-%d", i))
		want := fmt.Sprintf("ctx-%d", i)
		if err != nil || got != want {
			t.Fatalf("GetSession(key-%d) = (%q, %v), want (%q, nil)", i, got, err, want)
		}
	}
}

func TestStoreRemoveOldContextsCascadesMessages(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "sqlite3.db"))

	if err := s.SaveContext("old-ctx", []models.Message{&models.UserPrompt{Text: "old"}}); err != nil {
		t.Fatalf("SaveContext old-ctx: %v", err)
	}
	if err := s.SaveContext("new-ctx", []models.Message{&models.UserPrompt{Text: "new"}}); err != nil {
		t.Fatalf("SaveContext new-ctx: %v", err)
	}

	oldTime := time.Now().Add(-2 * time.Hour).UnixNano()
	if _, err := s.db.Exec(`UPDATE contexts SET created_at = ? WHERE id = ?`, oldTime, "old-ctx"); err != nil {
		t.Fatalf("backdate old-ctx: %v", err)
	}

	// Non-positive TTL is a no-op.
	if removed, err := s.RemoveOldContexts(0); err != nil || removed != 0 {
		t.Fatalf("RemoveOldContexts(0) = (%d, %v), want (0, nil)", removed, err)
	}

	removed, err := s.RemoveOldContexts(time.Hour)
	if err != nil {
		t.Fatalf("RemoveOldContexts: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}

	if _, err := s.LoadContext("old-ctx"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("expected old-ctx deleted, got err=%v", err)
	}
	if _, err := s.LoadContext("new-ctx"); err != nil {
		t.Fatalf("expected new-ctx kept, got err=%v", err)
	}

	// Verify foreign key cascade removed orphan rows from context_messages.
	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM context_messages WHERE context_id = ?`, "old-ctx").Scan(&remaining); err != nil {
		t.Fatalf("count context_messages: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 orphan context_messages for old-ctx, got %d", remaining)
	}
}

func TestStoreHistoryAddLoadAndPrune(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "sqlite3.db"))

	for _, p := range []string{"first", "second", "third", "fourth"} {
		if err := s.AddHistory(p, 3); err != nil {
			t.Fatalf("AddHistory(%q): %v", p, err)
		}
	}

	got, err := s.LoadHistory(3)
	if err != nil {
		t.Fatalf("LoadHistory(3): %v", err)
	}
	want := []string{"second", "third", "fourth"}
	if !slices.Equal(got, want) {
		t.Fatalf("LoadHistory(3) = %v, want %v", got, want)
	}

	// LoadHistory with smaller limit returns latest N in chronological order.
	got2, err := s.LoadHistory(2)
	if err != nil {
		t.Fatalf("LoadHistory(2): %v", err)
	}
	if !slices.Equal(got2, []string{"third", "fourth"}) {
		t.Fatalf("LoadHistory(2) = %v, want [third fourth]", got2)
	}

	// Negative maxCount disables pruning and loads all entries.
	if err := s.AddHistory("fifth", -1); err != nil {
		t.Fatalf("AddHistory unlimited: %v", err)
	}
	gotAll, err := s.LoadHistory(-1)
	if err != nil {
		t.Fatalf("LoadHistory(-1): %v", err)
	}
	if !slices.Equal(gotAll, []string{"second", "third", "fourth", "fifth"}) {
		t.Fatalf("LoadHistory(-1) = %v, want [second third fourth fifth]", gotAll)
	}

	// maxCount == 0 clears history and LoadHistory(0) returns nil.
	if err := s.AddHistory("ignored", 0); err != nil {
		t.Fatalf("AddHistory(0): %v", err)
	}
	gotZero, err := s.LoadHistory(-1)
	if err != nil {
		t.Fatalf("LoadHistory(-1) after clear: %v", err)
	}
	if len(gotZero) != 0 {
		t.Fatalf("expected empty history after maxCount=0, got %v", gotZero)
	}
	if gotLoadZero, err := s.LoadHistory(0); err != nil || len(gotLoadZero) != 0 {
		t.Fatalf("LoadHistory(0) = (%v, %v), want (nil, nil)", gotLoadZero, err)
	}
}

func TestStorePersistsAcrossReopenAndSpecialPathChars(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dir with space #1", "sqlite3.db")

	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if err := s1.SaveContext("ctx1", []models.Message{&models.UserPrompt{Text: "persisted"}}); err != nil {
		t.Fatalf("SaveContext: %v", err)
	}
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
	msgs, err := s2.LoadContext("ctx1")
	if err != nil {
		t.Fatalf("LoadContext after reopen: %v", err)
	}
	if len(msgs) != 1 || msgs[0].(*models.UserPrompt).Text != "persisted" {
		t.Fatalf("msgs after reopen = %#v", msgs)
	}
	sessCtx, err := s2.GetSession("sess1")
	if err != nil || sessCtx != "ctx1" {
		t.Fatalf("GetSession after reopen = (%q, %v), want (\"ctx1\", nil)", sessCtx, err)
	}
	hist, err := s2.LoadHistory(10)
	if err != nil {
		t.Fatalf("LoadHistory after reopen: %v", err)
	}
	if !slices.Equal(hist, []string{"hello world"}) {
		t.Fatalf("hist after reopen = %v, want [hello world]", hist)
	}
}

func TestStoreDatabaseAndSidecarPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	dbPath := filepath.Join(t.TempDir(), "sqlite3.db")
	s := openTestStore(t, dbPath)
	// Write a context so SQLite actively creates -wal and -shm sidecar files.
	if err := s.SaveContext("ctx1", []models.Message{&models.UserPrompt{Text: "hello"}}); err != nil {
		t.Fatalf("SaveContext: %v", err)
	}

	checkPerm := func(label, path string, mustExist bool) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			if !mustExist && errors.Is(err, os.ErrNotExist) {
				return
			}
			t.Fatalf("%s stat %s: %v", label, path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm on %s = %04o, want 0600", label, path, perm)
		}
	}

	checkPerm("new db", dbPath, true)
	checkPerm("new wal", dbPath+"-wal", true)
	checkPerm("new shm", dbPath+"-shm", true)

	// Loosen permissions on existing DB and sidecars, then reopen and verify tightening.
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatalf("chmod 0644 %s: %v", p, err)
		}
	}
	// Open a second handle while -wal/-shm exist so Open sees and tightens all three.
	_ = openTestStore(t, dbPath)

	checkPerm("tightened db", dbPath, true)
	checkPerm("tightened wal", dbPath+"-wal", true)
	checkPerm("tightened shm", dbPath+"-shm", true)
}

func TestSaveAndLoadContextInvalidUTF8(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "test.db"))
	bad := "prefix\xff\xfe-suffix"
	if err := s.SaveContext("utf8-ctx", []models.Message{
		&models.UserPrompt{Text: bad},
	}); err != nil {
		t.Fatalf("SaveContext with invalid UTF-8 failed: %v", err)
	}
	msgs, err := s.LoadContext("utf8-ctx")
	if err != nil {
		t.Fatalf("LoadContext failed: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
}
