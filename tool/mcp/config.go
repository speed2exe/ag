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
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/speed2exe/ag/tool"
)

const mcpConnectTimeout = 30 * time.Second

type serverConfig struct {
	path string
	name string

	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`

	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`

	// "stdio", "http" (Streamable HTTP), or "sse" (legacy SSE).
	Type string `json:"type"`
}

type config struct {
	MCPServers map[string]*serverConfig `json:"mcpServers"`
}

// Clients manages connected MCP client sessions and their discovered tools.
type Clients struct {
	sessions []*mcp.ClientSession
	tools    []*tool.Tool
}

// Tools returns all tools discovered across connected MCP servers.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil {
		return nil
	}
	return c.tools
}

// Close closes all active MCP client sessions (including stdio child processes).
func (c *Clients) Close() {
	if c == nil {
		return
	}
	for _, s := range c.sessions {
		if s != nil {
			_ = s.Close()
		}
	}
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
	return &http.Client{Transport: headerRoundTripper(headers)}
}

type headerRoundTripper map[string]string

func (headers headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func convertGoSDKTool(session *mcp.ClientSession, cfg *serverConfig, mt *mcp.Tool) (*tool.Tool, error) {
	rawSchema := mt.InputSchema
	if rawSchema == nil {
		rawSchema = map[string]any{"type": "object"}
	}
	schema, err := json.Marshal(rawSchema, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("failed to marshal input schema: %w", err)
	}
	if jsontext.Value(schema).Kind() != '{' {
		return nil, fmt.Errorf("input schema must be a JSON object, got %s", string(bytes.TrimSpace(schema)))
	}
	return &tool.Tool{
		Name:        fmt.Sprintf("%s_%s", cfg.name, mt.Name),
		Description: new(mt.Description),
		InputSchema: schema,
		Call: func(ctx context.Context, args []byte) ([]byte, error) {
			var arguments map[string]any
			if len(bytes.TrimSpace(args)) > 0 {
				if err := json.Unmarshal(args, &arguments); err != nil {
					return nil, fmt.Errorf("failed to unmarshal tool arguments: %w", err)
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

func readMcpConfigFile(path string) (*config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var cfg config
	if err := json.UnmarshalRead(f, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func loadMcpConfig(logf func(string, ...any), filePaths []string) map[string]*serverConfig {
	merged := make(map[string]*serverConfig)
	for _, path := range filePaths {
		cfg, err := readMcpConfigFile(path)
		if err != nil {
			logf("warning: failed to load MCP config %q: %v; skipping\n", path, err)
			continue
		}
		for k, v := range cfg.MCPServers {
			if v == nil {
				continue
			}
			v.name = k
			v.path = path
			merged[k] = v
		}
	}
	return merged
}

func buildEnv(extra map[string]string) []string {
	if len(extra) == 0 {
		return nil
	}
	result := slices.Grow(os.Environ(), len(extra))
	for k, v := range extra {
		result = append(result, k+"="+v)
	}
	return result
}
