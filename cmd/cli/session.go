package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/speed2exe/ag/internal/fileutil"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/setting"
)

func resolveInitialContextId(settings *setting.Settings) string {
	ctxId := settings.ContextId
	if settings.SessionKey != "" {
		if sessions, err := loadSessions(settings.SessionPath); err != nil {
			log.Warnf("failed to load session file %s: %v", settings.SessionPath, err)
		} else if sessCtxId, exists := sessions[settings.SessionKey]; exists {
			ctxId = sessCtxId
		} else if len(sessions) > 0 {
			log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
		}
	}
	return ctxId
}

func persistSessionIfEnabled(settings *setting.Settings, ctxId string) {
	if settings.SessionKey == "" || ctxId == "" {
		return
	}
	if err := saveSession(settings.SessionPath, settings.SessionKey, ctxId); err != nil {
		log.Errorf("failed to save session file %s: %v", settings.SessionPath, err)
	}
}

func loadSessions(path string) (map[string]string, error) {
	return fileutil.LoadStringMap(path)
}

func saveSession(path, key, ctxId string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("session file path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	unlock, err := lockSessionFile(path)
	if err != nil {
		return fmt.Errorf("lock session file: %w", err)
	}
	defer unlock()

	sessions, err := loadSessions(path)
	if err != nil {
		return fmt.Errorf("load existing sessions: %w", err)
	}
	sessions[key] = ctxId
	return fileutil.SaveStringMap(path, sessions)
}
