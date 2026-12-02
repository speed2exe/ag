# ag

`ag` is a lightweight Go CLI coding and task-execution agent—and an [A2A (Agent2Agent)](https://a2a-protocol.org/latest/) protocol server—that works across Anthropic, OpenAI, and Gemini models.

It streams syntax-highlighted Markdown to your terminal, persists conversation contexts on disk, and connects to external capabilities via built-in tools, [MCP](https://modelcontextprotocol.io/) servers, A2A agents, Agent Skills (`SKILL.md`), and project-level `AGENTS.md` files.

## Features

- **Multi-provider LLMs**: Anthropic Messages API, OpenAI Responses API (and OpenAI-compatible endpoints), and Gemini Interactions API—with streaming output and reasoning/thinking display.
- **Interactive & piped CLI**: Readline-powered interactive REPL with persistent input history, or one-shot execution from `stdin`.
- **Resumable conversations & automatic compaction**: Disk-backed conversation contexts with session keys (`-s`), context IDs (`-c`), automatic summarization when history grows long, and an on-demand `compact` tool.
- **Built-in tools**: Shell execution (`bash`), embedded Lua scripting (`lua`), isolated subagents (`agent`), and context compaction (`compact`).
- **Extensible ecosystem**:
  - **MCP servers** over `stdio`, Streamable HTTP (`http`), and legacy `sse`.
  - **A2A client** to discover and invoke remote A2A agents.
  - **A2A server (`cmd/a2a`)** to expose `ag` itself over JSON-RPC, HTTP+JSON REST, optional gRPC, and optional v0.3 compatibility endpoints.
  - **Agent Skills (`SKILL.md`)** loaded on demand or preloaded at startup.
  - **`AGENTS.md` discovery** walking from the current directory up to the `.git` root.

## Installation

### Requirements

- **Go 1.27+**
- For the default **cgo** build (GNU `readline` editing + C `lua` interpreter): `pkg-config`, `readline`, and `lua`.
- Alternatively, build with **`CGO_ENABLED=0`** for a pure-Go binary with no C dependencies (uses `bufio.Scanner` for input and [`lunar`](https://github.com/mmcdole/lunar) for Lua).

### Build from source

**macOS (Homebrew):**

```sh
brew install go pkg-config readline lua
export PKG_CONFIG_PATH="/opt/homebrew/opt/readline/lib/pkgconfig:$PKG_CONFIG_PATH"

go build -o ag ./cmd/cli
go build -o ag-a2a ./cmd/a2a
```

**Debian / Ubuntu:**

```sh
sudo apt-get install pkg-config libreadline-dev liblua5.4-dev

go build -o ag ./cmd/cli
go build -o ag-a2a ./cmd/a2a
```

**Nix:**

```sh
nix-shell -p lua pkg-config readline --run 'go build -o ag ./cmd/cli && go build -o ag-a2a ./cmd/a2a'
```

**Pure Go (no C dependencies):**

```sh
CGO_ENABLED=0 go build -o ag ./cmd/cli
CGO_ENABLED=0 go build -o ag-a2a ./cmd/a2a
```

Or install directly into `$GOBIN`:

```sh
go install github.com/speed2exe/ag/cmd/cli@latest
go install github.com/speed2exe/ag/cmd/a2a@latest
```

## Quick Start

Configure an LLM provider via environment variables or CLI flags.

> **Note:** CLI flags use space-separated values (`--flag value`), not `--flag=value`. CLI flags override `AG_*` environment variables.

### Choose a provider

**Anthropic:**

```sh
export AG_LLM_PROVIDER=anthropic
export AG_ANTHROPIC_MODEL=claude-sonnet-4-6
export ANTHROPIC_API_KEY=sk-ant-...

./ag
```

**OpenAI (or OpenAI-compatible Responses API):**

```sh
export AG_LLM_PROVIDER=openai
export AG_OPENAI_MODEL=gpt-4o
export OPENAI_API_KEY=sk-...   # or AG_OPENAI_API_KEY

./ag
```

**Gemini:**

```sh
export AG_LLM_PROVIDER=gemini
export AG_GEMINI_MODEL=gemini-2.5-pro
export GEMINI_API_KEY=...      # or GOOGLE_API_KEY / AG_GEMINI_API_KEY

./ag
```

### Interactive mode

Run `./ag` in a terminal to start a multi-turn session:

- Press **Enter** to submit a prompt.
- End a line with `\` to continue a multi-line prompt.
- Press **Ctrl+C** to interrupt the current generation/tool call.
- Press **Ctrl+D** to exit.

After every turn, `ag` prints `--context-id <id>` so you can resume the conversation later.

### Resuming conversations

Use a named **session key** in interactive mode to automatically save and resume a conversation across restarts:

```sh
./ag -s my-feature
```

Or continue from a specific **context ID** (works in both interactive and piped mode):

```sh
./ag -c 2026-01-15T10:30:00.123456789Z
```

(`-s`/`--session-key` and `-c`/`--context-id` are mutually exclusive.)

### Piped / non-interactive mode

When `stdin` is not a terminal, `ag` reads the entire prompt from `stdin`, runs to completion, and exits:

```sh
echo "Summarize the changes in the last 3 git commits" | ./ag
```

```sh
git diff | ./ag --llm-provider openai --openai-model gpt-4o
```

## Built-in Tools

| Tool | Description |
| --- | --- |
| `bash` | Runs shell commands via `bash -c <cmd>` and returns `stdout`, `stderr`, and `exit_code`. |
| `lua` | Executes Lua scripts in an embedded VM and returns `stdout`, `stderr`, and return values. |
| `agent` | Delegates a task to an isolated subagent with no parent conversation history and an explicit subset of tools and skills. |
| `compact` | Schedules on-demand conversation compaction to summarize history and reduce context size before the next turn. |
| `a2a_request_input` | *(A2A server only)* Pauses an A2A task in `TASK_STATE_INPUT_REQUIRED` to ask the caller for clarification or confirmation. |

## Customization & Extensibility

### System instructions & `AGENTS.md`

`ag` automatically assembles system instructions in this order:

1. **Global instructions**: `~/.ag/instruction.md` (override with `--instruction-path` / `AG_INSTRUCTION_PATH`).
2. **Project `AGENTS.md` files**: Walks from the current working directory up to the `.git` root and loads every `AGENTS.md` outermost-first, so closer files take implicit precedence.
3. **Agent Skills**: Preloaded skills and metadata for on-demand skills.
4. **A2A Agent Cards**: Discovered remote A2A agents (when `--a2a-urls` is configured).

### Agent Skills (`SKILL.md`)

Point `ag` at directories or `SKILL.md` files using `--skill-paths` (or `AG_SKILL_PATHS`). Directories are searched recursively for `SKILL.md` files with YAML frontmatter:

```markdown
---
name: deploy-check
description: Verify release readiness before deploying.
---

1. Run `go test -race ./...`
2. Verify `git status` is clean
...
```

- `--skill-paths` / `AG_SKILL_PATHS`: Exposes each skill's frontmatter and file path to the agent so it can read the full `SKILL.md` on demand.
- `--preload-skill-paths` / `AG_PRELOAD_SKILL_PATHS`: Injects the full `SKILL.md` contents directly into the system prompt at startup.

### MCP Servers

Connect external tools from [Model Context Protocol](https://modelcontextprotocol.io/) servers with `--mcp-conf-paths` / `AG_MCP_CONF_PATHS` (comma-separated, or pass the flag multiple times).

Example `mcp.json`:

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."],
      "env": {
        "NODE_ENV": "production"
      }
    },
    "remote_http": {
      "url": "https://example.com/mcp",
      "headers": {
        "Authorization": "Bearer YOUR_TOKEN"
      }
    },
    "legacy_sse": {
      "type": "sse",
      "url": "https://example.com/sse"
    }
  }
}
```

- Set `command` (plus optional `args`/`env`) for `stdio` servers.
- Set `url` (plus optional `headers`) for Streamable HTTP servers; add `"type": "sse"` for legacy SSE transport.
- MCP tools are registered as `<serverName>_<toolName>`.

### Calling Remote A2A Agents (Client)

Pass one or more A2A agent base URLs via `--a2a-urls` / `AG_A2A_URLS`:

```sh
./ag --a2a-urls http://localhost:8080,https://agent.example.com
```

`ag` fetches each agent's Agent Card, includes it in the instructions, and exposes A2A protocol tools (`a2a_send_message`, `a2a_send_streaming_message`, `a2a_get_task`, `a2a_list_tasks`, `a2a_cancel_task`, `a2a_subscribe_to_task`, push-config tools, and `a2a_get_extended_agent_card`).

## Running as an A2A Server (`cmd/a2a`)

`ag-a2a` exposes `ag` as an A2A v1.0 server with persistent task, push-notification, and context stores.

```sh
./ag-a2a \
  --llm-provider anthropic \
  --anthropic-model claude-sonnet-4-6 \
  --a2a-addr :8080 \
  --a2a-name my-coding-agent \
  --a2a-bearer-token secret-token
```

**Endpoints exposed by default:**

| Protocol | Path / Address |
| --- | --- |
| Agent Card (v1.0) | `GET /.well-known/agent-card.json` |
| JSON-RPC (v1.0) | `POST /jsonrpc` (and `POST /`) |
| HTTP+JSON REST (v1.0) | `/` |
| v0.3 compatibility *(enabled by default)* | `/.well-known/agent.json`, `/v0/jsonrpc`, `/v1/...` |
| gRPC *(optional)* | Set `--a2a-grpc-addr :9090` |

Authentication is optional and supports Bearer tokens (`--a2a-bearer-token`) and/or API keys (`--a2a-api-key`, default header `X-API-Key`). Push-notification webhooks targeting loopback or private networks are blocked by default for SSRF protection (override with `--a2a-allow-private-push`).

## Configuration Reference

Run `./ag --help` or `./ag-a2a --help` for full usage details.

### Common options (`ag` and `ag-a2a`)

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--llm-provider` | `AG_LLM_PROVIDER` | *(required)* | `anthropic`, `openai`, or `gemini` |
| `--anthropic-model` | `AG_ANTHROPIC_MODEL` | | Anthropic model name |
| `--anthropic-base-url` | `AG_ANTHROPIC_BASE_URL` | | Custom Anthropic API base URL |
| `--openai-model` | `AG_OPENAI_MODEL` | | OpenAI model name |
| `--openai-api-key` | `AG_OPENAI_API_KEY` | | OpenAI API key (falls back to `OPENAI_API_KEY`) |
| `--openai-base-url` | `AG_OPENAI_BASE_URL` | | OpenAI-compatible API base URL |
| `--gemini-model` | `AG_GEMINI_MODEL` | | Gemini model name |
| `--gemini-api-key` | `AG_GEMINI_API_KEY` | | Gemini API key (falls back to `GEMINI_API_KEY` / `GOOGLE_API_KEY`) |
| `--gemini-base-url` | `AG_GEMINI_BASE_URL` | | Custom Gemini API base URL |
| `--instruction-path` | `AG_INSTRUCTION_PATH` | `~/.ag/instruction.md` | Markdown file prepended to the system prompt |
| `--skill-paths` | `AG_SKILL_PATHS` | | Comma-separated paths/dirs for on-demand `SKILL.md` files |
| `--preload-skill-paths` | `AG_PRELOAD_SKILL_PATHS` | | Comma-separated paths/dirs for preloaded `SKILL.md` files |
| `--mcp-conf-paths` | `AG_MCP_CONF_PATHS` | | Comma-separated paths to MCP JSON config files |
| `--a2a-urls` | `AG_A2A_URLS` | | Comma-separated remote A2A agent URLs |
| `--context-dir` | `AG_CONTEXT_DIR` | `~/.ag/contexts` | Directory for persisted conversation contexts |
| `--context-ttl` | `AG_CONTEXT_TTL` | `168h0m0s` (7d) | Auto-delete contexts older than this duration |
| `--max-messages-before-user-prompt` | `AG_MAX_MESSAGES_BEFORE_USER_PROMPT` | `32` | Summarize history before a new user turn once exceeded |
| `--max-steps-after-user-prompt` | `AG_MAX_STEPS_AFTER_USER_PROMPT` | `32` | Maximum agent loop steps mid-turn before forcing a progress checkpoint summary (`<= 0` disables) |
| `--logging-enabled` | `AG_LOGGING_ENABLED` | `false` | Enable debug logging to file |
| `--log-path` | `AG_LOG_PATH` | `./ag.log` | Path for log file when logging is enabled |

### CLI-only options (`ag`)

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `-s`, `--session-key` | `AG_SESSION_KEY` | | Named session key to create or resume (interactive mode) |
| `-c`, `--context-id` | `AG_CONTEXT_ID` | | Context ID from a prior run to continue |
| `--session-path` | `AG_SESSION_PATH` | `~/.ag/sessions.json` | JSON file mapping session keys to context IDs |
| `--history-file-path` | `AG_HISTORY_FILE_PATH` | `~/.ag/history.json` | File storing interactive prompt history |
| `--history-max-count` | `AG_HISTORY_MAX_COUNT` | `128` | Maximum number of history entries to keep |

### A2A server options (`ag-a2a`)

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--a2a-addr` | `AG_A2A_ADDR` | `:8080` | HTTP listen address |
| `--a2a-grpc-addr` | `AG_A2A_GRPC_ADDR` | | Optional gRPC listen address (e.g. `:9090`) |
| `--a2a-url` | `AG_A2A_URL` | `http://localhost:<port>` | Public HTTP base URL advertised in the Agent Card |
| `--a2a-grpc-url` | `AG_A2A_GRPC_URL` | `localhost:<port>` | Public gRPC target advertised in the Agent Card |
| `--a2a-data-dir` | `AG_A2A_DATA_DIR` | `~/.ag/a2a` | Directory for persisted tasks, push configs, contexts, and uploads |
| `--a2a-name` | `AG_A2A_NAME` | `ag` | Agent name in the Agent Card |
| `--a2a-description` | `AG_A2A_DESCRIPTION` | `Autonomous coding and task execution agent powered by ag` | Agent description in the Agent Card |
| `--a2a-version` | `AG_A2A_VERSION` | `1.0.0` | Agent version in the Agent Card |
| `--a2a-provider-org` | `AG_A2A_PROVIDER_ORG` | | Optional `provider.organization` in the Agent Card |
| `--a2a-provider-url` | `AG_A2A_PROVIDER_URL` | | Optional `provider.url` in the Agent Card |
| `--a2a-icon-url` | `AG_A2A_ICON_URL` | | Optional icon URL in the Agent Card |
| `--a2a-doc-url` | `AG_A2A_DOC_URL` | | Optional documentation URL in the Agent Card |
| `--a2a-card-path` | `AG_A2A_CARD_PATH` | | JSON file to customize/override the public Agent Card |
| `--a2a-extended-card-path` | `AG_A2A_EXTENDED_CARD_PATH` | | JSON file for the authenticated extended Agent Card |
| `--a2a-input-modes` | `AG_A2A_INPUT_MODES` | `text/plain,text/markdown,application/json,application/octet-stream` | Supported input MIME types |
| `--a2a-output-modes` | `AG_A2A_OUTPUT_MODES` | `text/plain,text/markdown,application/json` | Supported output MIME types |
| `--a2a-bearer-token` | `AG_A2A_BEARER_TOKEN` | | Optional Bearer token for authentication |
| `--a2a-api-key` | `AG_A2A_API_KEY` | | Optional API key for authentication |
| `--a2a-api-key-header` | `AG_A2A_API_KEY_HEADER` | `X-API-Key` | Header / gRPC metadata key for API key auth |
| `--a2a-compat-v0` | `AG_A2A_COMPAT_V0` | `true` | Enable A2A v0.3 compatibility endpoints |
| `--a2a-allow-private-push` | `AG_A2A_ALLOW_PRIVATE_PUSH` | `false` | Allow push webhooks to loopback/private networks |
| `--a2a-keep-alive` | `AG_A2A_KEEP_ALIVE` | `15s` | SSE keep-alive interval (`0` disables) |
| `--a2a-inactivity-timeout` | `AG_A2A_INACTIVITY_TIMEOUT` | `0` (disabled) | Inactivity timeout for task execution |
| `--a2a-max-concurrent-tasks` | `AG_A2A_MAX_CONCURRENT_TASKS` | `0` (unlimited) | Maximum concurrent task executions |

## Local Data Layout (`~/.ag`)

By default, `ag` stores local state under `~/.ag/`:

```text
~/.ag/
├── instruction.md   # Optional global system prompt instructions
├── sessions.json    # Session key -> context ID mappings
├── history.json     # Interactive prompt history
├── contexts/        # Conversation transcripts (auto-pruned after --context-ttl)
└── a2a/             # A2A server tasks, push configs, context mappings, and uploads
```

## Development

For repository architecture, coding conventions, and contributor guidelines, see [AGENTS.md](AGENTS.md).

```sh
# Build & vet (both cgo and pure-Go modes)
go build ./... && go vet ./...
CGO_ENABLED=0 go build ./... && CGO_ENABLED=0 go vet ./...

# Run tests
go test -race ./...
```
