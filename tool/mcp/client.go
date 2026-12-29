// Package mcp loads Model Context Protocol server configurations (stdio,
// Streamable HTTP, and legacy SSE) and adapts their tools into *tool.Tool.
package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/speed2exe/ag/tool"
)

const (
	mcpConnectTimeout        = 30 * time.Second
	mcpResponseHeaderTimeout = 3 * time.Minute
)

type serverConfig struct {
	path string

	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`

	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`

	// "stdio", "http" (Streamable HTTP), or "sse" (legacy SSE).
	Type string `json:"type"`
}

// Clients manages connected MCP client sessions and their discovered tools.
type Clients struct {
	sessions      []*mcp.ClientSession
	httpTransport *http.Transport
	tools         []*tool.Tool
	closeOnce     sync.Once
}

// Tools returns all tools discovered across connected MCP servers.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil {
		return nil
	}
	return slices.Clone(c.tools)
}

// Close closes all active MCP client sessions (including stdio child processes).
// Close is safe to call multiple times.
func (c *Clients) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		for _, s := range c.sessions {
			_ = s.Close()
		}
		if c.httpTransport != nil {
			c.httpTransport.CloseIdleConnections()
		}
	})
}

// New parses MCP JSON config files in configPaths, connects to each configured
// server concurrently, and returns a Clients handle owning all open sessions.
func New(ctx context.Context, log func(string), configPaths []string) *Clients {
	if log == nil {
		log = func(string) {}
	}
	servers := loadMcpConfig(log, configPaths)
	serverNames := slices.Sorted(maps.Keys(servers))

	var sharedTransport *http.Transport
	var baseTransport http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && slices.ContainsFunc(serverNames, func(name string) bool {
		return servers[name].URL != ""
	}) {
		sharedTransport = dt.Clone()
		sharedTransport.ResponseHeaderTimeout = mcpResponseHeaderTimeout
		baseTransport = sharedTransport
	}

	type serverResult struct {
		session *mcp.ClientSession
		tools   []*tool.Tool
		logs    []string
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ag", Version: "1.0.0"}, nil)
	results := make([]serverResult, len(serverNames))
	var wg sync.WaitGroup
	for i, serverName := range serverNames {
		cfg := servers[serverName]
		r := &results[i]
		wg.Go(func() {
			serverCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
			defer cancel()
			recLog := func(format string, args ...any) {
				r.logs = append(r.logs, fmt.Sprintf(format, args...))
			}
			session, tools, err := connectServer(serverCtx, client, baseTransport, recLog, serverName, cfg)
			if err != nil {
				recLog("warning: failed to initialize MCP server %q: %v; skipping\n", serverName, err)
				return
			}
			r.session, r.tools = session, tools
		})
	}
	wg.Wait()

	c := &Clients{}
	for _, r := range results {
		for _, msg := range r.logs {
			log(msg)
		}
		if r.session != nil {
			c.sessions = append(c.sessions, r.session)
		}
		c.tools = append(c.tools, r.tools...)
	}
	if sharedTransport != nil {
		if len(c.sessions) > 0 {
			c.httpTransport = sharedTransport
		} else {
			sharedTransport.CloseIdleConnections()
		}
	}
	return c
}

func loadMcpConfig(log func(string), filePaths []string) map[string]*serverConfig {
	merged := make(map[string]*serverConfig)
	for _, path := range filePaths {
		var cfg struct {
			MCPServers map[string]*serverConfig `json:"mcpServers"`
		}
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &cfg)
		}
		if err != nil {
			log(fmt.Sprintf("warning: failed to load MCP config %q: %v; skipping\n", path, err))
			continue
		}
		for k, v := range cfg.MCPServers {
			if v == nil {
				continue
			}
			v.path = path
			merged[k] = v
		}
	}
	return merged
}

func buildTransport(baseTransport http.RoundTripper, cfg *serverConfig) (mcp.Transport, error) {
	switch {
	case cfg.URL != "" && cfg.Command != "":
		return nil, errors.New(`only one of "url" or "command" may be set`)
	case cfg.URL != "":
		return buildURLTransport(baseTransport, cfg)
	case cfg.Command != "":
		return buildCommandTransport(cfg)
	default:
		return nil, errors.New(`one of "url" or "command" must be set`)
	}
}

func buildURLTransport(baseTransport http.RoundTripper, cfg *serverConfig) (mcp.Transport, error) {
	baseURL, err := url.Parse(cfg.URL)
	if err != nil || baseURL.Hostname() == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
		return nil, fmt.Errorf("invalid MCP server URL %q", cfg.URL)
	}
	httpClient := &http.Client{
		Transport: &urlRoundTripper{
			base:       baseTransport,
			baseHost:   baseURL.Hostname(),
			basePort:   effectivePort(baseURL),
			requireTLS: baseURL.Scheme == "https",
			headers:    cfg.Headers,
		},
	}
	switch cfg.transportType() {
	case "sse":
		return &mcp.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}, nil
	case "", "http", "streamable_http", "streamable-http":
		return &mcp.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}, nil
	default:
		return nil, fmt.Errorf("unsupported MCP transport type %q for url server", cfg.Type)
	}
}

func buildCommandTransport(cfg *serverConfig) (mcp.Transport, error) {
	if typ := cfg.transportType(); typ != "" && typ != "stdio" {
		return nil, fmt.Errorf("unsupported MCP transport type %q for command server", cfg.Type)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if len(cfg.Env) > 0 {
		cmd.Env = slices.Grow(os.Environ(), len(cfg.Env))
		for k, v := range cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return &mcp.CommandTransport{Command: cmd}, nil
}

// transportType returns the normalized Type, or "" if unset.
func (c *serverConfig) transportType() string {
	return strings.ToLower(strings.TrimSpace(c.Type))
}

func connectServer(ctx context.Context, client *mcp.Client, baseTransport http.RoundTripper, logf func(string, ...any), serverName string, cfg *serverConfig) (retSession *mcp.ClientSession, tools []*tool.Tool, err error) {
	transport, err := buildTransport(baseTransport, cfg)
	if err != nil {
		return nil, nil, err
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect: %w", err)
	}
	defer func() {
		if retSession == nil {
			_ = session.Close()
		}
	}()

	for mt, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list tools: %w", err)
		}
		t, err := convertTool(session, serverName, mt)
		if err != nil {
			logf("warning: MCP config server %q: failed to convert tool %q: %v; skipping\n", serverName, mt.Name, err)
			continue
		}
		tools = append(tools, t)
	}

	logf("loaded MCP server from file: %s %q (%d tools)\n", cfg.path, serverName, len(tools))
	if len(tools) == 0 {
		return nil, nil, nil
	}
	return session, tools, nil
}

type urlRoundTripper struct {
	base       http.RoundTripper
	baseHost   string
	basePort   string
	requireTLS bool
	headers    map[string]string
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func (rt *urlRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, fmt.Errorf("disallowed MCP endpoint URL %q", req.URL)
	}
	if rt.requireTLS && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("disallowed downgrade from https to %s", req.URL.Scheme)
	}
	if !strings.EqualFold(req.URL.Hostname(), rt.baseHost) {
		return nil, fmt.Errorf("disallowed cross-host MCP request to %q (configured host %q)", req.URL.Hostname(), rt.baseHost)
	}
	if rt.basePort != "" && effectivePort(req.URL) != rt.basePort {
		return nil, fmt.Errorf("disallowed cross-port MCP request to %s (configured port %s)", req.URL.Host, rt.basePort)
	}
	if len(rt.headers) > 0 {
		req = req.Clone(req.Context())
		for k, v := range rt.headers {
			// Preserve protocol headers already set by the MCP transport (e.g.
			// Accept, Content-Type, Mcp-Session-Id, MCP-Protocol-Version).
			if len(req.Header.Values(k)) == 0 {
				req.Header.Set(k, v)
			}
		}
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func convertTool(session *mcp.ClientSession, serverName string, mt *mcp.Tool) (*tool.Tool, error) {
	schema := []byte(`{"type":"object"}`)
	if mt.InputSchema != nil {
		var err error
		schema, err = json.Marshal(mt.InputSchema, json.Deterministic(true))
		if err != nil {
			return nil, fmt.Errorf("failed to marshal input schema: %w", err)
		}
		if jsontext.Value(schema).Kind() != '{' {
			return nil, fmt.Errorf("input schema must be a JSON object, got %s", schema)
		}
	}
	return &tool.Tool{
		Name:        serverName + "_" + mt.Name,
		Description: mt.Description,
		InputSchema: schema,
		Call: func(ctx context.Context, args []byte) ([]byte, error) {
			var arguments any
			if raw := jsontext.Value(bytes.TrimSpace(args)); len(raw) > 0 {
				if !raw.IsValid() || (raw.Kind() != '{' && raw.Kind() != 'n') {
					return nil, errors.New("failed to unmarshal tool arguments: expected JSON object")
				}
				if raw.Kind() == '{' {
					arguments = raw
				}
			}
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      mt.Name,
				Arguments: arguments,
			})
			if err != nil {
				return nil, fmt.Errorf("MCP tool call failed: %w", err)
			}
			text := formatCallToolResult(result)
			if result.IsError {
				return nil, fmt.Errorf("MCP tool returned error: %s", text)
			}
			return []byte(text), nil
		},
	}, nil
}

func formatCallToolResult(result *mcp.CallToolResult) string {
	var parts []string
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if tc.Text != "" {
				parts = append(parts, tc.Text)
			}
			continue
		}
		if bs, err := json.Marshal(c, json.Deterministic(true)); err == nil {
			parts = append(parts, string(bs))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if result.StructuredContent != nil {
		if bs, err := json.Marshal(result.StructuredContent, json.Deterministic(true)); err == nil {
			return string(bs)
		}
	}
	return ""
}
