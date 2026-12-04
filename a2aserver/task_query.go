package a2aserver

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

const (
	defaultListPageSize      = 50
	maxListPageSize          = 100
	defaultListHistoryLength = 100
)

type pageCursor struct {
	updated time.Time
	id      a2a.TaskID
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
