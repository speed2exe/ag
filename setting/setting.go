// Package setting parses CLI flags and AG_* environment variables for both
// interactive/piped CLI mode (cmd/cli) and A2A server mode (cmd/a2a).
//
// Precedence order (highest to lowest):
//  1. Command-line flags (--flag / -f)
//  2. Environment variables (AG_*)
//  3. Built-in defaults
//
// Comma-separated list flags (--skill-paths, --preload-skill-paths,
// --mcp-conf-paths, --a2a-urls) merge values additively with env entries
// prepended before CLI entries.
package setting

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LLMProvider identifies a supported LLM backend.
type LLMProvider string

const (
	LLMProviderAnthropic LLMProvider = "anthropic"
	LLMProviderOpenAI    LLMProvider = "openai"
	LLMProviderGemini    LLMProvider = "gemini"
)

func (p *LLMProvider) String() string { return string(*p) }

func (p *LLMProvider) Set(v string) error {
	switch lp := LLMProvider(v); lp {
	case LLMProviderAnthropic, LLMProviderOpenAI, LLMProviderGemini:
		*p = lp
		return nil
	default:
		return fmt.Errorf("unsupported llm provider: %s", v)
	}
}

// csvValue implements flag.Value for comma-separated string slices.
// Values are appended (with env values prepended before CLI values).
type csvValue []string

func (v *csvValue) String() string { return strings.Join(*v, ",") }

func (v *csvValue) Set(raw string) error {
	*v = append(*v, parseCSV(raw)...)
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

// LLMSettings holds provider selection and per-provider credentials and model names.
type LLMSettings struct {
	Provider LLMProvider

	AnthropicBaseURL string
	AnthropicAPIKey  string
	AnthropicModel   string

	OpenAIBaseURL string
	OpenAIAPIKey  string
	OpenAIModel   string

	GeminiBaseURL string
	GeminiAPIKey  string
	GeminiModel   string
}

// CLISettings holds options specific to interactive and piped CLI mode (cmd/cli).
type CLISettings struct {
	SessionKey      string
	ContextID       string
	HistoryMaxCount int
	BellOnDone      bool
}

// A2AServerSettings holds options specific to A2A server mode (cmd/a2a).
type A2AServerSettings struct {
	Addr              string
	GrpcAddr          string
	PublicURL         string
	GrpcURL           string
	Name              string
	Description       string
	Version           string
	CardPath          string
	ExtendedCardPath  string
	BearerToken       string
	APIKey            string
	APIKeyHeader      string
	CompatV0          bool
	AllowPrivatePush  bool
	KeepAlive         time.Duration
	InactivityTimeout time.Duration
	MaxConcurrent     int
}

// Settings holds the resolved runtime configuration for ag.
type Settings struct {
	// General & storage settings.
	LogFilePath                 string
	LoggingEnabled              bool
	SkillPaths                  []string
	PreloadSkillPaths           []string
	McpConfPaths                []string
	A2aUrls                     []string
	LuaFuncDir                  string
	InstructionPath             string
	DBPath                      string
	ContextTtl                  time.Duration
	MaxMessagesBeforeUserPrompt int
	MaxStepsAfterUserPrompt     int
	MaxContextTokens            int
	CompactReminderTokens       int

	LLM       LLMSettings
	CLI       CLISettings
	A2AServer A2AServerSettings
}

// InitCLI parses CLI flags and AG_* environment variables for CLI mode.
func InitCLI() (*Settings, error) { return initMode(false) }

// InitA2AServer parses CLI flags and AG_* environment variables for A2A server mode.
func InitA2AServer() (*Settings, error) { return initMode(true) }

func initMode(a2aServer bool) (*Settings, error) {
	s, err := parse(os.Args[0], a2aServer, os.Args[1:], os.LookupEnv, os.Stdout)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, flag.ErrHelp
		}
		return nil, fmt.Errorf("failed to parse arguments: %w.\nUse -h/--help for usage", err)
	}
	return s, nil
}

func parse(progName string, a2aServer bool, argv []string, lookupEnv func(string) (string, bool), helpOut io.Writer) (*Settings, error) {
	var p Settings
	fs := p.flagSet(progName, a2aServer)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) && helpOut != nil {
			fs.SetOutput(helpOut)
			fs.Usage()
		}
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional argument: %s", fs.Arg(0))
	}

	// Keyed by pointer-comparable flag.Value so shorthands sharing the same Value (via fs.Var) match their long flag.
	cliSet := map[flag.Value]bool{}
	fs.Visit(func(f *flag.Flag) { cliSet[f.Value] = true })

	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		cv, isCSV := f.Value.(*csvValue)
		if envErr != nil || len(f.Name) == 1 || (!isCSV && cliSet[f.Value]) {
			return
		}
		envName := "AG_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		value, ok := lookupEnv(envName)
		if !ok {
			return
		}
		if isCSV {
			*cv = append(parseCSV(value), *cv...)
		} else if err := f.Value.Set(value); err != nil {
			envErr = fmt.Errorf("error parsing environment variable %s: %w", envName, err)
		}
	})
	if envErr != nil {
		return nil, envErr
	}

	if p.LLM.Provider == "" {
		return nil, errors.New("missing required setting: --llm-provider or environment variable AG_LLM_PROVIDER")
	}

	if p.CLI.SessionKey != "" && p.CLI.ContextID != "" {
		return nil, errors.New("cannot specify both --session-key (AG_SESSION_KEY) and --context-id (AG_CONTEXT_ID); use one or the other")
	}

	return &p, nil
}

func (s *Settings) flagSet(progName string, a2aServer bool) *flag.FlagSet {
	fs := flag.NewFlagSet(progName, flag.ContinueOnError)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: %s [options]\n\n", fs.Name())
		if a2aServer {
			fmt.Fprintln(out, "Description:\n  Run ag as an A2A (Agent2Agent) protocol server.\n\nOptions:")
		} else {
			fmt.Fprintln(out, "Input:\n  Read the user message from stdin.\n\nOptions:")
		}
		fs.PrintDefaults()
	}

	s.registerCommonFlags(fs)
	s.LLM.registerFlags(fs)
	if !a2aServer {
		s.CLI.registerFlags(fs)
	} else {
		s.A2AServer.registerFlags(fs)
	}

	return fs
}

func (s *Settings) registerCommonFlags(fs *flag.FlagSet) {
	var defaultInstructionPath, defaultDBPath string
	if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		agDir := filepath.Join(homeDir, ".ag")
		defaultInstructionPath = filepath.Join(agDir, "instruction.md")
		defaultDBPath = filepath.Join(agDir, "sqlite3.db")
	}

	fs.StringVar(&s.InstructionPath, "instruction-path", defaultInstructionPath,
		"Path to a Markdown file whose contents are prepended to the system prompt")
	fs.StringVar(&s.LogFilePath, "log-path", "./ag.log", "Log file path")
	fs.BoolVar(&s.LoggingEnabled, "logging-enabled", false,
		"Enable logging to file. By default, logging is disabled. If enabled, logs will be written to the path specified by --log-path.")
	fs.StringVar(&s.DBPath, "db-path", defaultDBPath,
		"Path to SQLite database file storing conversation contexts, sessions, and prompt history.")
	fs.DurationVar(&s.ContextTtl, "context-ttl", 7*24*time.Hour,
		"Time-to-live for conversation contexts. Contexts older than this duration will be automatically deleted.")
	fs.Var((*csvValue)(&s.SkillPaths), "skill-paths",
		"comma-separated list of paths to search for skill definitions. Paths can be directories or SKILL.md files. Directories are searched recursively for SKILL.md files.")
	fs.Var((*csvValue)(&s.PreloadSkillPaths), "preload-skill-paths",
		"like skill-paths but loaded during agent initialization instead of on demand. Use this for skills that must be available from the start.")
	fs.Var((*csvValue)(&s.McpConfPaths), "mcp-conf-paths",
		"comma-separated list of paths to MCP config files. See: https://gofastmcp.com/integrations/mcp-json-configuration")
	fs.Var((*csvValue)(&s.A2aUrls), "a2a-urls",
		"comma-separated list of a2a urls. See: https://a2a-protocol.org/latest/")
	fs.StringVar(&s.LuaFuncDir, "lua-func-dir", "",
		"Path to a directory of Lua function modules (*.lua or <name>/init.lua) loaded via require during initialization and exposed as LLM tools.")
	fs.IntVar(&s.MaxMessagesBeforeUserPrompt, "max-messages-before-user-prompt", 64,
		"Maximum number of messages to keep before the last user prompt, older messages will be summarized and replaced with a summary message")
	fs.IntVar(&s.MaxStepsAfterUserPrompt, "max-steps-after-user-prompt", 128,
		"Maximum number of agent loop steps after the last user prompt before forcing a progress checkpoint summary, as a backup to max-context-tokens (<= 0 disables)")
	fs.IntVar(&s.MaxContextTokens, "max-context-tokens", 160_000,
		"Context size in tokens at which history is summarized automatically; set it below the model's context window (<= 0 disables)")
	fs.IntVar(&s.CompactReminderTokens, "compact-reminder-tokens", 80_000,
		"Context size in tokens from which the model is invited to call the compact tool at a good stopping point (<= 0 disables)")
}

func (l *LLMSettings) registerFlags(fs *flag.FlagSet) {
	fs.Var(&l.Provider, "llm-provider",
		"LLM provider to use, e.g. 'anthropic', 'openai', or 'gemini' (required, or set AG_LLM_PROVIDER)")
	fs.StringVar(&l.AnthropicBaseURL, "anthropic-base-url", "", "Anthropic API base URL")
	fs.StringVar(&l.AnthropicAPIKey, "anthropic-api-key", "", "Anthropic API key (falls back to ANTHROPIC_API_KEY)")
	fs.StringVar(&l.AnthropicModel, "anthropic-model", "", "Anthropic model name, e.g. glm-5")
	fs.StringVar(&l.OpenAIBaseURL, "openai-base-url", "", "OpenAI-compatible API base URL")
	fs.StringVar(&l.OpenAIAPIKey, "openai-api-key", "", "OpenAI API key (falls back to OPENAI_API_KEY)")
	fs.StringVar(&l.OpenAIModel, "openai-model", "", "OpenAI model name, e.g. gpt-4o")
	fs.StringVar(&l.GeminiBaseURL, "gemini-base-url", "", "Gemini API base URL")
	fs.StringVar(&l.GeminiAPIKey, "gemini-api-key", "", "Gemini API key (falls back to GEMINI_API_KEY / GOOGLE_API_KEY)")
	fs.StringVar(&l.GeminiModel, "gemini-model", "", "Gemini model name, e.g. gemini-4-hydrogen")
}

func (c *CLISettings) registerFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.SessionKey, "session-key", "",
		"Specify a session key to use for this run or resume a previous session, session key is mapped to a context ID and would be updated on conversation turn.")
	fs.Var(fs.Lookup("session-key").Value, "s", "Shorthand for --session-key")
	fs.StringVar(&c.ContextID, "context-id", "",
		"Context ID from a previous run, to continue a prior conversation")
	fs.Var(fs.Lookup("context-id").Value, "c", "Shorthand for --context-id")
	fs.IntVar(&c.HistoryMaxCount, "history-max-count", 128,
		"Maximum number of historical user inputs to keep (0 disables recording, < 0 is unlimited)")
	fs.BoolVar(&c.BellOnDone, "bell-on-done", true,
		"Ring the terminal bell when an interactive response finishes")
}

func (a *A2AServerSettings) registerFlags(fs *flag.FlagSet) {
	fs.StringVar(&a.Addr, "a2a-addr", ":8080",
		"HTTP listen address for A2A JSON-RPC, HTTP+JSON REST, and Agent Card endpoints")
	fs.StringVar(&a.GrpcAddr, "a2a-grpc-addr", "",
		"Optional gRPC listen address for A2A gRPC transport (e.g. ':9090'; disabled if empty)")
	fs.StringVar(&a.PublicURL, "a2a-url", "",
		"Public HTTP base URL advertised in the Agent Card (defaults to http://localhost:<port> from --a2a-addr)")
	fs.StringVar(&a.GrpcURL, "a2a-grpc-url", "",
		"Public gRPC endpoint advertised in the Agent Card (defaults to localhost:<port> from --a2a-grpc-addr)")
	fs.StringVar(&a.Name, "a2a-name", "ag", "Agent name advertised in the Agent Card")
	fs.StringVar(&a.Description, "a2a-description",
		"Autonomous coding and task execution agent powered by ag", "Agent description advertised in the Agent Card")
	fs.StringVar(&a.Version, "a2a-version", "1.0.0", "Agent version advertised in the Agent Card")
	fs.StringVar(&a.CardPath, "a2a-card-path", "",
		"Optional path to a JSON Agent Card file to customize/override the public Agent Card")
	fs.StringVar(&a.ExtendedCardPath, "a2a-extended-card-path", "",
		"Optional path to a JSON Agent Card file for the extended authenticated Agent Card")
	fs.StringVar(&a.BearerToken, "a2a-bearer-token", "",
		"Optional Bearer token required to authenticate A2A requests (Authorization: Bearer <token>)")
	fs.StringVar(&a.APIKey, "a2a-api-key", "",
		"Optional API key required to authenticate A2A requests")
	fs.StringVar(&a.APIKeyHeader, "a2a-api-key-header", "X-API-Key",
		"HTTP header / gRPC metadata name for API key authentication")
	fs.BoolVar(&a.CompatV0, "a2a-compat-v0", true,
		"Enable A2A v0.3 compatibility endpoints (/.well-known/agent.json, /v0/jsonrpc, /v1/*, v0 gRPC)")
	fs.BoolVar(&a.AllowPrivatePush, "a2a-allow-private-push", false,
		"Allow push notification webhooks targeting loopback/private networks (disabled by default for SSRF protection)")
	fs.DurationVar(&a.KeepAlive, "a2a-keep-alive", 15*time.Second,
		"SSE keep-alive interval for streaming responses (0 disables keep-alive)")
	fs.DurationVar(&a.InactivityTimeout, "a2a-inactivity-timeout", 0,
		"Optional inactivity timeout for agent task execution (0 disables timeout)")
	fs.IntVar(&a.MaxConcurrent, "a2a-max-concurrent-tasks", 0,
		"Maximum number of concurrent task executions (0 means unlimited)")
}
