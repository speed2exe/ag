package setting

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type flagDef struct {
	name       string
	short      string
	env        string
	desc       string
	defDisplay string
	required   bool
	isBool     bool
	parse      func(string) error
	applyArgs  func([]*string) error
}

func (s *Settings) flagDefsForMode(mode Mode) []flagDef {
	defs := s.commonFlagDefs()
	switch mode {
	case ModeCLI:
		defs = append(defs, s.cliFlagDefs()...)
	case ModeA2AServer:
		defs = append(defs, s.a2aServerFlagDefs()...)
	}
	return defs
}

func (s *Settings) commonFlagDefs() []flagDef {
	return []flagDef{
		strFlag(&s.InstructionPath, "instruction-path", "", "AG_INSTRUCTION_PATH",
			"Path to a Markdown file whose contents are prepended to the system prompt"),
		strFlag(&s.LogFilePath, "log-path", "", "AG_LOG_PATH",
			"Log file path"),
		boolFlag(&s.LoggingEnabled, "logging-enabled", "AG_LOGGING_ENABLED",
			"Enable logging to file. By default, logging is disabled. If enabled, logs will be written to the path specified by --log-path."),
		strFlag(&s.ContextDir, "context-dir", "", "AG_CONTEXT_DIR",
			"Directory to store conversation contexts."),
		durationFlag(&s.ContextTtl, "context-ttl", "AG_CONTEXT_TTL",
			"Time-to-live for conversation contexts. Contexts older than this duration will be automatically deleted."),
		strSliceFlag(&s.SkillPaths, "skill-paths", "AG_SKILL_PATHS",
			"comma-separated list of paths to search for skill definitions. Paths can be directories or SKILL.md files. Directories are searched recursively for SKILL.md files."),
		strSliceFlag(&s.PreloadSkillPaths, "preload-skill-paths", "AG_PRELOAD_SKILL_PATHS",
			"like skill-paths but loaded during agent initialization instead of on demand. Use this for skills that must be available from the start."),
		strSliceFlag(&s.McpConfPaths, "mcp-conf-paths", "AG_MCP_CONF_PATHS",
			"comma-separated list of paths to MCP config files. See: https://gofastmcp.com/integrations/mcp-json-configuration"),
		strSliceFlag(&s.A2aUrls, "a2a-urls", "AG_A2A_URLS",
			"comma-separated list of a2a urls. See: https://a2a-protocol.org/latest/"),
		intFlag(&s.MaxMessagesBeforeUserPrompt, "max-messages-before-user-prompt", "AG_MAX_MESSAGES_BEFORE_USER_PROMPT",
			"Maximum number of messages to keep before the last user prompt, older messages will be summarized and replaced with a summary message"),
		intFlag(&s.MaxStepsAfterUserPrompt, "max-steps-after-user-prompt", "AG_MAX_STEPS_AFTER_USER_PROMPT",
			"Maximum number of agent loop steps after the last user prompt before forcing a progress checkpoint summary (<= 0 disables automatic checkpointing)"),
		valueFlag("llm-provider", "", "AG_LLM_PROVIDER",
			"LLM provider to use, e.g. 'anthropic', 'openai', or 'gemini'", "", true,
			func(v string) error {
				switch LlmProvider(v) {
				case LlmProviderAnthropic, LlmProviderOpenAI, LlmProviderGemini:
					s.LlmProvider = LlmProvider(v)
					return nil
				default:
					return fmt.Errorf("unsupported llm provider: %s", v)
				}
			}),
		strFlag(&s.AnthropicBaseUrl, "anthropic-base-url", "", "AG_ANTHROPIC_BASE_URL",
			"Anthropic API base URL"),
		strFlag(&s.AnthropicModel, "anthropic-model", "", "AG_ANTHROPIC_MODEL",
			"Anthropic model name, e.g. glm-5"),
		strFlag(&s.OpenAIBaseURL, "openai-base-url", "", "AG_OPENAI_BASE_URL",
			"OpenAI-compatible API base URL"),
		strFlag(&s.OpenAIApiKey, "openai-api-key", "", "AG_OPENAI_API_KEY",
			"OpenAI API key"),
		strFlag(&s.OpenAIModel, "openai-model", "", "AG_OPENAI_MODEL",
			"OpenAI model name, e.g. gpt-4o"),
		strFlag(&s.GeminiBaseURL, "gemini-base-url", "", "AG_GEMINI_BASE_URL",
			"Gemini API base URL"),
		strFlag(&s.GeminiApiKey, "gemini-api-key", "", "AG_GEMINI_API_KEY",
			"Gemini API key (falls back to GEMINI_API_KEY / GOOGLE_API_KEY)"),
		strFlag(&s.GeminiModel, "gemini-model", "", "AG_GEMINI_MODEL",
			"Gemini model name, e.g. gemini-4-hydrogen"),
	}
}

func (s *Settings) cliFlagDefs() []flagDef {
	return []flagDef{
		strFlag(&s.SessionPath, "session-path", "", "AG_SESSION_PATH",
			"Path to a JSON file that stores mapping of session keys to context IDs"),
		strFlag(&s.SessionKey, "session-key", "s", "AG_SESSION_KEY",
			"Specify a session key to use for this run or resume a previous session, session key is mapped to a context ID and would be updated on conversation turn."),
		strFlag(&s.ContextId, "context-id", "c", "AG_CONTEXT_ID",
			"Context ID from a previous run, to continue a prior conversation"),
		strFlag(&s.HistoryFilePath, "history-file-path", "", "AG_HISTORY_FILE_PATH",
			"Path to a JSON file storing historical user input"),
		intFlag(&s.HistoryMaxCount, "history-max-count", "AG_HISTORY_MAX_COUNT",
			"Maximum number of historical user input to keep"),
		boolFlag(&s.BellOnDone, "bell-on-done", "AG_BELL_ON_DONE",
			"Ring the terminal bell when an interactive response finishes while the terminal is unfocused"),
	}
}

func (s *Settings) a2aServerFlagDefs() []flagDef {
	return []flagDef{
		strFlag(&s.A2aServerAddr, "a2a-addr", "", "AG_A2A_ADDR",
			"HTTP listen address for A2A JSON-RPC, HTTP+JSON REST, and Agent Card endpoints"),
		strFlag(&s.A2aServerGrpcAddr, "a2a-grpc-addr", "", "AG_A2A_GRPC_ADDR",
			"Optional gRPC listen address for A2A gRPC transport (e.g. ':9090'; disabled if empty)"),
		strFlag(&s.A2aServerPublicURL, "a2a-url", "", "AG_A2A_URL",
			"Public HTTP base URL advertised in the Agent Card (defaults to http://localhost:<port> from --a2a-addr)"),
		strFlag(&s.A2aServerGrpcURL, "a2a-grpc-url", "", "AG_A2A_GRPC_URL",
			"Public gRPC endpoint advertised in the Agent Card (defaults to localhost:<port> from --a2a-grpc-addr)"),
		strFlag(&s.A2aServerDataDir, "a2a-data-dir", "", "AG_A2A_DATA_DIR",
			"Directory to persist A2A tasks, push notification configs, context mappings, and uploaded files"),
		strFlag(&s.A2aServerName, "a2a-name", "", "AG_A2A_NAME",
			"Agent name advertised in the Agent Card"),
		strFlag(&s.A2aServerDescription, "a2a-description", "", "AG_A2A_DESCRIPTION",
			"Agent description advertised in the Agent Card"),
		strFlag(&s.A2aServerVersion, "a2a-version", "", "AG_A2A_VERSION",
			"Agent version advertised in the Agent Card"),
		strFlag(&s.A2aServerProviderOrg, "a2a-provider-org", "", "AG_A2A_PROVIDER_ORG",
			"Optional organization name for AgentCard.provider.organization"),
		strFlag(&s.A2aServerProviderURL, "a2a-provider-url", "", "AG_A2A_PROVIDER_URL",
			"Optional URL for AgentCard.provider.url"),
		strFlag(&s.A2aServerIconURL, "a2a-icon-url", "", "AG_A2A_ICON_URL",
			"Optional icon URL advertised in the Agent Card"),
		strFlag(&s.A2aServerDocURL, "a2a-doc-url", "", "AG_A2A_DOC_URL",
			"Optional documentation URL advertised in the Agent Card"),
		strFlag(&s.A2aServerCardPath, "a2a-card-path", "", "AG_A2A_CARD_PATH",
			"Optional path to a JSON Agent Card file to customize/override the public Agent Card"),
		strFlag(&s.A2aServerExtendedCardPath, "a2a-extended-card-path", "", "AG_A2A_EXTENDED_CARD_PATH",
			"Optional path to a JSON Agent Card file for the extended authenticated Agent Card"),
		strSliceReplaceFlag(&s.A2aServerInputModes, "a2a-input-modes", "AG_A2A_INPUT_MODES",
			"Comma-separated list of supported input MIME types declared in the Agent Card"),
		strSliceReplaceFlag(&s.A2aServerOutputModes, "a2a-output-modes", "AG_A2A_OUTPUT_MODES",
			"Comma-separated list of supported output MIME types declared in the Agent Card"),
		strFlag(&s.A2aServerBearerToken, "a2a-bearer-token", "", "AG_A2A_BEARER_TOKEN",
			"Optional Bearer token required to authenticate A2A requests (Authorization: Bearer <token>)"),
		strFlag(&s.A2aServerApiKey, "a2a-api-key", "", "AG_A2A_API_KEY",
			"Optional API key required to authenticate A2A requests"),
		strFlag(&s.A2aServerApiKeyHeader, "a2a-api-key-header", "", "AG_A2A_API_KEY_HEADER",
			"HTTP header / gRPC metadata name for API key authentication"),
		boolFlag(&s.A2aServerCompatV0, "a2a-compat-v0", "AG_A2A_COMPAT_V0",
			"Enable A2A v0.3 compatibility endpoints (/.well-known/agent.json, /v0/jsonrpc, /v1/*, v0 gRPC)"),
		boolFlag(&s.A2aServerAllowPrivatePush, "a2a-allow-private-push", "AG_A2A_ALLOW_PRIVATE_PUSH",
			"Allow push notification webhooks targeting loopback/private networks (disabled by default for SSRF protection)"),
		durationFlag(&s.A2aServerKeepAlive, "a2a-keep-alive", "AG_A2A_KEEP_ALIVE",
			"SSE keep-alive interval for streaming responses (0 disables keep-alive)"),
		durationFlag(&s.A2aServerInactivityTimeout, "a2a-inactivity-timeout", "AG_A2A_INACTIVITY_TIMEOUT",
			"Optional inactivity timeout for agent task execution (0 disables timeout)"),
		intFlag(&s.A2aServerMaxConcurrent, "a2a-max-concurrent-tasks", "AG_A2A_MAX_CONCURRENT_TASKS",
			"Maximum number of concurrent task executions (0 means unlimited)"),
	}
}

func valueFlag(name, short, env, desc, defDisplay string, required bool, parse func(string) error) flagDef {
	return flagDef{
		name:       name,
		short:      short,
		env:        env,
		desc:       desc,
		defDisplay: defDisplay,
		required:   required,
		parse:      parse,
		applyArgs: func(values []*string) error {
			val := values[len(values)-1]
			if val == nil {
				return errors.New("expected value for flag but got none")
			}
			return parse(*val)
		},
	}
}

func strFlag(dst *string, name, short, env, desc string) flagDef {
	return valueFlag(name, short, env, desc, *dst, false, func(v string) error {
		*dst = v
		return nil
	})
}

func intFlag(dst *int, name, env, desc string) flagDef {
	return valueFlag(name, "", env, desc, strconv.Itoa(*dst), false, func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		*dst = n
		return nil
	})
}

func durationFlag(dst *time.Duration, name, env, desc string) flagDef {
	def := ""
	if *dst != 0 {
		def = dst.String()
	}
	return valueFlag(name, "", env, desc, def, false, func(v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return err
		}
		*dst = d
		return nil
	})
}

func boolFlag(dst *bool, name, env, desc string) flagDef {
	parse := func(v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return err
		}
		*dst = b
		return nil
	}
	return flagDef{
		name:       name,
		env:        env,
		desc:       desc,
		defDisplay: strconv.FormatBool(*dst),
		isBool:     true,
		parse:      parse,
		applyArgs: func(values []*string) error {
			val := values[len(values)-1]
			if val == nil {
				*dst = true // flag present without a value -> true
				return nil
			}
			return parse(*val)
		},
	}
}

// strSliceFlag appends comma-separated values from both env and CLI flags.
func strSliceFlag(dst *[]string, name, env, desc string) flagDef {
	return flagDef{
		name: name,
		env:  env,
		desc: desc,
		parse: func(v string) error {
			*dst = append(*dst, splitCommaList(v)...)
			return nil
		},
		applyArgs: func(values []*string) error {
			for _, v := range values {
				if v != nil {
					*dst = append(*dst, splitCommaList(*v)...)
				}
			}
			return nil
		},
	}
}

// strSliceReplaceFlag replaces the slice default with comma-separated values
// from env or CLI flags (CLI overrides env).
func strSliceReplaceFlag(dst *[]string, name, env, desc string) flagDef {
	return flagDef{
		name:       name,
		env:        env,
		desc:       desc,
		defDisplay: strings.Join(*dst, ","),
		parse: func(v string) error {
			*dst = splitCommaList(v)
			return nil
		},
		applyArgs: func(values []*string) error {
			var out []string
			for _, v := range values {
				if v != nil {
					out = append(out, splitCommaList(*v)...)
				}
			}
			*dst = out
			return nil
		},
	}
}

func splitCommaList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
