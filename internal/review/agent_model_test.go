package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
)

// writeReviewImage writes a repository whose Dockerfile installs agents (for
// example "opencode, claude") and returns its root.
func writeReviewImage(t *testing.T, agents string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	dockerfile := "# sandman build-tools: generic\n# sandman installed-agents: " + agents + "\nFROM debian:bookworm-slim\n"
	if err := os.WriteFile(filepath.Join(root, ".sandman", "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// The review daemon refuses a claude-agent model whose owner the image does not
// install at startup, naming the flags, before it scans or launches anything.
func TestDaemon_RunFailsFastOnClaudeAgentModelWhenClaudeIsNotInstalled(t *testing.T) {
	cases := []struct {
		name   string
		config *config.Config
		agent  string
		model  string
		want   string
	}{
		{
			name:   "--model on a configured opencode reviewer",
			config: &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "openai/gpt-6.1-sol"},
			model:  "claude-agent/opus",
			want:   `--model "claude-agent/opus" on agent "opencode" needs the claude agent`,
		},
		{
			name:   "--agent and --model away from a configured claude reviewer",
			config: &config.Config{DefaultReviewAgent: "claude", DefaultReviewModel: "claude-agent/opus"},
			agent:  "opencode",
			model:  "claude-agent/opus",
			want:   `--model "claude-agent/opus" on agent "opencode" needs the claude agent`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &capturedRequest{}
			d, _, _ := newDaemonForTest(t, &fakeGH{}, runner, tc.config)
			d.Agent, d.Model = tc.agent, tc.model
			d.Layout = paths.NewLayout(tc.config, writeReviewImage(t, "opencode"))
			d.Trigger = make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- d.Run(ctx) }()

			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Run error = %v, want it to mention %q", err, tc.want)
				}
				if !strings.Contains(err.Error(), "re-run `sandman init --install-agents opencode,claude`") {
					t.Errorf("Run error %q does not give the fix", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Run did not fail fast for a refused review pairing")
			}
			if runner.calls != 0 {
				t.Fatalf("review batches launched: %d, want none", runner.calls)
			}
		})
	}
}

func TestValidateInstalledAgents_ChecksTheReviewAgentAgainstTheImage(t *testing.T) {
	root := writeReviewImage(t, "opencode")
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "openai/gpt-6.1-sol"}

	if err := ValidateInstalledAgents(cfg, root, "podman", "", ""); err != nil {
		t.Fatalf("the configured review agent is installed: %v", err)
	}
	err := ValidateInstalledAgents(cfg, root, "podman", "claude", "sonnet")
	if err == nil || !strings.Contains(err.Error(), `--agent "claude" is not installed`) || !strings.Contains(err.Error(), "re-run `sandman init --install-agents opencode,claude`") {
		t.Fatalf("error = %v, want the missing --agent named with the fix", err)
	}
	err = ValidateInstalledAgents(cfg, root, "", "", "claude-agent/opus")
	if err == nil || !strings.Contains(err.Error(), `--model "claude-agent/opus" on agent "opencode" needs the claude agent`) {
		t.Fatalf("error = %v, want the missing owner named", err)
	}
	for _, mode := range []string{"worktree"} {
		if err := ValidateInstalledAgents(cfg, root, mode, "claude", "claude-agent/opus"); err != nil {
			t.Fatalf("%s mode skips the check: %v", mode, err)
		}
	}
	if err := ValidateInstalledAgents(cfg, writeReviewImage(t, "opencode, claude"), "podman", "", "claude-agent/opus"); err != nil {
		t.Fatalf("claude is installed: %v", err)
	}
}

// Every batch checks the image again, so a batch whose agent the image does not
// install fails before the runner (and so any worktree or container) is reached.
func TestDaemon_EveryBatchChecksTheInstalledAgentsBeforeLaunching(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs:      []github.PR{{Number: 1, State: "open"}},
		comments: map[int][]github.PRComment{1: {{ID: "101", Body: "/sandman review", CreatedAt: now.Add(time.Hour)}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "claude-agent/opus"}
	runner := &capturedRequest{}
	d, buf, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.Layout = paths.NewLayout(cfg, writeReviewImage(t, "opencode"))

	tickAndWait(t, d, context.Background())

	if runner.calls != 0 {
		t.Fatalf("a batch for an agent missing from the image reached the runner %d times", runner.calls)
	}
	if got := buf.String(); !strings.Contains(got, "sandman init --install-agents opencode,claude") {
		t.Fatalf("daemon log does not name the fix:\n%s", got)
	}
}
