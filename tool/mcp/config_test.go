package mcp

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFormatCallToolResultDeterministic(t *testing.T) {
	t.Run("structured content", func(t *testing.T) {
		res := &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"zeta":  1,
				"alpha": 2,
				"nested": map[string]any{
					"c": 3,
					"a": 1,
					"b": 2,
				},
			},
		}
		want := `{"alpha":2,"nested":{"a":1,"b":2,"c":3},"zeta":1}`
		for i := range 50 {
			if got := formatCallToolResult(res); got != want {
				t.Fatalf("iteration %d: got %s, want %s", i, got, want)
			}
		}
	})

	t.Run("non-text content with meta", func(t *testing.T) {
		res := &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.ImageContent{
					MIMEType: "image/png",
					Data:     []byte("abc"),
					Meta: mcp.Meta{
						"zeta":  "z",
						"alpha": "a",
						"mid":   "m",
					},
				},
			},
		}
		first := formatCallToolResult(res)
		for i := range 50 {
			if got := formatCallToolResult(res); got != first {
				t.Fatalf("iteration %d: non-deterministic output:\ngot:  %s\nwant: %s", i, got, first)
			}
		}
	})
}
