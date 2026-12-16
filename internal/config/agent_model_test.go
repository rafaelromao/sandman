package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadConfigText(t *testing.T, content string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(path)
}

func requireErrorMentions(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error mentioning %q, got nil", wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err.Error(), want)
		}
	}
}

// The claude-agent models of OpenCode load: whether the sandbox image can run
// them depends on the repository's installed agents, which the entry points
// (run, review, config set, the review daemon and the container preflight)
// check against the Dockerfile, not the configuration file.
func TestLoad_AcceptsClaudeAgentModelsOnEveryAgent(t *testing.T) {
	cases := map[string]string{
		"opencode on the default model":         "agent: opencode\nmodel: claude-agent/sonnet\n",
		"the opencode-v2 alias":                 "agent: opencode-v2\nmodel: claude-agent/sonnet\n",
		"opencode on the review model":          "agent: claude\nmodel: sonnet\nreview_agent: opencode\nreview_model: claude-agent/opus\n",
		"an agent's own model under its name":   "agent: claude\nmodel: sonnet\nagents:\n  opencode:\n    model: claude-agent/sonnet\n",
		"claude with its own provider's models": "agent: claude\nmodel: claude-agent/sonnet\nreview_agent: claude\nreview_model: claude-agent/opus\n",
		"opencode with another provider":        "agent: opencode\nmodel: openai/gpt-6-luna\nreview_agent: opencode\nreview_model: openai/gpt-6.1-sol\n",
		"a model naming no provider":            "agent: opencode\nmodel: gpt-4.1\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadConfigText(t, content); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}
