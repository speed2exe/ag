// Package setting parses CLI flags and AG_* environment variables for both
// interactive/piped CLI mode (cmd/cli) and A2A server mode (cmd/a2a).
//
// Precedence order (highest to lowest):
//  1. Command-line flags (--flag / -f)
//  2. Environment variables (AG_*)
//  3. Built-in defaults from defaultSettings
package setting

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/term"
)

// StdinIsTerm reports whether standard input is connected to an interactive terminal.
var StdinIsTerm = term.IsTerminal(int(os.Stdin.Fd()))

// Mode selects which set of CLI flags and defaults to register.
type Mode int

const (
	// ModeCLI registers common flags plus interactive/piped CLI flags.
	ModeCLI Mode = iota
	// ModeA2AServer registers common flags plus A2A HTTP/gRPC server flags.
	ModeA2AServer
)

// LlmProvider identifies a supported LLM backend.
type LlmProvider string

const (
	LlmProviderAnthropic LlmProvider = "anthropic"
	LlmProviderOpenAI    LlmProvider = "openai"
	LlmProviderGemini    LlmProvider = "gemini"
)

// Settings holds the resolved runtime configuration for ag.
type Settings struct {
	// General & storage settings.
	LogFilePath                 string
	LoggingEnabled              bool
	SkillPaths                  []string
	PreloadSkillPaths           []string
	McpConfPaths                []string
	A2aUrls                     []string
	InstructionPath             string
	SessionPath                 string
	SessionKey                  string
	ContextDir                  string
	ContextId                   string
	ContextTtl                  time.Duration
	HistoryFilePath             string
	HistoryMaxCount             int
	BellOnDone                  bool
	MaxMessagesBeforeUserPrompt int
	MaxStepsAfterUserPrompt     int

	// Piped stdin prompt populated in ModeCLI when StdinIsTerm is false.
	UserInput string

	// LLM provider selection and per-provider credentials/models.
	LlmProvider LlmProvider

	AnthropicBaseUrl string
	AnthropicModel   string

	OpenAIBaseURL string
	OpenAIApiKey  string
	OpenAIModel   string

	GeminiBaseURL string
	GeminiApiKey  string
	GeminiModel   string

	// A2A server settings (used in ModeA2AServer by cmd/a2a).
	A2aServerAddr              string
	A2aServerGrpcAddr          string
	A2aServerPublicURL         string
	A2aServerGrpcURL           string
	A2aServerDataDir           string
	A2aServerName              string
	A2aServerDescription       string
	A2aServerVersion           string
	A2aServerProviderOrg       string
	A2aServerProviderURL       string
	A2aServerIconURL           string
	A2aServerDocURL            string
	A2aServerCardPath          string
	A2aServerExtendedCardPath  string
	A2aServerInputModes        []string
	A2aServerOutputModes       []string
	A2aServerBearerToken       string
	A2aServerApiKey            string
	A2aServerApiKeyHeader      string
	A2aServerCompatV0          bool
	A2aServerAllowPrivatePush  bool
	A2aServerKeepAlive         time.Duration
	A2aServerInactivityTimeout time.Duration
	A2aServerMaxConcurrent     int
}

func defaultSettings() Settings {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not determine home directory: %v\n", err)
	}
	return Settings{
		LogFilePath:                 "./ag.log",
		InstructionPath:             filepath.Join(homeDir, ".ag", "instruction.md"),
		SessionPath:                 filepath.Join(homeDir, ".ag", "sessions.json"),
		ContextDir:                  filepath.Join(homeDir, ".ag", "contexts"),
		ContextTtl:                  7 * 24 * time.Hour,
		HistoryFilePath:             filepath.Join(homeDir, ".ag", "history.json"),
		HistoryMaxCount:             128,
		BellOnDone:                  true,
		MaxMessagesBeforeUserPrompt: 32,
		MaxStepsAfterUserPrompt:     32,

		A2aServerAddr:         ":8080",
		A2aServerDataDir:      filepath.Join(homeDir, ".ag", "a2a"),
		A2aServerName:         "ag",
		A2aServerDescription:  "Autonomous coding and task execution agent powered by ag",
		A2aServerVersion:      "1.0.0",
		A2aServerInputModes:   []string{"text/plain", "text/markdown", "application/json", "application/octet-stream"},
		A2aServerOutputModes:  []string{"text/plain", "text/markdown", "application/json"},
		A2aServerApiKeyHeader: "X-API-Key",
		A2aServerCompatV0:     true,
		A2aServerKeepAlive:    15 * time.Second,
	}
}

// Init parses CLI flags, environment variables, and (when piped) stdin for CLI mode.
func Init() (*Settings, error) {
	return initWithMode(ModeCLI)
}

// InitA2AServer parses CLI flags and environment variables for A2A server mode.
func InitA2AServer() (*Settings, error) {
	return initWithMode(ModeA2AServer)
}

func initWithMode(mode Mode) (*Settings, error) {
	p := defaultSettings()
	defs := p.flagDefsForMode(mode)
	s, err := parseConfigWithDefs(mode, &p, defs, os.Args[1:], os.LookupEnv, StdinIsTerm, os.Stdin)
	if errors.Is(err, errHelp) {
		printHelp(os.Stdout, os.Args[0], defs, mode)
		os.Exit(0)
	}
	return s, err
}

// parseConfig resolves Settings from explicit inputs so configuration parsing
// can be tested deterministically without mutating process globals.
func parseConfig(
	mode Mode,
	argv []string,
	lookupEnv func(string) (string, bool),
	stdinIsTerm bool,
	stdin io.Reader,
) (*Settings, error) {
	p := defaultSettings()
	return parseConfigWithDefs(mode, &p, p.flagDefsForMode(mode), argv, lookupEnv, stdinIsTerm, stdin)
}

func parseConfigWithDefs(
	mode Mode,
	p *Settings,
	defs []flagDef,
	argv []string,
	lookupEnv func(string) (string, bool),
	stdinIsTerm bool,
	stdin io.Reader,
) (*Settings, error) {
	cliArgs, err := parseCliArgs(argv, defs)
	if err != nil {
		if errors.Is(err, errHelp) {
			return nil, errHelp
		}
		return nil, fmt.Errorf("error initializing settings: error parsing command-line arguments: %w", err)
	}

	for _, f := range defs {
		applied := false
		cliValues, hasCLI := cliArgs[f.name]
		if f.env != "" && (!hasCLI || f.additive) {
			if value, ok := lookupEnv(f.env); ok {
				if err := f.parse(value); err != nil {
					return nil, fmt.Errorf("error initializing settings: error parsing environment variable %s: %w", f.env, err)
				}
				applied = true
			}
		}
		if hasCLI {
			if err := f.applyArgs(cliValues); err != nil {
				return nil, fmt.Errorf("error initializing settings: error parsing command-line argument --%s: %w", f.name, err)
			}
			applied = true
		}
		if f.required && !applied {
			envHelp := ""
			if f.env != "" {
				envHelp = " or environment variable " + f.env
			}
			return nil, fmt.Errorf("error initializing settings: missing required setting: --%s%s", f.name, envHelp)
		}
	}

	if mode == ModeCLI {
		if !stdinIsTerm && stdin != nil {
			bs, err := io.ReadAll(stdin)
			if err != nil {
				return nil, fmt.Errorf("error initializing settings: error reading user input from stdin: %w", err)
			}
			p.UserInput = string(bs)
		}

		if p.SessionKey != "" && p.ContextId != "" {
			return nil, fmt.Errorf("error initializing settings: cannot specify both --session-key (AG_SESSION_KEY) and --context-id (AG_CONTEXT_ID); use one or the other")
		}
	}

	return p, nil
}
