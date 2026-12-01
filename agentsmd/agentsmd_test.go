package agentsmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadGitRootOutermostFirst(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("SUB_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}

	var logged []string
	got := Load(func(msg string) { logged = append(logged, msg) }, sub)
	rootIdx := strings.Index(got, "ROOT_RULE")
	subIdx := strings.Index(got, "SUB_RULE")
	if rootIdx < 0 || subIdx < 0 || rootIdx >= subIdx {
		t.Fatalf("expected ROOT_RULE before SUB_RULE, got:\n%s", got)
	}
	if len(logged) != 2 {
		t.Fatalf("logged %d entries, want 2", len(logged))
	}

	// Nil logger must not panic.
	if gotNil := Load(nil, sub); gotNil != got {
		t.Fatalf("Load(nil, ...) differed from Load(log, ...)")
	}
}

func TestLoadNoGitFallbackAndEmptySkip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("   \n\t "), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Load(nil, dir); got != "" {
		t.Fatalf("expected empty result for whitespace-only AGENTS.md, got %q", got)
	}
}
