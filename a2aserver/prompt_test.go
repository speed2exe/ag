package a2aserver

import (
	"errors"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

func TestFormatPromptDeterministic(t *testing.T) {
	execCtx := &a2asrv.ExecutorContext{
		Message: &a2a.Message{
			Parts: a2a.ContentParts{
				a2a.NewDataPart(map[string]any{
					"zeta":  1,
					"alpha": 2,
					"nested": map[string]any{
						"k3": "v3",
						"k1": "v1",
						"k2": "v2",
					},
				}),
			},
			Metadata: map[string]any{
				"z": 1,
				"a": 2,
				"m": 3,
			},
		},
		Metadata: map[string]any{
			"req_z": "z",
			"req_a": "a",
			"req_m": "m",
		},
	}

	buildPrompt := func() (string, error) {
		msgText, err := formatMessageParts(execCtx.Message.Parts)
		if err != nil {
			return "", err
		}
		return assemblePrompt(execCtx, msgText)
	}
	first, err := buildPrompt()
	if err != nil {
		t.Fatalf("buildPrompt failed: %v", err)
	}
	for i := range 50 {
		got, err := buildPrompt()
		if err != nil {
			t.Fatalf("iteration %d: buildPrompt failed: %v", i, err)
		}
		if got != first {
			t.Fatalf("iteration %d: non-deterministic prompt:\ngot:\n%s\nwant:\n%s", i, got, first)
		}
	}
}

func TestFormatRelatedTasksAllNilAndAssemblePrompt(t *testing.T) {
	if got := formatRelatedTasks([]*a2a.Task{nil, nil}); got != "" {
		t.Fatalf("formatRelatedTasks(all-nil) = %q, want empty string", got)
	}

	execCtx := &a2asrv.ExecutorContext{
		Message:      &a2a.Message{},
		RelatedTasks: []*a2a.Task{nil, nil},
	}
	if got, err := assemblePrompt(execCtx, "hello"); err != nil || got != "hello" {
		t.Fatalf("assemblePrompt(all-nil, hello) = (%q, %v), want (%q, nil)", got, err, "hello")
	}
	if _, err := assemblePrompt(execCtx, ""); !errors.Is(err, a2a.ErrInvalidParams) {
		t.Fatalf("assemblePrompt(all-nil, empty) err = %v, want ErrInvalidParams", err)
	}
}

func TestFormatRelatedTasksArtifactTruncation(t *testing.T) {
	task := &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{
			{
				ID:    "art-1",
				Name:  "huge",
				Parts: a2a.ContentParts{a2a.NewTextPart(strings.Repeat("x", maxRelatedTasksBytes))},
			},
			{
				ID:    "art-2",
				Name:  "remaining",
				Parts: a2a.ContentParts{a2a.NewTextPart("should-not-appear")},
			},
		},
	}

	got := formatRelatedTasks([]*a2a.Task{task})
	if !strings.Contains(got, "... (artifacts truncated)") {
		t.Fatalf("expected artifact truncation marker, got suffix %q", got[max(0, len(got)-80):])
	}
	if strings.Contains(got, "should-not-appear") {
		t.Fatal("expected remaining artifact to be omitted after budget exhaustion")
	}
}
