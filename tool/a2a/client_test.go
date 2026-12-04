package a2a

import (
	"net/http"
	"net/url"
	"testing"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
)

func TestFilterSafeInterfaces(t *testing.T) {
	t.Run("accepts schemeless gRPC host:port on matching host", func(t *testing.T) {
		card := &a2acore.AgentCard{
			SupportedInterfaces: []*a2acore.AgentInterface{
				{URL: "localhost:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "evil.example.com:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
			},
		}
		if err := filterSafeInterfaces("http://localhost:8080", card); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != "localhost:50051" {
			t.Fatalf("got interfaces %+v, want only localhost:50051", card.SupportedInterfaces)
		}
	})

	t.Run("accepts file:// local card", func(t *testing.T) {
		card := &a2acore.AgentCard{
			SupportedInterfaces: []*a2acore.AgentInterface{
				{URL: "http://127.0.0.1:8080/a2a", ProtocolBinding: a2acore.TransportProtocolJSONRPC},
				{URL: "javascript:alert(1)", ProtocolBinding: a2acore.TransportProtocolJSONRPC},
			},
		}
		if err := filterSafeInterfaces("file:///tmp/card.json", card); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != "http://127.0.0.1:8080/a2a" {
			t.Fatalf("got interfaces %+v", card.SupportedInterfaces)
		}
	})

	t.Run("requireTLS rejects plaintext http, grpc, and loopback schemeless gRPC", func(t *testing.T) {
		cases := []struct {
			name   string
			rawURL string
			ifaces []*a2acore.AgentInterface
		}{
			{
				name:   "https rejects http and grpc",
				rawURL: "https://agent.example.com",
				ifaces: []*a2acore.AgentInterface{
					{URL: "http://agent.example.com/a2a", ProtocolBinding: a2acore.TransportProtocolJSONRPC},
					{URL: "grpc://agent.example.com:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				},
			},
			{
				name:   "https rejects loopback schemeless gRPC localhost",
				rawURL: "https://localhost:8443",
				ifaces: []*a2acore.AgentInterface{
					{URL: "localhost:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				},
			},
			{
				name:   "https rejects loopback schemeless gRPC 127.0.0.1",
				rawURL: "https://127.0.0.1:8443",
				ifaces: []*a2acore.AgentInterface{
					{URL: "127.0.0.1:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				},
			},
			{
				name:   "https rejects loopback schemeless gRPC [::1]",
				rawURL: "https://[::1]:8443",
				ifaces: []*a2acore.AgentInterface{
					{URL: "[::1]:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				card := &a2acore.AgentCard{SupportedInterfaces: tc.ifaces}
				if err := filterSafeInterfaces(tc.rawURL, card); err == nil {
					t.Fatalf("expected error rejecting all plaintext interfaces for %s, got interfaces %+v", tc.rawURL, card.SupportedInterfaces)
				}
			})
		}
	})

	t.Run("accepts schemeless gRPC on non-loopback https", func(t *testing.T) {
		card := &a2acore.AgentCard{
			SupportedInterfaces: []*a2acore.AgentInterface{
				{URL: "agent.example.com:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "http://agent.example.com/a2a", ProtocolBinding: a2acore.TransportProtocolJSONRPC},
			},
		}
		if err := filterSafeInterfaces("https://agent.example.com", card); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != "agent.example.com:50051" {
			t.Fatalf("got interfaces %+v, want only agent.example.com:50051", card.SupportedInterfaces)
		}
	})

	t.Run("rejects unix socket and invalid schemeless gRPC targets on file:// card", func(t *testing.T) {
		card := &a2acore.AgentCard{
			SupportedInterfaces: []*a2acore.AgentInterface{
				{URL: "unix:/var/run/docker.sock", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "dns:foo", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "example.com:50051/evil", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "example.com:0", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "example.com:65536", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "example.com:+443", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "bad/host:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "bad host:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "bad\nhost:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
				{URL: "valid.example.com:50051", ProtocolBinding: a2acore.TransportProtocolGRPC},
			},
		}
		if err := filterSafeInterfaces("file:///tmp/card.json", card); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != "valid.example.com:50051" {
			t.Fatalf("got interfaces %+v, want only valid.example.com:50051", card.SupportedInterfaces)
		}
	})

	t.Run("returns error when all interfaces are rejected", func(t *testing.T) {
		card := &a2acore.AgentCard{
			SupportedInterfaces: []*a2acore.AgentInterface{
				{URL: "https://evil.example.com/a2a", ProtocolBinding: a2acore.TransportProtocolJSONRPC},
				{URL: "unix:/var/run/docker.sock", ProtocolBinding: a2acore.TransportProtocolGRPC},
			},
		}
		if err := filterSafeInterfaces("https://good.example.com", card); err == nil {
			t.Fatal("expected error when all interfaces are rejected, got nil")
		}
	})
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

	t.Run("allows same-host redirect and http-to-https upgrade", func(t *testing.T) {
		via := []*http.Request{mustReq("http://example.com/a")}
		if err := safeRedirectPolicy(mustReq("https://EXAMPLE.COM/b"), via); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects cross-host redirect", func(t *testing.T) {
		via := []*http.Request{mustReq("https://agent.example.com/.well-known/agent-card.json")}
		if err := safeRedirectPolicy(mustReq("https://evil.example.com/card.json"), via); err == nil {
			t.Fatal("expected cross-host redirect to be rejected")
		}
	})

	t.Run("rejects https to http downgrade", func(t *testing.T) {
		via := []*http.Request{mustReq("https://agent.example.com/.well-known/agent-card.json")}
		if err := safeRedirectPolicy(mustReq("http://agent.example.com/card.json"), via); err == nil {
			t.Fatal("expected https->http downgrade redirect to be rejected")
		}
	})

	t.Run("rejects non-http(s) redirect scheme", func(t *testing.T) {
		via := []*http.Request{mustReq("http://agent.example.com/a")}
		if err := safeRedirectPolicy(mustReq("file:///etc/passwd"), via); err == nil {
			t.Fatal("expected file:// redirect to be rejected")
		}
	})

	t.Run("rejects redirect chain after 10 hops", func(t *testing.T) {
		via := make([]*http.Request, 10)
		for i := range via {
			via[i] = mustReq("https://agent.example.com/hop")
		}
		if err := safeRedirectPolicy(mustReq("https://agent.example.com/hop11"), via); err == nil {
			t.Fatal("expected redirect chain >= 10 to be rejected")
		}
	})
}
