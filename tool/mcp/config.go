// Package mcp loads Model Context Protocol server configurations (stdio,
// Streamable HTTP, and legacy SSE) and adapts their tools into *tool.Tool.
package mcp

import (
	"encoding/json/v2"
	"os"
	"slices"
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
