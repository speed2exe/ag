package models

// Built-in tool names registered with the agent runtime.
const (
	BashToolName    = "bash"
	AgentToolName   = "agent"
	LuaToolName     = "lua"
	CompactToolName = "compact"
)

// BashInput is the JSON input schema for the bash built-in tool.
type BashInput struct {
	Command string `json:"command"`
}

// BashOutput is the JSON output returned by the bash built-in tool.
type BashOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// AgentInput is the JSON input schema for the agent (subagent) built-in tool.
type AgentInput struct {
	ContextId  string   `json:"context_id,omitempty" jsonschema:"Optional context ID to continue an existing conversation (for example, the context_id returned by a previous agent tool call). Omit to start a fresh subagent context."`
	ToolNames  []string `json:"tool_names,omitempty"`
	SkillPaths []string `json:"skill_paths,omitempty"`
	Prompts    string   `json:"prompt"`
}

// AgentOutput is the JSON output returned by the agent built-in tool.
type AgentOutput struct {
	ContextId        string     `json:"context_id,omitempty"`
	Tokens           TokenUsage `json:",embed"`
	LastResponseText string     `json:"last_response_text"`
	Error            string     `json:"error,omitempty"`
}

// LuaInput is the JSON input schema for the lua built-in tool.
type LuaInput struct {
	Name   string `json:"name"`
	Script string `json:"script"`
}

// LuaOutput is the JSON output returned by the lua built-in tool.
type LuaOutput struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Result any    `json:"result,omitempty"`
}

// CompactInput is the JSON input schema for the compact built-in tool.
type CompactInput struct {
	Instructions string `json:"instructions,omitempty" jsonschema:"Optional guidance on what to prioritize or preserve when compacting the conversation history."`
}

// CompactOutput is the JSON output returned by the compact built-in tool.
type CompactOutput struct {
	Compacted bool   `json:"compacted"`
	Message   string `json:"message"`
}
