// Package a2aserver exposes an ag app.Runtime as an A2A (Agent2Agent) protocol
// server supporting JSON-RPC, HTTP+JSON REST, optional gRPC, and optional v0.3
// compatibility endpoints.
//
// Files are organized by concern:
//   - server.go, middleware.go: Server lifecycle, HTTP/gRPC wiring, panic recovery,
//     body limits, send validation, and route constants.
//   - executor.go, artifact_sink.go, keyed_lock.go: agentExecutor bridging A2A tasks
//     to core.Agent.Run, coalesced artifact streaming, and per-key locking.
//   - prompt.go: MIME output negotiation and A2A message/part prompt formatting.
//   - card.go: Public and extended AgentCard construction and merging.
//   - auth.go: Optional Bearer token and API key authentication interceptor.
//   - input_required.go: a2a_request_input tool and input-required status event builder.
//   - task_store.go, task_query.go, push_store.go, context_store.go, store_io.go:
//     Disk-backed atomic JSON stores and task filtering/pagination/projection.
//
// JSON encoding note: a2a-go types implement encoding/json v1 custom marshalers
// and must be serialized with stdlib encoding/json (aliased as stdjson), while
// internal ag maps/structs use encoding/json/v2.
package a2aserver
