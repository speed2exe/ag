package setting

import (
	"flag"
	"fmt"
	"strings"
	"time"
)

// csvValue implements flag.Value for comma-separated string slices.
// When replace is true, the first CLI or env assignment clears default items;
// otherwise values are appended (with env values prepended before CLI values).
type csvValue struct {
	dst     *[]string
	replace bool
	cleared bool
}

func (v *csvValue) String() string {
	if v.dst == nil {
		return ""
	}
	return strings.Join(*v.dst, ",")
}

func (v *csvValue) Set(raw string) error {
	if v.replace && !v.cleared {
		*v.dst = nil
		v.cleared = true
	}
	*v.dst = append(*v.dst, parseCSV(raw)...)
	return nil
}

func parseCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (s *Settings) flagSet(progName string, m mode) *flag.FlagSet {
	fs := flag.NewFlagSet(progName, flag.ContinueOnError)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: %s [options]\n\n", fs.Name())
		if m == modeA2AServer {
			fmt.Fprintln(out, "Description:\n  Run ag as an A2A (Agent2Agent) protocol server.\n\nOptions:")
		} else {
			fmt.Fprintln(out, "Input:\n  Read the user message from stdin.\n\nOptions:")
		}
		fs.PrintDefaults()
	}

	bind := func(ptr any, name, usage string) {
		switch p := ptr.(type) {
		case *string:
			fs.StringVar(p, name, *p, usage)
		case *bool:
			fs.BoolVar(p, name, *p, usage)
		case *int:
			fs.IntVar(p, name, *p, usage)
		case *time.Duration:
			fs.DurationVar(p, name, *p, usage)
		case *[]string:
			fs.Var(&csvValue{dst: p, replace: len(*p) > 0}, name, usage)
		case flag.Value:
			fs.Var(p, name, usage)
		default:
			panic(fmt.Sprintf("unsupported flag type %T for --%s", ptr, name))
		}
	}

	// Common flags.
	bind(&s.InstructionPath, "instruction-path",
		"Path to a Markdown file whose contents are prepended to the system prompt")
	bind(&s.LogFilePath, "log-path", "Log file path")
	bind(&s.LoggingEnabled, "logging-enabled",
		"Enable logging to file. By default, logging is disabled. If enabled, logs will be written to the path specified by --log-path.")
	bind(&s.DBPath, "db-path",
		"Path to SQLite database file storing conversation contexts and prompt history.")
	bind(&s.ContextTtl, "context-ttl",
		"Time-to-live for conversation contexts. Contexts older than this duration will be automatically deleted.")
	bind(&s.SkillPaths, "skill-paths",
		"comma-separated list of paths to search for skill definitions. Paths can be directories or SKILL.md files. Directories are searched recursively for SKILL.md files.")
	bind(&s.PreloadSkillPaths, "preload-skill-paths",
		"like skill-paths but loaded during agent initialization instead of on demand. Use this for skills that must be available from the start.")
	bind(&s.McpConfPaths, "mcp-conf-paths",
		"comma-separated list of paths to MCP config files. See: https://gofastmcp.com/integrations/mcp-json-configuration")
	bind(&s.A2aUrls, "a2a-urls",
		"comma-separated list of a2a urls. See: https://a2a-protocol.org/latest/")
	bind(&s.MaxMessagesBeforeUserPrompt, "max-messages-before-user-prompt",
		"Maximum number of messages to keep before the last user prompt, older messages will be summarized and replaced with a summary message")
	bind(&s.MaxStepsAfterUserPrompt, "max-steps-after-user-prompt",
		"Maximum number of agent loop steps after the last user prompt before forcing a progress checkpoint summary (<= 0 disables automatic checkpointing)")
	bind(&s.LlmProvider, "llm-provider",
		"LLM provider to use, e.g. 'anthropic', 'openai', or 'gemini' (required, or set AG_LLM_PROVIDER)")
	bind(&s.AnthropicBaseUrl, "anthropic-base-url", "Anthropic API base URL")
	bind(&s.AnthropicModel, "anthropic-model", "Anthropic model name, e.g. glm-5")
	bind(&s.OpenAIBaseURL, "openai-base-url", "OpenAI-compatible API base URL")
	bind(&s.OpenAIApiKey, "openai-api-key", "OpenAI API key")
	bind(&s.OpenAIModel, "openai-model", "OpenAI model name, e.g. gpt-4o")
	bind(&s.GeminiBaseURL, "gemini-base-url", "Gemini API base URL")
	bind(&s.GeminiApiKey, "gemini-api-key", "Gemini API key (falls back to GEMINI_API_KEY / GOOGLE_API_KEY)")
	bind(&s.GeminiModel, "gemini-model", "Gemini model name, e.g. gemini-4-hydrogen")

	switch m {
	case modeCLI:
		bind(&s.SessionPath, "session-path",
			"Path to a JSON file that stores mapping of session keys to context IDs")
		bind(&s.SessionKey, "session-key",
			"Specify a session key to use for this run or resume a previous session, session key is mapped to a context ID and would be updated on conversation turn.")
		fs.Var(fs.Lookup("session-key").Value, "s", "Shorthand for --session-key")
		bind(&s.ContextId, "context-id",
			"Context ID from a previous run, to continue a prior conversation")
		fs.Var(fs.Lookup("context-id").Value, "c", "Shorthand for --context-id")
		bind(&s.HistoryMaxCount, "history-max-count",
			"Maximum number of historical user input to keep")
		bind(&s.BellOnDone, "bell-on-done",
			"Ring the terminal bell when an interactive response finishes")

	case modeA2AServer:
		bind(&s.A2aServerAddr, "a2a-addr",
			"HTTP listen address for A2A JSON-RPC, HTTP+JSON REST, and Agent Card endpoints")
		bind(&s.A2aServerGrpcAddr, "a2a-grpc-addr",
			"Optional gRPC listen address for A2A gRPC transport (e.g. ':9090'; disabled if empty)")
		bind(&s.A2aServerPublicURL, "a2a-url",
			"Public HTTP base URL advertised in the Agent Card (defaults to http://localhost:<port> from --a2a-addr)")
		bind(&s.A2aServerGrpcURL, "a2a-grpc-url",
			"Public gRPC endpoint advertised in the Agent Card (defaults to localhost:<port> from --a2a-grpc-addr)")
		bind(&s.A2aServerDataDir, "a2a-data-dir",
			"Directory to persist A2A tasks, push notification configs, context mappings, and uploaded files")
		bind(&s.A2aServerName, "a2a-name", "Agent name advertised in the Agent Card")
		bind(&s.A2aServerDescription, "a2a-description",
			"Agent description advertised in the Agent Card")
		bind(&s.A2aServerVersion, "a2a-version", "Agent version advertised in the Agent Card")
		bind(&s.A2aServerProviderOrg, "a2a-provider-org",
			"Optional organization name for AgentCard.provider.organization")
		bind(&s.A2aServerProviderURL, "a2a-provider-url",
			"Optional URL for AgentCard.provider.url")
		bind(&s.A2aServerIconURL, "a2a-icon-url", "Optional icon URL advertised in the Agent Card")
		bind(&s.A2aServerDocURL, "a2a-doc-url",
			"Optional documentation URL advertised in the Agent Card")
		bind(&s.A2aServerCardPath, "a2a-card-path",
			"Optional path to a JSON Agent Card file to customize/override the public Agent Card")
		bind(&s.A2aServerExtendedCardPath, "a2a-extended-card-path",
			"Optional path to a JSON Agent Card file for the extended authenticated Agent Card")
		bind(&s.A2aServerInputModes, "a2a-input-modes",
			"Comma-separated list of supported input MIME types declared in the Agent Card")
		bind(&s.A2aServerOutputModes, "a2a-output-modes",
			"Comma-separated list of supported output MIME types declared in the Agent Card")
		bind(&s.A2aServerBearerToken, "a2a-bearer-token",
			"Optional Bearer token required to authenticate A2A requests (Authorization: Bearer <token>)")
		bind(&s.A2aServerApiKey, "a2a-api-key",
			"Optional API key required to authenticate A2A requests")
		bind(&s.A2aServerApiKeyHeader, "a2a-api-key-header",
			"HTTP header / gRPC metadata name for API key authentication")
		bind(&s.A2aServerCompatV0, "a2a-compat-v0",
			"Enable A2A v0.3 compatibility endpoints (/.well-known/agent.json, /v0/jsonrpc, /v1/*, v0 gRPC)")
		bind(&s.A2aServerAllowPrivatePush, "a2a-allow-private-push",
			"Allow push notification webhooks targeting loopback/private networks (disabled by default for SSRF protection)")
		bind(&s.A2aServerKeepAlive, "a2a-keep-alive",
			"SSE keep-alive interval for streaming responses (0 disables keep-alive)")
		bind(&s.A2aServerInactivityTimeout, "a2a-inactivity-timeout",
			"Optional inactivity timeout for agent task execution (0 disables timeout)")
		bind(&s.A2aServerMaxConcurrent, "a2a-max-concurrent-tasks",
			"Maximum number of concurrent task executions (0 means unlimited)")
	}

	return fs
}
