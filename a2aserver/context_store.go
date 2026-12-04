package a2aserver

import (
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
	mapping, err := fileutil.LoadStringMap(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load context map %s: %w", path, err)
	}
	return &contextMapStore{
		path:    path,
		mapping: mapping,
	}, nil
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
	if err := fileutil.SaveStringMap(s.path, next); err != nil {
		return err
	}
	s.mapping = next
	return nil
}
