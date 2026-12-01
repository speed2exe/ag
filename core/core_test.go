package core

import (
	"context"
	"io"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
)

type stubModel struct {
	turns [][]models.Event
	calls int
}

func (m *stubModel) GenerateStream(
	_ context.Context,
	_ []string,
	_ []*tool.Tool,
	_ []models.Message,
) <-chan models.Event {
	ch := make(chan models.Event, 16)
	idx := m.calls
	m.calls++
	go func() {
		defer close(ch)
		if idx < len(m.turns) {
			for _, ev := range m.turns[idx] {
				ch <- ev
			}
		}
	}()
	return ch
}

func TestGenerateStreamToolLoopAndCompact(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctxStore := store.NewCtxStore(t.TempDir())
	p := printer.New(ctx, io.Discard)
	settings := &setting.Settings{
		MaxMessagesBeforeUserPrompt: 32,
		MaxMessagesAfterUserPrompt:  64,
	}

	var toolRan bool
	echoTool := tool.NewJSONTool("echo", "echoes input", func(ctx context.Context, in *struct{}) (*struct{ OK bool }, error) {
		toolRan = true
		RequestCompact(ctx, "keep test flag")
		return &struct{ OK bool }{OK: true}, nil
	})

	model := &stubModel{
		turns: [][]models.Event{
			// Turn 1: model emits tool call with empty args (tests "{}" fallback)
			{&models.OutputFnCall{CallId: "call-1", Name: "echo"}},
			// Turn 2: compaction summarization call
			{&models.OutputText{Text: "compacted summary"}},
			// Turn 3: final assistant reply after compaction
			{&models.OutputText{Text: "final answer"}},
		},
	}

	st := &state.State{
		Printer:     p,
		Settings:    settings,
		Llm:         model,
		ToolsByName: map[string]*tool.Tool{"echo": echoTool},
		CtxStore:    ctxStore,
	}
	ctx = state.WithState(ctx, st)

	ctxID, events := GenerateStream(ctx, model, []*tool.Tool{echoTool}, nil, "", "start task")
	var sawCompacted bool
	var lastText string
	for ev := range events {
		switch e := ev.(type) {
		case *models.Compacted:
			sawCompacted = true
		case *models.OutputText:
			lastText = e.Text
		}
	}

	if !toolRan {
		t.Fatal("expected echo tool to be executed")
	}
	if !sawCompacted {
		t.Fatal("expected Compacted event after RequestCompact")
	}
	if lastText != "final answer" {
		t.Fatalf("lastText = %q, want %q", lastText, "final answer")
	}

	saved, err := ctxStore.Load(ctxID)
	if err != nil {
		t.Fatalf("CtxStore.Load(%q): %v", ctxID, err)
	}
	if len(saved) != 3 {
		t.Fatalf("saved %d messages, want 3 (UserPrompt, Summary, AgentResponse); got %#v", len(saved), saved)
	}
	if saved[1].(*models.Summary).Text != "compacted summary" {
		t.Fatalf("saved summary = %q", saved[1].(*models.Summary).Text)
	}
	if saved[2].(*models.AgentResponse).Text != "final answer" {
		t.Fatalf("saved response = %q", saved[2].(*models.AgentResponse).Text)
	}
}

func TestTrimMessagesToUserTurn(t *testing.T) {
	msgs := []models.Message{
		&models.UserPrompt{Text: "u1"},
		&models.AgentResponse{Text: "a1"},
		&models.ToolCalls{},
		&models.UserPrompt{Text: "u2"},
		&models.AgentResponse{Text: "a2"},
	}
	trimmed := trimMessagesToUserTurn(msgs, 3)
	if len(trimmed) != 2 {
		t.Fatalf("len(trimmed) = %d, want 2", len(trimmed))
	}
	if trimmed[0].(*models.UserPrompt).Text != "u2" {
		t.Fatalf("trimmed[0] = %#v, want u2", trimmed[0])
	}
}
