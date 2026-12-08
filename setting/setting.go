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
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mode selects which set of CLI flags and defaults to register.
type mode int

const (
	// modeCLI registers common flags plus interactive/piped CLI flags.
	modeCLI mode = iota
	// modeA2AServer registers common flags plus A2A HTTP/gRPC server flags.
	modeA2AServer
)

// LlmProvider identifies a supported LLM backend.
type LlmProvider string

const (
	LlmProviderAnthropic LlmProvider = "anthropic"
	LlmProviderOpenAI    LlmProvider = "openai"
	LlmProviderGemini    LlmProvider = "gemini"
)

func (p *LlmProvider) String() string { return string(*p) }

func (p *LlmProvider) Set(v string) error {
	switch lp := LlmProvider(v); lp {
	case LlmProviderAnthropic, LlmProviderOpenAI, LlmProviderGemini:
		*p = lp
		return nil
	default:
		return fmt.Errorf("unsupported llm provider: %s", v)
	}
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
	InstructionPath             string
	SessionPath                 string
	SessionKey                  string
	DBPath                      string
	ContextId                   string
	ContextTtl                  time.Duration
	HistoryMaxCount             int
	BellOnDone                  bool
	MaxMessagesBeforeUserPrompt int
	MaxStepsAfterUserPrompt     int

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

	// A2A server settings (used in modeA2AServer by cmd/a2a).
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
	var instructionPath, sessionPath, dbPath, a2aDataDir string
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not determine home directory: %v\n", err)
	} else if homeDir != "" {
		agDir := filepath.Join(homeDir, ".ag")
		instructionPath = filepath.Join(agDir, "instruction.md")
		sessionPath = filepath.Join(agDir, "sessions.json")
		dbPath = filepath.Join(agDir, "sqlite3.db")
		a2aDataDir = filepath.Join(agDir, "a2a")
	}
	return Settings{
		LogFilePath:                 "./ag.log",
		InstructionPath:             instructionPath,
		SessionPath:                 sessionPath,
		DBPath:                      dbPath,
		ContextTtl:                  7 * 24 * time.Hour,
		HistoryMaxCount:             128,
		BellOnDone:                  true,
		MaxMessagesBeforeUserPrompt: 64,
		MaxStepsAfterUserPrompt:     32,

		A2aServerAddr:         ":8080",
		A2aServerDataDir:      a2aDataDir,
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

// Init parses CLI flags and environment variables for CLI mode.
func Init() (*Settings, error) {
	return initWithMode(modeCLI)
}

// InitA2AServer parses CLI flags and environment variables for A2A server mode.
func InitA2AServer() (*Settings, error) {
	return initWithMode(modeA2AServer)
}

func initWithMode(m mode) (*Settings, error) {
	p := defaultSettings()
	if err := p.parse(m, os.Args[0], os.Args[1:], os.LookupEnv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs := p.flagSet(os.Args[0], m)
			fs.SetOutput(os.Stdout)
			fs.Usage()
			os.Exit(0)
		}
		return nil, err
	}
	return &p, nil
}

func (p *Settings) parse(m mode, progName string, argv []string, lookupEnv func(string) (string, bool)) error {
	fs := p.flagSet(progName, m)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(argv); err != nil {
		return fmt.Errorf("error parsing command-line arguments: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional argument: %s", fs.Arg(0))
	}

	cliSet := map[flag.Value]bool{}
	fs.Visit(func(f *flag.Flag) { cliSet[f.Value] = true })

	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		if envErr != nil || len(f.Name) == 1 {
			return
		}
		envName := "AG_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if cv, ok := f.Value.(*csvValue); ok && !cv.replace {
			if value, ok := lookupEnv(envName); ok {
				*cv.dst = append(parseCSV(value), *cv.dst...)
			}
			return
		}
		if cliSet[f.Value] {
			return
		}
		if value, ok := lookupEnv(envName); ok {
			if err := f.Value.Set(value); err != nil {
				envErr = fmt.Errorf("error parsing environment variable %s: %w", envName, err)
			}
		}
	})
	if envErr != nil {
		return envErr
	}

	if p.LlmProvider == "" {
		return errors.New("missing required setting: --llm-provider or environment variable AG_LLM_PROVIDER")
	}

	switch m {
	case modeCLI:
		if p.SessionKey != "" && p.ContextId != "" {
			return errors.New("cannot specify both --session-key (AG_SESSION_KEY) and --context-id (AG_CONTEXT_ID); use one or the other")
		}
		if p.SessionKey != "" && strings.TrimSpace(p.SessionPath) == "" {
			return errors.New("--session-path (AG_SESSION_PATH) must be set when --session-key is specified and home directory cannot be determined")
		}
	case modeA2AServer:
		if strings.TrimSpace(p.A2aServerDataDir) == "" {
			return errors.New("--a2a-data-dir (AG_A2A_DATA_DIR) must be set when home directory cannot be determined")
		}
	}

	return nil
}
