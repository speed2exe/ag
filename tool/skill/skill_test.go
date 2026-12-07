package skill

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildInstructionsDeterministic(t *testing.T) {
	skills := &Skills{
		SkillByFilePath: map[string]*Skill{
			"/b/SKILL.md": {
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
			"/a/SKILL.md": {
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
		},
	}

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

func TestSkillMetadataAndSubsetClonesPreload(t *testing.T) {
	s := &Skills{
		SkillByFilePath: map[string]*Skill{
			"/skills/demo/SKILL.md": {
				FilePath: "/skills/demo/SKILL.md",
				Frontmatter: map[string]any{
					"name":        " demo ",
					"description": " Demo skill ",
					"category":    " dev ",
					"tags":        []any{"go", " ", 123},
					"examples":    []string{"run demo"},
				},
			},
		},
		PreloadSkillByFilePath: map[string]string{
			"/preload/SKILL.md": "preloaded",
		},
	}

	meta := s.SkillByFilePath["/skills/demo/SKILL.md"].Metadata()
	if meta.Name != "demo" || meta.Description != "Demo skill" || meta.Category != "dev" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if len(meta.Tags) != 1 || meta.Tags[0] != "go" {
		t.Fatalf("unexpected tags: %v", meta.Tags)
	}
	if len(meta.Examples) != 1 || meta.Examples[0] != "run demo" {
		t.Fatalf("unexpected examples: %v", meta.Examples)
	}

	sub, err := s.Subset([]string{"/skills/demo/SKILL.md"})
	if err != nil {
		t.Fatalf("Subset failed: %v", err)
	}
	sub.PreloadSkillByFilePath["/preload/SKILL.md"] = "mutated"
	if s.PreloadSkillByFilePath["/preload/SKILL.md"] != "preloaded" {
		t.Fatalf("Subset shared mutable PreloadSkillByFilePath map with parent")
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
	if _, ok := skills.SkillByFilePath[goodPath]; !ok {
		t.Fatalf("expected valid skill %q to be loaded", goodPath)
	}
	if _, ok := skills.SkillByFilePath[badPath]; ok {
		t.Fatalf("expected non-UTF-8 skill %q to be skipped", badPath)
	}
	instructions := skills.BuildInstructions()
	if len(instructions) != 1 || !strings.Contains(instructions[0], goodPath) {
		t.Fatalf("BuildInstructions() = %v, want valid skill instructions", instructions)
	}
	if !strings.Contains(strings.Join(logs, ""), "warning:") {
		t.Fatalf("expected warning log for skipped non-UTF-8 skill, got %v", logs)
	}
}
