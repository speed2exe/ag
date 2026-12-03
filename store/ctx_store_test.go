package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/speed2exe/ag/models"
)

func TestCtxStoreSaveLoadAndAtomicFailure(t *testing.T) {
	dir := t.TempDir()
	s := NewCtxStore(dir)

	if err := s.Save("ctx1", []models.Message{
		&models.UserPrompt{Text: "hi"},
		&models.AgentResponse{Text: "hello"},
	}); err != nil {
		t.Fatalf("Save ctx1: %v", err)
	}
	if err := s.Save("ctx2", []models.Message{
		&models.ContextId{Id: "ctx1"},
		&models.UserPrompt{Text: "follow-up"},
	}); err != nil {
		t.Fatalf("Save ctx2: %v", err)
	}

	msgs, err := s.Load("ctx2")
	if err != nil {
		t.Fatalf("Load ctx2: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("len(msgs) = %d, want 3", len(msgs))
	}

	// Nil message should return an error without creating a partial directory.
	if err := s.Save("ctx-bad", []models.Message{
		&models.UserPrompt{Text: "ok"},
		nil,
	}); err == nil {
		t.Fatal("expected error saving nil message, got nil")
	}
	if _, err := os.Stat(filepath.Join(dir, "ctx-bad")); !os.IsNotExist(err) {
		t.Fatalf("expected ctx-bad not to exist after failed Save, stat err=%v", err)
	}
}
