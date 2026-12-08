package a2aserver

import (
	"cmp"
	"context"
	"encoding/base64"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/internal/fileutil"
)

const (
	defaultListPageSize      = 50
	maxListPageSize          = 100
	defaultListHistoryLength = 100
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

	mu    sync.RWMutex
	tasks map[a2a.TaskID]*persistedTask
}

type persistedTask struct {
	Task        *a2a.Task             `json:"task"`
	Version     taskstore.TaskVersion `json:"version"`
	User        string                `json:"user"`
	LastUpdated time.Time             `json:"lastUpdated"`
}

var _ taskstore.Store = (*fileTaskStore)(nil)

func newFileTaskStore(dir string, requireAuth bool) (*fileTaskStore, error) {
	s := &fileTaskStore{
		dir:          dir,
		requireAuth:  requireAuth,
		timeProvider: func() time.Time { return time.Now().UTC() },
		tasks:        make(map[a2a.TaskID]*persistedTask),
	}
	if err := loadJSONDir(dir, func(rec persistedTask) {
		if rec.Task != nil && rec.Task.ID != "" {
			s.tasks[rec.Task.ID] = &rec
		}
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

func (s *fileTaskStore) persistTaskLocked(task *a2a.Task, version taskstore.TaskVersion, user string) (taskstore.TaskVersion, error) {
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
	if err := fileutil.WriteAtomic(jsonFilePath(s.dir, task.ID), data); err != nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("failed to persist task %s: %w", task.ID, err)
	}
	s.tasks[task.ID] = &stored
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

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tasks[task.ID]; exists {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	return s.persistTaskLocked(task, taskstore.TaskVersion(1), userName)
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

	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.tasks[req.Task.ID]
	if stored == nil || stored.User != userName {
		// Mask ownership mismatch as ErrTaskNotFound per A2A spec §3.3.2.
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && stored.Version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	return s.persistTaskLocked(req.Task, stored.Version+1, stored.User)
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

type pageCursor struct {
	updated time.Time
	id      a2a.TaskID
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
		return cmp.Or(b.LastUpdated.Compare(a.LastUpdated), cmp.Compare(b.Task.ID, a.Task.ID))
	})

	page := filtered
	if cursor != nil {
		idx, found := slices.BinarySearchFunc(filtered, *cursor, func(rec *persistedTask, c pageCursor) int {
			return cmp.Or(c.updated.Compare(rec.LastUpdated), cmp.Compare(c.id, rec.Task.ID))
		})
		if found {
			idx++
		}
		page = filtered[idx:]
	}

	var nextPageToken string
	if len(page) > pageSize {
		last := page[pageSize-1]
		raw := fmt.Appendf(nil, "%s_%s", last.LastUpdated.UTC().Format(time.RFC3339Nano), last.Task.ID)
		nextPageToken = base64.URLEncoding.EncodeToString(raw)
		page = page[:pageSize]
	}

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

func (s *fileTaskStore) filterTasks(userName string, req *a2a.ListTasksRequest) []*persistedTask {
	s.mu.RLock()
	defer s.mu.RUnlock()

	filtered := make([]*persistedTask, 0, len(s.tasks))
	for _, rec := range s.tasks {
		if rec.User != userName {
			continue
		}
		if req.ContextID != "" && rec.Task.ContextID != req.ContextID {
			continue
		}
		if req.Status != a2a.TaskStateUnspecified && rec.Task.Status.State != req.Status {
			continue
		}
		if req.StatusTimestampAfter != nil && cmp.Or(rec.Task.Status.Timestamp, &rec.LastUpdated).Before(*req.StatusTimestampAfter) {
			continue
		}
		filtered = append(filtered, rec)
	}
	return filtered
}

func projectTaskPage(page []*persistedTask, req *a2a.ListTasksRequest) ([]*a2a.Task, error) {
	historyLen := defaultListHistoryLength
	if req.HistoryLength != nil {
		historyLen = *req.HistoryLength
	}
	result := make([]*a2a.Task, 0, len(page))
	for _, rec := range page {
		// Shallow-copy and prune before deep-copying so omitted artifacts and
		// truncated history messages aren't serialized and discarded.
		projected := *rec.Task
		if historyLen <= 0 {
			projected.History = nil
		} else if len(projected.History) > historyLen {
			projected.History = projected.History[len(projected.History)-historyLen:]
		}
		if !req.IncludeArtifacts {
			projected.Artifacts = nil
		}

		taskCopy, err := deepCopyA2A(&projected)
		if err != nil {
			return nil, err
		}
		if historyLen <= 0 {
			taskCopy.History = []*a2a.Message{}
		}
		result = append(result, taskCopy)
	}
	return result, nil
}

func decodePageToken(token string) (*pageCursor, error) {
	decoded, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		return nil, a2a.ErrParseError
	}
	timePart, idPart, ok := strings.Cut(string(decoded), "_")
	if !ok || idPart == "" {
		return nil, a2a.ErrParseError
	}
	ts, err := time.Parse(time.RFC3339Nano, timePart)
	if err != nil {
		return nil, a2a.ErrParseError
	}
	return &pageCursor{updated: ts, id: a2a.TaskID(idPart)}, nil
}
