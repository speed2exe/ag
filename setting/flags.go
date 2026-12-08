package setting

import (
	"flag"
	"fmt"
	"strings"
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

	// Common flags.
	fs.StringVar(&s.InstructionPath, "instruction-path", s.InstructionPath,
		"Path to a Markdown file whose contents are prepended to the system prompt")
	fs.StringVar(&s.LogFilePath, "log-path", s.LogFilePath, "Log file path")
	fs.BoolVar(&s.LoggingEnabled, "logging-enabled", s.LoggingEnabled,
		"Enable logging to file. By default, logging is disabled. If enabled, logs will be written to the path specified by --log-path.")
	fs.StringVar(&s.DBPath, "db-path", s.DBPath,
		"Path to SQLite database file storing conversation contexts and prompt history.")
	fs.DurationVar(&s.ContextTtl, "context-ttl", s.ContextTtl,
		"Time-to-live for conversation contexts. Contexts older than this duration will be automatically deleted.")
	fs.Var(&csvValue{dst: &s.SkillPaths}, "skill-paths",
		"comma-separated list of paths to search for skill definitions. Paths can be directories or SKILL.md files. Directories are searched recursively for SKILL.md files.")
	fs.Var(&csvValue{dst: &s.PreloadSkillPaths}, "preload-skill-paths",
		"like skill-paths but loaded during agent initialization instead of on demand. Use this for skills that must be available from the start.")
	fs.Var(&csvValue{dst: &s.McpConfPaths}, "mcp-conf-paths",
		"comma-separated list of paths to MCP config files. See: https://gofastmcp.com/integrations/mcp-json-configuration")
	fs.Var(&csvValue{dst: &s.A2aUrls}, "a2a-urls",
		"comma-separated list of a2a urls. See: https://a2a-protocol.org/latest/")
	fs.IntVar(&s.MaxMessagesBeforeUserPrompt, "max-messages-before-user-prompt", s.MaxMessagesBeforeUserPrompt,
		"Maximum number of messages to keep before the last user prompt, older messages will be summarized and replaced with a summary message")
	fs.IntVar(&s.MaxStepsAfterUserPrompt, "max-steps-after-user-prompt", s.MaxStepsAfterUserPrompt,
		"Maximum number of agent loop steps after the last user prompt before forcing a progress checkpoint summary (<= 0 disables automatic checkpointing)")
	fs.Var(&s.LlmProvider, "llm-provider",
		"LLM provider to use, e.g. 'anthropic', 'openai', or 'gemini' (required, or set AG_LLM_PROVIDER)")
	fs.StringVar(&s.AnthropicBaseUrl, "anthropic-base-url", s.AnthropicBaseUrl, "Anthropic API base URL")
	fs.StringVar(&s.AnthropicModel, "anthropic-model", s.AnthropicModel, "Anthropic model name, e.g. glm-5")
	fs.StringVar(&s.OpenAIBaseURL, "openai-base-url", s.OpenAIBaseURL, "OpenAI-compatible API base URL")
	fs.StringVar(&s.OpenAIApiKey, "openai-api-key", s.OpenAIApiKey, "OpenAI API key")
	fs.StringVar(&s.OpenAIModel, "openai-model", s.OpenAIModel, "OpenAI model name, e.g. gpt-4o")
	fs.StringVar(&s.GeminiBaseURL, "gemini-base-url", s.GeminiBaseURL, "Gemini API base URL")
	fs.StringVar(&s.GeminiApiKey, "gemini-api-key", s.GeminiApiKey, "Gemini API key (falls back to GEMINI_API_KEY / GOOGLE_API_KEY)")
	fs.StringVar(&s.GeminiModel, "gemini-model", s.GeminiModel, "Gemini model name, e.g. gemini-4-hydrogen")

	switch m {
	case modeCLI:
		fs.StringVar(&s.SessionPath, "session-path", s.SessionPath,
			"Path to a JSON file that stores mapping of session keys to context IDs")
		fs.StringVar(&s.SessionKey, "session-key", s.SessionKey,
			"Specify a session key to use for this run or resume a previous session, session key is mapped to a context ID and would be updated on conversation turn.")
		fs.Var(fs.Lookup("session-key").Value, "s", "Shorthand for --session-key")
		fs.StringVar(&s.ContextId, "context-id", s.ContextId,
			"Context ID from a previous run, to continue a prior conversation")
		fs.Var(fs.Lookup("context-id").Value, "c", "Shorthand for --context-id")
		fs.IntVar(&s.HistoryMaxCount, "history-max-count", s.HistoryMaxCount,
			"Maximum number of historical user input to keep")
		fs.BoolVar(&s.BellOnDone, "bell-on-done", s.BellOnDone,
			"Ring the terminal bell when an interactive response finishes")

	case modeA2AServer:
		fs.StringVar(&s.A2aServerAddr, "a2a-addr", s.A2aServerAddr,
			"HTTP listen address for A2A JSON-RPC, HTTP+JSON REST, and Agent Card endpoints")
		fs.StringVar(&s.A2aServerGrpcAddr, "a2a-grpc-addr", s.A2aServerGrpcAddr,
			"Optional gRPC listen address for A2A gRPC transport (e.g. ':9090'; disabled if empty)")
		fs.StringVar(&s.A2aServerPublicURL, "a2a-url", s.A2aServerPublicURL,
			"Public HTTP base URL advertised in the Agent Card (defaults to http://localhost:<port> from --a2a-addr)")
		fs.StringVar(&s.A2aServerGrpcURL, "a2a-grpc-url", s.A2aServerGrpcURL,
			"Public gRPC endpoint advertised in the Agent Card (defaults to localhost:<port> from --a2a-grpc-addr)")
		fs.StringVar(&s.A2aServerDataDir, "a2a-data-dir", s.A2aServerDataDir,
			"Directory to persist A2A tasks, push notification configs, context mappings, and uploaded files")
		fs.StringVar(&s.A2aServerName, "a2a-name", s.A2aServerName, "Agent name advertised in the Agent Card")
		fs.StringVar(&s.A2aServerDescription, "a2a-description", s.A2aServerDescription,
			"Agent description advertised in the Agent Card")
		fs.StringVar(&s.A2aServerVersion, "a2a-version", s.A2aServerVersion, "Agent version advertised in the Agent Card")
		fs.StringVar(&s.A2aServerProviderOrg, "a2a-provider-org", s.A2aServerProviderOrg,
			"Optional organization name for AgentCard.provider.organization")
		fs.StringVar(&s.A2aServerProviderURL, "a2a-provider-url", s.A2aServerProviderURL,
			"Optional URL for AgentCard.provider.url")
		fs.StringVar(&s.A2aServerIconURL, "a2a-icon-url", s.A2aServerIconURL, "Optional icon URL advertised in the Agent Card")
		fs.StringVar(&s.A2aServerDocURL, "a2a-doc-url", s.A2aServerDocURL,
			"Optional documentation URL advertised in the Agent Card")
		fs.StringVar(&s.A2aServerCardPath, "a2a-card-path", s.A2aServerCardPath,
			"Optional path to a JSON Agent Card file to customize/override the public Agent Card")
		fs.StringVar(&s.A2aServerExtendedCardPath, "a2a-extended-card-path", s.A2aServerExtendedCardPath,
			"Optional path to a JSON Agent Card file for the extended authenticated Agent Card")
		fs.Var(&csvValue{dst: &s.A2aServerInputModes, replace: true}, "a2a-input-modes",
			"Comma-separated list of supported input MIME types declared in the Agent Card")
		fs.Var(&csvValue{dst: &s.A2aServerOutputModes, replace: true}, "a2a-output-modes",
			"Comma-separated list of supported output MIME types declared in the Agent Card")
		fs.StringVar(&s.A2aServerBearerToken, "a2a-bearer-token", s.A2aServerBearerToken,
			"Optional Bearer token required to authenticate A2A requests (Authorization: Bearer <token>)")
		fs.StringVar(&s.A2aServerApiKey, "a2a-api-key", s.A2aServerApiKey,
			"Optional API key required to authenticate A2A requests")
		fs.StringVar(&s.A2aServerApiKeyHeader, "a2a-api-key-header", s.A2aServerApiKeyHeader,
			"HTTP header / gRPC metadata name for API key authentication")
		fs.BoolVar(&s.A2aServerCompatV0, "a2a-compat-v0", s.A2aServerCompatV0,
			"Enable A2A v0.3 compatibility endpoints (/.well-known/agent.json, /v0/jsonrpc, /v1/*, v0 gRPC)")
		fs.BoolVar(&s.A2aServerAllowPrivatePush, "a2a-allow-private-push", s.A2aServerAllowPrivatePush,
			"Allow push notification webhooks targeting loopback/private networks (disabled by default for SSRF protection)")
		fs.DurationVar(&s.A2aServerKeepAlive, "a2a-keep-alive", s.A2aServerKeepAlive,
			"SSE keep-alive interval for streaming responses (0 disables keep-alive)")
		fs.DurationVar(&s.A2aServerInactivityTimeout, "a2a-inactivity-timeout", s.A2aServerInactivityTimeout,
			"Optional inactivity timeout for agent task execution (0 disables timeout)")
		fs.IntVar(&s.A2aServerMaxConcurrent, "a2a-max-concurrent-tasks", s.A2aServerMaxConcurrent,
			"Maximum number of concurrent task executions (0 means unlimited)")
	}

	return fs
}
