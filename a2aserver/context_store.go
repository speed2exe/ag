package a2aserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

type contextLock struct {
	sem  chan struct{}
	refs int
}

// ContextMapStore persists the mapping between A2A contextIds and ag CtxStore
// context IDs on disk and provides per-context serialization locks so multi-turn
// conversations in the same contextId stay consistent across concurrent requests.
type ContextMapStore struct {
	path string

	mapMu   sync.RWMutex
	mapping map[string]string

	lockMu   sync.Mutex
	ctxLocks map[string]*contextLock
}

// NewContextMapStore loads the A2A-to-ag context mapping from path.
func NewContextMapStore(path string) (*ContextMapStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create context map directory: %w", err)
	}
	s := &ContextMapStore{
		path:     path,
		mapping:  make(map[string]string),
		ctxLocks: make(map[string]*contextLock),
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

// LockContext acquires a per-contextId lock and returns an unlock function.
// If ctx is cancelled while waiting for the lock, it returns ctx.Err().
func (s *ContextMapStore) LockContext(ctx context.Context, contextID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.lockMu.Lock()
	entry := s.ctxLocks[contextID]
	if entry == nil {
		entry = &contextLock{sem: make(chan struct{}, 1)}
		s.ctxLocks[contextID] = entry
	}
	entry.refs++
	s.lockMu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.sem
				s.releaseContextLock(contextID, entry)
			})
		}, nil
	case <-ctx.Done():
		s.releaseContextLock(contextID, entry)
		return nil, ctx.Err()
	}
}

func (s *ContextMapStore) releaseContextLock(contextID string, entry *contextLock) {
	s.lockMu.Lock()
	entry.refs--
	if entry.refs == 0 && s.ctxLocks[contextID] == entry {
		delete(s.ctxLocks, contextID)
	}
	s.lockMu.Unlock()
}

// Get returns the latest ag CtxStore ID for the given A2A contextId, or "".
func (s *ContextMapStore) Get(contextID string) string {
	s.mapMu.RLock()
	defer s.mapMu.RUnlock()
	return s.mapping[contextID]
}

// Set updates and atomically persists the latest ag CtxStore ID for an A2A
// contextId. In-memory state is only updated once disk persistence succeeds.
func (s *ContextMapStore) Set(contextID, agCtxID string) error {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()

	next := maps.Clone(s.mapping)
	if next == nil {
		next = make(map[string]string, 1)
	}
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
