# AGENTS.md

`ag` (`github.com/speed2exe/ag`) is a Go CLI coding agent supporting multiple LLM
providers (Anthropic, OpenAI Responses API, Gemini Interactions API), built-in
tools (`bash`, `agent`, `lua`, `compact`), MCP servers, A2A agents, Agent Skills
(`SKILL.md`), and `AGENTS.md` discovery.

## Build & Verify

Requires **Go 1.27+** (see `go.mod`) and **CGo** (`CGO_ENABLED=1` is mandatory;
non-CGo builds are unsupported) for SQLite (`github.com/mattn/go-sqlite3`), GNU
`readline`, and C `lua` (resolved via `pkg-config`).

### Nix

```sh
nix-shell -p lua pkg-config readline --run 'go build ./...'
```

### macOS (Homebrew)

Requires Go plus the C dependencies for CGo (`readline` and `lua`, resolved via
`pkg-config`):

```sh
export PKG_CONFIG_PATH="/opt/homebrew/opt/readline/lib/pkgconfig:$PKG_CONFIG_PATH"
brew install go pkg-config readline lua
```

### Verification

Run build, `go vet`, and tests (with CGo enabled) before finishing changes:

```sh
go build ./... && go vet ./... && go test -race ./...
```

- Build binaries explicitly with `go build -o /tmp/ag ./cmd/cli` and
  `go build -o /tmp/ag-a2a ./cmd/a2a` (or `go build ./...`) so compiled binaries
  aren't left in the repo root.

## Repository Layout

- `cmd/cli/` — Interactive/piped CLI entrypoint (`main.go`), REPL loop & prompt
  execution (`repl.go`), session persistence (`session.go`, `session_lock*.go`),
  subagent render coordination (`subagent.go`), and terminal focus tracking
  (`focus*.go`).
- `cmd/a2a/` — A2A protocol server entrypoint (`main.go`) serving JSON-RPC,
  HTTP+JSON REST, optional gRPC, and optional v0.3 compatibility endpoints.
- `app/` — Shared runtime initialization (`Runtime`, `Init`, `(*Runtime).NewAgent`
  in `app.go`) and recursive subagent scoping (`subagent.go`) used by both
  `cmd/cli` and `cmd/a2a`.
- `a2aserver/` — A2A server implementation:
  - `server.go`, `middleware.go` — HTTP/gRPC server setup, route constants, panic
    recovery, body limits, send validation, and capped referenced-task loading
  - `executor.go`, `artifact_sink.go`, `prompt.go`, `keyed_lock.go` —
    `agentExecutor` bridging A2A tasks to `core.Agent.Run` (with per-context
    locking and coalesced artifact streaming), plus A2A message formatting
  - `task_store.go`, `task_query.go`, `push_store.go`, `context_store.go`,
    `store_io.go` — disk-backed stores (`fileTaskStore`, `filePushConfigStore`,
    `contextMapStore`) and task filtering/pagination/projection
  - `auth.go`, `card.go`, `input_required.go` — Bearer/API-key auth, Agent Card
    builder, and `a2a_request_input` tool
- `core/` — Streaming agentic turn engine (`Agent`, `ContextStore`, `core.go`),
  step event collector (`stream.go`), automatic/on-demand compaction
  (`compact.go`), and embedded compaction prompts (`prompts.go`, `prompts/*.md`).
- `llm/` — `Model` interface (`llm.go`), shared provider helpers & generic
  `ThoughtCache` (`llm/internal/provider/`), and provider clients:
  - `llm/anthropic/` — Anthropic Messages API
  - `llm/openai/` — OpenAI Responses API
  - `llm/gemini/` — Gemini Interactions API
- `render/` — Streaming ANSI terminal renderer (`event_printer.go`,
  `EventPrinter`), tool-call formatting (`tool_format.go`), line-wrap/cursor
  rewriting (`rewrite.go`), ANSI sanitization (`sanitize.go`), and
  Markdown/HTML/JSON/code formatting (`markdown.go`).
- `models/` — Sealed `Event` (`events.go`), `Message` (`messages.go`), and
  built-in tool names & input/output structs (`tools.go`).
- `tool/` — `Tool` definition (`tool.go`), `NewJSONTool` & `SortedListFromMap`
  (`json.go`), and implementations:
  - `tool/builtin/` — `bash`, `agent` (subagent), `lua` (C Lua bridge in
    `lua_bridge.h`/`lua_bridge.c`, runner in `lua.go`, value decoder in
    `lua_decode.go`), `compact` (wired via `CompactRequester` callback; does not
    import `core`)
  - `tool/mcp/` — MCP server config loader (`config.go`), transport/session
    client (`client.go`), and tool adapters (`tools.go`) for `stdio`, `http`, `sse`
  - `tool/a2a/` — A2A client discovery (`client.go`), HTTP/gRPC transports &
    SSRF filtering (`transport.go`), `a2a_`-prefixed tools (`tools.go`), and
    message/part conversion (`convert.go`)
  - `tool/skill/` — `SKILL.md` YAML frontmatter/preload loader (`loader.go`),
    typed metadata accessor, and instruction builder (`skill.go`)
- `internal/` — Internal helpers shared across packages:
  - `internal/a2acompat/` — Shared A2A v0.3/v1.0 agent card parser and legacy
    card path constant used by `tool/a2a` and `a2aserver`
  - `internal/fileutil/` — Atomic file writes (`atomic.go`) and JSON string-map
    persistence (`kvmap.go`)
- `setting/` — Settings struct & defaults (`setting.go`), flag/env definitions
  (`flags.go`), and custom CLI/env parser (`parser.go`).
- `store/` — SQLite persistence (`~/.ag/sqlite3.db` via `mattn/go-sqlite3`,
  CGo required) for conversation contexts (linked via `ContextId`) and
  interactive prompt history, with `ErrContextNotFound` /
  `ErrParentContextNotFound` sentinels.
- `agentsmd/` — Walks from working directory up to `.git` root collecting
  `AGENTS.md` files outermost-first.
- `printer/` — Thread-safe buffered ANSI terminal writer with lazy indentation
  and lifecycle cleanup (`Close()`).
- `readline/` — GNU readline bindings via CGo (`readline.go`).
- `log/` — Optional file logger enabled via `--logging-enabled` (`Close()` on shutdown).

## Architecture & Conventions

- **Go 1.27 idioms & `encoding/json/v2`**: Code uses Go 1.27 stdlib features
  including `encoding/json/v2`, `errors.AsType`, `sync.WaitGroup.Go`,
  `new(expr)`, and `slices`/`maps` helpers. Prefer `encoding/json/v2` for JSON;
  only import `encoding/json` (aliased as `stdjson`) when interoperating with a
  third-party type that requires v1 semantics (such as `a2a-go` types).
- **CGo mandatory**: Compilation requires `CGO_ENABLED=1` (there are no `!cgo`
  fallbacks). `store/` (`github.com/mattn/go-sqlite3`), `readline/` (GNU
  `readline`), and `tool/builtin/lua*.{go,c,h}` (C `lua`) all require CGo
  (`//go:build cgo`).
- **Explicit dependency wiring**: `core.Agent` receives its `Model`, optional
  `ContextStore`, `Tools`, `Instructions`, and step/message limits directly as
  struct fields (no runtime service-locator in `context.Context`). `core`,
  `app`, and `tool/builtin` are UI-agnostic and do not import `printer` or
  `render`; `tool/builtin` also does not import `core` (`builtin.Compact` accepts
  a `CompactRequester` callback wired in `app/app.go`). CLI terminal rendering is
  injected via `app.AgentOptions.SubagentObserver`.
- **Provider subpackage boundary**: `llm` imports `llm/anthropic`, `llm/openai`,
  and `llm/gemini`, so provider subpackages cannot import `llm`; shared provider
  helpers live in `llm/internal/provider`.
- **Adding `models.Message` or `models.Event` types**:
  - New `models.Message` types must be handled in `store/store.go`
    (`messageKind`/`newMessageForKind`) and all three providers (`llm/anthropic`,
    `llm/openai`, `llm/gemini`) — providers panic and `SaveContext` returns an
    error on unknown message types.
  - New `models.Event` types should be checked against `core/stream.go`
    (`stepCollector`) and `render/event_printer.go` (`EventPrinter`).
- **Adding a built-in tool**: Define its name constant and input/output structs
  in `models/tools.go`, build it with `tool.NewJSONTool` in `tool/builtin/`
  (JSON schema is derived automatically via
  `github.com/google/jsonschema-go/jsonschema` from `json` and `jsonschema`
  struct tags), and register it in `(*Runtime).NewAgent` in `app/app.go`.
- **Prompt cache determinism**: Keep tools (`tool.SortedListFromMap`) and
  instruction/skill lists sorted deterministically, and pass
  `json.Deterministic(true)` to `encoding/json/v2` `json.Marshal` calls (v2
  iterates Go maps in random order by default) so prompts and tool payloads
  stay cacheable across turns.
- **Subagent isolation**: `(*Runtime).newAgentTool` in `app/subagent.go` binds
  each `agent` tool to an immutable allow-listed tool map and `skill.Skills`
  subset, re-scoping nested `agent` tools so subagents cannot escalate beyond
  their parent's permissions.
- **Settings & CLI flags**: `setting/parser.go` implements a custom flag parser
  (not stdlib `flag`). Register new options in `setting/flags.go`
  (`commonFlagDefs` / `cliFlagDefs` / `a2aServerFlagDefs`) with both a `--flag`
  and an `AG_*` env var (CLI flags override env vars).
