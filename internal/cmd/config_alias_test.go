package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

func writeAliasConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireOneAliasWarning(t *testing.T, stderr string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "warning: ") || !strings.Contains(lines[0], "opencode-v2") || !strings.Contains(lines[0], "deprecated") {
		t.Fatalf("stderr = %q, want exactly one deprecation warning naming opencode-v2", stderr)
	}
}

func TestConfigGet_DeprecatedOpenCodeV2AliasLoadsAsOpenCodeWithOneWarning(t *testing.T) {
	path := writeAliasConfig(t, "agent: opencode-v2\nreview_agent: opencode-v2\n")
	for _, key := range []string{"agent", "review_agent"} {
		var out, errOut bytes.Buffer
		cmd := NewConfigGetCmd(&config.FileStore{Path: path})
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{key})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("get %s: %v", key, err)
		}

		if out.String() != "opencode\n" {
			t.Fatalf("%s = %q, want opencode", key, out.String())
		}
		requireOneAliasWarning(t, errOut.String())
	}
}

func TestConfigSet_RewritesTheDeprecatedAlias(t *testing.T) {
	path := writeAliasConfig(t, "agent: opencode-v2\nreview_agent: opencode-v2\nagents:\n  opencode-v2:\n    model: opencode/custom\n")
	var errOut bytes.Buffer
	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"parallel", "2"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("set: %v", err)
	}

	requireOneAliasWarning(t, errOut.String())
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "opencode-v2") || !strings.Contains(string(saved), "model: opencode/custom") {
		t.Fatalf("saved config = %q, %v; want the alias rewritten and settings kept", saved, err)
	}
}

func TestConfigSet_AliasCollisionKeepsTheFileUnchanged(t *testing.T) {
	original := "agents:\n  opencode:\n    model: opencode/one\n  opencode-v2:\n    model: opencode/two\n"
	path := writeAliasConfig(t, original)
	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"parallel", "2"})

	err := cmd.Execute()

	if err == nil || !strings.Contains(err.Error(), "agents.opencode-v2") {
		t.Fatalf("error = %v, want the collision named", err)
	}
	if after, readErr := os.ReadFile(path); readErr != nil || string(after) != original {
		t.Fatalf("config changed: %q, %v", after, readErr)
	}
}

func TestConfigSet_AgentAliasIsSavedAsOpenCode(t *testing.T) {
	path := writeAliasConfig(t, "agent: claude\nmodel: sonnet\n")
	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetArgs([]string{"agent", "opencode-v2"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("set: %v", err)
	}

	saved, _ := os.ReadFile(path)
	if !strings.Contains(string(saved), "agent: opencode\n") || strings.Contains(string(saved), "opencode-v2") {
		t.Fatalf("saved config = %q, want agent: opencode", saved)
	}
}
