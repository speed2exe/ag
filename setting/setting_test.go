package setting

import (
	"slices"
	"strings"
	"testing"
)

func mapEnv(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestParseConfigPrecedenceAndSlices(t *testing.T) {
	env := mapEnv(map[string]string{
		"AG_LLM_PROVIDER":   "openai",
		"AG_OPENAI_MODEL":   "env-model",
		"AG_SKILL_PATHS":    "/env/a,/env/b",
		"AG_HISTORY_MAX_COUNT": "42",
	})
	argv := []string{
		"--openai-model", "cli-model",
		"--skill-paths", "/cli/c",
		"--logging-enabled",
		"-s", "my-session",
	}

	got, err := parseConfig(ModeCLI, argv, env, false, strings.NewReader("piped prompt"))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if got.LlmProvider != LlmProviderOpenAI {
		t.Fatalf("LlmProvider = %q, want openai", got.LlmProvider)
	}
	if got.OpenAIModel != "cli-model" {
		t.Fatalf("OpenAIModel = %q, want cli-model", got.OpenAIModel)
	}
	if !got.LoggingEnabled {
		t.Fatal("LoggingEnabled = false, want true")
	}
	if got.HistoryMaxCount != 42 {
		t.Fatalf("HistoryMaxCount = %d, want 42", got.HistoryMaxCount)
	}
	if got.SessionKey != "my-session" {
		t.Fatalf("SessionKey = %q, want my-session", got.SessionKey)
	}
	if got.UserInput != "piped prompt" {
		t.Fatalf("UserInput = %q, want piped prompt", got.UserInput)
	}
	wantSkills := []string{"/env/a", "/env/b", "/cli/c"}
	if !slices.Equal(got.SkillPaths, wantSkills) {
		t.Fatalf("SkillPaths = %v, want %v", got.SkillPaths, wantSkills)
	}
}

func TestParseConfigValidationErrors(t *testing.T) {
	// Missing required --llm-provider
	if _, err := parseConfig(ModeCLI, nil, mapEnv(nil), true, nil); err == nil {
		t.Fatal("expected error when llm-provider is missing")
	}

	// Mutually exclusive --session-key and --context-id
	argv := []string{"--llm-provider", "gemini", "-s", "sess", "-c", "ctx"}
	if _, err := parseConfig(ModeCLI, argv, mapEnv(nil), true, nil); err == nil {
		t.Fatal("expected error when both --session-key and --context-id are set")
	}

	// A2A server slice replace flag overrides defaults
	a2aArgv := []string{"--llm-provider", "anthropic", "--a2a-output-modes", "text/plain,application/json"}
	got, err := parseConfig(ModeA2AServer, a2aArgv, mapEnv(nil), true, nil)
	if err != nil {
		t.Fatalf("ModeA2AServer failed: %v", err)
	}
	if !slices.Equal(got.A2aServerOutputModes, []string{"text/plain", "application/json"}) {
		t.Fatalf("A2aServerOutputModes = %v", got.A2aServerOutputModes)
	}
}
