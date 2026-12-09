// Package tool defines the Tool interface struct shared by built-in, MCP,
// A2A, and server-injected tools, along with helpers for building typed JSON
// tools and deterministically sorting tool collections.
package tool

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// Tool represents an executable tool exposed to an LLM.
// InputSchema is a JSON Schema document describing the expected JSON object
// passed to Call. Call receives raw JSON arguments and returns JSON-encoded
// output bytes.
type Tool struct {
	Name        string
	Description string
	InputSchema []byte
	Call        func(ctx context.Context, args []byte) ([]byte, error)
}

// SortedListFromMap returns all tools in toolsByName sorted by Tool.Name so
// system/tool prompt prefixes stay deterministic for LLM prompt caching.
func SortedListFromMap(toolsByName map[string]*Tool) []*Tool {
	return slices.SortedFunc(maps.Values(toolsByName), func(a, b *Tool) int {
		return cmp.Compare(a.Name, b.Name)
	})
}

// NewJSONTool constructs a Tool whose InputSchema is automatically derived from
// Input via github.com/google/jsonschema-go/jsonschema. Call unmarshals raw
// JSON arguments into Input, invokes call, and marshals Output back to JSON.
// Panics if schema generation for Input fails (a programmer error).
func NewJSONTool[Input, Output any](
	name, description string,
	call func(ctx context.Context, input *Input) (*Output, error),
) *Tool {
	s, err := jsonschema.For[Input](nil)
	if err != nil {
		panic(fmt.Errorf("failed to generate json schema for tool %s: %w", name, err))
	}
	return NewJSONToolWithSchema(name, description, s, call)
}

// NewJSONToolWithSchema constructs a JSON Tool using an explicit schema rather
// than deriving one directly from Input.
func NewJSONToolWithSchema[Input, Output any](
	name, description string,
	s *jsonschema.Schema,
	call func(ctx context.Context, input *Input) (*Output, error),
) *Tool {
	schema, err := s.MarshalJSON()
	if err != nil {
		panic(fmt.Errorf("failed to marshal json schema for tool %s: %w", name, err))
	}
	return &Tool{
		Name:        name,
		Description: description,
		InputSchema: schema,
		Call: func(ctx context.Context, args []byte) ([]byte, error) {
			var input Input
			if len(bytes.TrimSpace(args)) > 0 {
				if err := json.Unmarshal(args, &input); err != nil {
					return nil, fmt.Errorf("failed to unmarshal tool input: %w", err)
				}
			}
			output, err := call(ctx, &input)
			if err != nil {
				return nil, fmt.Errorf("tool call failed: %w", err)
			}
			bs, err := json.Marshal(output, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
			if err != nil {
				return nil, fmt.Errorf("failed to marshal tool output: %w", err)
			}
			return bs, nil
		},
	}
}
