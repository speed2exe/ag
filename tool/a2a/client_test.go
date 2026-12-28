package a2a

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
)

func TestFilterSafeInterfaces(t *testing.T) {
	const (
		grpc     = a2acore.TransportProtocolGRPC
		jsonrpc  = a2acore.TransportProtocolJSONRPC
		httpjson = a2acore.TransportProtocolHTTPJSON
	)
	iface := func(rawURL string, binding a2acore.TransportProtocol) *a2acore.AgentInterface {
		return &a2acore.AgentInterface{URL: rawURL, ProtocolBinding: binding}
	}

	tests := []struct {
		name    string
		rawURL  string
		in      []*a2acore.AgentInterface
		want    []*a2acore.AgentInterface
		wantErr bool
	}{
		{
			name:   "accepts schemeless gRPC host:port on matching host",
			rawURL: "http://localhost:8080",
			in:     []*a2acore.AgentInterface{iface("localhost:50051", grpc), iface("evil.example.com:50051", grpc)},
			want:   []*a2acore.AgentInterface{iface("localhost:50051", grpc)},
		},
		{
			name:   "accepts file:// local card",
			rawURL: "file:///tmp/card.json",
			in:     []*a2acore.AgentInterface{iface("http://127.0.0.1:8080/a2a", jsonrpc), iface("javascript:alert(1)", jsonrpc)},
			want:   []*a2acore.AgentInterface{iface("http://127.0.0.1:8080/a2a", jsonrpc)},
		},
		{
			name:    "https rejects http and grpc",
			rawURL:  "https://agent.example.com",
			in:      []*a2acore.AgentInterface{iface("http://agent.example.com/a2a", jsonrpc), iface("grpc://agent.example.com:50051", grpc)},
			wantErr: true,
		},
		{
			name:    "https rejects loopback schemeless gRPC localhost",
			rawURL:  "https://localhost:8443",
			in:      []*a2acore.AgentInterface{iface("localhost:50051", grpc)},
			wantErr: true,
		},
		{
			name:    "https rejects loopback schemeless gRPC 127.0.0.1",
			rawURL:  "https://127.0.0.1:8443",
			in:      []*a2acore.AgentInterface{iface("127.0.0.1:50051", grpc)},
			wantErr: true,
		},
		{
			name:    "https rejects loopback schemeless gRPC [::1]",
			rawURL:  "https://[::1]:8443",
			in:      []*a2acore.AgentInterface{iface("[::1]:50051", grpc)},
			wantErr: true,
		},
		{
			name:   "accepts schemeless gRPC on non-loopback https",
			rawURL: "https://agent.example.com",
			in:     []*a2acore.AgentInterface{iface("agent.example.com:50051", grpc), iface("http://agent.example.com/a2a", jsonrpc)},
			want:   []*a2acore.AgentInterface{iface("agent.example.com:50051", grpc)},
		},
		{
			name:   "rejects unix socket and invalid schemeless gRPC targets on file:// card",
			rawURL: "file:///tmp/card.json",
			in: []*a2acore.AgentInterface{
				iface("unix:/var/run/docker.sock", grpc),
				iface("dns:foo", grpc),
				iface("example.com:50051/evil", grpc),
				iface("example.com:0", grpc),
				iface("example.com:65536", grpc),
				iface("example.com:+443", grpc),
				iface("bad/host:50051", grpc),
				iface("bad host:50051", grpc),
				iface("bad\nhost:50051", grpc),
				iface("valid.example.com:50051", grpc),
			},
			want: []*a2acore.AgentInterface{iface("valid.example.com:50051", grpc)},
		},
		{
			name:    "returns error when all interfaces are rejected",
			rawURL:  "https://good.example.com",
			in:      []*a2acore.AgentInterface{iface("https://evil.example.com/a2a", jsonrpc), iface("unix:/var/run/docker.sock", grpc)},
			wantErr: true,
		},
		{
			name:   "rejects grpc/grpcs schemes for non-gRPC bindings while allowing http/https for gRPC",
			rawURL: "http://agent.example.com",
			in: []*a2acore.AgentInterface{
				iface("grpc://agent.example.com:50051", jsonrpc),
				iface("grpcs://agent.example.com:50051", httpjson),
				iface("grpc://agent.example.com:50051", grpc),
				iface("grpcs://agent.example.com:50052", grpc),
				iface("http://agent.example.com:50053", grpc),
				iface("https://agent.example.com:50054", grpc),
			},
			want: []*a2acore.AgentInterface{
				iface("grpc://agent.example.com:50051", grpc),
				iface("grpcs://agent.example.com:50052", grpc),
				iface("http://agent.example.com:50053", grpc),
				iface("https://agent.example.com:50054", grpc),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			card := &a2acore.AgentCard{SupportedInterfaces: slices.Clone(tc.in)}
			err := filterSafeInterfaces(tc.rawURL, card)
			if (err != nil) != tc.wantErr {
				t.Fatalf("filterSafeInterfaces(%q) err = %v, wantErr = %v (ifaces=%+v)", tc.rawURL, err, tc.wantErr, card.SupportedInterfaces)
			}
			if !tc.wantErr && !slices.EqualFunc(card.SupportedInterfaces, tc.want, func(a, b *a2acore.AgentInterface) bool { return *a == *b }) {
				t.Fatalf("got interfaces %+v, want %+v", card.SupportedInterfaces, tc.want)
			}
		})
	}
}

func TestResolveClient(t *testing.T) {
	c1, c2 := new(a2aclient.Client), new(a2aclient.Client)
	clients := &Clients{
		agents: []*agent{
			{
				URL: "https://one.example.com/",
				Card: &a2acore.AgentCard{
					Name:                " Alpha ",
					SupportedInterfaces: []*a2acore.AgentInterface{{URL: "https://one.example.com/rpc/"}},
				},
				client: c1,
			},
			{
				URL:    "https://two.example.com",
				Card:   &a2acore.AgentCard{Name: "Beta"},
				client: c2,
			},
		},
	}

	for _, tc := range []struct {
		target string
		want   *a2aclient.Client
	}{
		{"https://one.example.com", c1},
		{" https://one.example.com/rpc ", c1},
		{"Alpha", c1},
		{"Beta", c2},
	} {
		got, err := clients.resolveClient(tc.target)
		if err != nil || got != tc.want {
			t.Fatalf("resolveClient(%q) = (%p, %v), want (%p, nil)", tc.target, got, err, tc.want)
		}
	}

	clients.agents[1].Card.Name = "Alpha"
	if _, err := clients.resolveClient("Alpha"); err == nil {
		t.Fatal("expected ambiguity error for duplicate agent name, got nil")
	}
	if _, err := clients.resolveClient("   "); err == nil {
		t.Fatal("expected error for blank target, got nil")
	}
}

func TestNewToolListTasksUnmarshal(t *testing.T) {
	clients := &Clients{
		agents: []*agent{{
			URL:    "https://agent.example.com",
			Card:   &a2acore.AgentCard{Name: "Test"},
			client: new(a2aclient.Client),
		}},
	}
	var gotReq a2acore.ListTasksRequest
	tl := newTool(clients, "list_tasks", "list tasks",
		func(_ *a2aclient.Client, _ context.Context, req *a2acore.ListTasksRequest) (*a2acore.ListTasksResponse, error) {
			gotReq = *req
			return &a2acore.ListTasksResponse{}, nil
		})

	if _, err := tl.Call(t.Context(), []byte(`{"agent_url":"https://agent.example.com","contextId":"ctx-1","status":"TASK_STATE_WORKING","pageSize":10}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotReq.ContextID != "ctx-1" || gotReq.Status != a2acore.TaskStateWorking || gotReq.PageSize != 10 {
		t.Fatalf("got req %+v, want contextId=ctx-1 status=TASK_STATE_WORKING pageSize=10", gotReq)
	}
}

func TestSafeRedirectPolicy(t *testing.T) {
	mustReq := func(raw string) *http.Request {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse url %q: %v", raw, err)
		}
		return &http.Request{URL: u}
	}

	tests := []struct {
		name    string
		via     []string
		target  string
		wantErr bool
	}{
		{"allows same-host redirect and http-to-https upgrade", []string{"http://example.com/a"}, "https://EXAMPLE.COM/b", false},
		{"rejects cross-host redirect", []string{"https://agent.example.com/.well-known/agent-card.json"}, "https://evil.example.com/card.json", true},
		{"rejects https to http downgrade", []string{"https://agent.example.com/.well-known/agent-card.json"}, "http://agent.example.com/card.json", true},
		{"rejects non-http(s) redirect scheme", []string{"http://agent.example.com/a"}, "file:///etc/passwd", true},
		{"rejects redirect chain after 10 hops", slices.Repeat([]string{"https://agent.example.com/hop"}, 10), "https://agent.example.com/hop11", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			via := make([]*http.Request, len(tc.via))
			for i, raw := range tc.via {
				via[i] = mustReq(raw)
			}
			if err := safeRedirectPolicy(mustReq(tc.target), via); (err != nil) != tc.wantErr {
				t.Fatalf("safeRedirectPolicy err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestParseAgentCard(t *testing.T) {
	tests := []struct {
		name string
		body string
		want a2acore.AgentInterface
	}{
		{
			name: "dual v1.0 and v0.3 card preserves supportedInterfaces without synthesizing",
			body: `{
				"name": "dual-agent",
				"url": "https://example.com/v0/jsonrpc",
				"supportedInterfaces": [
					{"url": "https://example.com/jsonrpc", "protocolBinding": "JSONRPC", "protocolVersion": "1.0"}
				]
			}`,
			want: a2acore.AgentInterface{
				URL:             "https://example.com/jsonrpc",
				ProtocolBinding: a2acore.TransportProtocolJSONRPC,
				ProtocolVersion: a2acore.Version,
			},
		},
		{
			name: "legacy v0.3 card without preferredTransport synthesizes JSON-RPC interface",
			body: `{"name": "legacy-agent", "url": "https://example.com/v0/jsonrpc"}`,
			want: a2acore.AgentInterface{
				URL:             "https://example.com/v0/jsonrpc",
				ProtocolBinding: a2acore.TransportProtocolJSONRPC,
				ProtocolVersion: a2av0.Version,
			},
		},
		{
			name: "legacy v0.3 card with empty supportedInterfaces and mention in description",
			body: `{"name": "legacy-agent", "description": "no supportedInterfaces yet", "url": "https://example.com/v0/jsonrpc", "supportedInterfaces": []}`,
			want: a2acore.AgentInterface{
				URL:             "https://example.com/v0/jsonrpc",
				ProtocolBinding: a2acore.TransportProtocolJSONRPC,
				ProtocolVersion: a2av0.Version,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			card, err := ParseAgentCard([]byte(tc.body))
			if err != nil {
				t.Fatalf("ParseAgentCard failed: %v", err)
			}
			if len(card.SupportedInterfaces) != 1 || *card.SupportedInterfaces[0] != tc.want {
				t.Fatalf("SupportedInterfaces = %+v, want [%+v]", card.SupportedInterfaces, tc.want)
			}
		})
	}
}

func TestParseInterfaceEndpointAuthorityAndPortValidation(t *testing.T) {
	const (
		grpc    = a2acore.TransportProtocolGRPC
		jsonrpc = a2acore.TransportProtocolJSONRPC
	)
	for _, tc := range []struct {
		raw      string
		protocol a2acore.TransportProtocol
		wantOK   bool
	}{
		{"grpc://agent.example.com:50051", grpc, true},
		{"https://agent.example.com:50051/", grpc, true},
		{"grpc://user:pass@agent.example.com:50051", grpc, false},
		{"grpc://agent.example.com:50051/evil", grpc, false},
		{"grpc://agent.example.com:50051?a=1", grpc, false},
		{"grpc://agent.example.com:0", grpc, false},
		{"grpc://agent.example.com:65536", grpc, false},
		{"https://agent.example.com:0/rpc", jsonrpc, false},
		{"https://agent.example.com:65536/rpc", jsonrpc, false},
		{"https://agent.example.com:8443/rpc?x=1", jsonrpc, true},
	} {
		_, ok := parseInterfaceEndpoint(tc.raw, tc.protocol)
		if ok != tc.wantOK {
			t.Errorf("parseInterfaceEndpoint(%q, %q) ok=%v, want %v", tc.raw, tc.protocol, ok, tc.wantOK)
		}
	}
}

func TestResolveCardFallbackOnlyOn404Or405(t *testing.T) {
	for _, tc := range []struct {
		name         string
		primaryCode  int
		wantFallback bool
	}{
		{"falls back on 404", http.StatusNotFound, true},
		{"falls back on 405", http.StatusMethodNotAllowed, true},
		{"does not fall back on 500", http.StatusInternalServerError, false},
		{"does not fall back on 401", http.StatusUnauthorized, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacyHits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case LegacyAgentCardPath:
					legacyHits++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"legacy","url":"http://127.0.0.1/rpc"}`))
				default:
					http.Error(w, "nope", tc.primaryCode)
				}
			}))
			defer srv.Close()

			resolver := &agentcard.Resolver{Client: srv.Client(), CardParser: ParseAgentCard}
			card, err := resolveCard(t.Context(), resolver, srv.URL)
			if tc.wantFallback {
				if err != nil || card == nil || card.Name != "legacy" || legacyHits != 1 {
					t.Fatalf("got card=%v err=%v legacyHits=%d, want legacy card with 1 fallback hit", card, err, legacyHits)
				}
			} else {
				if err == nil || legacyHits != 0 {
					t.Fatalf("got card=%v err=%v legacyHits=%d, want error with 0 fallback hits", card, err, legacyHits)
				}
			}
		})
	}
}
