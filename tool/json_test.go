package tool

import (
	"bytes"
	"context"
	"testing"
)

func TestNewJSONToolOutputDeterministic(t *testing.T) {
	type in struct{}
	type out struct {
		Data map[string]any `json:"data"`
	}

	tl := NewJSONTool("test", "test tool", func(ctx context.Context, _ *in) (*out, error) {
		return &out{
			Data: map[string]any{
				"zeta":  1,
				"alpha": 2,
				"mid": map[string]any{
					"k3": "v3",
					"k1": "v1",
					"k2": "v2",
				},
			},
		}, nil
	})

	want := []byte(`{"data":{"alpha":2,"mid":{"k1":"v1","k2":"v2","k3":"v3"},"zeta":1}}`)
	for i := range 50 {
		got, err := tl.Call(t.Context(), nil)
		if err != nil {
			t.Fatalf("iteration %d: Call failed: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("iteration %d: got %s, want %s", i, got, want)
		}
	}
}
