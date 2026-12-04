// Package a2a discovers remote Agent2Agent (A2A) servers, manages protocol
// clients (JSON-RPC, HTTP+JSON, gRPC, and v0.3 fallback), and exposes A2A
// operations as a2a_-prefixed agent tools.
package a2a

import (
	"context"
	stdjson "encoding/json" // required for *stdjson.SyntaxError returned by a2av0.NewAgentCardParser
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/speed2exe/ag/internal/a2acompat"
	"github.com/speed2exe/ag/tool"
)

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
	agents        []*agent
	httpTransport *http.Transport
	toolsOnce     sync.Once
	tools         []*tool.Tool
	closeOnce     sync.Once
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
	factory, httpTransport := newClientFactory()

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

	c := &Clients{httpTransport: httpTransport}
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
		if c.httpTransport != nil {
			c.httpTransport.CloseIdleConnections()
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

// compatCardParser parses both A2A v1.0 and v0.3 agent cards and requires at
// least one supported interface.
func compatCardParser() agentcard.Parser {
	base := a2acompat.NewCompatCardParser()
	return func(body []byte) (*a2acore.AgentCard, error) {
		card, err := base(body)
		if err != nil {
			return nil, err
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
		if legacyCard, legacyErr := resolver.Resolve(ctx, rawURL, agentcard.WithPath(a2acompat.LegacyAgentCardPath)); legacyErr == nil {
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
