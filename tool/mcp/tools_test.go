package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	tl, err := convertTool(cs, "srv", &mcp.Tool{Name: "echo"})
	if err != nil {
		t.Fatalf("convertTool: %v", err)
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

func TestURLRoundTripperValidationAndHeaders(t *testing.T) {
	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	rt := &urlRoundTripper{
		baseHost: u.Hostname(),
		headers: map[string]string{
			"Authorization": "Bearer secret",
			"Accept":        "application/json",
		},
	}

	// Same-host request succeeds, injects missing headers, and preserves existing ones.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/rpc", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("same-host RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	if gotAuth != "Bearer secret" || gotAccept != "text/event-stream" {
		t.Fatalf("headers = (Authorization=%q, Accept=%q), want (Bearer secret, text/event-stream)", gotAuth, gotAccept)
	}

	// Reject cross-host, cross-port, disallowed scheme, and HTTPS->HTTP downgrade.
	httpsRT := &urlRoundTripper{baseHost: u.Hostname(), requireTLS: true}
	portRT := &urlRoundTripper{baseHost: u.Hostname(), basePort: effectivePort(u)}
	for _, tc := range []struct {
		name string
		rt   *urlRoundTripper
		raw  string
	}{
		{"cross-host", rt, "http://evil.example/rpc"},
		{"cross-port", portRT, "http://" + u.Hostname() + ":1/rpc"},
		{"file scheme", rt, "file:///etc/passwd"},
		{"https downgrade", httpsRT, srv.URL + "/rpc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.raw, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if _, err := tc.rt.RoundTrip(r); err == nil {
				t.Fatalf("expected error for %s (%s)", tc.name, tc.raw)
			}
		})
	}
}
