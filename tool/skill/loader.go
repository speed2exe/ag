package skill

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const maxFrontmatterLineBytes = 1024 * 1024 // 1 MiB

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
	markVisited := func(path string) bool {
		key := canonicalKey(path)
		if visited[key] {
			return false
		}
		visited[key] = true
		return true
	}

	var walk func(path string)
	walk = func(path string) {
		info, err := os.Stat(path)
		if err != nil {
			logf("warning: walking skill path %q: %v\n", path, err)
			return
		}
		if info.IsDir() {
			if !markVisited(path) {
				return
			}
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
		if filepath.Base(path) != "SKILL.md" || !markVisited(path) {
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
	sk := &Skill{
		Frontmatter: fm,
		FilePath:    filePath,
	}
	if _, err := json.Marshal(sk); err != nil {
		return nil, fmt.Errorf("SKILL.md is not JSON-serializable: %w", err)
	}

	return sk, nil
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
