package core

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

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
	calls  []recordedCall
	events []models.Event
}

func (f *fakeModel) GenerateStream(
	_ context.Context,
	instructions []string,
	tools []*tool.Tool,
	messages []models.Message,
) <-chan models.Event {
	f.calls = append(f.calls, recordedCall{
		instructions: slices.Clone(instructions),
		tools:        slices.Clone(tools),
		messages:     slices.Clone(messages),
	})
	ch := make(chan models.Event, len(f.events))
	for _, ev := range f.events {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestFormatStepReminder(t *testing.T) {
	tests := []struct {
		name           string
		step, maxSteps int
		want           string
		wantCompact    bool
	}{
		{
			name:        "unlimited steps",
			step:        3,
			maxSteps:    0,
			want:        "<system-reminder>Agent loop step 3.</system-reminder>",
			wantCompact: false,
		},
		{
			name:        "early step has no compact nudge",
			step:        1,
			maxSteps:    32,
			want:        "<system-reminder>Agent loop step 1/32.</system-reminder>",
			wantCompact: false,
		},
		{
			name:        "just above reminder threshold has no compact nudge",
			step:        26,
			maxSteps:    32,
			want:        "<system-reminder>Agent loop step 26/32.</system-reminder>",
			wantCompact: false,
		},
		{
			name:        "at reminder threshold nudges compact",
			step:        27,
			maxSteps:    32,
			want:        "<system-reminder>Agent loop step 27/32 (5 steps remaining after this one before a forced progress checkpoint). Consider calling `compact` to create a progress checkpoint soon.</system-reminder>",
			wantCompact: true,
		},
		{
			name:        "one step remaining requires compact without extra format args",
			step:        31,
			maxSteps:    32,
			want:        "<system-reminder>Agent loop step 31/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact: true,
		},
		{
			name:        "at max steps requires compact",
			step:        32,
			maxSteps:    32,
			want:        "<system-reminder>Agent loop step 32/32. You MUST call `compact` right now.</system-reminder>",
			wantCompact: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatStepReminder(tc.step, tc.maxSteps)
			if got != tc.want {
				t.Fatalf("formatStepReminder(%d, %d) = %q, want %q", tc.step, tc.maxSteps, got, tc.want)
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

func TestSummarizeMessagesWithPromptPreservesCachePrefix(t *testing.T) {
	instructions := []string{"system rule 1", "system rule 2"}
	tools := []*tool.Tool{{Name: "bash"}, {Name: "compact"}}
	history := []models.Message{&models.UserPrompt{Text: "hello"}}

	model := &fakeModel{
		events: []models.Event{&models.OutputText{Text: "# Summary\nDone."}},
	}
	events := make(chan models.Event, 16)

	summary, err := summarizeMessagesWithPrompt(
		context.Background(),
		model,
		tools,
		instructions,
		history,
		"summarize now",
		"start",
		"end",
		events,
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

	_, err := summarizeMessagesWithPrompt(
		context.Background(),
		model,
		[]*tool.Tool{{Name: "bash"}},
		[]string{"sys"},
		[]models.Message{&models.UserPrompt{Text: "hello"}},
		"summarize now",
		"start",
		"end",
		events,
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
		Printer:  printer.New(context.Background(), io.Discard),
		Settings: &setting.Settings{MaxStepsAfterUserPrompt: 5},
	}

	t.Run("requested compact", func(t *testing.T) {
		model := &fakeModel{
			events: []models.Event{&models.OutputText{Text: "# Compacted"}},
		}
		req := &compactRequest{requested: true}
		events := make(chan models.Event, 16)

		next, compacted, ok := maybeCompactMessages(context.Background(), st, model, tools, instructions, req, history, 1, events)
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

		next, compacted, ok := maybeCompactMessages(context.Background(), st, model, tools, instructions, req, history, 5, events)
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
