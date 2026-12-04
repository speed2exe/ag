//go:build cgo

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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

func TestStoreContextSaveLoadChainAndAtomicFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sqlite3.db")
	s := openTestStore(t, dbPath)

	if err := s.SaveContext("ctx1", []models.Message{
		&models.Summary{Text: "prev summary"},
		&models.UserPrompt{Text: "hi"},
		&models.AgentReasoning{Reasoning: "thinking"},
		&models.ToolCalls{Items: []*models.ToolCall{{CallId: "1", Name: "bash", Args: "{}", Result: "ok"}}},
		&models.AgentResponse{Text: "hello"},
		&models.OutputErr{Err: "warn"},
		&models.SystemReminder{Text: "rem"},
	}); err != nil {
		t.Fatalf("SaveContext ctx1: %v", err)
	}
	if err := s.SaveContext("ctx2", []models.Message{
		&models.ContextId{Id: "ctx1"},
		&models.UserPrompt{Text: "follow-up"},
	}); err != nil {
		t.Fatalf("SaveContext ctx2: %v", err)
	}

	msgs, err := s.LoadContext("ctx2")
	if err != nil {
		t.Fatalf("LoadContext ctx2: %v", err)
	}
	if len(msgs) != 8 {
		t.Fatalf("len(msgs) = %d, want 8", len(msgs))
	}
	if got, ok := msgs[0].(*models.Summary); !ok || got.Text != "prev summary" {
		t.Fatalf("msgs[0] = %#v, want Summary(prev summary)", msgs[0])
	}
	if got, ok := msgs[7].(*models.UserPrompt); !ok || got.Text != "follow-up" {
		t.Fatalf("msgs[7] = %#v, want UserPrompt(follow-up)", msgs[7])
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

	// Missing context returns os.ErrNotExist.
	if _, err := s.LoadContext("does-not-exist"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadContext missing err = %v, want os.ErrNotExist", err)
	}

	// Nil message should fail without creating a partial context.
	if err := s.SaveContext("ctx-bad", []models.Message{
		&models.UserPrompt{Text: "ok"},
		nil,
	}); err == nil {
		t.Fatal("expected error saving nil message, got nil")
	}
	if _, err := s.LoadContext("ctx-bad"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ctx-bad not to exist after failed SaveContext, got err=%v", err)
	}

	// Cyclic reference should return an error.
	if err := s.SaveContext("cyc-a", []models.Message{&models.ContextId{Id: "cyc-b"}}); err != nil {
		t.Fatalf("SaveContext cyc-a: %v", err)
	}
	if err := s.SaveContext("cyc-b", []models.Message{&models.ContextId{Id: "cyc-a"}}); err != nil {
		t.Fatalf("SaveContext cyc-b: %v", err)
	}
	if _, err := s.LoadContext("cyc-a"); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic error, got %v", err)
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

	if _, err := s.LoadContext("old-ctx"); !errors.Is(err, os.ErrNotExist) {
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
	hist, err := s2.LoadHistory(10)
	if err != nil {
		t.Fatalf("LoadHistory after reopen: %v", err)
	}
	if !slices.Equal(hist, []string{"hello world"}) {
		t.Fatalf("hist after reopen = %v, want [hello world]", hist)
	}
}

func TestStoreRemoveOldContextsPreservesChainedAncestors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sqlite3.db")
	s := openTestStore(t, dbPath)

	if err := s.SaveContext("ctx-old-parent", []models.Message{
		&models.UserPrompt{Text: "parent msg"},
	}); err != nil {
		t.Fatalf("SaveContext parent: %v", err)
	}
	if err := s.SaveContext("ctx-old-orphan", []models.Message{
		&models.UserPrompt{Text: "orphan msg"},
	}); err != nil {
		t.Fatalf("SaveContext orphan: %v", err)
	}
	if err := s.SaveContext("ctx-new-child", []models.Message{
		&models.ContextId{Id: "ctx-old-parent"},
		&models.UserPrompt{Text: "child msg"},
	}); err != nil {
		t.Fatalf("SaveContext child: %v", err)
	}

	oldTime := time.Now().Add(-2 * time.Hour).UnixNano()
	if _, err := s.db.Exec(
		`UPDATE contexts SET created_at = ? WHERE id IN ('ctx-old-parent', 'ctx-old-orphan')`,
		oldTime,
	); err != nil {
		t.Fatalf("backdate contexts: %v", err)
	}

	removed, err := s.RemoveOldContexts(time.Hour)
	if err != nil {
		t.Fatalf("RemoveOldContexts: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only orphan)", removed)
	}

	msgs, err := s.LoadContext("ctx-new-child")
	if err != nil {
		t.Fatalf("LoadContext child: %v", err)
	}
	if len(msgs) != 2 || msgs[0].(*models.UserPrompt).Text != "parent msg" || msgs[1].(*models.UserPrompt).Text != "child msg" {
		t.Fatalf("LoadContext child = %#v, want parent+child messages", msgs)
	}
	if _, err := s.LoadContext("ctx-old-orphan"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadContext orphan = %v, want os.ErrNotExist", err)
	}
}

func TestLoadContextAllowsDAGDiamondAndHasContext(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.SaveContext("base", []models.Message{&models.UserPrompt{Text: "root"}}); err != nil {
		t.Fatalf("save base: %v", err)
	}
	if err := st.SaveContext("left", []models.Message{&models.ContextId{Id: "base"}, &models.UserPrompt{Text: "L"}}); err != nil {
		t.Fatalf("save left: %v", err)
	}
	if err := st.SaveContext("right", []models.Message{&models.ContextId{Id: "base"}, &models.UserPrompt{Text: "R"}}); err != nil {
		t.Fatalf("save right: %v", err)
	}
	if err := st.SaveContext("top", []models.Message{&models.ContextId{Id: "left"}, &models.ContextId{Id: "right"}}); err != nil {
		t.Fatalf("save top: %v", err)
	}

	msgs, err := st.LoadContext("top")
	if err != nil {
		t.Fatalf("LoadContext on DAG diamond failed: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("len(msgs) = %d, want 4", len(msgs))
	}
	if ok, err := st.HasContext("top"); err != nil || !ok {
		t.Fatalf("HasContext(top) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := st.HasContext("missing"); err != nil || ok {
		t.Fatalf("HasContext(missing) = %v, %v; want false, nil", ok, err)
	}
}

func TestLoadContextDiamondDAGMemoizationAndCaps(t *testing.T) {
	st := openTestStore(t, ":memory:")

	// 10-level binary diamond: 2^10 = 1024 expanded messages, memoized in O(levels) queries.
	if err := st.SaveContext("d0", []models.Message{&models.UserPrompt{Text: "leaf"}}); err != nil {
		t.Fatalf("save d0: %v", err)
	}
	for i := 1; i <= 10; i++ {
		prev := fmt.Sprintf("d%d", i-1)
		curr := fmt.Sprintf("d%d", i)
		if err := st.SaveContext(curr, []models.Message{
			&models.ContextId{Id: prev},
			&models.ContextId{Id: prev},
		}); err != nil {
			t.Fatalf("save %s: %v", curr, err)
		}
	}
	msgs, err := st.LoadContext("d10")
	if err != nil {
		t.Fatalf("LoadContext(d10): %v", err)
	}
	if len(msgs) != 1024 {
		t.Fatalf("len(msgs) = %d, want 1024", len(msgs))
	}

	// 25-level diamond with an empty base must load cleanly and fast via memoization (26 queries, not 2^25).
	if err := st.SaveContext("e0", nil); err != nil {
		t.Fatalf("save e0: %v", err)
	}
	for i := 1; i <= 25; i++ {
		prev := fmt.Sprintf("e%d", i-1)
		curr := fmt.Sprintf("e%d", i)
		if err := st.SaveContext(curr, []models.Message{
			&models.ContextId{Id: prev},
			&models.ContextId{Id: prev},
		}); err != nil {
			t.Fatalf("save %s: %v", curr, err)
		}
	}
	start := time.Now()
	emptyDiamond, err := st.LoadContext("e25")
	if err != nil {
		t.Fatalf("LoadContext(e25): %v", err)
	}
	if len(emptyDiamond) != 0 {
		t.Fatalf("len(emptyDiamond) = %d, want 0", len(emptyDiamond))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("25-level memoized diamond took too long: %v", elapsed)
	}

	// Extending d10..d25 produces 2^25 expanded messages; must fail fast on maxLoadedMessages cap.
	for i := 11; i <= 25; i++ {
		prev := fmt.Sprintf("d%d", i-1)
		curr := fmt.Sprintf("d%d", i)
		if err := st.SaveContext(curr, []models.Message{
			&models.ContextId{Id: prev},
			&models.ContextId{Id: prev},
		}); err != nil {
			t.Fatalf("save %s: %v", curr, err)
		}
	}
	start = time.Now()
	if _, err := st.LoadContext("d25"); err == nil || !strings.Contains(err.Error(), "maximum message limit") {
		t.Fatalf("LoadContext(d25) err = %v, want maximum message limit error", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("capped 25-level diamond took too long: %v", elapsed)
	}

	// Chain exceeding maxContextDepth must fail cleanly with depth limit error.
	if err := st.SaveContext("chain0", []models.Message{&models.UserPrompt{Text: "root"}}); err != nil {
		t.Fatalf("save chain0: %v", err)
	}
	for i := 1; i <= maxContextDepth+2; i++ {
		prev := fmt.Sprintf("chain%d", i-1)
		curr := fmt.Sprintf("chain%d", i)
		if err := st.SaveContext(curr, []models.Message{&models.ContextId{Id: prev}}); err != nil {
			t.Fatalf("save %s: %v", curr, err)
		}
	}
	if _, err := st.LoadContext(fmt.Sprintf("chain%d", maxContextDepth+2)); err == nil || !strings.Contains(err.Error(), "depth exceeds limit") {
		t.Fatalf("expected depth limit error, got %v", err)
	}
}

func TestStoreDatabaseAndSidecarPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	dbPath := filepath.Join(t.TempDir(), "sqlite3.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Write a context so SQLite actively creates -wal and -shm sidecar files.
	if err := s.SaveContext("ctx1", []models.Message{&models.UserPrompt{Text: "hello"}}); err != nil {
		_ = s.Close()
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
			_ = s.Close()
			t.Fatalf("chmod 0644 %s: %v", p, err)
		}
	}
	// Open a second handle while -wal/-shm exist so Open sees and tightens all three.
	s2, err := Open(dbPath)
	if err != nil {
		_ = s.Close()
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	defer func() { _ = s.Close() }()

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
