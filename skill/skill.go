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

// Skill represents a loaded Agent Skills package (https://agentskills.io/specification).
type Skill struct {
	Frontmatter   map[string]any `json:"frontmatter"` // raw YAML frontmatter as a generic map
	FilePath      string         `json:"file_path"`   // discovered path to the SKILL.md file
	canonicalPath string
}

// String returns a trimmed string value from Frontmatter[key], or "".
func (s *Skill) String(key string) string {
	if s == nil {
		return ""
	}
	v, _ := s.Frontmatter[key].(string)
	return strings.TrimSpace(v)
}

// Strings returns trimmed non-empty string items from a YAML list at Frontmatter[key].
func (s *Skill) Strings(key string) []string {
	if s == nil {
		return nil
	}
	list, _ := s.Frontmatter[key].([]any)
	var out []string
	for _, item := range list {
		s, _ := item.(string)
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Skills is an immutable collection of discovered on-demand skills (parsed
// frontmatter) and preloaded skills (full raw SKILL.md contents).
type Skills struct {
	skills    []*Skill
	byPath    map[string]*Skill // indexed by FilePath and canonicalPath
	preloaded []string
}

// New loads on-demand and preloaded skills from the configured paths.
func New(log func(string), skillPaths, preloadSkillPaths []string) *Skills {
	loaded := loadFromPaths(log, skillPaths, "loaded", loadSkillFile)
	preloaded := loadFromPaths(log, preloadSkillPaths, "preloaded", func(path string) (string, error) {
		contents, err := os.ReadFile(path)
		return string(contents), err
	})
	return FromSkills(loaded, preloaded)
}

// FromSkills constructs an immutable Skills collection from pre-built skills
// and preloaded instruction bodies.
func FromSkills(skills []*Skill, preloaded []string) *Skills {
	s := &Skills{
		preloaded: slices.Clone(preloaded),
	}
	if len(skills) == 0 {
		return s
	}
	dedup := make(map[string]*Skill, len(skills))
	for _, sk := range skills {
		if sk == nil {
			continue
		}
		if sk.canonicalPath == "" {
			sk.canonicalPath = canonicalKey(sk.FilePath)
		}
		dedup[sk.FilePath] = sk
	}
	s.skills = slices.SortedFunc(maps.Values(dedup), func(a, b *Skill) int {
		return cmp.Compare(a.FilePath, b.FilePath)
	})
	s.byPath = make(map[string]*Skill, len(s.skills)*2)
	for _, sk := range s.skills {
		s.byPath[sk.FilePath] = sk
		if s.byPath[sk.canonicalPath] == nil {
			s.byPath[sk.canonicalPath] = sk
		}
	}
	return s
}

// Sorted returns on-demand skills ordered deterministically by FilePath.
func (s *Skills) Sorted() []*Skill {
	if s == nil {
		return nil
	}
	return slices.Clone(s.skills)
}

// Subset returns a new Skills containing only the requested on-demand skill
// paths while preserving any preloaded skills from s.
func (s *Skills) Subset(paths []string) (*Skills, error) {
	if s == nil {
		s = &Skills{}
	}
	selected := make([]*Skill, 0, len(paths))
	for _, path := range paths {
		sk := s.byPath[path]
		if sk == nil && len(s.byPath) > 0 {
			sk = s.byPath[canonicalKey(path)]
		}
		if sk == nil {
			return nil, fmt.Errorf("skill %s not found", path)
		}
		selected = append(selected, sk)
	}
	return FromSkills(selected, s.preloaded), nil
}

// BuildInstructions returns system prompt fragments for preloaded and on-demand skills.
// Entries are sorted by FilePath to keep prompt order deterministic for prompt cache hits.
func (s *Skills) BuildInstructions() []string {
	if s == nil {
		return nil
	}
	instructions := slices.Clone(s.preloaded)
	if len(s.skills) > 0 {
		if bs, err := json.Marshal(s.skills, json.Deterministic(true)); err == nil {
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

func loadFromPaths[T any](log func(string), roots []string, verb string, parse func(string) (T, error)) []T {
	logf := func(format string, args ...any) {
		if log != nil {
			log(fmt.Sprintf(format, args...))
		}
	}
	result := make(map[string]T)
	visited := make(map[string]bool)

	var walk func(path string, isRoot bool) bool
	walk = func(path string, isRoot bool) bool {
		info, err := os.Stat(path)
		if err != nil {
			logf("warning: walking skill path %q: %v\n", path, err)
			return false
		}
		if !info.IsDir() && filepath.Base(path) != "SKILL.md" {
			if isRoot {
				logf("warning: skill path %q is not a directory or SKILL.md\n", path)
			}
			return false
		}
		key := canonicalKey(path)
		if visited[key] {
			return true
		}
		visited[key] = true
		if info.IsDir() {
			entries, err := os.ReadDir(path)
			if err != nil {
				logf("warning: walking skill path %q: %v\n", path, err)
				return false
			}
			for _, entry := range entries {
				if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || entry.Name() == "SKILL.md" {
					walk(filepath.Join(path, entry.Name()), false)
				}
			}
			return true
		}
		v, err := parse(path)
		if err != nil {
			logf("warning: skill %q: %v\n", path, err)
			return true
		}
		result[path] = v
		return true
	}

	for _, root := range roots {
		before := len(result)
		if walk(root, true) {
			logf("%s %d skills from %s\n", verb, len(result)-before, root)
		}
	}
	out := make([]T, 0, len(result))
	for _, path := range slices.Sorted(maps.Keys(result)) {
		out = append(out, result[path])
	}
	return out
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
		return nil, errors.New("reading SKILL.md: must begin with YAML frontmatter (---)")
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
		return nil, errors.New("reading SKILL.md: unclosed frontmatter (missing closing ---)")
	}

	var fm map[string]any
	if err := yaml.Unmarshal(frontmatter, &fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter: %w", err)
	}
	if len(fm) == 0 {
		return nil, errors.New("SKILL.md frontmatter must be a non-empty YAML mapping")
	}
	sk := &Skill{
		Frontmatter:   fm,
		FilePath:      filePath,
		canonicalPath: canonicalKey(filePath),
	}
	if _, err := json.Marshal(sk); err != nil {
		return nil, fmt.Errorf("SKILL.md is not JSON-serializable: %w", err)
	}
	return sk, nil
}
