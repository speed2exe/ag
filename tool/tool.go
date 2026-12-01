// Package tool defines the Tool interface struct shared by built-in, MCP,
// A2A, and server-injected tools, along with helpers for building typed JSON
// tools and deterministically sorting tool collections.
package tool

import (
	"cmp"
	"context"
	"maps"
	"slices"
)

// Tool represents an executable tool exposed to an LLM.
// InputSchema is a JSON Schema document describing the expected JSON object
// passed to Call. Call receives raw JSON arguments and returns JSON-encoded
// output bytes.
type Tool struct {
	Name        string
	Description *string
	InputSchema []byte
	Call        func(ctx context.Context, args []byte) ([]byte, error)
}

// SortedListFromMap returns all tools in toolsByName sorted by Tool.Name so
// system/tool prompt prefixes stay deterministic for LLM prompt caching.
func SortedListFromMap(toolsByName map[string]*Tool) []*Tool {
	tools := slices.Collect(maps.Values(toolsByName))
	slices.SortFunc(tools, func(a, b *Tool) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return tools
}
