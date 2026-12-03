package a2aserver

import (
	"context"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
)

const maxPushConfigsPerTask = 50

// FilePushConfigStore is a disk-backed implementation of push.ConfigStore.
//
// Concurrency invariant: per-task config maps and stored *a2a.PushConfig values
// are immutable once published into configs (Save/Delete always copy-on-write
// and replace the inner map wholesale), so Get and List may safely deep-copy
// after releasing mu.RLock.
type FilePushConfigStore struct {
	dir     string
	mu      sync.RWMutex
	configs map[a2a.TaskID]map[string]*a2a.PushConfig
}

var _ push.ConfigStore = (*FilePushConfigStore)(nil)

// NewFilePushConfigStore loads persisted push notification configs from dir.
func NewFilePushConfigStore(dir string) (*FilePushConfigStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create push config store directory %s: %w", dir, err)
	}
	s := &FilePushConfigStore{
		dir:     dir,
		configs: make(map[a2a.TaskID]map[string]*a2a.PushConfig),
	}

	if err := forEachJSONFile(dir, func(name string, data []byte) error {
		var taskConfigs map[string]*a2a.PushConfig
		if err := stdjson.Unmarshal(data, &taskConfigs); err != nil {
			return fmt.Errorf("failed to unmarshal push config file %s: %w", name, err)
		}
		var taskID a2a.TaskID
		for id, cfg := range taskConfigs {
			if cfg == nil || cfg.TaskID == "" {
				delete(taskConfigs, id)
				continue
			}
			if taskID == "" {
				taskID = cfg.TaskID
			}
		}
		if taskID != "" {
			s.configs[taskID] = taskConfigs
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to load push config store %s: %w", dir, err)
	}
	return s, nil
}

func (s *FilePushConfigStore) filePath(taskID a2a.TaskID) string {
	return jsonFilePath(s.dir, string(taskID))
}

// Save implements push.ConfigStore.
func (s *FilePushConfigStore) Save(_ context.Context, taskID a2a.TaskID, config *a2a.PushConfig) (*a2a.PushConfig, error) {
	if err := validatePushConfig(config); err != nil {
		return nil, fmt.Errorf("%w: %w", a2a.ErrInvalidParams, err)
	}

	toSave, err := deepCopyA2A(config)
	if err != nil {
		return nil, err
	}
	if toSave.ID == "" {
		toSave.ID = a2a.NewMessageID()
	}
	toSave.TaskID = taskID

	if err := s.saveLocked(taskID, toSave); err != nil {
		return nil, err
	}
	return deepCopyA2A(toSave)
}

func (s *FilePushConfigStore) saveLocked(taskID a2a.TaskID, toSave *a2a.PushConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	configs := s.configs[taskID]
	if _, exists := configs[toSave.ID]; !exists && len(configs) >= maxPushConfigsPerTask {
		return fmt.Errorf("%w: task %s already has the maximum number of push notification configs (%d)", a2a.ErrInvalidParams, taskID, maxPushConfigsPerTask)
	}

	next := maps.Clone(configs)
	if next == nil {
		next = make(map[string]*a2a.PushConfig, 1)
	}
	next[toSave.ID] = toSave

	if err := writeStdJSONAtomic(s.filePath(taskID), next); err != nil {
		return fmt.Errorf("failed to persist push config for task %s: %w", taskID, err)
	}
	s.configs[taskID] = next
	return nil
}

// Get implements push.ConfigStore.
func (s *FilePushConfigStore) Get(_ context.Context, taskID a2a.TaskID, configID string) (*a2a.PushConfig, error) {
	s.mu.RLock()
	cfg := s.configs[taskID][configID]
	s.mu.RUnlock()

	if cfg == nil {
		return nil, push.ErrPushConfigNotFound
	}
	return deepCopyA2A(cfg)
}

// List implements push.ConfigStore.
func (s *FilePushConfigStore) List(_ context.Context, taskID a2a.TaskID) ([]*a2a.PushConfig, error) {
	s.mu.RLock()
	configs := s.configs[taskID]
	s.mu.RUnlock()

	if len(configs) == 0 {
		return []*a2a.PushConfig{}, nil
	}
	ids := slices.Sorted(maps.Keys(configs))

	result := make([]*a2a.PushConfig, 0, len(ids))
	for _, id := range ids {
		cp, err := deepCopyA2A(configs[id])
		if err != nil {
			return nil, err
		}
		result = append(result, cp)
	}
	return result, nil
}

// Delete implements push.ConfigStore.
func (s *FilePushConfigStore) Delete(_ context.Context, taskID a2a.TaskID, configID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	configs := s.configs[taskID]
	if _, ok := configs[configID]; !ok {
		return nil
	}
	next := maps.Clone(configs)
	delete(next, configID)

	if len(next) == 0 {
		return s.deleteAllLocked(taskID)
	}
	if err := writeStdJSONAtomic(s.filePath(taskID), next); err != nil {
		return err
	}
	s.configs[taskID] = next
	return nil
}

// DeleteAll implements push.ConfigStore.
func (s *FilePushConfigStore) DeleteAll(_ context.Context, taskID a2a.TaskID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteAllLocked(taskID)
}

func (s *FilePushConfigStore) deleteAllLocked(taskID a2a.TaskID) error {
	if err := os.Remove(s.filePath(taskID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.configs, taskID)
	return nil
}

func validatePushConfig(cfg *a2a.PushConfig) error {
	if cfg == nil {
		return errors.New("push config cannot be nil")
	}
	if cfg.URL == "" {
		return errors.New("push config endpoint cannot be empty")
	}
	if _, err := url.ParseRequestURI(cfg.URL); err != nil {
		return fmt.Errorf("invalid push config endpoint URL: %w", err)
	}
	return nil
}
