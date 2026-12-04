package a2aserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/speed2exe/ag/tool/skill"
)

func TestContextMapStoreNullFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contexts.json")
	if err := os.WriteFile(path, []byte("null"), 0o644); err != nil {
		t.Fatalf("write null file: %v", err)
	}
	store, err := newContextMapStore(path)
	if err != nil {
		t.Fatalf("newContextMapStore: %v", err)
	}
	if err := store.set("ctx1", "ag1"); err != nil {
		t.Fatalf("set after null file: %v", err)
	}
	if got := store.get("ctx1"); got != "ag1" {
		t.Fatalf("get = %q, want ag1", got)
	}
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

func TestFileTaskStoreRequireAuthAndPagination(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store, err := newFileTaskStore(t.TempDir(), &fileTaskStoreConfig{
		requireAuth: true,
		authenticator: func(ctx context.Context) (string, error) {
			u, _ := ctx.Value(struct{}{}).(string)
			return u, nil
		},
		timeProvider: func() time.Time {
			now = now.Add(time.Second)
			return now
		},
	})
	if err != nil {
		t.Fatalf("newFileTaskStore: %v", err)
	}

	unauthCtx := t.Context()
	if _, err := store.Create(unauthCtx, &a2a.Task{ID: "t1", ContextID: "c1"}); !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("Create unauth = %v, want ErrUnauthenticated", err)
	}
	if _, err := store.Get(unauthCtx, "missing"); !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("Get unauth = %v, want ErrUnauthenticated", err)
	}

	authCtx := context.WithValue(t.Context(), struct{}{}, "alice")
	for _, id := range []a2a.TaskID{"t1", "t2", "t3"} {
		if _, err := store.Create(authCtx, &a2a.Task{ID: id, ContextID: "c1"}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}

	resp1, err := store.List(authCtx, &a2a.ListTasksRequest{PageSize: 2})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(resp1.Tasks) != 2 || resp1.Tasks[0].ID != "t3" || resp1.Tasks[1].ID != "t2" || resp1.NextPageToken == "" {
		t.Fatalf("unexpected page 1: %+v", resp1)
	}

	resp2, err := store.List(authCtx, &a2a.ListTasksRequest{PageSize: 2, PageToken: resp1.NextPageToken})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if len(resp2.Tasks) != 1 || resp2.Tasks[0].ID != "t1" || resp2.NextPageToken != "" {
		t.Fatalf("unexpected page 2: %+v", resp2)
	}
}

func TestSkillsFromLoadedDeduplicatesIDs(t *testing.T) {
	loaded := &skill.Skills{
		SkillByFilePath: map[string]*skill.Skill{
			"/a/SKILL.md": {FilePath: "/a/SKILL.md", Frontmatter: map[string]any{"name": "foo"}},
			"/b/SKILL.md": {FilePath: "/b/SKILL.md", Frontmatter: map[string]any{"name": "foo"}},
			"/c/SKILL.md": {FilePath: "/c/SKILL.md", Frontmatter: map[string]any{"name": "foo-2"}},
		},
	}
	got := skillsFromLoaded(loaded)
	seen := make(map[string]bool)
	for _, s := range got {
		if seen[s.ID] {
			t.Fatalf("duplicate skill ID %q in %+v", s.ID, got)
		}
		seen[s.ID] = true
	}
}
