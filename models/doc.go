// Package models defines the core data types shared across providers, core
// turn orchestration, persistence, rendering, and built-in tools.
//
// The package organizes types into two sealed hierarchies:
//   - Event: items emitted on streaming channels from LLM providers and core.
//   - Message: conversation history entries persisted by store.CtxStore and
//     translated by each LLM provider (llm/anthropic, llm/openai, llm/gemini).
//
// Two types intentionally span both hierarchies:
//   - OutputErr implements Event and Message.
//   - ToolCalls implements Event and Message.
//
// Whenever a new Message type is added, it must be handled in store/ctx_store.go
// and all three LLM providers. Whenever a new Event type is added, it should be
// checked in core/stream.go and render/event_printer.go.
package models
