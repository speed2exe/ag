// Package a2a discovers remote Agent2Agent (A2A) servers, manages protocol
// clients (JSON-RPC, HTTP+JSON, gRPC, and v0.3 fallback), and exposes A2A
// operations as a2a_-prefixed agent tools.
package a2a

import (
	"cmp"
	"context"
	"crypto/tls"
	stdjson "encoding/json" // required for *stdjson.SyntaxError returned by a2av0.NewAgentCardParser
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2agrpcv0 "github.com/a2aproject/a2a-go/v2/a2agrpc/v0"
	a2agrpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

const legacyAgentCardPath = "/.well-known/agent.json"

var errInvalidAgentCard = errors.New("agent card has no supported interfaces")

type agent struct {
	URL         string             `json:"url"`
	Card        *a2acore.AgentCard `json:"agent_card"`
	client      *a2aclient.Client
	primaryKey  string
	urlKeys     []string
	trimmedName string
}

func newAgent(rawURL string, card *a2acore.AgentCard, client *a2aclient.Client) *agent {
	primaryKey := strings.TrimRight(rawURL, "/")
	urlKeys := make([]string, 0, len(card.SupportedInterfaces))
	for _, iface := range card.SupportedInterfaces {
		if iface != nil && iface.URL != "" {
			urlKeys = append(urlKeys, strings.TrimRight(iface.URL, "/"))
		}
	}
	return &agent{
		URL:         rawURL,
		Card:        card,
		client:      client,
		primaryKey:  primaryKey,
		urlKeys:     urlKeys,
		trimmedName: strings.TrimSpace(card.Name),
	}
}

// Clients manages a collection of initialized A2A agent clients.
type Clients struct {
	agents []*agent
}

// New resolves agent cards and initializes A2A clients for each configured URL.
// Failed URLs emit warnings via log and are skipped.
func New(ctx context.Context, log func(string), urls []string) *Clients {
	seen := make(map[string]bool, len(urls))
	unique := make([]string, 0, len(urls))
	for _, u := range urls {
		u = strings.TrimSpace(u)
		norm := strings.TrimRight(u, "/")
		if norm != "" && !seen[norm] {
			seen[norm] = true
			unique = append(unique, u)
		}
	}
	if len(unique) == 0 {
		return &Clients{}
	}

	const a2aDiscoveryTimeout = 30 * time.Second
	resolver := &agentcard.Resolver{
		Client: &http.Client{
			Timeout:       a2aDiscoveryTimeout,
			CheckRedirect: safeRedirectPolicy,
		},
		CardParser: compatCardParser(),
	}
	factory := newClientFactory()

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
			results[i] = newAgent(rawURL, card, client)
			logs[i] = fmt.Sprintf("loaded A2A agent %q from %s (%d skills)\n", card.Name, rawURL, len(card.Skills))
		})
	}
	wg.Wait()

	c := &Clients{}
	for i, a := range results {
		if log != nil && logs[i] != "" {
			log(logs[i])
		}
		if a != nil {
			c.agents = append(c.agents, a)
		}
	}
	return c
}

// Close destroys all underlying A2A client transports.
func (c *Clients) Close() {
	if c == nil {
		return
	}
	for _, a := range c.agents {
		if a.client != nil {
			_ = a.client.Destroy()
		}
	}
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
	key := strings.TrimRight(trimmed, "/")
	for _, a := range c.agents {
		if a.primaryKey == key {
			return a.client, nil
		}
	}
	for _, a := range c.agents {
		if slices.Contains(a.urlKeys, key) {
			return a.client, nil
		}
	}
	var matched *agent
	for _, a := range c.agents {
		if a.trimmedName != "" && a.trimmedName == trimmed {
			if matched != nil {
				return nil, fmt.Errorf("A2A agent name %q is ambiguous; specify one of: %s", target, c.summary())
			}
			matched = a
		}
	}
	if matched != nil {
		return matched.client, nil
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

// compatCardParser parses both A2A v1.0 and v0.3 agent cards.
// If a v0.3 card specifies "url" without "preferredTransport", it defaults to JSONRPC per the v0.3 spec.
func compatCardParser() agentcard.Parser {
	base := a2av0.NewAgentCardParser()
	return func(body []byte) (*a2acore.AgentCard, error) {
		card, err := base(body)
		if err != nil {
			return nil, err
		}
		var legacy struct {
			URL                string                  `json:"url"`
			PreferredTransport string                  `json:"preferredTransport"`
			ProtocolVersion    a2acore.ProtocolVersion `json:"protocolVersion"`
		}
		if err := json.Unmarshal(body, &legacy); err == nil && legacy.URL != "" && legacy.PreferredTransport == "" {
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
		if len(card.SupportedInterfaces) == 0 {
			return nil, errInvalidAgentCard
		}
		return card, nil
	}
}

func resolveCard(ctx context.Context, resolver *agentcard.Resolver, rawURL string) (*a2acore.AgentCard, error) {
	card, err := resolver.Resolve(ctx, rawURL)
	if err == nil {
		return card, nil
	}

	// Fallback to the v0.3 well-known path (/.well-known/agent.json) for base URLs when
	// the default v1.0 path returned 404/405 or a non-card response.
	if u, parseErr := url.Parse(rawURL); parseErr == nil && u.Scheme != "file" && (u.Path == "" || u.Path == "/") && shouldFallbackToLegacyCardPath(err) {
		if legacyCard, legacyErr := resolver.Resolve(ctx, rawURL, agentcard.WithPath(legacyAgentCardPath)); legacyErr == nil {
			return legacyCard, nil
		}
	}
	return nil, err
}

func shouldFallbackToLegacyCardPath(err error) bool {
	if statusErr, ok := errors.AsType[*agentcard.ErrStatusNotOK](err); ok {
		return statusErr.StatusCode == http.StatusNotFound || statusErr.StatusCode == http.StatusMethodNotAllowed
	}
	_, isSyntax := errors.AsType[*stdjson.SyntaxError](err)
	return errors.Is(err, errInvalidAgentCard) || isSyntax
}

func newClientFactory() *a2aclient.Factory {
	httpClient := &http.Client{
		Timeout:       3 * time.Minute,
		CheckRedirect: safeRedirectPolicy,
	}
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
	if req == nil || req.URL == nil {
		return errors.New("disallowed redirect with nil URL")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
	}
	if len(via) > 0 && via[0].URL != nil {
		orig := via[0].URL
		prev := via[len(via)-1].URL
		if (strings.EqualFold(orig.Scheme, "https") || (prev != nil && strings.EqualFold(prev.Scheme, "https"))) && scheme != "https" {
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
		target, creds := parseGRPCTarget(iface.URL)
		conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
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
	if err != nil {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	baseScheme := strings.ToLower(baseURL.Scheme)
	isFileCard := baseScheme == "file"
	baseHost := baseURL.Hostname()
	if !isFileCard && baseHost == "" {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	requireTLS := baseScheme == "https" || baseScheme == "grpcs"
	valid := make([]*a2acore.AgentInterface, 0, len(card.SupportedInterfaces))
	for _, iface := range card.SupportedInterfaces {
		if iface == nil || iface.URL == "" {
			continue
		}
		var host string
		if !strings.Contains(iface.URL, "://") && iface.ProtocolBinding == a2acore.TransportProtocolGRPC {
			h, port, splitErr := net.SplitHostPort(iface.URL)
			if splitErr != nil || !isValidSchemelessGRPCHost(h) || !isValidPort(port) {
				continue
			}
			host = h
			if requireTLS {
				if ip := net.ParseIP(host); strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()) {
					continue
				}
			}
		} else {
			u, err := url.Parse(iface.URL)
			if err != nil || u.Hostname() == "" {
				continue
			}
			switch strings.ToLower(u.Scheme) {
			case "https", "grpcs":
			case "http", "grpc":
				if requireTLS {
					continue
				}
			default:
				continue
			}
			host = u.Hostname()
		}
		if !isFileCard && !strings.EqualFold(host, baseHost) {
			continue
		}
		valid = append(valid, iface)
	}
	if len(card.SupportedInterfaces) > 0 && len(valid) == 0 {
		return fmt.Errorf("no supported interfaces match configured host %q", baseHost)
	}
	card.SupportedInterfaces = valid
	return nil
}

func parseGRPCTarget(rawURL string) (string, credentials.TransportCredentials) {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		host := u.Host
		switch strings.ToLower(u.Scheme) {
		case "http", "grpc":
			if u.Port() == "" {
				host = net.JoinHostPort(u.Hostname(), "80")
			}
			return host, insecure.NewCredentials()
		case "https", "grpcs":
			if u.Port() == "" {
				host = net.JoinHostPort(u.Hostname(), "443")
			}
			return host, credentials.NewTLS(&tls.Config{})
		}
	}
	host, _, err := net.SplitHostPort(rawURL)
	if err != nil {
		host = rawURL
	}
	if ip := net.ParseIP(host); strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()) {
		return rawURL, insecure.NewCredentials()
	}
	return rawURL, credentials.NewTLS(&tls.Config{})
}

func isValidSchemelessGRPCHost(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func isValidPort(port string) bool {
	if port == "" {
		return false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}
