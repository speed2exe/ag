package a2aserver

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// ContextMapStore persists the mapping between A2A contextIds and ag CtxStore
// context IDs on disk and provides per-context serialization locks so multi-turn
// conversations in the same contextId stay consistent across concurrent requests.
type ContextMapStore struct {
	path string

	mu       sync.RWMutex
	mapping  map[string]string
	ctxLocks map[string]*sync.Mutex
}

// NewContextMapStore loads the A2A-to-ag context mapping from path.
func NewContextMapStore(path string) (*ContextMapStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create context map directory: %w", err)
	}
	s := &ContextMapStore{
		path:     path,
		mapping:  make(map[string]string),
		ctxLocks: make(map[string]*sync.Mutex),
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
	}
	return s, nil
}

// LockContext acquires a per-contextId mutex and returns an unlock function.
func (s *ContextMapStore) LockContext(contextID string) func() {
	s.mu.Lock()
	l := s.ctxLocks[contextID]
	if l == nil {
		l = &sync.Mutex{}
		s.ctxLocks[contextID] = l
	}
	s.mu.Unlock()

	l.Lock()
	return l.Unlock
}

// Get returns the latest ag CtxStore ID for the given A2A contextId, or "".
func (s *ContextMapStore) Get(contextID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mapping[contextID]
}

// Set updates and atomically persists the latest ag CtxStore ID for an A2A
// contextId. In-memory state is only updated once disk persistence succeeds.
func (s *ContextMapStore) Set(contextID, agCtxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := maps.Clone(s.mapping)
	next[contextID] = agCtxID
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("failed to marshal context map: %w", err)
	}
	if err := writeBytesAtomic(s.path, data); err != nil {
		return err
	}
	s.mapping = next
	return nil
}
