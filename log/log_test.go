package log

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitFailurePreservesPreviousLogFile(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.log")
	if err := Init(firstPath); err != nil {
		t.Fatalf("Init(%q): %v", firstPath, err)
	}
	defer func() { _ = Close() }()

	Infof("before failed init")

	// Fails during os.MkdirAll because firstPath is a regular file, not a directory.
	if err := Init(filepath.Join(firstPath, "nested.log")); err == nil {
		t.Fatal("expected Init with file-as-parent path to fail")
	}
	// Fails during os.OpenFile because dir is an existing directory.
	if err := Init(dir); err == nil {
		t.Fatal("expected Init with directory path to fail")
	}

	Infof("after failed init")

	data, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", firstPath, err)
	}
	got := string(data)
	if !strings.Contains(got, "before failed init") || !strings.Contains(got, "after failed init") {
		t.Fatalf("log file missing expected entries; got %q", got)
	}

	if err := Init(""); err != nil {
		t.Fatalf(`Init(""): %v`, err)
	}
	Infof("after disable")
	data2, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", firstPath, err)
	}
	if strings.Contains(string(data2), "after disable") {
		t.Fatalf(`expected logging to be disabled after Init(""), got %q`, string(data2))
	}
}
