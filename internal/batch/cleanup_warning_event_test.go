package batch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// A worktree whose host paths cannot be restored after a container batch is
// reported as a run.warning event that names the branch and belongs to no Run.
func TestRunBatch_RecordsAWarningWhenWorktreePathsCannotBeRestored(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	// A directory in place of the .git pointer file makes the restore fail.
	if err := os.MkdirAll(filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug", ".git"), 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	log := &spyEventLog{}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}},
		&noopRenderer{}, &fakeConfigStore{config: &config.Config{
			Agent: "test-agent", Sandbox: "podman", WorktreeDir: ".sandman/worktrees",
			Git:            config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
		}}, log,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(dir, "wt")}}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "failure", Branch: "42-fix-bug"}}}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{
			starter: &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}},
		}),
	)

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Sandbox: "podman"})

	warnings := 0
	for _, event := range log.snapshot() {
		if event.Type != "run.warning" {
			continue
		}
		warnings++
		message, _ := event.Payload["message"].(string)
		if event.RunID != "" || event.Issue != 42 || event.Payload["branch"] != "42-fix-bug" || message == "" {
			t.Errorf("warning event = %+v, want issue 42, no RunID, the branch and the restore error", event)
		}
	}
	if warnings != 1 {
		t.Fatalf("run.warning events = %d (batch error: %v), want 1", warnings, err)
	}
}
