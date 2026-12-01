package models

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
	ToolNames  []string `json:"tool_names,omitempty"`
	SkillPaths []string `json:"skill_paths,omitempty"`
	Prompts    string   `json:"prompt"`
}

// AgentOutput is the JSON output returned by the agent built-in tool.
type AgentOutput struct {
	TotalInputTokens           int     `json:"total_input_tokens"`
	TotalInputTokensCached     int     `json:"total_input_tokens_cached"`
	TotalOutputTokens          int     `json:"total_output_tokens"`
	TotalOutputTokensReasoning int     `json:"total_output_tokens_reasoning"`
	LastResponseText           string  `json:"last_response_text"`
	Error                      *string `json:"error,omitempty"`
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

// A2ARequestInputInput is the JSON input schema for the a2a_request_input tool.
type A2ARequestInputInput struct {
	Prompt   string         `json:"prompt" jsonschema:"Clear question or instructions describing the additional input needed from the caller."`
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Optional structured metadata to include with the input-required status update."`
}

// A2ARequestInputOutput is the JSON output returned by the a2a_request_input tool.
type A2ARequestInputOutput struct {
	Requested bool   `json:"requested"`
	Message   string `json:"message"`
}
