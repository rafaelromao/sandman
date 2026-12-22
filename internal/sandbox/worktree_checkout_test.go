package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sandman adds a run worktree without a checkout and checks the branch out
// with a second command, so the hooks its configuration defines can be
// disabled first. These tests pin what `git worktree add` guarantees alone.

func newRepoWithTrackedFile(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	initGitRepoWithRemote(t, repo)
	commitGitFile(t, repo, "tracked.txt", "content\n", "add tracked file")
	runGit(t, repo, "push", "origin", "main")
	return repo
}

func requireCleanCheckout(t *testing.T, workDir string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(workDir, "tracked.txt"))
	if err != nil || string(content) != "content\n" {
		t.Fatalf("tracked.txt = %q, %v; want the committed content", content, err)
	}
	if status := runGit(t, workDir, "status", "--porcelain"); status != "" {
		t.Fatalf("status = %q, want a clean checkout", status)
	}
}

func TestWorktreeSandboxStartRemovesTheWorktreeWhenItsCheckoutFails(t *testing.T) {
	for _, existingBranch := range []bool{false, true} {
		name := "new branch"
		if existingBranch {
			name = "existing branch"
		}
		t.Run(name, func(t *testing.T) {
			repo := newRepoWithTrackedFile(t)
			if existingBranch {
				runGit(t, repo, "branch", "42-fix-bug")
			}
			writeGitFile(t, filepath.Join(repo, ".git", "info"), "attributes", "tracked.txt filter=broken\n")
			runGit(t, repo, "config", "filter.broken.smudge", "false")
			runGit(t, repo, "config", "filter.broken.required", "true")

			s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-fix-bug", "main")
			err := s.Start(SandboxStart{Override: existingBranch})
			if err == nil || !strings.Contains(err.Error(), "smudge filter broken failed") {
				t.Fatalf("Start = %v, want Git's checkout failure", err)
			}
			if _, err := os.Stat(s.WorkDir()); !os.IsNotExist(err) {
				t.Errorf("worktree directory remains: %v", err)
			}
			if list := runGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "42-fix-bug") {
				t.Errorf("worktree registration remains:\n%s", list)
			}

			runGit(t, repo, "config", "--unset", "filter.broken.required")
			runGit(t, repo, "config", "--unset", "filter.broken.smudge")
			if err := s.Start(SandboxStart{Override: true}); err != nil {
				t.Fatalf("Start after the failure: %v", err)
			}
			requireCleanCheckout(t, s.WorkDir())
		})
	}
}

// A run killed between the two commands leaves the worktree registered on its
// branch without an index or files. The next run finishes its checkout.
func TestWorktreeSandboxStartFinishesAnInterruptedCheckout(t *testing.T) {
	repo := newRepoWithTrackedFile(t)
	base := filepath.Join(repo, ".sandman", "worktrees")
	runGit(t, repo, "worktree", "add", "--no-checkout", "-b", "42-fix-bug", filepath.Join(base, "42-fix-bug"), "main")

	s := NewWorktreeSandbox(repo, base, "42-fix-bug", "main")
	if err := s.Start(SandboxStart{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	requireCleanCheckout(t, s.WorkDir())
}

// A worktree with an index was checked out, so its missing files are the
// agent's work, not an interrupted checkout.
func TestWorktreeSandboxStartKeepsDeletedFilesOfAReusedWorktree(t *testing.T) {
	repo := newRepoWithTrackedFile(t)
	base := filepath.Join(repo, ".sandman", "worktrees")
	workDir := filepath.Join(base, "42-fix-bug")
	runGit(t, repo, "worktree", "add", "-b", "42-fix-bug", workDir, "main")
	if err := os.Remove(filepath.Join(workDir, "tracked.txt")); err != nil {
		t.Fatal(err)
	}

	s := NewWorktreeSandbox(repo, base, "42-fix-bug", "main")
	if err := s.Start(SandboxStart{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if status := runGit(t, workDir, "status", "--porcelain"); status != " D tracked.txt\n" {
		t.Fatalf("status = %q, want the deletion kept", status)
	}
}

// In a partial clone the checkout still fetches the file contents it lacks.
func TestWorktreeSandboxStartFetchesMissingContentsInAPartialClone(t *testing.T) {
	seed := newRepoWithTrackedFile(t)
	remote := strings.TrimSpace(runGit(t, seed, "remote", "get-url", "origin"))
	runGit(t, remote, "config", "uploadpack.allowFilter", "true")
	runGit(t, remote, "config", "uploadpack.allowAnySHA1InWant", "true")
	repo := filepath.Join(t.TempDir(), "partial")
	runGit(t, seed, "clone", "-q", "--filter=blob:none", "--no-checkout", "-b", "main", "file://"+remote, repo)
	if missing := runGit(t, repo, "rev-list", "--objects", "--missing=print", "HEAD"); !strings.Contains(missing, "\n?") {
		t.Fatalf("the clone lacks no object, so the test cannot show the fetch:\n%s", missing)
	}

	s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	requireCleanCheckout(t, s.WorkDir())
}
