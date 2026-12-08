package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// The unset Base is the default GitHub reports for the repository, not the
// local origin/HEAD ref, which newRunDeps leaves pointing at main and which
// goes stale whenever the default changes.
func TestRun_UnsetBaseBranchIsTheDefaultGitHubReports(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", ReviewCommand: "/oc review"}}
	client := &fakeGitHubClient{defaultBranch: "trunk"}
	deps.GitHubClient = client

	cmd := NewRunCmd(deps)
	cmd.SetArgs([]string{"42"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute run command: %v", err)
	}

	if spy.req.BaseBranch != "trunk" {
		t.Fatalf("request Base branch = %q, want the GitHub default trunk", spy.req.BaseBranch)
	}
	if client.defaultBranchCalls != 1 {
		t.Fatalf("default lookups = %d, want exactly one per command", client.defaultBranchCalls)
	}
}

func TestRun_UnsetBaseBranchFailsClosedWhenGitHubCannotReportTheDefault(t *testing.T) {
	for name, client := range map[string]github.Client{
		"lookup fails":       &fakeGitHubClient{defaultBranchErr: errors.New("gh unavailable")},
		"capability missing": &noDefaultBranchClient{&fakeGitHubClient{}},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &spyBatchRunner{result: &batch.Result{}}
			deps := newRunDeps(t, spy)
			deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", ReviewCommand: "/oc review"}}
			deps.GitHubClient = client

			cmd := NewRunCmd(deps)
			cmd.SetArgs([]string{"42"})
			err := cmd.Execute()

			if err == nil || !strings.Contains(err.Error(), "repository default branch is unknown") ||
				!strings.Contains(err.Error(), "git.base_branch") || !strings.Contains(err.Error(), "--base-branch") {
				t.Fatalf("err = %v, want an unknown-default error naming git.base_branch and --base-branch", err)
			}
			if spy.called {
				t.Fatal("batch runner was called without a resolvable Base branch")
			}
		})
	}
}

// noDefaultBranchClient hides the optional default-branch capability.
type noDefaultBranchClient struct{ *fakeGitHubClient }

func (noDefaultBranchClient) FetchDefaultBranch() {}

func TestRun_ConfiguredBaseNeverAsksGitHubForTheDefault(t *testing.T) {
	for name, tc := range map[string]struct {
		cfgBase string
		args    []string
		want    string
	}{
		"configured":   {cfgBase: "release", args: []string{"42"}, want: "release"},
		"flag":         {args: []string{"--base-branch", "hotfix", "42"}, want: "hotfix"},
		"flag wins":    {cfgBase: "release", args: []string{"--base-branch", "hotfix", "42"}, want: "hotfix"},
		"config alone": {cfgBase: "trunk", args: []string{"42"}, want: "trunk"},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &spyBatchRunner{result: &batch.Result{}}
			deps := newRunDeps(t, spy)
			deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", ReviewCommand: "/oc review", Git: config.GitConfig{BaseBranch: tc.cfgBase}}}
			client := &fakeGitHubClient{defaultBranchErr: errors.New("must not be asked")}
			deps.GitHubClient = client

			cmd := NewRunCmd(deps)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute run command: %v", err)
			}

			if spy.req.BaseBranch != tc.want || client.defaultBranchCalls != 0 {
				t.Fatalf("Base = %q after %d default lookups, want %q after none", spy.req.BaseBranch, client.defaultBranchCalls, tc.want)
			}
		})
	}
}

// A restart that only resumes ready continuations already knows each row's
// Base from its Run, so it must not depend on repository metadata.
func TestRun_ReadyOnlyRestartNeedsNoRepositoryDefault(t *testing.T) {
	f := newCompactFixture(t, nil)
	_, readyRunID := addReadyContinuation(t, f)
	client := f.deps.GitHubClient.(*fakeGitHubClient)
	client.defaultBranchErr = errors.New("default unavailable")
	f.deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", WorktreeDir: f.deps.ConfigStore.(*fakeStore).config.WorktreeDir, ReviewCommand: "/oc review",
		AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}

	out, err := f.run(t)

	if err != nil || !f.spy.called {
		t.Fatalf("err = %v, batch ran = %t, want the ready continuation resumed\n%s", err, f.spy.called, out)
	}
	if !f.spy.req.ReadyContinuations[43] || f.spy.req.RunIDs[43] != readyRunID {
		t.Fatalf("#43 lost its ready routing:\n%s", out)
	}
	if got := f.spy.req.BaseBranches[43]; got != "main" {
		t.Fatalf("ready row Base = %q, want its saved main", got)
	}
	if client.defaultBranchCalls != 0 {
		t.Fatalf("default lookups = %d, want none", client.defaultBranchCalls)
	}
}

// A fresh row beside a ready continuation has no saved Base, so it still takes
// the repository default and still fails closed without one.
func TestRun_FreshRowBesideAReadyContinuationStillNeedsTheDefault(t *testing.T) {
	setup := func(t *testing.T) (compactFixture, *fakeGitHubClient) {
		f := newCompactFixture(t, nil)
		addReadyContinuation(t, f)
		client := f.deps.GitHubClient.(*fakeGitHubClient)
		client.issues[44] = &github.Issue{Number: 44, State: "open", Title: "Fresh"}
		f.deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", WorktreeDir: f.deps.ConfigStore.(*fakeStore).config.WorktreeDir, ReviewCommand: "/oc review",
			AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}
		return f, client
	}

	t.Run("resolved", func(t *testing.T) {
		f, client := setup(t)
		client.defaultBranch = "trunk"

		if out, err := f.run(t, "44"); err != nil {
			t.Fatalf("run 44: %v\n%s", err, out)
		}

		if f.spy.req.BaseBranch != "trunk" || f.spy.req.BaseBranches[43] != "main" {
			t.Fatalf("Base = %q, ready row Base = %q, want trunk and main", f.spy.req.BaseBranch, f.spy.req.BaseBranches[43])
		}
	})
	t.Run("unknown", func(t *testing.T) {
		f, client := setup(t)
		client.defaultBranchErr = errors.New("default unavailable")

		_, err := f.run(t, "44")

		if err == nil || !strings.Contains(err.Error(), "repository default branch is unknown") || f.spy.called {
			t.Fatalf("err = %v, batch ran = %t, want a fail-closed unknown default", err, f.spy.called)
		}
	})
}
