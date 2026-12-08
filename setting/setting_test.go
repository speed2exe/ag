package setting

import (
	"errors"
	"flag"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func emptyEnv(string) (string, bool) { return "", false }

func parseConfig(
	m mode,
	argv []string,
	lookupEnv func(string) (string, bool),
) (*Settings, error) {
	p := defaultSettings()
	if err := p.parse(m, "ag", argv, lookupEnv); err != nil {
		return nil, err
	}
	return &p, nil
}

func TestParseConfigFlagsAndValues(t *testing.T) {
	s, err := parseConfig(modeCLI, []string{
		"--llm-provider=openai",
		"--max-steps-after-user-prompt", "-1",
		"-s=my-session",
		"--bell-on-done=false",
		"--skill-paths", "a,b",
		"--skill-paths=c",
	}, emptyEnv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.LlmProvider != LlmProviderOpenAI {
		t.Fatalf("LlmProvider = %q, want %q", s.LlmProvider, LlmProviderOpenAI)
	}
	if s.MaxStepsAfterUserPrompt != -1 {
		t.Fatalf("MaxStepsAfterUserPrompt = %d, want -1", s.MaxStepsAfterUserPrompt)
	}
	if s.SessionKey != "my-session" {
		t.Fatalf("SessionKey = %q, want my-session", s.SessionKey)
	}
	if s.BellOnDone {
		t.Fatal("BellOnDone = true, want false")
	}
	if !slices.Equal(s.SkillPaths, []string{"a", "b", "c"}) {
		t.Fatalf("SkillPaths = %v, want [a b c]", s.SkillPaths)
	}
}

func TestParseConfigHelpAndDashValue(t *testing.T) {
	if _, err := parseConfig(modeCLI, []string{"-h"}, emptyEnv); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp for -h, got %v", err)
	}
	if _, err := parseConfig(modeCLI, []string{"--help"}, emptyEnv); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp for --help, got %v", err)
	}

	s, err := parseConfig(modeA2AServer, []string{
		"--llm-provider", "anthropic",
		"--a2a-description", "-h",
	}, emptyEnv)
	if err != nil {
		t.Fatalf("value -h for --a2a-description should not trigger help: %v", err)
	}
	if s.A2aServerDescription != "-h" {
		t.Fatalf("A2aServerDescription = %q, want -h", s.A2aServerDescription)
	}
}

func TestParseConfigSliceMissingValueErrors(t *testing.T) {
	_, err := parseConfig(modeA2AServer, []string{
		"--llm-provider", "anthropic",
		"--a2a-input-modes",
	}, emptyEnv)
	if err == nil {
		t.Fatal("expected error for missing value on --a2a-input-modes, got nil")
	}
}

func TestParseConfigCLIOverridesInvalidEnv(t *testing.T) {
	env := map[string]string{
		"AG_LLM_PROVIDER": "",
		"AG_CONTEXT_TTL":  "not-a-duration",
		"AG_SKILL_PATHS":  "env1,env2",
		"AG_SESSION_KEY":  "env-session",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
	s, err := parseConfig(modeCLI, []string{
		"--llm-provider=openai",
		"--context-ttl=1h",
		"--skill-paths=cli1",
		"-s", "cli-session",
	}, lookup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.LlmProvider != LlmProviderOpenAI {
		t.Fatalf("LlmProvider = %q, want openai", s.LlmProvider)
	}
	if !slices.Equal(s.SkillPaths, []string{"env1", "env2", "cli1"}) {
		t.Fatalf("SkillPaths = %v, want [env1 env2 cli1]", s.SkillPaths)
	}
	if s.SessionKey != "cli-session" {
		t.Fatalf("SessionKey = %q, want cli-session", s.SessionKey)
	}
}

func TestParseConfigReplaceSliceModes(t *testing.T) {
	s, err := parseConfig(modeA2AServer, []string{
		"--llm-provider=anthropic",
		"--a2a-input-modes=text/plain,text/markdown",
		"--a2a-input-modes=application/json",
	}, func(k string) (string, bool) {
		if k == "AG_A2A_INPUT_MODES" {
			return "ignored/type", true
		}
		if k == "AG_A2A_OUTPUT_MODES" {
			return "text/plain", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(s.A2aServerInputModes, []string{"text/plain", "text/markdown", "application/json"}) {
		t.Fatalf("A2aServerInputModes = %v", s.A2aServerInputModes)
	}
	if !slices.Equal(s.A2aServerOutputModes, []string{"text/plain"}) {
		t.Fatalf("A2aServerOutputModes = %v", s.A2aServerOutputModes)
	}
}

func TestParseConfigDBPathDefaultAndOverride(t *testing.T) {
	s, err := parseConfig(modeCLI, []string{"--llm-provider=openai"}, emptyEnv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantSuffix := filepath.Join(".ag", "sqlite3.db")
	if !strings.HasSuffix(s.DBPath, wantSuffix) {
		t.Fatalf("default DBPath = %q, want suffix %q", s.DBPath, wantSuffix)
	}

	s2, err := parseConfig(modeCLI, []string{"--llm-provider=openai", "--db-path=/tmp/custom.db"}, emptyEnv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s2.DBPath != "/tmp/custom.db" {
		t.Fatalf("DBPath = %q, want /tmp/custom.db", s2.DBPath)
	}
}

func TestParseConfigRejectsMalformedEarlierRepeatedFlag(t *testing.T) {
	if _, err := parseConfig(modeCLI, []string{
		"--llm-provider=bogus",
		"--llm-provider=openai",
	}, emptyEnv); err == nil {
		t.Fatal("expected error for invalid earlier --llm-provider value")
	}
	if _, err := parseConfig(modeCLI, []string{
		"--llm-provider=openai",
		"--logging-enabled=notabool",
		"--logging-enabled",
	}, emptyEnv); err == nil {
		t.Fatal("expected error for invalid earlier --logging-enabled value")
	}
}

func TestParseConfigEmptySessionPathWithSessionKeyFails(t *testing.T) {
	// Explicit empty/whitespace --session-path with --session-key must fail.
	for _, sp := range []string{"", "   "} {
		if _, err := parseConfig(modeCLI, []string{
			"--llm-provider=openai",
			"--session-key=my-session",
			"--session-path=" + sp,
		}, emptyEnv); err == nil || !strings.Contains(err.Error(), "--session-path") {
			t.Fatalf("SessionPath=%q: got err=%v, want error mentioning --session-path", sp, err)
		}
	}

	// Simulate home directory unavailable (default SessionPath == "") with --session-key.
	p := defaultSettings()
	p.SessionPath = ""
	if err := p.parse(modeCLI, "ag", []string{
		"--llm-provider=openai",
		"--session-key=my-session",
	}, emptyEnv); err == nil || !strings.Contains(err.Error(), "--session-path") {
		t.Fatalf("missing default SessionPath with --session-key: got err=%v, want error mentioning --session-path", err)
	}

	// Without --session-key, empty SessionPath is allowed.
	p2 := defaultSettings()
	p2.SessionPath = ""
	if err := p2.parse(modeCLI, "ag", []string{
		"--llm-provider=openai",
	}, emptyEnv); err != nil {
		t.Fatalf("expected empty SessionPath without --session-key to succeed, got %v", err)
	}
}

func TestParseConfigEmptyA2aDataDirFails(t *testing.T) {
	for _, dir := range []string{"", "   "} {
		if _, err := parseConfig(modeA2AServer, []string{
			"--llm-provider=anthropic",
			"--a2a-data-dir=" + dir,
		}, emptyEnv); err == nil || !strings.Contains(err.Error(), "--a2a-data-dir") {
			t.Fatalf("A2aServerDataDir=%q: got err=%v, want error mentioning --a2a-data-dir", dir, err)
		}
	}

	// Simulate home directory unavailable (default A2aServerDataDir == "").
	p := defaultSettings()
	p.A2aServerDataDir = ""
	if err := p.parse(modeA2AServer, "ag", []string{
		"--llm-provider=anthropic",
	}, emptyEnv); err == nil || !strings.Contains(err.Error(), "--a2a-data-dir") {
		t.Fatalf("missing default A2aServerDataDir: got err=%v, want error mentioning --a2a-data-dir", err)
	}
}

func TestParseConfigPositionalArgRejected(t *testing.T) {
	if _, err := parseConfig(modeCLI, []string{"--llm-provider=openai", "extra"}, emptyEnv); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
}
