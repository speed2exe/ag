package a2aserver

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/speed2exe/ag/internal/fileutil"
)

// contextMapStore persists the mapping between A2A contextIds and ag
// store.Store context IDs atomically on disk.
type contextMapStore struct {
	path string

	mu      sync.RWMutex
	mapping map[string]string
}

func newContextMapStore(path string) (*contextMapStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create context map directory: %w", err)
	}
	s := &contextMapStore{
		path:    path,
		mapping: make(map[string]string),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("failed to read context map %s: %w", path, err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &s.mapping); err != nil {
			return nil, fmt.Errorf("failed to unmarshal context map %s: %w", path, err)
		}
		if s.mapping == nil {
			s.mapping = make(map[string]string)
		}
	}
	return s, nil
}

func (s *contextMapStore) get(contextID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mapping[contextID]
}

// set updates and atomically persists the latest ag store.Store context ID for an A2A
// contextId. In-memory state is only updated once disk persistence succeeds.
func (s *contextMapStore) set(contextID, agCtxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := maps.Clone(s.mapping)
	next[contextID] = agCtxID
	data, err := json.Marshal(next, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("failed to marshal context map: %w", err)
	}
	if err := fileutil.WriteAtomic(s.path, data); err != nil {
		return err
	}
	s.mapping = next
	return nil
}
