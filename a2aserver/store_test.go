package a2aserver

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
)

func TestFileTaskStoreCRUDAndPagination(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store, err := NewFileTaskStore(dir, &FileTaskStoreConfig{
		TimeProvider: func() time.Time {
			now = now.Add(time.Second)
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewFileTaskStore: %v", err)
	}

	ctx := context.Background()
	for _, id := range []a2a.TaskID{"t1", "t2", "t3"} {
		v, err := store.Create(ctx, &a2a.Task{
			ID:        id,
			ContextID: "ctx-a",
			Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
		})
		if err != nil || v != 1 {
			t.Fatalf("Create(%s): v=%v err=%v", id, v, err)
		}
	}

	// Optimistic concurrency conflict check
	_, err = store.Update(ctx, &taskstore.UpdateRequest{
		Task:        &a2a.Task{ID: "t1", ContextID: "ctx-a", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}},
		PrevVersion: 99,
	})
	if !errors.Is(err, taskstore.ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}

	// Reload from disk to verify persistence and pagination
	reloaded, err := NewFileTaskStore(dir, nil)
	if err != nil {
		t.Fatalf("reload FileTaskStore: %v", err)
	}
	page1, err := reloaded.List(ctx, &a2a.ListTasksRequest{PageSize: 2})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(page1.Tasks) != 2 || page1.TotalSize != 3 || page1.NextPageToken == "" {
		t.Fatalf("unexpected page 1: len=%d total=%d next=%q", len(page1.Tasks), page1.TotalSize, page1.NextPageToken)
	}
	page2, err := reloaded.List(ctx, &a2a.ListTasksRequest{PageSize: 2, PageToken: page1.NextPageToken})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if len(page2.Tasks) != 1 || page2.NextPageToken != "" {
		t.Fatalf("unexpected page 2: len=%d next=%q", len(page2.Tasks), page2.NextPageToken)
	}
}

func TestFilePushConfigStoreAndContextMapStore(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()

	pushStore, err := NewFilePushConfigStore(filepath.Join(base, "push"))
	if err != nil {
		t.Fatalf("NewFilePushConfigStore: %v", err)
	}
	saved, err := pushStore.Save(ctx, "task-1", &a2a.PushConfig{URL: "https://example.com/hook"})
	if err != nil {
		t.Fatalf("Save push config: %v", err)
	}
	got, err := pushStore.Get(ctx, "task-1", saved.ID)
	if err != nil || got.URL != "https://example.com/hook" {
		t.Fatalf("Get push config: got=%#v err=%v", got, err)
	}
	if err := pushStore.Delete(ctx, "task-1", saved.ID); err != nil {
		t.Fatalf("Delete push config: %v", err)
	}

	ctxPath := filepath.Join(base, "contexts.json")
	ctxMap, err := NewContextMapStore(ctxPath)
	if err != nil {
		t.Fatalf("NewContextMapStore: %v", err)
	}
	if err := ctxMap.Set("a2a-1", "ag-1"); err != nil {
		t.Fatalf("ContextMapStore.Set: %v", err)
	}
	reloaded, err := NewContextMapStore(ctxPath)
	if err != nil {
		t.Fatalf("reload ContextMapStore: %v", err)
	}
	if got := reloaded.Get("a2a-1"); got != "ag-1" {
		t.Fatalf("reloaded.Get = %q, want ag-1", got)
	}
}
