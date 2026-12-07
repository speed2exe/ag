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
	if settings.SessionKey == "" {
		return settings.ContextId
	}
	sessions, err := fileutil.LoadStringMap(settings.SessionPath)
	if err != nil {
		log.Warnf("failed to load session file %s: %v", settings.SessionPath, err)
		return settings.ContextId
	}
	if sessCtxId, exists := sessions[settings.SessionKey]; exists {
		return sessCtxId
	}
	if len(sessions) > 0 {
		log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
	}
	return settings.ContextId
}

func persistSessionIfEnabled(settings *setting.Settings, ctxId string) {
	if settings.SessionKey == "" || ctxId == "" {
		return
	}
	if err := saveSession(settings.SessionPath, settings.SessionKey, ctxId); err != nil {
		log.Errorf("failed to save session file %s: %v", settings.SessionPath, err)
	}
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

	sessions, err := fileutil.LoadStringMap(path)
	if err != nil {
		return fmt.Errorf("load existing sessions: %w", err)
	}
	sessions[key] = ctxId
	return fileutil.SaveStringMap(path, sessions)
}
