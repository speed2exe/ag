package models

// Message is a sealed interface implemented by all conversation history entries
// persisted in SQLite by store.Store and translated by LLM providers.
type Message interface{ isMessage() }

// UserPrompt is a prompt submitted by the user.
type UserPrompt struct{ Text string }

func (*UserPrompt) isMessage() {}

// AgentReasoning is the accumulated reasoning/thinking text from a model turn.
type AgentReasoning struct{ Reasoning string }

func (*AgentReasoning) isMessage() {}

// AgentResponse is the accumulated response text from a model turn.
type AgentResponse struct{ Text string }

func (*AgentResponse) isMessage() {}

// ToolCall holds a single tool invocation and its JSON-encoded result.
type ToolCall struct{ CallId, Name, Args, Result string }

// ToolCalls is a batch of tool invocations executed in a single model turn.
// It implements both Event (for streaming results) and Message (for history).
type ToolCalls struct{ Items []*ToolCall }

func (*ToolCalls) isMessage() {}
func (*ToolCalls) isEvent()   {}

// ContextId links a persisted context to its parent context ID in SQLite.
// It is expanded by store.Store.LoadContext and never sent to LLM providers.
type ContextId struct{ Id string }

func (*ContextId) isMessage() {}

// Summary is a condensed handoff summary replacing older conversation history.
type Summary struct{ Text string }

func (*Summary) isMessage() {}

// SystemReminder is an ephemeral runtime reminder appended to LLM requests
// (e.g. current agent loop step status). It is not persisted by core's context
// recorder.
type SystemReminder struct{ Text string }

func (*SystemReminder) isMessage() {}
