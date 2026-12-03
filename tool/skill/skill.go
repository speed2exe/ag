// Package skill discovers, parses, and formats Agent Skills (SKILL.md) files
// into deterministic system prompt instructions.
package skill

import (
	"cmp"
	"encoding/json/v2"
	"maps"
	"slices"

	"github.com/speed2exe/ag/setting"
)

// Skills holds discovered on-demand skills (parsed frontmatter) and preloaded
// skills (full raw SKILL.md content) keyed by file path.
type Skills struct {
	SkillByFilePath        map[string]*Skill
	PreloadSkillByFilePath map[string]string
}

// New loads skills from the configured skill paths and stores them in Skills.
func New(settings *setting.Settings, log func(string)) *Skills {
	return &Skills{
		SkillByFilePath:        loadSkills(log, settings.SkillPaths),
		PreloadSkillByFilePath: preloadSkills(log, settings.PreloadSkillPaths),
	}
}

// Skill represents a loaded Agent Skills package (https://agentskills.io/specification).
type Skill struct {
	Frontmatter any    `json:"frontmatter"` // raw YAML frontmatter as a generic map
	FilePath    string `json:"file_path"`   // discovered path to the SKILL.md file
}

// BuildInstructions returns system prompt fragments for preloaded and on-demand skills.
// Entries are sorted by FilePath to keep prompt order deterministic for prompt cache hits.
func (s *Skills) BuildInstructions() []string {
	if s == nil {
		return nil
	}
	var instructions []string
	if len(s.PreloadSkillByFilePath) > 0 {
		paths := slices.Collect(maps.Keys(s.PreloadSkillByFilePath))
		slices.Sort(paths)
		for _, path := range paths {
			instructions = append(instructions, s.PreloadSkillByFilePath[path])
		}
	}
	if len(s.SkillByFilePath) > 0 {
		list := slices.Collect(maps.Values(s.SkillByFilePath))
		slices.SortFunc(list, func(a, b *Skill) int {
			return cmp.Compare(a.FilePath, b.FilePath)
		})
		if bs, err := json.Marshal(list, json.Deterministic(true)); err == nil {
			instructions = append(instructions,
				"You have access to the following skills. To activate a skill, read the respective SKILL.md.\n"+string(bs))
		}
	}
	return instructions
}
