package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/speed2exe/ag/tool"
)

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
