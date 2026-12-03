// Package mcp loads Model Context Protocol server configurations (stdio,
// Streamable HTTP, and legacy SSE) and adapts their tools into *tool.Tool.
package mcp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/speed2exe/ag/tool"
)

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
	if log == nil {
		log = func(string) {}
	}
	servers := loadMcpConfig(log, configPaths)

	var (
		mu       sync.Mutex
		sessions []*mcp.ClientSession
		allTools []*tool.Tool
		wg       sync.WaitGroup
	)
	for serverName, cfg := range servers {
		wg.Go(func() {
			session, tools, err := connectServer(ctx, log, cfg)
			if err != nil {
				log(fmt.Sprintf("warning: failed to initialize MCP server %q: %v; skipping\n", serverName, err))
				return
			}
			mu.Lock()
			if session != nil {
				sessions = append(sessions, session)
			}
			allTools = append(allTools, tools...)
			mu.Unlock()
		})
	}
	wg.Wait()
	return &Clients{sessions: sessions, tools: allTools}
}

func connectServer(ctx context.Context, log func(string), cfg *serverConfig) (*mcp.ClientSession, []*tool.Tool, error) {
	var transport mcp.Transport
	switch {
	case cfg.URL != "" && cfg.Command != "":
		return nil, nil, errors.New(`only one of "url" or "command" may be set`)
	case cfg.URL != "":
		httpClient := httpClientWithHeaders(cfg.Headers)
		if strings.EqualFold(cfg.Type, "sse") {
			transport = &mcp.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}
		} else {
			transport = &mcp.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}
		}
	case cfg.Command != "":
		cmd := exec.Command(cfg.Command, cfg.Args...)
		cmd.Env = buildEnv(cfg.Env)
		transport = &mcp.CommandTransport{Command: cmd}
	default:
		return nil, nil, errors.New(`one of "url" or "command" must be set`)
	}

	session, err := mcp.NewClient(&mcp.Implementation{}, nil).Connect(ctx, transport, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect: %w", err)
	}

	var tools []*tool.Tool
	for mt, err := range session.Tools(ctx, nil) {
		if err != nil {
			_ = session.Close()
			return nil, nil, fmt.Errorf("failed to list tools: %w", err)
		}
		t, err := convertGoSDKTool(session, cfg, mt)
		if err != nil {
			log(fmt.Sprintf("warning: MCP config server %q: failed to convert tool %q: %v; skipping\n", cfg.name, mt.Name, err))
			continue
		}
		tools = append(tools, t)
	}

	if len(tools) == 0 {
		_ = session.Close()
		session = nil
	}
	log(fmt.Sprintf("loaded MCP server from file: %s %q (%d tools)\n", cfg.path, cfg.name, len(tools)))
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
	trimmed := bytes.TrimSpace(schema)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("input schema must be a JSON object, got %s", string(trimmed))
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
			parts = append(parts, tc.Text)
			continue
		}
		if bs, err := json.Marshal(c); err == nil {
			parts = append(parts, string(bs))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if result.StructuredContent != nil {
		if bs, err := json.Marshal(result.StructuredContent); err == nil {
			return string(bs)
		}
	}
	return ""
}

func loadMcpConfig(log func(string), filePaths []string) map[string]*serverConfig {
	merged := make(map[string]*serverConfig)
	for _, path := range filePaths {
		data, err := os.ReadFile(path)
		if err != nil {
			log(fmt.Sprintf("warning: failed to load MCP config %q: %v; skipping\n", path, err))
			continue
		}
		var cfg config
		if err := json.Unmarshal(data, &cfg); err != nil {
			log(fmt.Sprintf("warning: failed to load MCP config %q: %v; skipping\n", path, err))
			continue
		}
		for k, v := range cfg.MCPServers {
			if v == nil {
				delete(cfg.MCPServers, k)
				continue
			}
			v.name = k
			v.path = path
		}
		maps.Copy(merged, cfg.MCPServers)
	}
	return merged
}

func buildEnv(extra map[string]string) []string {
	result := os.Environ()
	for k, v := range extra {
		result = append(result, k+"="+v)
	}
	return result
}
