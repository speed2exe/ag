package a2aserver

import (
	"cmp"
	"context"
	"encoding/base64"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
)

const (
	defaultListPageSize      = 50
	maxListPageSize          = 100
	defaultListHistoryLength = 100
)

// FileTaskStore is a disk-backed implementation of taskstore.Store that persists
// tasks atomically as JSON files and survives server restarts.
//
// Concurrency invariant: stored *persistedTask values are immutable once
// inserted into tasks (Update always replaces the pointer wholesale), so Get
// and List may safely deep-copy stored.Task after releasing mu.RLock.
type FileTaskStore struct {
	dir           string
	requireAuth   bool
	authenticator taskstore.Authenticator
	timeProvider  func() time.Time

	mu    sync.RWMutex
	tasks map[a2a.TaskID]*persistedTask
}

type persistedTask struct {
	Task        *a2a.Task             `json:"task"`
	Version     taskstore.TaskVersion `json:"version"`
	User        string                `json:"user"`
	LastUpdated time.Time             `json:"lastUpdated"`
}

type pageCursor struct {
	updated time.Time
	id      a2a.TaskID
}

// FileTaskStoreConfig configures FileTaskStore.
type FileTaskStoreConfig struct {
	RequireAuth   bool                    // reject unauthenticated requests if true
	Authenticator taskstore.Authenticator // extracts caller identity from ctx
	TimeProvider  func() time.Time        // clock source for LastUpdated timestamps
}

var _ taskstore.Store = (*FileTaskStore)(nil)

// NewFileTaskStore loads any existing tasks from dir and returns a persistent store.
func NewFileTaskStore(dir string, cfg *FileTaskStoreConfig) (*FileTaskStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create task store directory %s: %w", dir, err)
	}
	s := &FileTaskStore{
		dir:           dir,
		authenticator: a2asrv.NewTaskStoreAuthenticator(),
		timeProvider:  func() time.Time { return time.Now().UTC() },
		tasks:         make(map[a2a.TaskID]*persistedTask),
	}
	if cfg != nil {
		s.requireAuth = cfg.RequireAuth
		if cfg.Authenticator != nil {
			s.authenticator = cfg.Authenticator
		}
		if cfg.TimeProvider != nil {
			s.timeProvider = cfg.TimeProvider
		}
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

func (s *FileTaskStore) taskFilePath(id a2a.TaskID) string {
	return jsonFilePath(s.dir, string(id))
}

func (s *FileTaskStore) resolveUser(ctx context.Context) (string, error) {
	userName, err := s.authenticator(ctx)
	if err != nil {
		if !s.requireAuth && errors.Is(err, a2a.ErrUnauthenticated) {
			return "", nil
		}
		return "", fmt.Errorf("taskstore auth failed: %w", err)
	}
	if s.requireAuth && userName == "" {
		return "", a2a.ErrUnauthenticated
	}
	return userName, nil
}

func (s *FileTaskStore) prepareTask(ctx context.Context, task *a2a.Task) (string, *a2a.Task, error) {
	if task == nil || task.ID == "" {
		return "", nil, fmt.Errorf("task ID is required: %w", a2a.ErrInvalidParams)
	}
	userName, err := s.resolveUser(ctx)
	if err != nil {
		return "", nil, err
	}
	taskCopy, err := deepCopyA2A(task)
	if err != nil {
		return "", nil, fmt.Errorf("task copy failed: %w", err)
	}
	return userName, taskCopy, nil
}

func (s *FileTaskStore) persistTaskLocked(taskCopy *a2a.Task, version taskstore.TaskVersion, user string) (taskstore.TaskVersion, error) {
	rec := &persistedTask{
		Task:        taskCopy,
		Version:     version,
		User:        user,
		LastUpdated: s.timeProvider(),
	}
	if err := writeStdJSONAtomic(s.taskFilePath(taskCopy.ID), rec); err != nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("failed to persist task %s: %w", taskCopy.ID, err)
	}
	s.tasks[taskCopy.ID] = rec
	return rec.Version, nil
}

// Create implements taskstore.Store.
func (s *FileTaskStore) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	userName, taskCopy, err := s.prepareTask(ctx, task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.tasks[taskCopy.ID]; exists {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	return s.persistTaskLocked(taskCopy, taskstore.TaskVersion(1), userName)
}

// Update implements taskstore.Store.
func (s *FileTaskStore) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	var task *a2a.Task
	if req != nil {
		task = req.Task
	}
	userName, taskCopy, err := s.prepareTask(ctx, task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stored := s.tasks[taskCopy.ID]
	if stored == nil || stored.User != userName {
		// Mask ownership mismatch as ErrTaskNotFound per A2A spec §3.3.2.
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && stored.Version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	return s.persistTaskLocked(taskCopy, stored.Version+1, stored.User)
}

// Get implements taskstore.Store.
func (s *FileTaskStore) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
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
func (s *FileTaskStore) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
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

func (s *FileTaskStore) filterTasks(userName string, req *a2a.ListTasksRequest) []*persistedTask {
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
		if req.StatusTimestampAfter != nil {
			ts := rec.Task.Status.Timestamp
			if ts == nil {
				ts = &rec.LastUpdated
			}
			if ts.Before(*req.StatusTimestampAfter) {
				continue
			}
		}
		filtered = append(filtered, rec)
	}
	return filtered
}

func paginateTasks(sorted []*persistedTask, cursor *pageCursor, pageSize int) ([]*persistedTask, string) {
	page := sorted
	if cursor != nil {
		idx, found := slices.BinarySearchFunc(sorted, *cursor, func(rec *persistedTask, c pageCursor) int {
			return compareTaskDesc(rec.LastUpdated, rec.Task.ID, c.updated, c.id)
		})
		if found {
			idx++
		}
		page = sorted[idx:]
	}

	var nextPageToken string
	if len(page) > pageSize {
		last := page[pageSize-1]
		nextPageToken = encodePageToken(last.LastUpdated, last.Task.ID)
		page = page[:pageSize]
	}
	return page, nextPageToken
}

func projectTaskPage(page []*persistedTask, req *a2a.ListTasksRequest) ([]*a2a.Task, error) {
	historyLen := defaultListHistoryLength
	if req.HistoryLength != nil {
		historyLen = *req.HistoryLength
	}
	result := make([]*a2a.Task, 0, len(page))
	for _, rec := range page {
		taskCopy, err := deepCopyA2A(rec.Task)
		if err != nil {
			return nil, err
		}
		if historyLen <= 0 {
			taskCopy.History = []*a2a.Message{}
		} else if len(taskCopy.History) > historyLen {
			taskCopy.History = taskCopy.History[len(taskCopy.History)-historyLen:]
		}
		if !req.IncludeArtifacts {
			taskCopy.Artifacts = nil
		}
		result = append(result, taskCopy)
	}
	return result, nil
}

func encodePageToken(updated time.Time, taskID a2a.TaskID) string {
	raw := fmt.Appendf(nil, "%s_%s", updated.UTC().Format(time.RFC3339Nano), taskID)
	return base64.URLEncoding.EncodeToString(raw)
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

func compareTaskDesc(aTime time.Time, aID a2a.TaskID, bTime time.Time, bID a2a.TaskID) int {
	return cmp.Or(bTime.Compare(aTime), cmp.Compare(bID, aID))
}
