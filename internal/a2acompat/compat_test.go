package a2acompat

import (
	"testing"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
)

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
