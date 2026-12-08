package a2aserver

import (
	"context"
	"encoding/base64"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
	"github.com/speed2exe/ag/internal/fileutil"
)

const maxPushConfigsPerTask = 50

func jsonFilePath[K ~string](dir string, key K) string {
	return filepath.Join(dir, base64.RawURLEncoding.EncodeToString([]byte(key))+".json")
}

// deepCopyA2A clones an a2a-go struct via stdlib JSON round-trip.
func deepCopyA2A[T any](v *T) (*T, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := stdjson.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out T
	if err := stdjson.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// loadJSONDir ensures dir exists and unmarshals every top-level *.json file in
// dir using stdlib encoding/json, passing each decoded value to visit.
func loadJSONDir[T any](dir string, visit func(v T)) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to read directory %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("failed to read file %s: %w", entry.Name(), err)
		}
		var v T
		if err := stdjson.Unmarshal(data, &v); err != nil {
			return fmt.Errorf("failed to unmarshal file %s: %w", entry.Name(), err)
		}
		visit(v)
	}
	return nil
}

// filePushConfigStore is a disk-backed implementation of push.ConfigStore.
type filePushConfigStore struct {
	dir     string
	mu      sync.RWMutex
	configs map[a2a.TaskID]map[string]*a2a.PushConfig
}

var _ push.ConfigStore = (*filePushConfigStore)(nil)

func newFilePushConfigStore(dir string) (*filePushConfigStore, error) {
	s := &filePushConfigStore{
		dir:     dir,
		configs: make(map[a2a.TaskID]map[string]*a2a.PushConfig),
	}
	if err := loadJSONDir(dir, func(taskConfigs map[string]*a2a.PushConfig) {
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

func (s *filePushConfigStore) persistLocked(taskID a2a.TaskID, next map[string]*a2a.PushConfig) error {
	path := jsonFilePath(s.dir, taskID)
	if len(next) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		delete(s.configs, taskID)
		return nil
	}
	data, err := stdjson.Marshal(next)
	if err != nil {
		return err
	}
	if err := fileutil.WriteAtomic(path, data); err != nil {
		return err
	}
	s.configs[taskID] = next
	return nil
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
	if err := s.persistLocked(taskID, next); err != nil {
		return nil, fmt.Errorf("failed to persist push config for task %s: %w", taskID, err)
	}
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
	defer s.mu.RUnlock()

	configs := s.configs[taskID]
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
	next := maps.Clone(configs)
	delete(next, configID)
	return s.persistLocked(taskID, next)
}

// DeleteAll implements push.ConfigStore.
func (s *filePushConfigStore) DeleteAll(_ context.Context, taskID a2a.TaskID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked(taskID, nil)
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

// contextMapStore persists the mapping between A2A contextIds and ag
// store.Store context IDs atomically on disk.
type contextMapStore struct {
	path    string
	mu      sync.RWMutex
	mapping map[string]string
}

func newContextMapStore(path string) (*contextMapStore, error) {
	mapping, err := fileutil.LoadStringMap(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load context map %s: %w", path, err)
	}
	return &contextMapStore{path: path, mapping: mapping}, nil
}

func (s *contextMapStore) get(contextID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mapping[contextID]
}

// set updates and atomically persists the latest ag store.Store context ID for
// an A2A contextId. In-memory state is only updated once disk persistence succeeds.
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
