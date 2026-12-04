package a2aserver

import (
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

	first, err := formatPrompt(execCtx)
	if err != nil {
		t.Fatalf("formatPrompt failed: %v", err)
	}
	for i := range 50 {
		got, err := formatPrompt(execCtx)
		if err != nil {
			t.Fatalf("iteration %d: formatPrompt failed: %v", i, err)
		}
		if got != first {
			t.Fatalf("iteration %d: non-deterministic prompt:\ngot:\n%s\nwant:\n%s", i, got, first)
		}
	}
}
