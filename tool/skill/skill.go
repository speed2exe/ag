// Package skill discovers, parses, and formats Agent Skills (SKILL.md) files
// into deterministic system prompt instructions.
package skill

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Skills holds discovered on-demand skills (parsed frontmatter) and preloaded
// skills (full raw SKILL.md content) keyed by file path.
type Skills struct {
	SkillByFilePath        map[string]*Skill
	PreloadSkillByFilePath map[string]string
}

// New loads on-demand and preloaded skills from the configured paths.
func New(log func(string), skillPaths, preloadSkillPaths []string) *Skills {
	return &Skills{
		SkillByFilePath: loadFromPaths(log, skillPaths, "loaded", loadSkillFile),
		PreloadSkillByFilePath: loadFromPaths(log, preloadSkillPaths, "preloaded", func(path string) (string, error) {
			contents, err := os.ReadFile(path)
			return string(contents), err
		}),
	}
}

// Skill represents a loaded Agent Skills package (https://agentskills.io/specification).
type Skill struct {
	Frontmatter map[string]any `json:"frontmatter"` // raw YAML frontmatter as a generic map
	FilePath    string         `json:"file_path"`   // discovered path to the SKILL.md file
}

// SkillMetadata holds commonly used typed fields extracted from a Skill's
// YAML frontmatter.
type SkillMetadata struct {
	Name        string
	Description string
	Category    string
	Tags        []string
	Examples    []string
}

// Metadata extracts typed frontmatter fields from s, ignoring missing or
// non-matching field types.
func (s *Skill) Metadata() SkillMetadata {
	if s == nil || len(s.Frontmatter) == 0 {
		return SkillMetadata{}
	}
	return SkillMetadata{
		Name:        frontmatterString(s.Frontmatter, "name"),
		Description: frontmatterString(s.Frontmatter, "description"),
		Category:    frontmatterString(s.Frontmatter, "category"),
		Tags:        frontmatterStringSlice(s.Frontmatter, "tags"),
		Examples:    frontmatterStringSlice(s.Frontmatter, "examples"),
	}
}

func frontmatterString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func frontmatterStringSlice(m map[string]any, key string) []string {
	var out []string
	add := func(s string) {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	switch list := m[key].(type) {
	case []string:
		for _, item := range list {
			add(item)
		}
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	}
	return out
}

// Sorted returns on-demand skills ordered deterministically by FilePath.
func (s *Skills) Sorted() []*Skill {
	if s == nil || len(s.SkillByFilePath) == 0 {
		return nil
	}
	return slices.SortedFunc(maps.Values(s.SkillByFilePath), func(a, b *Skill) int {
		return cmp.Compare(a.FilePath, b.FilePath)
	})
}

// Subset returns a new Skills containing only the requested on-demand skill
// paths while preserving a cloned copy of any preloaded skills from s.
func (s *Skills) Subset(paths []string) (*Skills, error) {
	sub := &Skills{
		SkillByFilePath: make(map[string]*Skill, len(paths)),
	}
	var parent map[string]*Skill
	if s != nil {
		sub.PreloadSkillByFilePath = maps.Clone(s.PreloadSkillByFilePath)
		parent = s.SkillByFilePath
	}
	var byCanonical map[string]*Skill
	for _, path := range paths {
		sk, ok := parent[path]
		if !ok && len(parent) > 0 {
			if byCanonical == nil {
				byCanonical = make(map[string]*Skill, len(parent))
				for k, v := range parent {
					byCanonical[canonicalKey(k)] = v
				}
			}
			sk, ok = byCanonical[canonicalKey(path)]
		}
		if !ok {
			return nil, fmt.Errorf("skill %s not found", path)
		}
		sub.SkillByFilePath[sk.FilePath] = sk
	}
	return sub, nil
}

// BuildInstructions returns system prompt fragments for preloaded and on-demand skills.
// Entries are sorted by FilePath to keep prompt order deterministic for prompt cache hits.
func (s *Skills) BuildInstructions() []string {
	if s == nil {
		return nil
	}
	var instructions []string
	for _, path := range slices.Sorted(maps.Keys(s.PreloadSkillByFilePath)) {
		instructions = append(instructions, s.PreloadSkillByFilePath[path])
	}
	if list := s.Sorted(); len(list) > 0 {
		if bs, err := json.Marshal(list, json.Deterministic(true)); err == nil {
			instructions = append(instructions,
				"You have access to the following skills. To activate a skill, read the respective SKILL.md.\n"+string(bs))
		}
	}
	return instructions
}

func canonicalKey(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func loadFromPaths[T any](log func(string), roots []string, verb string, parse func(string) (T, error)) map[string]T {
	logf := func(format string, args ...any) {
		if log != nil {
			log(fmt.Sprintf(format, args...))
		}
	}
	result := make(map[string]T)
	visited := make(map[string]bool)

	var walk func(path string)
	walk = func(path string) {
		info, err := os.Stat(path)
		if err != nil {
			logf("warning: walking skill path %q: %v\n", path, err)
			return
		}
		if !info.IsDir() && filepath.Base(path) != "SKILL.md" {
			return
		}
		key := canonicalKey(path)
		if visited[key] {
			return
		}
		visited[key] = true
		if info.IsDir() {
			entries, err := os.ReadDir(path)
			if err != nil {
				logf("warning: walking skill path %q: %v\n", path, err)
				return
			}
			for _, entry := range entries {
				if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || entry.Name() == "SKILL.md" {
					walk(filepath.Join(path, entry.Name()))
				}
			}
			return
		}
		v, err := parse(path)
		if err != nil {
			logf("warning: skill %q: %v\n", path, err)
			return
		}
		result[path] = v
	}

	for _, root := range roots {
		before := len(result)
		walk(root)
		logf("%s %d skills from %s\n", verb, len(result)-before, root)
	}
	return result
}

// loadSkillFile parses SKILL.md content according to the Agent Skills specification.
// The loader requires delimited, parseable YAML frontmatter that can be
// serialized to JSON, but does not interpret individual fields.
func loadSkillFile(filePath string) (*Skill, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("reading SKILL.md: %w", err)
	}
	first, rest, _ := bytes.Cut(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), []byte("\n"))
	if !bytes.Equal(bytes.TrimRight(first, " \t\r"), []byte("---")) {
		return nil, errors.New("reading SKILL.md: SKILL.md must begin with YAML frontmatter (---)")
	}
	var frontmatter []byte
	pos := 0
	for line := range bytes.Lines(rest) {
		// Closing delimiter must start at column 0 so indented "---" inside
		// multiline YAML block scalars does not prematurely end frontmatter.
		if bytes.Equal(bytes.TrimRight(line, " \t\r\n"), []byte("---")) {
			frontmatter = rest[:pos]
			break
		}
		pos += len(line)
	}
	if frontmatter == nil {
		return nil, errors.New("reading SKILL.md: SKILL.md has unclosed frontmatter (missing closing ---)")
	}

	var fm map[string]any
	if err := yaml.Unmarshal(frontmatter, &fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter: %w", err)
	}
	if len(fm) == 0 {
		return nil, errors.New("SKILL.md frontmatter must be a non-empty YAML mapping")
	}
	sk := &Skill{
		Frontmatter: fm,
		FilePath:    filePath,
	}
	if _, err := json.Marshal(sk); err != nil {
		return nil, fmt.Errorf("SKILL.md is not JSON-serializable: %w", err)
	}
	return sk, nil
}
