// Package models defines the core data types shared across providers, core
// turn orchestration, persistence, rendering, and built-in tools.
//
// Types are organized into two sealed hierarchies:
//   - Event: items streamed from LLM providers and core.Agent.Run.
//   - Message: conversation history entries persisted by store.Store and
//     translated by each LLM provider in package llm.
//
// OutputErr and ToolCalls intentionally implement both Event and Message.
package models

// Event is a sealed interface implemented by all items streamed from LLM
// providers and core.Agent.Run.
type Event interface{ isEvent() }

// Message is a sealed interface implemented by all conversation history entries
// persisted in SQLite by store.Store and translated by LLM providers.
type Message interface{ isMessage() }

// OutputText is an incremental chunk of assistant response text.
type OutputText struct{ Text string }

// OutputReasoning is an incremental chunk of model reasoning/thinking text.
type OutputReasoning struct{ Reasoning string }

// OutputFnCall announces the start of a tool call with its call ID and name.
type OutputFnCall struct {
	CallId string
	Name   string
}

// OutputFnArgs is an incremental JSON argument chunk for the active tool call.
type OutputFnArgs struct{ Args string }

// OutputErr reports an error from the LLM stream or runtime. It also implements
// Message so stream errors are preserved in conversation history.
type OutputErr struct{ Err string }

// TokenUsage reports token consumption for a single model generation call.
type TokenUsage struct {
	InputTokens           int `json:"total_input_tokens"`
	InputTokensCached     int `json:"total_input_tokens_cached"`
	OutputTokens          int `json:"total_output_tokens"`
	OutputTokensReasoning int `json:"total_output_tokens_reasoning"`
}

// Add accumulates other into u.
func (u *TokenUsage) Add(other TokenUsage) {
	u.InputTokens += other.InputTokens
	u.InputTokensCached += other.InputTokensCached
	u.OutputTokens += other.OutputTokens
	u.OutputTokensReasoning += other.OutputTokensReasoning
}

// LogKind categorizes a Log lifecycle event so consumers (such as terminal
// renderers and A2A servers) can handle warnings and summarization boundaries
// without parsing English text.
type LogKind int

const (
	_ LogKind = iota
	LogWarn
	LogSummaryStart
	LogSummaryEnd
)

// Log carries a status, warning, or progress message (e.g. summarization start/finish).
type Log struct {
	Text string
	Kind LogKind
}

// Spin instructs terminal renderers to show an elapsed-time spinner while
// waiting for model or tool activity.
type Spin struct{}

// UserPrompt is a prompt submitted by the user.
type UserPrompt struct{ Text string }

// AgentReasoning is the accumulated reasoning/thinking text from a model turn.
type AgentReasoning struct{ Reasoning string }

// AgentResponse is the accumulated response text from a model turn.
type AgentResponse struct{ Text string }

// ToolCall holds a single tool invocation and its JSON-encoded result.
type ToolCall struct {
	CallId string
	Name   string
	Args   string
	Result string
}

// ToolCalls is a batch of tool invocations executed in a single model turn.
// It implements both Event (for streaming results) and Message (for history).
type ToolCalls struct{ Items []*ToolCall }

// Summary is a condensed handoff summary replacing older conversation history.
type Summary struct{ Text string }

func (*OutputText) isEvent()      {}
func (*OutputReasoning) isEvent() {}
func (*OutputFnCall) isEvent()    {}
func (*OutputFnArgs) isEvent()    {}
func (*OutputErr) isEvent()       {}
func (*TokenUsage) isEvent()      {}
func (*Log) isEvent()             {}
func (*Spin) isEvent()            {}
func (*ToolCalls) isEvent()       {}

func (*OutputErr) isMessage()      {}
func (*UserPrompt) isMessage()     {}
func (*AgentReasoning) isMessage() {}
func (*AgentResponse) isMessage()  {}
func (*ToolCalls) isMessage()      {}
func (*Summary) isMessage()        {}

// Built-in tool names registered with the agent runtime.
const (
	BashToolName    = "bash"
	AgentToolName   = "agent"
	LuaToolName     = "lua"
	CompactToolName = "compact"
)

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
