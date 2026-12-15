package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
)

func TestRun_RefusesAnOwnedProviderModelWhoseOwnerIsNotInstalledBeforeAnyWork(t *testing.T) {
	cases := []struct {
		name   string
		config *config.Config
		args   []string
		wants  []string
	}{
		{
			name:   "--model on an OpenCode default agent",
			config: &config.Config{Agent: "opencode", ReviewCommand: "/oc review"},
			args:   []string{"--model", "claude-agent/sonnet", "42"},
			wants: []string{
				`--model "claude-agent/sonnet" on agent "opencode" needs the claude agent`,
				"re-run `sandman init --install-agents opencode,claude`",
			},
		},
		{
			// The check runs before --continue reads or normalizes any worktree.
			name:   "--continue with --model on an OpenCode default agent",
			config: &config.Config{Agent: "opencode", ReviewCommand: "/oc review"},
			args:   []string{"--continue", "--model", "claude-agent/sonnet", "42"},
			wants:  []string{`--model "claude-agent/sonnet" on agent "opencode" needs the claude agent`},
		},
		{
			name:   "--agent and --model away from a claude default",
			config: &config.Config{DefaultAgent: "claude", DefaultModel: "claude-agent/sonnet", ReviewCommand: "/oc review"},
			args:   []string{"--agent", "opencode", "--model", "claude-agent/sonnet", "42"},
			wants:  []string{`--model "claude-agent/sonnet" on agent "opencode" needs the claude agent`},
		},
		{
			name:   "the deprecated alias names the agent it loads as",
			config: &config.Config{DefaultAgent: "claude", DefaultModel: "claude-agent/sonnet", ReviewCommand: "/oc review"},
			args:   []string{"--agent", "opencode-v2", "--model", "claude-agent/sonnet", "42"},
			wants:  []string{`--model "claude-agent/sonnet" on agent "opencode" needs the claude agent`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := &spyBatchRunner{result: &batch.Result{}}
			deps := newRunDeps(t, spy)
			writeInstalledAgentsDockerfile(t, ".", "opencode")
			deps.ConfigStore = &fakeStore{config: tc.config}
			gh := &fakeGitHubClient{}
			deps.GitHubClient = gh
			cmd := NewRunCmd(deps)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("sandman run %v: expected the pairing to be refused", tc.args)
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err.Error(), want)
				}
			}
			if spy.called {
				t.Error("batch runner was called for a refused pairing")
			}
			if len(gh.fetchCount) != 0 || gh.searchIssuesQuery != "" {
				t.Errorf("GitHub was queried for a refused pairing: fetches %v, search %q", gh.fetchCount, gh.searchIssuesQuery)
			}
		})
	}
}

// --agent alone never inherits another preset's model: the run gets the
// agent's own preset default, so it is not refused.
func TestRun_AgentFlagAloneDoesNotInheritAClaudeAgentModel(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	deps.ConfigStore = &fakeStore{config: &config.Config{DefaultAgent: "claude", DefaultModel: "claude-agent/sonnet", ReviewCommand: "/oc review"}}
	cmd := NewRunCmd(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--agent", "opencode", "42"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("sandman run --agent opencode: %v", err)
	}
	if want := config.DefaultModelForAgent("opencode"); spy.req.Model != want {
		t.Fatalf("model = %q, want the opencode preset default %q", spy.req.Model, want)
	}
}

func TestRun_RefusesAnAgentMissingFromTheImageBeforeAnyWork(t *testing.T) {
	for name, args := range map[string][]string{
		"--agent":                   {"--agent", "claude", "42"},
		"--agent on --continue":     {"--continue", "--agent", "claude", "42"},
		"--agent with a --model":    {"--agent", "claude", "--model", "sonnet", "42"},
		"the deprecated alias name": {"--agent", "opencode-v2", "--model", "claude-agent/sonnet", "42"},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &spyBatchRunner{result: &batch.Result{}}
			deps := newRunDeps(t, spy)
			writeInstalledAgentsDockerfile(t, ".", "opencode")
			gh := &fakeGitHubClient{}
			deps.GitHubClient = gh
			cmd := NewRunCmd(deps)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(args)

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("sandman run %v: expected a refusal", args)
			}
			if !strings.Contains(err.Error(), "sandman init --install-agents opencode,claude") {
				t.Errorf("error %q does not name the fix", err)
			}
			if spy.called || len(gh.fetchCount) != 0 || gh.searchIssuesQuery != "" {
				t.Errorf("work started for a refused selection: runner %t, fetches %v, search %q", spy.called, gh.fetchCount, gh.searchIssuesQuery)
			}
		})
	}
}

func TestRun_AcceptsWhatTheImageInstalls(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	writeInstalledAgentsDockerfile(t, ".", "opencode, claude")
	cmd := NewRunCmd(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--model", "claude-agent/claude-haiku-4-5-20251001", "42"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("an OpenCode run of a claude-agent model with claude installed: %v", err)
	}
	if got := spy.req.Model; got != "claude-agent/claude-haiku-4-5-20251001" {
		t.Fatalf("model = %q, want the claude-agent model forwarded", got)
	}
}

func TestRun_WorktreeModeSkipsTheInstalledAgentsCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		config *config.Config
		args   []string
	}{
		"--sandbox worktree": {&config.Config{Agent: "opencode", ReviewCommand: "/oc review"}, []string{"--sandbox", "worktree", "--agent", "claude", "--model", "sonnet", "42"}},
		"sandbox: worktree":  {&config.Config{Agent: "opencode", Sandbox: "worktree", ReviewCommand: "/oc review"}, []string{"--model", "claude-agent/sonnet", "42"}},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &spyBatchRunner{result: &batch.Result{}}
			deps := newRunDeps(t, spy)
			writeInstalledAgentsDockerfile(t, ".", "opencode")
			deps.ConfigStore = &fakeStore{config: tc.config}
			cmd := NewRunCmd(deps)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("worktree mode relies on the host's tools and credentials: %v", err)
			}
			if !spy.called {
				t.Fatal("the run did not start")
			}
		})
	}
}
