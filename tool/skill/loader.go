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

const maxFrontmatterLineBytes = 1024 * 1024 // 1 MiB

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

func canonicalKey(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return normalizePath(resolved)
	}
	return normalizePath(p)
}

func loadFromPaths[T any](log func(string), roots []string, verb string, parse func(string) (T, error)) map[string]T {
	logf := func(format string, args ...any) {
		if log != nil {
			log(fmt.Sprintf(format, args...))
		}
	}
	result := make(map[string]T)
	visited := make(map[string]bool)
	markVisited := func(path string) bool {
		key := canonicalKey(path)
		if visited[key] {
			return false
		}
		visited[key] = true
		return true
	}

	var walkRoot func(root string, count *int)
	walkRoot = func(root string, count *int) {
		_ = filepath.WalkDir(root, func(leaf string, d fs.DirEntry, err error) error {
			if err != nil {
				logf("warning: walking skill path %q: %v\n", leaf, err)
				return nil
			}
			isDir := d.IsDir()
			isSymlinkDir := false
			if d.Type()&fs.ModeSymlink != 0 {
				info, statErr := os.Stat(leaf)
				if statErr != nil {
					logf("warning: walking skill path %q: %v\n", leaf, statErr)
					return nil
				}
				if info.IsDir() {
					isDir = true
					isSymlinkDir = true
				}
			}
			if !isDir && d.Name() != "SKILL.md" {
				return nil
			}
			if !markVisited(leaf) {
				if isDir && !isSymlinkDir {
					return fs.SkipDir
				}
				return nil
			}
			if isSymlinkDir {
				entries, readErr := os.ReadDir(leaf)
				if readErr != nil {
					logf("warning: walking skill path %q: %v\n", leaf, readErr)
					return nil
				}
				for _, entry := range entries {
					walkRoot(filepath.Join(leaf, entry.Name()), count)
				}
				return nil
			}
			if isDir {
				return nil
			}
			v, err := parse(leaf)
			if err != nil {
				logf("warning: skill %q: %v\n", leaf, err)
				return nil
			}
			result[leaf] = v
			*count++
			return nil
		})
	}

	for _, root := range roots {
		count := 0
		walkRoot(root, &count)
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

	var fm map[string]any
	if err := yaml.Unmarshal(frontmatter, &fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter: %w", err)
	}
	if len(fm) == 0 {
		return nil, errors.New("SKILL.md frontmatter must be a non-empty YAML mapping")
	}
	if _, err := json.Marshal(fm, json.Deterministic(true)); err != nil {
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
	scanner.Buffer(make([]byte, 0, 64*1024), maxFrontmatterLineBytes)

	// First line must be "---" (skip BOM if present).
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}
	if strings.TrimRight(strings.TrimPrefix(scanner.Text(), "\xef\xbb\xbf"), " \t\r") != "---" {
		return nil, errors.New("SKILL.md must begin with YAML frontmatter (---)")
	}

	var buf bytes.Buffer
	for scanner.Scan() {
		line := scanner.Text()
		// Closing delimiter must start at column 0 so indented "---" inside
		// multiline YAML block scalars does not prematurely end frontmatter.
		if strings.TrimRight(line, " \t\r") == "---" {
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
