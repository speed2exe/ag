package setting

import (
	"errors"
	"flag"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func parseConfig(a2aServer bool, argv []string, env map[string]string) (*Settings, error) {
	return parse("ag", a2aServer, argv, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}, nil)
}

func mustParse(t *testing.T, a2aServer bool, argv []string, env map[string]string) *Settings {
	t.Helper()
	s, err := parseConfig(a2aServer, argv, env)
	if err != nil {
		t.Fatalf("parse(%v): %v", argv, err)
	}
	return s
}

func TestParseConfigFlagsAndValues(t *testing.T) {
	s := mustParse(t, false, []string{
		"--llm-provider=openai",
		"--max-steps-after-user-prompt", "-1",
		"--max-context-tokens=1000",
		"-s=my-session",
		"--bell-on-done=false",
		"--skill-paths", "a,b",
		"--skill-paths=c",
	}, nil)
	if s.LLM.Provider != LLMProviderOpenAI {
		t.Fatalf("LLM.Provider = %q, want %q", s.LLM.Provider, LLMProviderOpenAI)
	}
	if s.MaxStepsAfterUserPrompt != -1 {
		t.Fatalf("MaxStepsAfterUserPrompt = %d, want -1", s.MaxStepsAfterUserPrompt)
	}
	if s.MaxContextTokens != 1000 || s.CompactReminderTokens != 80_000 {
		t.Fatalf("MaxContextTokens = %d, CompactReminderTokens = %d, want 1000 and default 80000", s.MaxContextTokens, s.CompactReminderTokens)
	}
	if s.CLI.SessionKey != "my-session" {
		t.Fatalf("CLI.SessionKey = %q, want my-session", s.CLI.SessionKey)
	}
	if s.CLI.BellOnDone {
		t.Fatal("CLI.BellOnDone = true, want false")
	}
	if !slices.Equal(s.SkillPaths, []string{"a", "b", "c"}) {
		t.Fatalf("SkillPaths = %v, want [a b c]", s.SkillPaths)
	}
}

func TestParseConfigDashValueNotHelp(t *testing.T) {
	s := mustParse(t, true, []string{"--llm-provider", "anthropic", "--a2a-description", "-h"}, nil)
	if s.A2AServer.Description != "-h" {
		t.Fatalf("A2AServer.Description = %q, want -h", s.A2AServer.Description)
	}
}

func TestParseConfigCLIOverridesInvalidEnv(t *testing.T) {
	s := mustParse(t, false, []string{
		"--llm-provider=openai",
		"--context-ttl=1h",
		"--skill-paths=cli1",
		"-s", "cli-session",
	}, map[string]string{
		"AG_LLM_PROVIDER": "",
		"AG_CONTEXT_TTL":  "not-a-duration",
		"AG_SKILL_PATHS":  "env1,env2",
		"AG_SESSION_KEY":  "env-session",
	})
	if s.LLM.Provider != LLMProviderOpenAI {
		t.Fatalf("LLM.Provider = %q, want openai", s.LLM.Provider)
	}
	if !slices.Equal(s.SkillPaths, []string{"env1", "env2", "cli1"}) {
		t.Fatalf("SkillPaths = %v, want [env1 env2 cli1]", s.SkillPaths)
	}
	if s.CLI.SessionKey != "cli-session" {
		t.Fatalf("CLI.SessionKey = %q, want cli-session", s.CLI.SessionKey)
	}
}

func TestParseConfigDBPathDefaultAndOverride(t *testing.T) {
	s := mustParse(t, false, []string{"--llm-provider=openai"}, nil)
	wantSuffix := filepath.Join(".ag", "sqlite3.db")
	if !strings.HasSuffix(s.DBPath, wantSuffix) {
		t.Fatalf("default DBPath = %q, want suffix %q", s.DBPath, wantSuffix)
	}

	s2 := mustParse(t, false, []string{"--llm-provider=openai", "--db-path=/tmp/custom.db"}, nil)
	if s2.DBPath != "/tmp/custom.db" {
		t.Fatalf("DBPath = %q, want /tmp/custom.db", s2.DBPath)
	}
}

func TestParseConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		argv    []string
		wantErr error
	}{
		{"short help", []string{"-h"}, flag.ErrHelp},
		{"long help", []string{"--help"}, flag.ErrHelp},
		{"slice missing value", []string{"--llm-provider", "anthropic", "--skill-paths"}, nil},
		{"malformed earlier enum flag", []string{"--llm-provider=bogus", "--llm-provider=openai"}, nil},
		{"malformed earlier bool flag", []string{"--llm-provider=openai", "--logging-enabled=notabool", "--logging-enabled"}, nil},
		{"unexpected positional arg", []string{"--llm-provider=openai", "extra"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig(false, tc.argv, nil)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err == nil {
				t.Fatalf("expected error for %v, got nil", tc.argv)
			}
		})
	}
}

func TestParseConfigLuaFuncDir(t *testing.T) {
	s := mustParse(t, false, []string{"--llm-provider=openai"}, nil)
	if s.LuaFuncDir != "" {
		t.Fatalf("default LuaFuncDir = %q, want empty", s.LuaFuncDir)
	}

	sEnv := mustParse(t, false, []string{"--llm-provider=openai"}, map[string]string{
		"AG_LUA_FUNC_DIR": "/env/lua-funcs",
	})
	if sEnv.LuaFuncDir != "/env/lua-funcs" {
		t.Fatalf("env LuaFuncDir = %q, want /env/lua-funcs", sEnv.LuaFuncDir)
	}

	sCLI := mustParse(t, true, []string{"--llm-provider=openai", "--lua-func-dir=/cli/lua-funcs"}, map[string]string{
		"AG_LUA_FUNC_DIR": "/env/lua-funcs",
	})
	if sCLI.LuaFuncDir != "/cli/lua-funcs" {
		t.Fatalf("CLI override LuaFuncDir = %q, want /cli/lua-funcs", sCLI.LuaFuncDir)
	}
}
