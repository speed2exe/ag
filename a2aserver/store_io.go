package a2aserver

import (
	"encoding/base64"
	stdjson "encoding/json" // required for a2a-go v1 custom JSON marshalers
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/speed2exe/ag/internal/fileutil"
)

func jsonFilePath[K ~string](dir string, key K) string {
	return filepath.Join(dir, base64.RawURLEncoding.EncodeToString([]byte(key))+".json")
}

// deepCopyA2A clones an a2a-go struct via stdlib JSON round-trip.
func deepCopyA2A[T any](v *T) (*T, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := stdjson.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out T
	if err := stdjson.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// forEachJSONFile iterates over all top-level *.json files in dir and invokes
// fn with each filename and raw contents.
func forEachJSONFile(dir string, fn func(name string, data []byte) error) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to read directory %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("failed to read file %s: %w", entry.Name(), err)
		}
		if err := fn(entry.Name(), data); err != nil {
			return err
		}
	}
	return nil
}

func writeStdJSONAtomic(path string, v any) error {
	data, err := stdjson.Marshal(v)
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(path, data)
}
