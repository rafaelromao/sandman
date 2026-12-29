package batch

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// The container keeps .sandman read-only and mounts the worktree directory
// writable over it, so it must know the configured worktree_dir.
func TestRunBatch_PassesConfiguredWorktreeDirToContainers(t *testing.T) {
	chdirTempRepo(t)

	fakeRuntimePath(t, "podman")
	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}},
		&noopRenderer{}, &fakeConfigStore{config: &config.Config{
			Agent: "test-agent", Sandbox: "podman",
			WorktreeDir: ".sandman/custom-worktrees", Git: config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
		}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})

	if !starter.startCalled {
		t.Fatal("expected the podman container to start")
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, ".sandman", "custom-worktrees"); starter.startOpts.WorktreeDir != want {
		t.Fatalf("WorktreeDir = %q, want %q", starter.startOpts.WorktreeDir, want)
	}
}
