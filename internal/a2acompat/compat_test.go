package a2acompat

import (
	"testing"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
)

func TestNewCompatCardParser(t *testing.T) {
	parse := NewCompatCardParser()

	t.Run("dual v1.0 and v0.3 card preserves supportedInterfaces without synthesizing", func(t *testing.T) {
		body := []byte(`{
			"name": "dual-agent",
			"url": "https://example.com/v0/jsonrpc",
			"supportedInterfaces": [
				{
					"url": "https://example.com/jsonrpc",
					"protocolBinding": "JSONRPC",
					"protocolVersion": "1.0"
				}
			]
		}`)
		card, err := parse(body)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 {
			t.Fatalf("SupportedInterfaces len = %d, want 1: %+v", len(card.SupportedInterfaces), card.SupportedInterfaces)
		}
		iface := card.SupportedInterfaces[0]
		if iface.URL != "https://example.com/jsonrpc" || iface.ProtocolVersion != a2acore.Version {
			t.Fatalf("unexpected interface = %+v", iface)
		}
	})

	t.Run("legacy v0.3 card without preferredTransport synthesizes JSON-RPC interface", func(t *testing.T) {
		body := []byte(`{
			"name": "legacy-agent",
			"url": "https://example.com/v0/jsonrpc"
		}`)
		card, err := parse(body)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if len(card.SupportedInterfaces) != 1 {
			t.Fatalf("SupportedInterfaces len = %d, want 1: %+v", len(card.SupportedInterfaces), card.SupportedInterfaces)
		}
		iface := card.SupportedInterfaces[0]
		if iface.URL != "https://example.com/v0/jsonrpc" ||
			iface.ProtocolBinding != a2acore.TransportProtocolJSONRPC ||
			iface.ProtocolVersion != a2av0.Version {
			t.Fatalf("unexpected synthesized interface = %+v", iface)
		}
	})
}
