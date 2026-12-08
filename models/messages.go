// Package models defines the core data types shared across providers, core
// turn orchestration, persistence, rendering, and built-in tools.
//
// The package organizes types into two sealed hierarchies:
//   - Event: items emitted on streaming channels from LLM providers and core.
//   - Message: conversation history entries persisted by store.Store and
//     translated by each LLM provider (llm/anthropic, llm/openai, llm/gemini).
//
// Two types intentionally span both hierarchies:
//   - OutputErr implements Event and Message.
//   - ToolCalls implements Event and Message.
//
// Whenever a new Message type is added, it must be handled in store/store.go
// and all three LLM providers. Whenever a new Event type is added, it should be
// checked in core/core.go and render/event_printer.go.
package models

// Message is a sealed interface implemented by all conversation history entries
// persisted in SQLite by store.Store and translated by LLM providers.
type Message interface{ isMessage() }

// UserPrompt is a prompt submitted by the user.
type UserPrompt struct {
	Text string `json:"Text"`
}

func (*UserPrompt) isMessage() {}

// AgentReasoning is the accumulated reasoning/thinking text from a model turn.
type AgentReasoning struct {
	Reasoning string `json:"Reasoning"`
}

func (*AgentReasoning) isMessage() {}

// AgentResponse is the accumulated response text from a model turn.
type AgentResponse struct {
	Text string `json:"Text"`
}

func (*AgentResponse) isMessage() {}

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

func (*ToolCalls) isMessage() {}
func (*ToolCalls) isEvent()   {}

// ContextId links a persisted context to its parent context ID in SQLite.
// It is expanded by store.Store.LoadContext and never sent to LLM providers.
type ContextId struct {
	Id string `json:"Id"`
}

func (*ContextId) isMessage() {}

// Summary is a condensed handoff summary replacing older conversation history.
type Summary struct {
	Text string `json:"Text"`
}

func (*Summary) isMessage() {}
