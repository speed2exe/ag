package setting

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func emptyEnv(string) (string, bool) { return "", false }

func TestParseConfigFlagsAndValues(t *testing.T) {
	s, err := parseConfig(ModeCLI, []string{
		"--llm-provider=openai",
		"--max-steps-after-user-prompt", "-1",
		"-s=my-session",
		"--bell-on-done=false",
		"--skill-paths", "a,b",
		"--skill-paths=c",
	}, emptyEnv, true, nil)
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
	if _, err := parseConfig(ModeCLI, []string{"-h"}, emptyEnv, true, nil); !errors.Is(err, errHelp) {
		t.Fatalf("expected errHelp for -h, got %v", err)
	}
	if _, err := parseConfig(ModeCLI, []string{"--help"}, emptyEnv, true, nil); !errors.Is(err, errHelp) {
		t.Fatalf("expected errHelp for --help, got %v", err)
	}

	s, err := parseConfig(ModeA2AServer, []string{
		"--llm-provider", "anthropic",
		"--a2a-description", "-h",
	}, emptyEnv, true, nil)
	if err != nil {
		t.Fatalf("value -h for --a2a-description should not trigger help: %v", err)
	}
	if s.A2aServerDescription != "-h" {
		t.Fatalf("A2aServerDescription = %q, want -h", s.A2aServerDescription)
	}
}

func TestParseConfigSliceMissingValueErrors(t *testing.T) {
	_, err := parseConfig(ModeA2AServer, []string{
		"--llm-provider", "anthropic",
		"--a2a-input-modes",
	}, emptyEnv, true, nil)
	if err == nil {
		t.Fatal("expected error for missing value on --a2a-input-modes, got nil")
	}
}

func TestParseConfigCLIOverridesInvalidEnv(t *testing.T) {
	env := map[string]string{
		"AG_LLM_PROVIDER": "",
		"AG_CONTEXT_TTL":  "not-a-duration",
		"AG_SKILL_PATHS":  "env1,env2",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
	s, err := parseConfig(ModeCLI, []string{
		"--llm-provider=openai",
		"--context-ttl=1h",
		"--skill-paths=cli1",
	}, lookup, true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.LlmProvider != LlmProviderOpenAI {
		t.Fatalf("LlmProvider = %q, want openai", s.LlmProvider)
	}
	if !slices.Equal(s.SkillPaths, []string{"env1", "env2", "cli1"}) {
		t.Fatalf("SkillPaths = %v, want [env1 env2 cli1]", s.SkillPaths)
	}
}

func TestParseConfigDBPathDefaultAndOverride(t *testing.T) {
	s, err := parseConfig(ModeCLI, []string{"--llm-provider=openai"}, emptyEnv, true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantSuffix := filepath.Join(".ag", "sqlite3.db")
	if !strings.HasSuffix(s.DBPath, wantSuffix) {
		t.Fatalf("default DBPath = %q, want suffix %q", s.DBPath, wantSuffix)
	}

	s2, err := parseConfig(ModeCLI, []string{"--llm-provider=openai", "--db-path=/tmp/custom.db"}, emptyEnv, true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s2.DBPath != "/tmp/custom.db" {
		t.Fatalf("DBPath = %q, want /tmp/custom.db", s2.DBPath)
	}
}
