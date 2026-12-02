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
