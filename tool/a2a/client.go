// Package a2a discovers remote Agent2Agent (A2A) servers, manages protocol
// clients (JSON-RPC, HTTP+JSON, gRPC, and v0.3 fallback), and exposes A2A
// operations as a2a_-prefixed agent tools.
package a2a

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2agrpcv0 "github.com/a2aproject/a2a-go/v2/a2agrpc/v0"
	a2agrpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/speed2exe/ag/tool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

type agent struct {
	URL       string             `json:"url"`
	Card      *a2acore.AgentCard `json:"agent_card"`
	client    *a2aclient.Client
	normURL   string
	ifaceURLs []string
}

// Clients manages a collection of initialized A2A agent clients.
type Clients struct {
	agents     []*agent
	httpClient *http.Client
	tools      []*tool.Tool
	closeOnce  sync.Once
}

func normalizeURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// New resolves agent cards and initializes A2A clients for each configured URL.
// Failed URLs emit warnings via log and are skipped.
func New(ctx context.Context, log func(string), urls []string) *Clients {
	seen := make(map[string]bool, len(urls))
	unique := make([]string, 0, len(urls))
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if norm := normalizeURL(u); norm != "" && !seen[norm] {
			seen[norm] = true
			unique = append(unique, u)
		}
	}
	if len(unique) == 0 {
		return &Clients{}
	}

	const a2aDiscoveryTimeout = 30 * time.Second
	httpClient := newHTTPClient()
	resolver := &agentcard.Resolver{
		Client:     httpClient,
		CardParser: ParseAgentCard,
	}
	factory := newClientFactory(httpClient)

	results := make([]*agent, len(unique))
	logs := make([]string, len(unique))
	var wg sync.WaitGroup
	for i, rawURL := range unique {
		wg.Go(func() {
			cardCtx, cancel := context.WithTimeout(ctx, a2aDiscoveryTimeout)
			defer cancel()
			card, err := resolveCard(cardCtx, resolver, rawURL)
			if err != nil {
				logs[i] = fmt.Sprintf("warning: failed to resolve A2A agent card %q: %v; skipping\n", rawURL, err)
				return
			}
			if err := filterSafeInterfaces(rawURL, card); err != nil {
				logs[i] = fmt.Sprintf("warning: rejecting A2A agent card %q: %v; skipping\n", rawURL, err)
				return
			}
			client, err := factory.CreateFromCard(cardCtx, card)
			if err != nil {
				logs[i] = fmt.Sprintf("warning: failed to create A2A client for %q (%s): %v; skipping\n", rawURL, card.Name, err)
				return
			}
			ifaceURLs := make([]string, 0, len(card.SupportedInterfaces))
			for _, iface := range card.SupportedInterfaces {
				if iface != nil {
					ifaceURLs = append(ifaceURLs, normalizeURL(iface.URL))
				}
			}
			results[i] = &agent{URL: rawURL, Card: card, client: client, normURL: normalizeURL(rawURL), ifaceURLs: ifaceURLs}
			logs[i] = fmt.Sprintf("loaded A2A agent %q from %s (%d skills)\n", card.Name, rawURL, len(card.Skills))
		})
	}
	wg.Wait()

	c := &Clients{httpClient: httpClient}
	for i, a := range results {
		if log != nil && logs[i] != "" {
			log(logs[i])
		}
		if a != nil {
			c.agents = append(c.agents, a)
		}
	}
	if len(c.agents) > 0 {
		c.tools = c.buildTools()
	} else {
		httpClient.CloseIdleConnections()
		c.httpClient = nil
	}
	return c
}

// Close destroys all underlying A2A client transports. Close is safe to call
// multiple times.
func (c *Clients) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		for _, a := range c.agents {
			if a.client != nil {
				_ = a.client.Destroy()
			}
		}
		if c.httpClient != nil {
			c.httpClient.CloseIdleConnections()
		}
	})
}

// BuildInstructions returns a system prompt fragment containing all resolved A2A agent cards.
func (c *Clients) BuildInstructions() string {
	if c == nil || len(c.agents) == 0 {
		return ""
	}
	bs, err := json.Marshal(c.agents, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return "You have access to the following A2A (Agent2Agent) remote agents. " +
		"Use the a2a_* tools with the agent's url to interact with them.\n" + string(bs)
}

func (c *Clients) resolveClient(target string) (*a2aclient.Client, error) {
	if c == nil || len(c.agents) == 0 {
		return nil, errors.New("no A2A agents configured")
	}

	trimmed := strings.TrimSpace(target)
	key := normalizeURL(trimmed)

	var ifaceMatch, nameMatch *agent
	nameMatches := 0
	for _, a := range c.agents {
		if key != "" {
			if cmp.Or(a.normURL, normalizeURL(a.URL)) == key {
				return a.client, nil
			}
			if ifaceMatch == nil && (slices.Contains(a.ifaceURLs, key) || (len(a.ifaceURLs) == 0 && slices.ContainsFunc(a.Card.SupportedInterfaces, func(iface *a2acore.AgentInterface) bool {
				return iface != nil && normalizeURL(iface.URL) == key
			}))) {
				ifaceMatch = a
			}
		}
		if name := strings.TrimSpace(a.Card.Name); name != "" && name == trimmed {
			nameMatch = a
			nameMatches++
		}
	}
	if ifaceMatch != nil {
		return ifaceMatch.client, nil
	}
	if nameMatches > 1 {
		return nil, fmt.Errorf("A2A agent name %q is ambiguous; specify one of: %s", target, c.summary())
	}
	if nameMatch != nil {
		return nameMatch.client, nil
	}
	return nil, fmt.Errorf("unknown A2A agent %q; available agents: %s", target, c.summary())
}

func (c *Clients) summary() string {
	parts := make([]string, 0, len(c.agents))
	for _, a := range c.agents {
		if a.Card.Name != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", a.URL, a.Card.Name))
		} else {
			parts = append(parts, a.URL)
		}
	}
	return strings.Join(parts, ", ")
}

// LegacyAgentCardPath is the A2A v0.3 well-known agent card path.
const LegacyAgentCardPath = "/.well-known/agent.json"

var baseCardParser = a2av0.NewAgentCardParser()

// ParseAgentCard parses both A2A v1.0 and v0.3 agent cards. Per the v0.3 spec,
// if a card specifies "url" without "preferredTransport", a primary JSON-RPC
// interface is synthesized.
func ParseAgentCard(body []byte) (*a2acore.AgentCard, error) {
	card, err := baseCardParser(body)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(body, []byte(`"url"`)) && !bytes.Contains(body, []byte(`"supportedInterfaces"`)) {
		var legacy struct {
			URL                 string                  `json:"url"`
			PreferredTransport  string                  `json:"preferredTransport"`
			ProtocolVersion     a2acore.ProtocolVersion `json:"protocolVersion"`
			SupportedInterfaces []jsontext.Value        `json:"supportedInterfaces"`
		}
		if err := json.Unmarshal(body, &legacy); err == nil && len(legacy.SupportedInterfaces) == 0 && legacy.URL != "" && legacy.PreferredTransport == "" {
			card.SupportedInterfaces = slices.Insert(card.SupportedInterfaces, 0, &a2acore.AgentInterface{
				URL:             legacy.URL,
				ProtocolBinding: a2acore.TransportProtocolJSONRPC,
				ProtocolVersion: cmp.Or(legacy.ProtocolVersion, a2av0.Version),
			})
		}
	}
	return card, nil
}

func resolveCard(ctx context.Context, resolver *agentcard.Resolver, rawURL string) (*a2acore.AgentCard, error) {
	card, err := resolver.Resolve(ctx, rawURL)
	if err == nil {
		return card, nil
	}
	// Fallback to the v0.3 well-known path (/.well-known/agent.json) only when
	// the v1.0 well-known endpoint returns 404/405 on a base URL.
	statusErr, ok := errors.AsType[*agentcard.ErrStatusNotOK](err)
	if !ok || (statusErr.StatusCode != http.StatusNotFound && statusErr.StatusCode != http.StatusMethodNotAllowed) {
		return nil, err
	}
	if u, parseErr := url.Parse(rawURL); parseErr == nil && (u.Path == "" || u.Path == "/") {
		if legacyCard, legacyErr := resolver.Resolve(ctx, rawURL, agentcard.WithPath(LegacyAgentCardPath)); legacyErr == nil {
			return legacyCard, nil
		}
	}
	return nil, err
}

func newHTTPClient() *http.Client {
	// Use ResponseHeaderTimeout instead of http.Client.Timeout so long-lived
	// requests are bounded by context cancellation rather than a fixed timeout.
	httpClient := &http.Client{
		CheckRedirect: safeRedirectPolicy,
	}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport := dt.Clone()
		transport.ResponseHeaderTimeout = 3 * time.Minute
		httpClient.Transport = transport
	}
	return httpClient
}

func newClientFactory(httpClient *http.Client) *a2aclient.Factory {
	return a2aclient.NewFactory(
		a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2acore.TransportProtocol{
				a2acore.TransportProtocolJSONRPC,
				a2acore.TransportProtocolHTTPJSON,
				a2acore.TransportProtocolGRPC,
			},
		}),
		a2aclient.WithJSONRPCTransport(httpClient),
		a2aclient.WithRESTTransport(httpClient),
		a2av0.WithJSONRPCTransport(a2av0.JSONRPCTransportConfig{Client: httpClient}),
		a2av0.WithRESTTransport(a2av0.RESTTransportConfig{Client: httpClient}),
		a2aclient.WithTransport(a2acore.TransportProtocolGRPC, grpcTransportFactory(a2agrpcv1.NewGRPCTransport)),
		a2aclient.WithCompatTransport(a2av0.Version, a2acore.TransportProtocolGRPC, grpcTransportFactory(a2agrpcv0.NewGRPCTransport)),
	)
}

// safeRedirectPolicy restricts HTTP redirects to at most 10 hops on the same
// hostname and rejects non-HTTP(S) schemes and HTTPS-to-HTTP downgrades.
func safeRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
	}
	if len(via) > 0 {
		orig, prev := via[0].URL, via[len(via)-1].URL
		if strings.EqualFold(prev.Scheme, "https") && scheme != "https" {
			return fmt.Errorf("disallowed redirect scheme downgrade to %q", req.URL.Scheme)
		}
		if !strings.EqualFold(req.URL.Hostname(), orig.Hostname()) {
			return fmt.Errorf("disallowed cross-host redirect from %q to %q", orig.Hostname(), req.URL.Hostname())
		}
	}
	return nil
}

func grpcTransportFactory(newTransport func(*grpc.ClientConn) a2aclient.Transport) a2aclient.TransportFactory {
	return a2aclient.TransportFactoryFn(func(ctx context.Context, card *a2acore.AgentCard, iface *a2acore.AgentInterface) (a2aclient.Transport, error) {
		ep, ok := parseInterfaceEndpoint(iface.URL, a2acore.TransportProtocolGRPC)
		if !ok {
			return nil, fmt.Errorf("invalid gRPC endpoint %q", iface.URL)
		}
		creds := insecure.NewCredentials()
		if ep.useTLS {
			creds = credentials.NewTLS(&tls.Config{})
		}
		conn, err := grpc.NewClient(ep.grpcTarget, grpc.WithTransportCredentials(creds))
		if err != nil {
			return nil, err
		}
		return newTransport(conn), nil
	})
}

// filterSafeInterfaces drops remote-advertised interface URLs that use
// disallowed schemes or redirect traffic to a different hostname than rawURL
// (preventing SSRF via untrusted AgentCards while permitting multi-port
// HTTP/gRPC endpoints on the same host).
func filterSafeInterfaces(rawURL string, card *a2acore.AgentCard) error {
	baseURL, err := url.Parse(rawURL)
	if err != nil || (baseURL.Scheme != "file" && baseURL.Hostname() == "") {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	isFileCard, baseHost, requireTLS := baseURL.Scheme == "file", baseURL.Hostname(), baseURL.Scheme == "https"
	card.SupportedInterfaces = slices.DeleteFunc(card.SupportedInterfaces, func(iface *a2acore.AgentInterface) bool {
		if iface == nil {
			return true
		}
		ep, ok := parseInterfaceEndpoint(iface.URL, iface.ProtocolBinding)
		return !ok || (requireTLS && !ep.useTLS) || (!isFileCard && !strings.EqualFold(ep.host, baseHost))
	})
	if len(card.SupportedInterfaces) == 0 {
		if isFileCard {
			return errors.New("no supported interfaces with valid endpoints")
		}
		return fmt.Errorf("no supported interfaces match configured host %q", baseHost)
	}
	return nil
}

func validPort(p string) bool {
	port, err := strconv.ParseUint(p, 10, 16)
	return err == nil && port > 0
}

type parsedEndpoint struct {
	host       string
	grpcTarget string
	useTLS     bool
}

func parseInterfaceEndpoint(rawURL string, protocol a2acore.TransportProtocol) (parsedEndpoint, bool) {
	isGRPC := protocol == a2acore.TransportProtocolGRPC
	schemelessGRPC := isGRPC && !strings.Contains(rawURL, "://")
	if schemelessGRPC {
		rawURL = "grpc://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return parsedEndpoint{}, false
	}
	port := u.Port()
	if port != "" && !validPort(port) {
		return parsedEndpoint{}, false
	}
	if isGRPC && (u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && (schemelessGRPC || u.Path != "/"))) {
		return parsedEndpoint{}, false
	}

	host := u.Hostname()
	if schemelessGRPC {
		if port == "" {
			return parsedEndpoint{}, false
		}
		addr, addrErr := netip.ParseAddr(host)
		loopback := strings.EqualFold(host, "localhost") || (addrErr == nil && addr.Unmap().IsLoopback())
		return parsedEndpoint{host: host, grpcTarget: "dns:///" + net.JoinHostPort(host, port), useTLS: !loopback}, true
	}

	var useTLS bool
	var defaultPort string
	switch {
	case u.Scheme == "https", u.Scheme == "grpcs" && isGRPC:
		useTLS, defaultPort = true, "443"
	case u.Scheme == "http", u.Scheme == "grpc" && isGRPC:
		useTLS, defaultPort = false, "80"
	default:
		return parsedEndpoint{}, false
	}
	ep := parsedEndpoint{host: host, useTLS: useTLS}
	if isGRPC {
		ep.grpcTarget = "dns:///" + net.JoinHostPort(host, cmp.Or(port, defaultPort))
	}
	return ep, true
}
