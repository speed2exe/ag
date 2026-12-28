package skill

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestBuildInstructionsDeterministic(t *testing.T) {
	skills := FromSkills([]*Skill{
		{
			FilePath: "/b/SKILL.md",
			Frontmatter: map[string]any{
				"name":        "beta",
				"version":     "1.0.0",
				"description": "second skill",
				"category":    "tools",
				"metadata": map[string]any{
					"zeta":  1,
					"alpha": 2,
					"mid":   3,
				},
			},
		},
		{
			FilePath: "/a/SKILL.md",
			Frontmatter: map[string]any{
				"name":        "alpha",
				"version":     "2.0.0",
				"description": "first skill",
				"category":    "dev",
				"metadata": map[string]any{
					"k3": "v3",
					"k1": "v1",
					"k2": "v2",
				},
			},
		},
	}, nil)

	first := skills.BuildInstructions()
	if len(first) != 1 {
		t.Fatalf("len(BuildInstructions()) = %d, want 1", len(first))
	}

	for i := range 50 {
		got := skills.BuildInstructions()
		if !slices.Equal(got, first) {
			t.Fatalf("iteration %d produced non-deterministic output:\ngot:  %s\nwant: %s", i, got[0], first[0])
		}
	}
}

func TestSubsetPreservesPreloadAndIsolates(t *testing.T) {
	s := FromSkills([]*Skill{
		{
			FilePath:    "/skills/demo/SKILL.md",
			Frontmatter: map[string]any{"name": "demo"},
		},
		{
			FilePath:    "/skills/other/SKILL.md",
			Frontmatter: map[string]any{"name": "other"},
		},
	}, []string{"preloaded"})

	sub, err := s.Subset([]string{"/skills/demo/SKILL.md"})
	if err != nil {
		t.Fatalf("Subset failed: %v", err)
	}
	if got := sub.Sorted(); len(got) != 1 || got[0].FilePath != "/skills/demo/SKILL.md" {
		t.Fatalf("sub.Sorted() = %+v, want only /skills/demo/SKILL.md", got)
	}
	inst := sub.BuildInstructions()
	if len(inst) != 2 || inst[0] != "preloaded" || !strings.Contains(inst[1], "demo") || strings.Contains(inst[1], "other") {
		t.Fatalf("sub.BuildInstructions() = %v, want preloaded + demo only", inst)
	}
	inst[0] = "mutated"
	if got := s.BuildInstructions(); got[0] != "preloaded" {
		t.Fatalf("mutating BuildInstructions slice mutated parent: %v", got)
	}
}

func TestLoadSkillSkipsNonUTF8FilePath(t *testing.T) {
	dir := t.TempDir()
	validDir := filepath.Join(dir, "good")
	badDir := filepath.Join(dir, "bad\xffdir")
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatalf("mkdir valid: %v", err)
	}
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Skipf("filesystem does not allow non-UTF-8 paths: %v", err)
	}
	content := []byte("---\nname: demo\ndescription: test\n---\nbody\n")
	goodPath := filepath.Join(validDir, "SKILL.md")
	badPath := filepath.Join(badDir, "SKILL.md")
	if err := os.WriteFile(goodPath, content, 0o600); err != nil {
		t.Fatalf("write good skill: %v", err)
	}
	if err := os.WriteFile(badPath, content, 0o600); err != nil {
		t.Skipf("filesystem rejected non-UTF-8 file: %v", err)
	}

	var logs []string
	skills := New(func(s string) { logs = append(logs, s) }, []string{dir}, nil)
	loaded := skills.Sorted()
	if len(loaded) != 1 || loaded[0].FilePath != goodPath {
		t.Fatalf("Sorted() = %+v, want only %q", loaded, goodPath)
	}
	instructions := skills.BuildInstructions()
	if len(instructions) != 1 || !strings.Contains(instructions[0], goodPath) {
		t.Fatalf("BuildInstructions() = %v, want valid skill instructions", instructions)
	}
	if !strings.Contains(strings.Join(logs, ""), "warning:") {
		t.Fatalf("expected warning log for skipped non-UTF-8 skill, got %v", logs)
	}
}

func TestFromSkillsConcurrentNoRace(t *testing.T) {
	input := []*Skill{{FilePath: "/tmp/a/SKILL.md", Frontmatter: map[string]any{"name": "a"}}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = FromSkills(input, nil)
		})
	}
	wg.Wait()
}
