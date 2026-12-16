package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

func TestConfigSet_RefusesAnAgentOrModelTheImageDoesNotInstallAndKeepsTheFile(t *testing.T) {
	cases := []struct {
		name     string
		original string
		args     []string
		want     string
	}{
		{
			name:     "model on an opencode config",
			original: "agent: opencode\nmodel: openai/gpt-6-luna\n",
			args:     []string{"model", "claude-agent/sonnet"},
			want:     `model "claude-agent/sonnet" on agent "opencode" needs the claude agent`,
		},
		{
			name:     "agent away from claude while the model is claude-agent",
			original: "agent: claude\nmodel: claude-agent/sonnet\n",
			args:     []string{"agent", "opencode"},
			want:     `model "claude-agent/sonnet" on agent "opencode" needs the claude agent`,
		},
		{
			name:     "review_model on an opencode reviewer",
			original: "agent: opencode\nmodel: openai/gpt-6-luna\nreview_agent: opencode\nreview_model: openai/gpt-6.1-sol\n",
			args:     []string{"review_model", "claude-agent/opus"},
			want:     `review_model "claude-agent/opus" on agent "opencode" needs the claude agent`,
		},
		{
			name:     "review_agent away from claude while the review model is claude-agent",
			original: "agent: opencode\nmodel: openai/gpt-6-luna\nreview_agent: claude\nreview_model: claude-agent/opus\n",
			args:     []string{"review_agent", "opencode"},
			want:     `review_model "claude-agent/opus" on agent "opencode" needs the claude agent`,
		},
		{
			name:     "agent that is not installed",
			original: "agent: opencode\nmodel: openai/gpt-6-luna\n",
			args:     []string{"agent", "claude"},
			want:     `agent "claude" is not installed in the sandbox image`,
		},
		{
			name:     "review_agent that is not installed",
			original: "agent: opencode\nmodel: openai/gpt-6-luna\n",
			args:     []string{"review_agent", "claude"},
			want:     `review_agent "claude" is not installed in the sandbox image`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.original), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			writeDockerfileWithAgents(t, filepath.Dir(path), "opencode")
			cmd := NewConfigSetCmd(&config.FileStore{Path: path})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "re-run `sandman init --install-agents") {
				t.Fatalf("config set %v: error %v, want it to mention %q", tc.args, err, tc.want)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read config: %v", readErr)
			}
			if string(data) != tc.original {
				t.Fatalf("config.yaml changed to %q, want it unchanged", data)
			}
		})
	}
}

// The review model is checked as stored: clearing it hands the review agent
// its preset default, never the global model of another agent.
func TestConfigSet_ClearingReviewModelIsNotRefusedForTheGlobalModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := "agent: claude\nmodel: claude-agent/sonnet\nreview_agent: opencode\nreview_model: opencode/big-pickle\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"review_model", ""})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("config set review_model \"\": %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if got := cfg.EffectiveReviewModel(); got != config.DefaultModelForAgent("opencode") {
		t.Fatalf("review model = %q, want the opencode preset default", got)
	}
}

func TestConfigSet_InstalledAgentsAreAcceptedAndOtherKeysAreNeverBlocked(t *testing.T) {
	set := func(t *testing.T, original, image string, args ...string) (string, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		if image != "" {
			writeDockerfileWithAgents(t, filepath.Dir(path), image)
		}
		cmd := NewConfigSetCmd(&config.FileStore{Path: path})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		err := cmd.Execute()
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return string(data), err
	}

	if got, err := set(t, "agent: opencode\nmodel: openai/gpt-6\n", "opencode, claude", "model", "claude-agent/sonnet"); err != nil || !strings.Contains(got, "model: claude-agent/sonnet") {
		t.Fatalf("claude installed: err %v, config:\n%s", err, got)
	}
	if got, err := set(t, "agent: opencode\nmodel: openai/gpt-6\n", "opencode, claude", "agent", "claude"); err != nil || !strings.Contains(got, "agent: claude") {
		t.Fatalf("an installed agent: err %v, config:\n%s", err, got)
	}
	// Worktree mode relies on the host's tools, so nothing is checked.
	if got, err := set(t, "agent: opencode\nsandbox: worktree\nmodel: openai/gpt-6\n", "opencode", "model", "claude-agent/sonnet"); err != nil || !strings.Contains(got, "model: claude-agent/sonnet") {
		t.Fatalf("worktree mode: err %v, config:\n%s", err, got)
	}
	// An opaque custom Dockerfile, or none, cannot be checked.
	if _, err := set(t, "agent: opencode\nmodel: openai/gpt-6\n", "", "agent", "claude"); err != nil {
		t.Fatalf("no image to check against: %v", err)
	}
	// The fix itself, and unrelated keys, are never blocked by the setting
	// they repair: a config that already names a missing agent still saves.
	broken := "agent: claude\nmodel: sonnet\n"
	if got, err := set(t, broken, "opencode", "sandbox", "worktree"); err != nil || !strings.Contains(got, "sandbox: worktree") {
		t.Fatalf("config set sandbox worktree must stay possible: err %v, config:\n%s", err, got)
	}
	if _, err := set(t, broken, "opencode", "retries", "5"); err != nil {
		t.Fatalf("an unrelated key must not be checked against the image: %v", err)
	}
}

// locatedStore is a store that is not a FileStore but tells where its config
// lives, as the capability the check reads the image through.
type locatedStore struct {
	*config.FileStore
}

func (s locatedStore) ConfigPath() string { return s.Path }

func TestConfigSet_ChecksTheImageOfAnyStoreThatSaysWhereItsConfigLives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\nmodel: openai/gpt-6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDockerfileWithAgents(t, filepath.Dir(path), "opencode")
	cmd := NewConfigSetCmd(locatedStore{&config.FileStore{Path: path}})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"model", "claude-agent/sonnet"})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "needs the claude agent") {
		t.Fatalf("config set error = %v, want the missing-owner refusal", err)
	}
}

// A pairing the operator is not changing never blocks the fix of the one they
// are: with both agents missing from the image, setting either is judged alone.
func TestConfigSet_JudgesOnlyThePairingTheKeyChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("agent: claude\nreview_agent: claude\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDockerfileWithAgents(t, filepath.Dir(path), "opencode")
	run := func(args ...string) error {
		cmd := NewConfigSetCmd(&config.FileStore{Path: path})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		return cmd.Execute()
	}

	if err := run("agent", "opencode"); err != nil {
		t.Fatalf("config set agent opencode was blocked by the review pairing: %v", err)
	}
	err := run("review_model", "opencode/big-pickle")
	if err == nil || !strings.Contains(err.Error(), `review_agent "claude" is not installed`) {
		t.Fatalf("config set review_model error = %v, want the still-missing review agent named", err)
	}
	if err := run("review_agent", "opencode"); err != nil {
		t.Fatalf("config set review_agent opencode: %v", err)
	}
}
