package core

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/tool"
)

type recordedCall struct {
	instructions []string
	tools        []*tool.Tool
	messages     []models.Message
}

type fakeModel struct {
	calls      []recordedCall
	events     []models.Event
	callEvents [][]models.Event
}

func (f *fakeModel) GenerateStream(
	_ context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	callIdx := len(f.calls)
	f.calls = append(f.calls, recordedCall{
		instructions: slices.Clone(instructions),
		tools:        slices.Clone(tools),
		messages:     slices.Clone(messages),
	})
	events := f.events
	if callIdx < len(f.callEvents) {
		events = f.callEvents[callIdx]
	}
	ch := make(chan models.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestFormatStepReminder(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 3, 4, 55, 0, 0, time.UTC)
	tests := []struct {
		name           string
		step, maxSteps int
		contextTokens  int
		now            time.Time
		want           string
		wantCompact    bool
	}{
		{
			name:          "unlimited steps without context or time",
			step:          3,
			maxSteps:      0,
			contextTokens: 0,
			want:          "<system-reminder>Agent loop step 3.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "early step with time and no context yet",
			step:          1,
			maxSteps:      32,
			contextTokens: 0,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Agent loop step 1/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "small context token count renders exact integer",
			step:          2,
			maxSteps:      32,
			contextTokens: 850,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~850 tokens | Agent loop step 2/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "just above reminder threshold has no compact nudge",
			step:          26,
			maxSteps:      32,
			contextTokens: 31582,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~31.6k tokens | Agent loop step 26/32.</system-reminder>",
			wantCompact:   false,
		},
		{
			name:          "at reminder threshold nudges compact",
			step:          27,
			maxSteps:      32,
			contextTokens: 42300,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~42.3k tokens | Agent loop step 27/32 (5 steps remaining after this one before a forced progress checkpoint). Consider calling `compact` to create a progress checkpoint soon.</system-reminder>",
			wantCompact:   true,
		},
		{
			name:          "one step remaining requires compact without extra format args",
			step:          31,
			maxSteps:      32,
			contextTokens: 85000,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~85.0k tokens | Agent loop step 31/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact:   true,
		},
		{
			name:          "at max steps requires compact",
			step:          32,
			maxSteps:      32,
			contextTokens: 1000,
			now:           fixedNow,
			want:          "<system-reminder>Now: Thu, 2026-12-03 04:55 UTC | Context: ~1.0k tokens | Agent loop step 32/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatStepReminder(tc.step, tc.maxSteps, tc.contextTokens, tc.now)
			if got != tc.want {
				t.Fatalf("formatStepReminder(%d, %d, %d, %v) = %q, want %q", tc.step, tc.maxSteps, tc.contextTokens, tc.now, got, tc.want)
			}
			if strings.Contains(got, "%!(") {
				t.Fatalf("unexpected fmt formatting error in %q", got)
			}
			if strings.Contains(got, "compact") != tc.wantCompact {
				t.Fatalf("compact mention mismatch in %q (want %v)", got, tc.wantCompact)
			}
		})
	}
}

func TestRunToolLoopStepReminderTracksAndResetsContextSize(t *testing.T) {
	noopTool := &tool.Tool{
		Name: "noop",
		Call: func(context.Context, []byte) ([]byte, error) {
			return []byte("ok"), nil
		},
	}
	compactTool := &tool.Tool{
		Name: "compact",
		Call: func(ctx context.Context, _ []byte) ([]byte, error) {
			RequestCompact(ctx, "")
			return []byte("compacting"), nil
		},
	}

	model := &fakeModel{
		callEvents: [][]models.Event{
			// Step 1: emits usage + noop tool call.
			{
				&models.OutputFnCall{CallId: "c1", Name: "noop"},
				&models.OutputFnArgs{Args: "{}"},
				&models.TokenUsage{InputTokens: 12345},
			},
			// Step 2: emits larger usage + requests compaction.
			{
				&models.OutputFnCall{CallId: "c2", Name: "compact"},
				&models.OutputFnArgs{Args: "{}"},
				&models.TokenUsage{InputTokens: 25600},
			},
			// Compaction summarization call.
			{
				&models.OutputText{Text: "# Compacted summary"},
			},
			// Post-compaction step 1: finishes turn.
			{
				&models.OutputText{Text: "done"},
			},
		},
	}

	st := &state.State{
		Printer:  printer.New(t.Context(), io.Discard),
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 10},
	}
	ctx := state.WithState(t.Context(), st)
	events := make(chan models.Event, 64)
	var recorded []models.Message

	runner := &turnRunner{
		st:           st,
		model:        model,
		tools:        []*tool.Tool{noopTool, compactTool},
		instructions: []string{"inst"},
		events:       events,
	}
	runner.runToolLoop(
		ctx,
		[]models.Message{&models.UserPrompt{Text: "hello"}},
		&recorded,
	)

	if len(model.calls) != 4 {
		t.Fatalf("expected 4 model calls, got %d", len(model.calls))
	}

	reminderText := func(callIdx int) string {
		msgs := model.calls[callIdx].messages
		rem, ok := msgs[len(msgs)-1].(*models.SystemReminder)
		if !ok {
			t.Fatalf("call %d last message = %T, want *models.SystemReminder", callIdx, msgs[len(msgs)-1])
		}
		return rem.Text
	}

	step1 := reminderText(0)
	if !strings.Contains(step1, "Now: ") || strings.Contains(step1, "Context:") || !strings.Contains(step1, "Agent loop step 1/10.") {
		t.Fatalf("unexpected step 1 reminder: %q", step1)
	}

	step2 := reminderText(1)
	if !strings.Contains(step2, "Now: ") || !strings.Contains(step2, "Context: ~12.3k tokens") || !strings.Contains(step2, "Agent loop step 2/10.") {
		t.Fatalf("unexpected step 2 reminder: %q", step2)
	}

	postCompact := reminderText(3)
	if !strings.Contains(postCompact, "Now: ") || strings.Contains(postCompact, "Context:") || !strings.Contains(postCompact, "Agent loop step 1/10.") {
		t.Fatalf("unexpected post-compaction reminder: %q", postCompact)
	}
}

func TestSummarizeMessagesWithPromptPreservesCachePrefix(t *testing.T) {
	instructions := []string{"system rule 1", "system rule 2"}
	tools := []*tool.Tool{{Name: "bash"}, {Name: "compact"}}
	history := []models.Message{&models.UserPrompt{Text: "hello"}}

	model := &fakeModel{
		events: []models.Event{&models.OutputText{Text: "# Summary\nDone."}},
	}
	events := make(chan models.Event, 16)

	runner := &turnRunner{
		model:        model,
		tools:        tools,
		instructions: instructions,
		events:       events,
	}
	summary, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		history,
		"summarize now",
		"start",
		"end",
	)
	if err != nil {
		t.Fatalf("summarizeMessagesWithPrompt returned unexpected error: %v", err)
	}
	if summary.Text != "# Summary\nDone." {
		t.Fatalf("summary.Text = %q, want %q", summary.Text, "# Summary\nDone.")
	}
	if len(model.calls) != 1 {
		t.Fatalf("expected 1 model call, got %d", len(model.calls))
	}
	call := model.calls[0]
	if !slices.Equal(call.instructions, instructions) {
		t.Fatalf("instructions = %v, want %v", call.instructions, instructions)
	}
	if !slices.Equal(call.tools, tools) {
		t.Fatalf("tools = %v, want %v", call.tools, tools)
	}
	if len(call.messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(call.messages))
	}
}

func TestSummarizeMessagesWithPromptRejectsEmptyOutput(t *testing.T) {
	model := &fakeModel{
		events: []models.Event{&models.OutputFnCall{CallId: "1", Name: "bash"}},
	}
	events := make(chan models.Event, 16)

	runner := &turnRunner{
		model:        model,
		tools:        []*tool.Tool{{Name: "bash"}},
		instructions: []string{"sys"},
		events:       events,
	}
	_, err := runner.summarizeMessagesWithPrompt(
		t.Context(),
		[]models.Message{&models.UserPrompt{Text: "hello"}},
		"summarize now",
		"start",
		"end",
	)
	if err == nil {
		t.Fatal("expected error for empty summarization output, got nil")
	}
}

func TestMaybeCompactMessagesForwardsInstructionsAndTools(t *testing.T) {
	instructions := []string{"inst"}
	tools := []*tool.Tool{{Name: "bash"}}
	history := []models.Message{
		&models.UserPrompt{Text: "task"},
		&models.AgentResponse{Text: "working"},
	}

	st := &state.State{
		Printer:  printer.New(t.Context(), io.Discard),
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
	}

	t.Run("requested compact", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Compacted"}},
		}
		req := &compactRequest{requested: true}
		events := make(chan models.Event, 16)

		runner := &turnRunner{
			st:           st,
			model:        model,
			tools:        tools,
			instructions: instructions,
			events:       events,
			compactReq:   req,
		}
		next, compacted, ok := runner.maybeCompactMessages(t.Context(), history, 1)
		if !ok || !compacted {
			t.Fatalf("got compacted=%v ok=%v, want true, true", compacted, ok)
		}
		if len(next) != 2 {
			t.Fatalf("len(next) = %d, want 2", len(next))
		}
		if !slices.Equal(model.calls[0].instructions, instructions) || !slices.Equal(model.calls[0].tools, tools) {
			t.Fatalf("compact call did not preserve instructions/tools")
		}
	})

	t.Run("max steps checkpoint", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Progress checkpoint"}},
		}
		req := &compactRequest{}
		events := make(chan models.Event, 16)

		runner := &turnRunner{
			st:           st,
			model:        model,
			tools:        tools,
			instructions: instructions,
			events:       events,
			compactReq:   req,
		}
		next, compacted, ok := runner.maybeCompactMessages(t.Context(), history, 5)
		if !ok || !compacted {
			t.Fatalf("got compacted=%v ok=%v, want true, true", compacted, ok)
		}
		if len(next) != 2 {
			t.Fatalf("len(next) = %d, want 2", len(next))
		}
		if !slices.Equal(model.calls[0].instructions, instructions) || !slices.Equal(model.calls[0].tools, tools) {
			t.Fatalf("checkpoint call did not preserve instructions/tools")
		}
	})
}
