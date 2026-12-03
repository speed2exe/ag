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

- `cmd/cli/` — Interactive/piped CLI entrypoint (`main.go`), session & prompt
  history persistence.
- `cmd/a2a/` — A2A protocol server entrypoint (`main.go`) serving JSON-RPC,
  HTTP+JSON REST, optional gRPC, and optional v0.3 compatibility endpoints.
- `app/` — Shared runtime initialization (`Runtime`, `Init`, `(*Runtime).NewState`,
  `BuildTools`, `BuildInstructions`, `RemoveOldContexts`) used by both `cmd/cli`
  and `cmd/a2a`.
- `a2aserver/` — A2A server implementation:
  - `server.go` — HTTP/gRPC server setup and route constants
  - `executor.go`, `prompt.go` — `AgentExecutor` turn execution and A2A message
    formatting
  - `task_store.go`, `push_store.go`, `context_store.go`, `store_io.go` —
    disk-backed stores (`FileTaskStore`, `FilePushConfigStore`, `ContextMapStore`)
  - `auth.go`, `card.go`, `input_required.go` — Bearer/API-key auth, Agent Card
    builder, and `a2a_request_input` tool
- `core/` — Streaming agentic turn loop (`core.go`), stream handlers
  (`stream.go`), and automatic/on-demand compaction (`compact.go`).
- `llm/` — `Model` interface (`llm.go`), shared provider helpers
  (`llm/internal/provider/`), and provider clients:
  - `llm/anthropic/` — Anthropic Messages API
  - `llm/openai/` — OpenAI Responses API
  - `llm/gemini/` — Gemini Interactions API
- `render/` — Streaming ANSI terminal renderer (`event_printer.go`,
  `EventPrinter`) and Markdown/HTML/JSON/code formatting (`markdown.go`).
- `models/` — Sealed `Event` (`events.go`), `Message` (`messages.go`),
  and built-in tool input/output structs (`tools.go`).
- `tool/` — `Tool` definition (`tool.go`), `NewJSONTool` & `SortedListFromMap`
  (`json.go`), and implementations:
  - `tool/builtin/` — `bash`, `agent` (subagent), `lua` (C Lua via CGo in
    `lua.go`), `compact`
  - `tool/mcp/` — MCP server config loader and tool adapters (`stdio`, `http`, `sse`)
  - `tool/a2a/` — A2A client discovery (`client.go`) and `a2a_`-prefixed tools (`tools.go`)
  - `tool/skill/` — `SKILL.md` YAML frontmatter/preload loader (`loader.go`) and
    instruction builder (`skill.go`)
- `setting/` — Settings struct & defaults (`setting.go`), flag/env definitions
  (`flags.go`), and custom CLI/env parser (`parser.go`).
- `state/` — Request-scoped `context.Context` container (`Printer`, `Settings`,
  `Llm`, `ToolsByName`, `Skills`, `A2a`, `Store`).
- `store/` — SQLite persistence (`~/.ag/sqlite3.db` via `mattn/go-sqlite3`,
  CGo required) for conversation contexts (linked via `ContextId`) and
  interactive prompt history.
- `agentsmd/` — Walks from working directory up to `.git` root collecting
  `AGENTS.md` files outermost-first.
- `printer/` — Thread-safe buffered ANSI terminal writer with indentation support.
- `readline/` — GNU readline bindings via CGo (`readline.go`).
- `consts/` — Built-in tool name constants (`const.go`) and `//go:embed`
  summarization/compaction prompts (`prompts.go`, `prompts/*.md`).
- `log/` — Optional file logger enabled via `--logging-enabled` (`Close()` on shutdown).

## Architecture & Conventions

- **Go 1.27 idioms & `encoding/json/v2`**: Code uses Go 1.27 stdlib features
  including `encoding/json/v2`, `errors.AsType`, `sync.WaitGroup.Go`,
  `new(expr)`, and `slices`/`maps` helpers. Prefer `encoding/json/v2` for JSON;
  only import `encoding/json` (aliased as `stdjson`) when interoperating with a
  third-party type that requires v1 semantics (such as `a2a-go` types).
- **CGo mandatory**: Compilation requires `CGO_ENABLED=1` (there are no `!cgo`
  fallbacks). `store/` (`github.com/mattn/go-sqlite3`), `readline/` (GNU
  `readline`), and `tool/builtin/lua.go` (C `lua`) all require CGo (`//go:build cgo`).
- **Provider subpackage boundary**: `llm` imports `llm/anthropic`, `llm/openai`,
  and `llm/gemini`, so provider subpackages cannot import `llm`; shared provider
  helpers live in `llm/internal/provider`.
- **Adding `models.Message` or `models.Event` types**:
  - New `models.Message` types must be handled in `store/store.go`
    (`SaveContext`/`LoadContext`) and all three providers (`llm/anthropic`, `llm/openai`,
    `llm/gemini`) — providers panic and `SaveContext` returns an error on unknown message types.
  - New `models.Event` types should be checked against `core/stream.go`
    (`outputAccumulator`, `toolCallExtractor`) and `render/event_printer.go`
    (`EventPrinter`).
- **Adding a built-in tool**: Define input/output structs in `models/tools.go`,
  add the name constant in `consts/const.go`, build it with `tool.NewJSONTool` in
  `tool/builtin/` (JSON schema is derived automatically via
  `github.com/google/jsonschema-go/jsonschema` from `json` and `jsonschema`
  struct tags), and register it in `BuildTools` in `app/app.go`.
- **Prompt cache determinism**: Keep tools (`tool.SortedListFromMap`) and
  instruction/skill lists sorted deterministically so system prompt prefixes
  stay cacheable across turns.
- **Subagent isolation**: `tool/builtin/agent.go` isolates subagents by
  shallow-copying `state.State` with scoped `ToolsByName`/`Skills` and indenting
  `st.Printer`. Do not mutate maps on a shared parent `state.State`.
- **Settings & CLI flags**: `setting/parser.go` implements a custom flag parser
  (not stdlib `flag`). Register new options in `setting/flags.go`
  (`commonFlagDefs` / `cliFlagDefs` / `a2aServerFlagDefs`) with both a `--flag`
  and an `AG_*` env var (CLI flags override env vars).
