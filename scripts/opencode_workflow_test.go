package main

import (
	"os"
	"strings"
	"testing"
)

// The upstream comment action is retired and its installer fetched a mutable
// executable. Do not reintroduce it into privileged CI by accident.
func TestRetiredOpenCodeCommentWorkflowIsAbsent(t *testing.T) {
	if _, err := os.Stat("../.github/workflows/opencode.yml"); !os.IsNotExist(err) {
		t.Fatalf("retired OpenCode comment workflow must be absent: %v", err)
	}
	for _, file := range automationFiles(t) {
		if strings.Contains(readRepositoryFile(t, file), "anomalyco/opencode/github@") {
			t.Errorf("%s reintroduces the retired OpenCode GitHub action", automationName(file))
		}
	}
}
