package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/speed2exe/ag/tool"
)

const mcpConnectTimeout = 30 * time.Second

// Clients manages connected MCP client sessions and their discovered tools.
type Clients struct {
	sessions  []*mcp.ClientSession
	tools     []*tool.Tool
	closeOnce sync.Once
}

// Tools returns all tools discovered across connected MCP servers.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil {
		return nil
	}
	return c.tools
}

// Close closes all active MCP client sessions (including stdio child processes).
// Close is safe to call multiple times.
func (c *Clients) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		for _, s := range c.sessions {
			if s != nil {
				_ = s.Close()
			}
		}
	})
}

// New parses MCP JSON config files in configPaths, connects to each configured
// server concurrently, and returns a Clients handle owning all open sessions.
func New(ctx context.Context, log func(string), configPaths []string) *Clients {
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		if log == nil {
			return
		}
		logMu.Lock()
		log(fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	servers := loadMcpConfig(logf, configPaths)
	serverNames := slices.Sorted(maps.Keys(servers))

	type serverResult struct {
		session *mcp.ClientSession
		tools   []*tool.Tool
	}
	results := make([]serverResult, len(serverNames))
	var wg sync.WaitGroup
	for i, serverName := range serverNames {
		cfg := servers[serverName]
		wg.Go(func() {
			serverCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
			defer cancel()
			session, tools, err := connectServer(serverCtx, logf, cfg)
			if err != nil {
				logf("warning: failed to initialize MCP server %q: %v; skipping\n", serverName, err)
				return
			}
			results[i] = serverResult{session: session, tools: tools}
		})
	}
	wg.Wait()

	var (
		sessions []*mcp.ClientSession
		allTools []*tool.Tool
	)
	for _, r := range results {
		if r.session != nil {
			sessions = append(sessions, r.session)
		}
		allTools = append(allTools, r.tools...)
	}
	return &Clients{sessions: sessions, tools: allTools}
}

func buildTransport(cfg *serverConfig) (mcp.Transport, error) {
	switch {
	case cfg.URL != "" && cfg.Command != "":
		return nil, errors.New(`only one of "url" or "command" may be set`)
	case cfg.URL != "":
		httpClient := httpClientWithHeaders(cfg.Headers)
		switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
		case "sse":
			return &mcp.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}, nil
		case "", "http", "streamable_http", "streamable-http":
			return &mcp.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}, nil
		default:
			return nil, fmt.Errorf("unsupported MCP transport type %q for url server", cfg.Type)
		}
	case cfg.Command != "":
		switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
		case "", "stdio":
			cmd := exec.Command(cfg.Command, cfg.Args...)
			cmd.Env = buildEnv(cfg.Env)
			return &mcp.CommandTransport{Command: cmd}, nil
		default:
			return nil, fmt.Errorf("unsupported MCP transport type %q for command server", cfg.Type)
		}
	default:
		return nil, errors.New(`one of "url" or "command" must be set`)
	}
}

func connectServer(ctx context.Context, logf func(string, ...any), cfg *serverConfig) (*mcp.ClientSession, []*tool.Tool, error) {
	transport, err := buildTransport(cfg)
	if err != nil {
		return nil, nil, err
	}

	session, err := mcp.NewClient(&mcp.Implementation{Name: "ag", Version: "1.0.0"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect: %w", err)
	}
	keepSession := false
	defer func() {
		if !keepSession {
			_ = session.Close()
		}
	}()

	var tools []*tool.Tool
	for mt, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list tools: %w", err)
		}
		t, err := convertGoSDKTool(session, cfg, mt)
		if err != nil {
			logf("warning: MCP config server %q: failed to convert tool %q: %v; skipping\n", cfg.name, mt.Name, err)
			continue
		}
		tools = append(tools, t)
	}

	logf("loaded MCP server from file: %s %q (%d tools)\n", cfg.path, cfg.name, len(tools))
	if len(tools) == 0 {
		return nil, nil, nil
	}
	keepSession = true
	return session, tools, nil
}

func httpClientWithHeaders(headers map[string]string) *http.Client {
	if len(headers) == 0 {
		return nil
	}
	return &http.Client{Transport: headerRoundTripper(maps.Clone(headers))}
}

type headerRoundTripper map[string]string

func (headers headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range headers {
		// Preserve protocol headers already set by the MCP transport (e.g.
		// Accept, Content-Type, Mcp-Session-Id, MCP-Protocol-Version).
		if len(req.Header.Values(k)) == 0 {
			req.Header.Set(k, v)
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}
