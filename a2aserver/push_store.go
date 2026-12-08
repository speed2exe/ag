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

// filePushConfigStore is a disk-backed implementation of push.ConfigStore.
type filePushConfigStore struct {
	dir     string
	mu      sync.RWMutex
	configs map[a2a.TaskID]map[string]*a2a.PushConfig
}

var _ push.ConfigStore = (*filePushConfigStore)(nil)

func newFilePushConfigStore(dir string) (*filePushConfigStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create push config store directory %s: %w", dir, err)
	}
	s := &filePushConfigStore{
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

func clonePushConfig(cfg *a2a.PushConfig) *a2a.PushConfig {
	cp := *cfg
	if cfg.Auth != nil {
		cp.Auth = new(*cfg.Auth)
	}
	return &cp
}

// Save implements push.ConfigStore.
func (s *filePushConfigStore) Save(_ context.Context, taskID a2a.TaskID, config *a2a.PushConfig) (*a2a.PushConfig, error) {
	if err := validatePushConfig(config); err != nil {
		return nil, fmt.Errorf("%w: %w", a2a.ErrInvalidParams, err)
	}

	toSave := clonePushConfig(config)
	if toSave.ID == "" {
		toSave.ID = a2a.NewMessageID()
	}
	toSave.TaskID = taskID

	s.mu.Lock()
	defer s.mu.Unlock()

	configs := s.configs[taskID]
	if _, exists := configs[toSave.ID]; !exists && len(configs) >= maxPushConfigsPerTask {
		return nil, fmt.Errorf("%w: task %s already has the maximum number of push notification configs (%d)", a2a.ErrInvalidParams, taskID, maxPushConfigsPerTask)
	}

	next := maps.Clone(configs)
	if next == nil {
		next = make(map[string]*a2a.PushConfig, 1)
	}
	next[toSave.ID] = toSave
	if err := writeStdJSONAtomic(jsonFilePath(s.dir, taskID), next); err != nil {
		return nil, fmt.Errorf("failed to persist push config for task %s: %w", taskID, err)
	}
	s.configs[taskID] = next
	return clonePushConfig(toSave), nil
}

// Get implements push.ConfigStore.
func (s *filePushConfigStore) Get(_ context.Context, taskID a2a.TaskID, configID string) (*a2a.PushConfig, error) {
	s.mu.RLock()
	cfg := s.configs[taskID][configID]
	s.mu.RUnlock()

	if cfg == nil {
		return nil, push.ErrPushConfigNotFound
	}
	return clonePushConfig(cfg), nil
}

// List implements push.ConfigStore.
func (s *filePushConfigStore) List(_ context.Context, taskID a2a.TaskID) ([]*a2a.PushConfig, error) {
	s.mu.RLock()
	configs := s.configs[taskID]
	s.mu.RUnlock()

	ids := slices.Sorted(maps.Keys(configs))
	result := make([]*a2a.PushConfig, 0, len(ids))
	for _, id := range ids {
		result = append(result, clonePushConfig(configs[id]))
	}
	return result, nil
}

// Delete implements push.ConfigStore.
func (s *filePushConfigStore) Delete(_ context.Context, taskID a2a.TaskID, configID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	configs := s.configs[taskID]
	if _, ok := configs[configID]; !ok {
		return nil
	}
	if len(configs) == 1 {
		if err := os.Remove(jsonFilePath(s.dir, taskID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		delete(s.configs, taskID)
		return nil
	}
	next := maps.Clone(configs)
	delete(next, configID)
	if err := writeStdJSONAtomic(jsonFilePath(s.dir, taskID), next); err != nil {
		return err
	}
	s.configs[taskID] = next
	return nil
}

// DeleteAll implements push.ConfigStore.
func (s *filePushConfigStore) DeleteAll(_ context.Context, taskID a2a.TaskID) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Remove(jsonFilePath(s.dir, taskID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.configs, taskID)
	return nil
}

func validatePushConfig(cfg *a2a.PushConfig) error {
	if cfg == nil {
		return errors.New("push config cannot be nil")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid push config endpoint URL %q: must be an http or https URL with a host", cfg.URL)
	}
	return nil
}
