package a2aserver

import (
	"cmp"
	"context"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/internal/fileutil"
)

// fileTaskStore is a disk-backed implementation of taskstore.Store that persists
// tasks atomically as JSON files and survives server restarts.
//
// Concurrency invariant: stored *persistedTask values are immutable once
// inserted into tasks (Update always replaces the pointer wholesale), so Get
// and List may safely deep-copy stored.Task after releasing mu.RLock.
type fileTaskStore struct {
	dir          string
	requireAuth  bool
	timeProvider func() time.Time

	mu        sync.RWMutex
	tasks     map[a2a.TaskID]*persistedTask
	taskLocks keyedLock[a2a.TaskID]
}

type persistedTask struct {
	Task        *a2a.Task             `json:"task"`
	Version     taskstore.TaskVersion `json:"version"`
	User        string                `json:"user"`
	LastUpdated time.Time             `json:"lastUpdated"`
}

var _ taskstore.Store = (*fileTaskStore)(nil)

func newFileTaskStore(dir string, requireAuth bool) (*fileTaskStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create task store directory %s: %w", dir, err)
	}
	s := &fileTaskStore{
		dir:          dir,
		requireAuth:  requireAuth,
		timeProvider: func() time.Time { return time.Now().UTC() },
		tasks:        make(map[a2a.TaskID]*persistedTask),
	}

	if err := forEachJSONFile(dir, func(name string, data []byte) error {
		var rec persistedTask
		if err := stdjson.Unmarshal(data, &rec); err != nil {
			return fmt.Errorf("failed to unmarshal task file %s: %w", name, err)
		}
		if rec.Task != nil && rec.Task.ID != "" {
			s.tasks[rec.Task.ID] = &rec
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to load task store %s: %w", dir, err)
	}
	return s, nil
}

func (s *fileTaskStore) resolveUser(ctx context.Context) (string, error) {
	if user := authenticatedUser(ctx); user != "" {
		return user, nil
	}
	if s.requireAuth {
		return "", a2a.ErrUnauthenticated
	}
	return "", nil
}

func (s *fileTaskStore) persistTask(task *a2a.Task, version taskstore.TaskVersion, user string) (taskstore.TaskVersion, error) {
	rec := persistedTask{
		Task:        task,
		Version:     version,
		User:        user,
		LastUpdated: s.timeProvider(),
	}
	data, err := stdjson.Marshal(&rec)
	if err != nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("failed to marshal task %s: %w", task.ID, err)
	}
	// Unmarshal back into an independent in-memory copy so caller mutations
	// cannot alias stored state while marshaling only once.
	var stored persistedTask
	if err := stdjson.Unmarshal(data, &stored); err != nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("task copy failed: %w", err)
	}
	// Perform disk I/O + fsync outside s.mu while serialized per task ID by
	// taskLocks so concurrent reads/writes to other tasks are not blocked.
	if err := fileutil.WriteAtomic(jsonFilePath(s.dir, task.ID), data); err != nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("failed to persist task %s: %w", task.ID, err)
	}
	s.mu.Lock()
	s.tasks[task.ID] = &stored
	s.mu.Unlock()
	return stored.Version, nil
}

// Create implements taskstore.Store.
func (s *fileTaskStore) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	if task == nil || task.ID == "" {
		return taskstore.TaskVersionMissing, fmt.Errorf("task ID is required: %w", a2a.ErrInvalidParams)
	}
	userName, err := s.resolveUser(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}

	unlock := s.taskLocks.lockUninterruptible(task.ID)
	defer unlock()

	s.mu.RLock()
	_, exists := s.tasks[task.ID]
	s.mu.RUnlock()
	if exists {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	return s.persistTask(task, taskstore.TaskVersion(1), userName)
}

// Update implements taskstore.Store.
func (s *fileTaskStore) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	if req == nil || req.Task == nil || req.Task.ID == "" {
		return taskstore.TaskVersionMissing, fmt.Errorf("task ID is required: %w", a2a.ErrInvalidParams)
	}
	userName, err := s.resolveUser(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}

	unlock := s.taskLocks.lockUninterruptible(req.Task.ID)
	defer unlock()

	s.mu.RLock()
	stored := s.tasks[req.Task.ID]
	s.mu.RUnlock()
	if stored == nil || stored.User != userName {
		// Mask ownership mismatch as ErrTaskNotFound per A2A spec §3.3.2.
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && stored.Version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	return s.persistTask(req.Task, stored.Version+1, stored.User)
}

// Get implements taskstore.Store.
func (s *fileTaskStore) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	userName, err := s.resolveUser(ctx)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	stored, ok := s.tasks[taskID]
	s.mu.RUnlock()

	if !ok || stored.User != userName {
		return nil, a2a.ErrTaskNotFound
	}

	taskCopy, err := deepCopyA2A(stored.Task)
	if err != nil {
		return nil, fmt.Errorf("task copy failed: %w", err)
	}
	return &taskstore.StoredTask{
		Task:    taskCopy,
		Version: stored.Version,
		User:    stored.User,
	}, nil
}

// List implements taskstore.Store.
func (s *fileTaskStore) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	if req == nil {
		req = &a2a.ListTasksRequest{}
	}
	userName, err := s.resolveUser(ctx)
	if err != nil {
		return nil, err
	}

	pageSize := cmp.Or(req.PageSize, defaultListPageSize)
	if pageSize < 1 || pageSize > maxListPageSize {
		return nil, fmt.Errorf("page size must be between 1 and %d inclusive, got %d: %w", maxListPageSize, pageSize, a2a.ErrInvalidRequest)
	}
	var cursor *pageCursor
	if req.PageToken != "" {
		cursor, err = decodePageToken(req.PageToken)
		if err != nil {
			return nil, err
		}
	}

	filtered := s.filterTasks(userName, req)
	totalSize := len(filtered)
	slices.SortFunc(filtered, func(a, b *persistedTask) int {
		return compareTaskDesc(a.LastUpdated, a.Task.ID, b.LastUpdated, b.Task.ID)
	})

	page, nextPageToken := paginateTasks(filtered, cursor, pageSize)

	result, err := projectTaskPage(page, req)
	if err != nil {
		return nil, err
	}

	return &a2a.ListTasksResponse{
		Tasks:         result,
		TotalSize:     totalSize,
		PageSize:      pageSize,
		NextPageToken: nextPageToken,
	}, nil
}
