package mcp

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFormatCallToolResultDeterministic(t *testing.T) {
	tests := []struct {
		name string
		res  *mcp.CallToolResult
		want string
	}{
		{
			name: "structured content",
			res: &mcp.CallToolResult{
				StructuredContent: map[string]any{
					"zeta":   1,
					"alpha":  2,
					"nested": map[string]any{"c": 3, "a": 1, "b": 2},
				},
			},
			want: `{"alpha":2,"nested":{"a":1,"b":2,"c":3},"zeta":1}`,
		},
		{
			name: "non-text content with meta",
			res: &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						MIMEType: "image/png",
						Data:     []byte("abc"),
						Meta:     mcp.Meta{"zeta": "z", "alpha": "a", "mid": "m"},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = formatCallToolResult(tc.res)
			}
			for i := range 50 {
				if got := formatCallToolResult(tc.res); got != want {
					t.Fatalf("iteration %d: got %s, want %s", i, got, want)
				}
			}
		})
	}
}
