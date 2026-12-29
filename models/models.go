// Package models defines the core data types shared across providers, agent
// turn orchestration, persistence, rendering, and built-in tools.
//
// Types are organized into two sealed hierarchies:
//   - Event: items streamed from LLM providers and app.Agent.Run.
//   - Message: conversation history entries persisted by store.Store and
//     translated by each LLM provider in package llm.
//
// OutputErr, ToolCalls, and Summary intentionally implement both Event and Message.
package models

import "time"

// Event is a sealed interface implemented by all items streamed from LLM
// providers and app.Agent.Run.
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
type OutputErr struct {
	Err string `json:"Err"`
}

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

// Log carries a status, warning, or progress message (e.g. summarization start/finish).
type Log struct {
	Text string
	Warn bool
}

// Spin instructs terminal renderers to show an elapsed-time spinner while
// waiting for model or tool activity.
type Spin struct{}

// UserPrompt is a prompt submitted by the user.
type UserPrompt struct {
	Text string `json:"Text"`
	// Time is when the prompt was submitted. It is zero for prompts saved
	// before it was recorded, and for internal ones.
	Time time.Time `json:"Time,omitzero"`
}

// AgentResponse is the accumulated response text from a model turn.
type AgentResponse struct {
	Text string `json:"Text"`
}

// ToolCall holds a single tool invocation and its JSON-encoded result.
type ToolCall struct {
	CallId string `json:"CallId"`
	Name   string `json:"Name"`
	Args   string `json:"Args"`
	Result string `json:"Result"`
}

// ToolCalls is a batch of tool invocations executed in a single model turn.
// It implements both Event (for streaming results) and Message (for history).
type ToolCalls struct {
	Items []*ToolCall `json:"Items"`
}

// Summary is a condensed handoff summary replacing older conversation history.
// It implements both Event (for streaming summary chunks) and Message (for history).
type Summary struct {
	Text string `json:"Text"`
}

func (*OutputText) isEvent()      {}
func (*OutputReasoning) isEvent() {}
func (*OutputFnCall) isEvent()    {}
func (*OutputFnArgs) isEvent()    {}
func (*OutputErr) isEvent()       {}
func (*TokenUsage) isEvent()      {}
func (*Log) isEvent()             {}
func (*Spin) isEvent()            {}
func (*ToolCalls) isEvent()       {}
func (*Summary) isEvent()         {}

func (*OutputErr) isMessage()     {}
func (*UserPrompt) isMessage()    {}
func (*AgentResponse) isMessage() {}
func (*ToolCalls) isMessage()     {}
func (*Summary) isMessage()       {}

// Built-in tool names referenced across packages.
const (
	BashToolName  = "bash"
	AgentToolName = "agent"
	LuaToolName   = "lua"
)

// BashInput is the JSON input accepted by the bash built-in tool.
type BashInput struct {
	Command string `json:"command"`
}

// BashOutput is the JSON output returned by the bash built-in tool.
type BashOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// LuaInput is the JSON input accepted by the lua built-in tool.
type LuaInput struct {
	Name   string `json:"name"`
	Script string `json:"script"`
}

// LuaOutput is the JSON output returned by the lua built-in tool.
type LuaOutput struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Result any    `json:"result,omitzero"`
}

// AgentOutput is the JSON output returned by the agent built-in tool.
type AgentOutput struct {
	ContextId        string     `json:"context_id,omitempty"`
	Tokens           TokenUsage `json:",embed"`
	LastResponseText string     `json:"last_response_text"`
	Error            string     `json:"error,omitempty"`
}
