package skill

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

func loadSkills(log func(string), roots []string) map[string]*Skill {
	return loadFromPaths(log, roots, "loaded", loadSkillFile)
}

func preloadSkills(log func(string), roots []string) map[string]string {
	return loadFromPaths(log, roots, "preloaded", func(path string) (string, error) {
		contents, err := os.ReadFile(path)
		return string(contents), err
	})
}

func normalizePath(p string) string {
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
	for _, root := range roots {
		count := 0
		_ = filepath.WalkDir(root, func(leaf string, d fs.DirEntry, err error) error {
			if err != nil {
				logf("warning: walking skill path %q: %v\n", leaf, err)
				return nil
			}
			if !d.IsDir() && d.Name() != "SKILL.md" {
				return nil
			}
			key := normalizePath(leaf)
			if visited[key] {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			visited[key] = true
			if d.IsDir() {
				return nil
			}
			v, err := parse(leaf)
			if err != nil {
				logf("warning: skill %q: %v\n", leaf, err)
				return nil
			}
			result[leaf] = v
			count++
			return nil
		})
		logf("%s %d skills from %s\n", verb, count, root)
	}
	return result
}

// loadSkillFile parses SKILL.md content according to the Agent Skills specification.
// The loader requires delimited, parseable YAML frontmatter that can be
// serialized to JSON, but does not interpret individual fields.
func loadSkillFile(filePath string) (*Skill, error) {
	frontmatter, err := readFrontmatter(filePath)
	if err != nil {
		return nil, fmt.Errorf("reading SKILL.md: %w", err)
	}

	var fm any
	if err := yaml.Unmarshal(frontmatter, &fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter: %w", err)
	}
	if _, err := json.Marshal(fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter is not JSON-serializable: %w", err)
	}

	return &Skill{
		Frontmatter: fm,
		FilePath:    filePath,
	}, nil
}

func readFrontmatter(filePath string) ([]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)

	// First line must be "---" (skip BOM if present).
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\xef\xbb\xbf")) != "---" {
		return nil, errors.New("SKILL.md must begin with YAML frontmatter (---)")
	}

	var buf bytes.Buffer
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "---" {
			return buf.Bytes(), nil
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("SKILL.md has unclosed frontmatter (missing closing ---)")
}
