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
	additive   bool // when true, CLI values append to env values instead of overriding them
	parse      func(string) error
	applyArgs  func([]*string) error
}

func (f flagDef) withShort(short string) flagDef {
	f.short = short
	return f
}

func envNameForFlag(name string) string {
	return "AG_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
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
		strFlag(&s.InstructionPath, "instruction-path",
			"Path to a Markdown file whose contents are prepended to the system prompt"),
		strFlag(&s.LogFilePath, "log-path",
			"Log file path"),
		boolFlag(&s.LoggingEnabled, "logging-enabled",
			"Enable logging to file. By default, logging is disabled. If enabled, logs will be written to the path specified by --log-path."),
		strFlag(&s.ContextDir, "context-dir",
			"Directory to store conversation contexts."),
		durationFlag(&s.ContextTtl, "context-ttl",
			"Time-to-live for conversation contexts. Contexts older than this duration will be automatically deleted."),
		sliceFlag(&s.SkillPaths, "skill-paths", false,
			"comma-separated list of paths to search for skill definitions. Paths can be directories or SKILL.md files. Directories are searched recursively for SKILL.md files."),
		sliceFlag(&s.PreloadSkillPaths, "preload-skill-paths", false,
			"like skill-paths but loaded during agent initialization instead of on demand. Use this for skills that must be available from the start."),
		sliceFlag(&s.McpConfPaths, "mcp-conf-paths", false,
			"comma-separated list of paths to MCP config files. See: https://gofastmcp.com/integrations/mcp-json-configuration"),
		sliceFlag(&s.A2aUrls, "a2a-urls", false,
			"comma-separated list of a2a urls. See: https://a2a-protocol.org/latest/"),
		intFlag(&s.MaxMessagesBeforeUserPrompt, "max-messages-before-user-prompt",
			"Maximum number of messages to keep before the last user prompt, older messages will be summarized and replaced with a summary message"),
		intFlag(&s.MaxStepsAfterUserPrompt, "max-steps-after-user-prompt",
			"Maximum number of agent loop steps after the last user prompt before forcing a progress checkpoint summary (<= 0 disables automatic checkpointing)"),
		valueFlag("llm-provider",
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
		strFlag(&s.AnthropicBaseUrl, "anthropic-base-url", "Anthropic API base URL"),
		strFlag(&s.AnthropicModel, "anthropic-model", "Anthropic model name, e.g. glm-5"),
		strFlag(&s.OpenAIBaseURL, "openai-base-url", "OpenAI-compatible API base URL"),
		strFlag(&s.OpenAIApiKey, "openai-api-key", "OpenAI API key"),
		strFlag(&s.OpenAIModel, "openai-model", "OpenAI model name, e.g. gpt-4o"),
		strFlag(&s.GeminiBaseURL, "gemini-base-url", "Gemini API base URL"),
		strFlag(&s.GeminiApiKey, "gemini-api-key", "Gemini API key (falls back to GEMINI_API_KEY / GOOGLE_API_KEY)"),
		strFlag(&s.GeminiModel, "gemini-model", "Gemini model name, e.g. gemini-4-hydrogen"),
	}
}

func (s *Settings) cliFlagDefs() []flagDef {
	return []flagDef{
		strFlag(&s.SessionPath, "session-path",
			"Path to a JSON file that stores mapping of session keys to context IDs"),
		strFlag(&s.SessionKey, "session-key",
			"Specify a session key to use for this run or resume a previous session, session key is mapped to a context ID and would be updated on conversation turn.").withShort("s"),
		strFlag(&s.ContextId, "context-id",
			"Context ID from a previous run, to continue a prior conversation").withShort("c"),
		strFlag(&s.HistoryFilePath, "history-file-path",
			"Path to a JSON file storing historical user input"),
		intFlag(&s.HistoryMaxCount, "history-max-count",
			"Maximum number of historical user input to keep"),
		boolFlag(&s.BellOnDone, "bell-on-done",
			"Ring the terminal bell when an interactive response finishes while the terminal is unfocused"),
	}
}

func (s *Settings) a2aServerFlagDefs() []flagDef {
	return []flagDef{
		strFlag(&s.A2aServerAddr, "a2a-addr",
			"HTTP listen address for A2A JSON-RPC, HTTP+JSON REST, and Agent Card endpoints"),
		strFlag(&s.A2aServerGrpcAddr, "a2a-grpc-addr",
			"Optional gRPC listen address for A2A gRPC transport (e.g. ':9090'; disabled if empty)"),
		strFlag(&s.A2aServerPublicURL, "a2a-url",
			"Public HTTP base URL advertised in the Agent Card (defaults to http://localhost:<port> from --a2a-addr)"),
		strFlag(&s.A2aServerGrpcURL, "a2a-grpc-url",
			"Public gRPC endpoint advertised in the Agent Card (defaults to localhost:<port> from --a2a-grpc-addr)"),
		strFlag(&s.A2aServerDataDir, "a2a-data-dir",
			"Directory to persist A2A tasks, push notification configs, context mappings, and uploaded files"),
		strFlag(&s.A2aServerName, "a2a-name",
			"Agent name advertised in the Agent Card"),
		strFlag(&s.A2aServerDescription, "a2a-description",
			"Agent description advertised in the Agent Card"),
		strFlag(&s.A2aServerVersion, "a2a-version",
			"Agent version advertised in the Agent Card"),
		strFlag(&s.A2aServerProviderOrg, "a2a-provider-org",
			"Optional organization name for AgentCard.provider.organization"),
		strFlag(&s.A2aServerProviderURL, "a2a-provider-url",
			"Optional URL for AgentCard.provider.url"),
		strFlag(&s.A2aServerIconURL, "a2a-icon-url",
			"Optional icon URL advertised in the Agent Card"),
		strFlag(&s.A2aServerDocURL, "a2a-doc-url",
			"Optional documentation URL advertised in the Agent Card"),
		strFlag(&s.A2aServerCardPath, "a2a-card-path",
			"Optional path to a JSON Agent Card file to customize/override the public Agent Card"),
		strFlag(&s.A2aServerExtendedCardPath, "a2a-extended-card-path",
			"Optional path to a JSON Agent Card file for the extended authenticated Agent Card"),
		sliceFlag(&s.A2aServerInputModes, "a2a-input-modes", true,
			"Comma-separated list of supported input MIME types declared in the Agent Card"),
		sliceFlag(&s.A2aServerOutputModes, "a2a-output-modes", true,
			"Comma-separated list of supported output MIME types declared in the Agent Card"),
		strFlag(&s.A2aServerBearerToken, "a2a-bearer-token",
			"Optional Bearer token required to authenticate A2A requests (Authorization: Bearer <token>)"),
		strFlag(&s.A2aServerApiKey, "a2a-api-key",
			"Optional API key required to authenticate A2A requests"),
		strFlag(&s.A2aServerApiKeyHeader, "a2a-api-key-header",
			"HTTP header / gRPC metadata name for API key authentication"),
		boolFlag(&s.A2aServerCompatV0, "a2a-compat-v0",
			"Enable A2A v0.3 compatibility endpoints (/.well-known/agent.json, /v0/jsonrpc, /v1/*, v0 gRPC)"),
		boolFlag(&s.A2aServerAllowPrivatePush, "a2a-allow-private-push",
			"Allow push notification webhooks targeting loopback/private networks (disabled by default for SSRF protection)"),
		durationFlag(&s.A2aServerKeepAlive, "a2a-keep-alive",
			"SSE keep-alive interval for streaming responses (0 disables keep-alive)"),
		durationFlag(&s.A2aServerInactivityTimeout, "a2a-inactivity-timeout",
			"Optional inactivity timeout for agent task execution (0 disables timeout)"),
		intFlag(&s.A2aServerMaxConcurrent, "a2a-max-concurrent-tasks",
			"Maximum number of concurrent task executions (0 means unlimited)"),
	}
}

var errMissingFlagValue = errors.New("expected value for flag but got none")

func valueFlag(name, desc, defDisplay string, required bool, parse func(string) error) flagDef {
	return flagDef{
		name:       name,
		env:        envNameForFlag(name),
		desc:       desc,
		defDisplay: defDisplay,
		required:   required,
		parse:      parse,
		applyArgs: func(values []*string) error {
			val := values[len(values)-1]
			if val == nil {
				return errMissingFlagValue
			}
			return parse(*val)
		},
	}
}

func strFlag(dst *string, name, desc string) flagDef {
	return valueFlag(name, desc, *dst, false, func(v string) error {
		*dst = v
		return nil
	})
}

func intFlag(dst *int, name, desc string) flagDef {
	return valueFlag(name, desc, strconv.Itoa(*dst), false, func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		*dst = n
		return nil
	})
}

func durationFlag(dst *time.Duration, name, desc string) flagDef {
	def := ""
	if *dst != 0 {
		def = dst.String()
	}
	return valueFlag(name, desc, def, false, func(v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return err
		}
		*dst = d
		return nil
	})
}

func boolFlag(dst *bool, name, desc string) flagDef {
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
		env:        envNameForFlag(name),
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

// sliceFlag parses comma-separated values from env and CLI flags. When replace
// is true, env or CLI values replace the default slice (and CLI overrides env);
// otherwise values are appended.
func sliceFlag(dst *[]string, name string, replace bool, desc string) flagDef {
	defDisplay := ""
	if replace {
		defDisplay = strings.Join(*dst, ",")
	}
	return flagDef{
		name:       name,
		env:        envNameForFlag(name),
		desc:       desc,
		defDisplay: defDisplay,
		additive:   !replace,
		parse: func(v string) error {
			items := splitCommaList(v)
			if replace {
				*dst = items
			} else {
				*dst = append(*dst, items...)
			}
			return nil
		},
		applyArgs: func(values []*string) error {
			var parsed []string
			for _, v := range values {
				if v == nil {
					return errMissingFlagValue
				}
				parsed = append(parsed, splitCommaList(*v)...)
			}
			if replace {
				*dst = parsed
			} else {
				*dst = append(*dst, parsed...)
			}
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
