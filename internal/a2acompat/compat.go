// Package a2acompat holds A2A protocol compatibility constants and agent card
// parsing helpers shared between the outbound A2A client (tool/a2a) and the
// inbound A2A server (a2aserver).
package a2acompat

import (
	"cmp"
	"encoding/json/v2"
	"slices"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
)

// LegacyAgentCardPath is the A2A v0.3 well-known agent card endpoint path.
const LegacyAgentCardPath = "/.well-known/agent.json"

// NewCompatCardParser returns an agentcard.Parser that accepts both A2A v1.0
// and v0.3 agent cards. Per the v0.3 spec, if a card specifies "url" without
// "preferredTransport", a primary JSON-RPC interface is synthesized.
func NewCompatCardParser() agentcard.Parser {
	base := a2av0.NewAgentCardParser()
	return func(body []byte) (*a2acore.AgentCard, error) {
		card, err := base(body)
		if err != nil {
			return nil, err
		}
		var legacy struct {
			URL                 string                  `json:"url"`
			PreferredTransport  string                  `json:"preferredTransport"`
			ProtocolVersion     a2acore.ProtocolVersion `json:"protocolVersion"`
			SupportedInterfaces []any                   `json:"supportedInterfaces"`
		}
		if err := json.Unmarshal(body, &legacy); err == nil && len(legacy.SupportedInterfaces) == 0 && legacy.URL != "" && legacy.PreferredTransport == "" {
			hasPrimary := slices.ContainsFunc(card.SupportedInterfaces, func(iface *a2acore.AgentInterface) bool {
				return iface != nil && iface.URL == legacy.URL
			})
			if !hasPrimary {
				card.SupportedInterfaces = slices.Insert(card.SupportedInterfaces, 0, &a2acore.AgentInterface{
					URL:             legacy.URL,
					ProtocolBinding: a2acore.TransportProtocolJSONRPC,
					ProtocolVersion: cmp.Or(legacy.ProtocolVersion, a2av0.Version),
				})
			}
		}
		return card, nil
	}
}
