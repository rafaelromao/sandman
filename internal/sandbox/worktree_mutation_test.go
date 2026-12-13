package sandbox

import (
	"fmt"
	"testing"
)

// Simultaneously remove the last linked worktree and register the next.
// Without serialization, Git can rmdir .git/worktrees just as add attempts
// to mkdir the new registration, leaving an AgentRun without a sandbox.
func TestWorktreeSandbox_ConcurrentAddAndRemove(t *testing.T) {
	repo := t.TempDir()
	initGitRepoWithRemote(t, repo)
	base := t.TempDir()

	current := NewWorktreeSandbox(repo, base, "parallel-0", "main")
	if err := current.Start(SandboxStart{}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 48; i++ {
		next := NewWorktreeSandbox(repo, base, fmt.Sprintf("parallel-%d", i), "main")
		start := make(chan struct{})
		removed := make(chan error, 1)
		go func(previous *WorktreeSandbox) {
			<-start
			removed <- previous.Stop()
		}(current)
		close(start)
		addErr := next.Start(SandboxStart{})
		if removeErr := <-removed; removeErr != nil {
			t.Fatalf("iteration %d: remove previous worktree: %v", i, removeErr)
		}
		if addErr != nil {
			t.Fatalf("iteration %d: add next worktree: %v", i, addErr)
		}
		current = next
	}
	if err := current.Stop(); err != nil {
		t.Fatal(err)
	}
}
