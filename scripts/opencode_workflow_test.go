package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The upstream comment action is retired and its installer fetched a mutable
// executable. Do not reintroduce it into privileged CI by accident.
func TestRetiredOpenCodeCommentWorkflowIsAbsent(t *testing.T) {
	const dir = "../.github/workflows"
	if _, err := os.Stat(filepath.Join(dir, "opencode.yml")); !os.IsNotExist(err) {
		t.Fatalf("retired OpenCode comment workflow must be absent: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !(strings.HasSuffix(entry.Name(), ".yml") || strings.HasSuffix(entry.Name(), ".yaml")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "anomalyco/opencode/github@") {
			t.Errorf("%s reintroduces the retired OpenCode GitHub action", entry.Name())
		}
	}
}
