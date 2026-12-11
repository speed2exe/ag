package mcp

import (
	"context"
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

func TestConvertGoSDKToolArguments(t *testing.T) {
	ct, st := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	var gotArgs string
	srv.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gotArgs = string(req.Params.Arguments)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: gotArgs}}}, nil
	})
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "ag", Version: "1.0.0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	tl, err := convertGoSDKTool(cs, "srv", &mcp.Tool{Name: "echo"})
	if err != nil {
		t.Fatalf("convertGoSDKTool: %v", err)
	}

	for _, tc := range []struct {
		args string
		want string
	}{
		{"", "{}"},
		{"  null ", "{}"},
		{`{"n":9007199254740993}`, `{"n":9007199254740993}`},
	} {
		out, err := tl.Call(t.Context(), []byte(tc.args))
		if err != nil {
			t.Fatalf("Call(%q) error: %v", tc.args, err)
		}
		if string(out) != tc.want {
			t.Fatalf("Call(%q) = %q, want %q", tc.args, out, tc.want)
		}
	}

	for _, bad := range []string{"[]", `"str"`, "{bad"} {
		if _, err := tl.Call(t.Context(), []byte(bad)); err == nil {
			t.Fatalf("Call(%q) expected error, got nil", bad)
		}
	}
}
