// Package store persists conversation histories on disk as zero-padded JSON
// message files under a per-context directory.
//
// Each context directory stores messages as "<index>-<kind>.json" so
// lexicographical directory order matches chronological message order.
// Contexts can chain to earlier contexts via a *models.ContextId message, which
// Load expands recursively.
package store

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/speed2exe/ag/models"
)

// On-disk filename suffixes for persisted models.Message types.
// Keep messageSuffix and newMessageForSuffix in sync when adding new types.
const (
	suffixSummary        = "summary"
	suffixContext        = "context"
	suffixUser           = "user"
	suffixAgentReasoning = "agent_reasoning"
	suffixAgentResponse  = "agent_response"
	suffixTools          = "tools"
	suffixError          = "error"
	suffixSystemReminder = "system_reminder"
)

// CtxStore reads and writes conversation contexts in a root directory on disk.
type CtxStore struct {
	dir string
}

// NewCtxStore returns a CtxStore rooted at dir.
func NewCtxStore(dir string) *CtxStore {
	return &CtxStore{dir: dir}
}

// Save writes messages into <dir>/<contextId> as zero-padded JSON files.
func (s *CtxStore) Save(contextId string, messages []models.Message) error {
	dirPath, err := s.contextDir(contextId)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	width := len(strconv.Itoa(len(messages)))
	for i, msg := range messages {
		suffix := messageSuffix(msg)
		data, err := json.Marshal(msg)
		if err != nil {
			return fmt.Errorf("failed to encode json: %w", err)
		}
		fileName := fmt.Sprintf("%0*d-%s.json", width, i, suffix)
		if err := os.WriteFile(filepath.Join(dirPath, fileName), data, 0o644); err != nil {
			return fmt.Errorf("failed to write file: %w", err)
		}
	}

	return nil
}

// Load reads all messages stored for contextId in chronological order,
// recursively expanding any parent *models.ContextId reference.
func (s *CtxStore) Load(contextId string) ([]models.Message, error) {
	return s.load(contextId, make(map[string]bool))
}

func (s *CtxStore) load(contextId string, visited map[string]bool) ([]models.Message, error) {
	if visited[contextId] {
		return nil, fmt.Errorf("cyclic context reference detected: %q", contextId)
	}
	visited[contextId] = true

	dirPath, err := s.contextDir(contextId)
	if err != nil {
		return nil, err
	}
	// os.ReadDir returns entries sorted by filename; zero-padded numeric
	// prefixes keep lexicographical order identical to chronological order.
	files, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	messages := make([]models.Message, 0, len(files))
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		fileName := file.Name()
		_, rest, hasDash := strings.Cut(fileName, "-")
		suffix, hasExt := strings.CutSuffix(rest, ".json")
		if !hasDash || !hasExt {
			return nil, fmt.Errorf("invalid file name: %s", fileName)
		}

		bs, err := os.ReadFile(filepath.Join(dirPath, fileName))
		if err != nil {
			return nil, fmt.Errorf("failed to read file: %w", err)
		}

		if suffix == suffixContext {
			var contextMsg models.ContextId
			if err := json.Unmarshal(bs, &contextMsg); err != nil {
				return nil, fmt.Errorf("failed to unmarshal context message: %w", err)
			}
			prevCtxMessages, err := s.load(contextMsg.Id, visited)
			if err != nil {
				return nil, fmt.Errorf("failed to load previous context: %w", err)
			}
			messages = append(prevCtxMessages, messages...)
			continue
		}

		msg, err := newMessageForSuffix(suffix)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(bs, msg); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %s message: %w", suffix, err)
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func (s *CtxStore) contextDir(contextId string) (string, error) {
	if contextId == "" || contextId == "." || contextId == ".." || strings.ContainsAny(contextId, `/\`) {
		return "", fmt.Errorf("invalid context ID: %q", contextId)
	}
	return filepath.Join(s.dir, contextId), nil
}

func messageSuffix(msg models.Message) string {
	switch msg.(type) {
	case *models.Summary:
		return suffixSummary
	case *models.ContextId:
		return suffixContext
	case *models.UserPrompt:
		return suffixUser
	case *models.AgentReasoning:
		return suffixAgentReasoning
	case *models.AgentResponse:
		return suffixAgentResponse
	case *models.ToolCalls:
		return suffixTools
	case *models.OutputErr:
		return suffixError
	case *models.SystemReminder:
		return suffixSystemReminder
	default:
		panic(fmt.Sprintf("unsupported message type: %T", msg))
	}
}

func newMessageForSuffix(suffix string) (models.Message, error) {
	switch suffix {
	case suffixSummary:
		return &models.Summary{}, nil
	case suffixUser:
		return &models.UserPrompt{}, nil
	case suffixAgentReasoning:
		return &models.AgentReasoning{}, nil
	case suffixAgentResponse:
		return &models.AgentResponse{}, nil
	case suffixTools:
		return &models.ToolCalls{}, nil
	case suffixError:
		return &models.OutputErr{}, nil
	case suffixSystemReminder:
		return &models.SystemReminder{}, nil
	default:
		return nil, fmt.Errorf("unsupported message file suffix: %q", suffix)
	}
}
