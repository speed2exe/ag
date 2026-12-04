package skill

import (
	"slices"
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
