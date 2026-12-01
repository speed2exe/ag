package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/speed2exe/ag/models"
)

func TestCtxStoreSaveLoadAndChaining(t *testing.T) {
	s := NewCtxStore(t.TempDir())

	parentMsgs := []models.Message{
		&models.Summary{Text: "earlier summary"},
		&models.UserPrompt{Text: "hello"},
		&models.AgentReasoning{Reasoning: "thinking"},
		&models.AgentResponse{Text: "hi there"},
		&models.ToolCalls{Items: []*models.ToolCall{{CallId: "c1", Name: "bash", Args: `{"command":"ls"}`, Result: "ok"}}},
		&models.OutputErr{Err: "minor glitch"},
	}
	if err := s.Save("ctx-1", parentMsgs); err != nil {
		t.Fatalf("Save parent: %v", err)
	}

	childMsgs := []models.Message{
		&models.ContextId{Id: "ctx-1"},
		&models.UserPrompt{Text: "follow up"},
		&models.AgentResponse{Text: "done"},
	}
	if err := s.Save("ctx-2", childMsgs); err != nil {
		t.Fatalf("Save child: %v", err)
	}

	loaded, err := s.Load("ctx-2")
	if err != nil {
		t.Fatalf("Load child: %v", err)
	}
	if got, want := len(loaded), len(parentMsgs)+2; got != want {
		t.Fatalf("loaded %d messages, want %d", got, want)
	}
	if got := loaded[0].(*models.Summary).Text; got != "earlier summary" {
		t.Fatalf("first message = %q, want %q", got, "earlier summary")
	}
	if got := loaded[len(loaded)-1].(*models.AgentResponse).Text; got != "done" {
		t.Fatalf("last message = %q, want %q", got, "done")
	}
}

func TestCtxStoreValidationAndCycleDetection(t *testing.T) {
	dir := t.TempDir()
	s := NewCtxStore(dir)

	if err := s.Save("../escape", nil); err == nil {
		t.Fatal("expected error for path-traversal context ID")
	}

	if err := s.Save("a", []models.Message{&models.ContextId{Id: "b"}}); err != nil {
		t.Fatalf("Save a: %v", err)
	}
	if err := s.Save("b", []models.Message{&models.ContextId{Id: "a"}}); err != nil {
		t.Fatalf("Save b: %v", err)
	}
	if _, err := s.Load("a"); err == nil {
		t.Fatal("expected error for cyclic context reference")
	}

	badDir := filepath.Join(dir, "bad")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "0-unknown.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load("bad"); err == nil {
		t.Fatal("expected error for unsupported message suffix")
	}
}
