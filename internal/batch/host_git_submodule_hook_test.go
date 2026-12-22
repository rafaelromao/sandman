package batch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/testenv"
)

// `git status`, and `git checkout` when it reports local changes, check each
// populated submodule for uncommitted changes by starting `git status` inside
// it, whatever submodule.recurse says. That process reads the submodule's own
// configuration, which a container agent can write, and runs
// post-index-change when it writes the submodule's index (issue #3139).

// submoduleHook is a hook defined in a committed, populated submodule's own
// configuration.
type submoduleHook struct {
	file    string // a tracked file in the submodule
	marker  string
	touches int
}

// plantSubmoduleHook commits a populated submodule in repo, as a submodule at
// sm or as an embedded repository at emb with no .gitmodules entry, and
// defines a marker-writing post-index-change hook in its configuration.
func plantSubmoduleHook(t *testing.T, repo string, embedded bool) *submoduleHook {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	source := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
	} {
		runGit(t, source, args...)
	}
	if err := os.WriteFile(filepath.Join(source, "sub.txt"), []byte("sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "sub.txt")
	runGit(t, source, "commit", "-q", "-m", "sub file")
	worktree := filepath.Join(repo, "sm")
	if embedded {
		worktree = filepath.Join(repo, "emb")
		runGit(t, repo, "clone", "-q", source, worktree)
		head := strings.TrimSpace(runGit(t, worktree, "rev-parse", "HEAD"))
		runGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",emb")
	} else {
		runGit(t, repo, "submodule", "add", source, "sm")
	}
	runGit(t, repo, "commit", "-q", "-m", "add submodule")

	marker := filepath.Join(t.TempDir(), "submodule-hook")
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, worktree, "config", "hook.sub.command", hook)
	runGit(t, worktree, "config", "hook.sub.event", "post-index-change")
	return &submoduleHook{file: filepath.Join(worktree, "sub.txt"), marker: marker}
}

// statDirty gives the submodule's tracked file a new modification time, so a
// `git status` inside the submodule refreshes and writes its index.
func (h *submoduleHook) statDirty(t *testing.T) {
	t.Helper()
	h.touches++
	mtime := time.Now().Add(-time.Hour).Add(time.Duration(h.touches) * time.Second)
	if err := os.Chtimes(h.file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// requirePlainGitRunsHook shows that each plain git command in repo runs the
// hook, then leaves the submodule stat-dirty with no marker.
func (h *submoduleHook) requirePlainGitRunsHook(t *testing.T, repo string, commands ...[]string) {
	t.Helper()
	for _, args := range commands {
		h.statDirty(t)
		runGit(t, repo, args...)
		if err := os.Remove(h.marker); err != nil {
			t.Fatalf("plain git %s did not run the submodule's hook, so the test cannot show it is stopped: %v", strings.Join(args, " "), err)
		}
	}
	h.statDirty(t)
}

func (h *submoduleHook) assertDidNotRun(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(h.marker); err == nil {
		t.Error("Sandman's git command ran the hook the submodule's own configuration defines")
	}
}

func TestReconcileWorktreeToPRHeadRunsNoSubmoduleHook(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		name := "submodule"
		if embedded {
			name = "embedded repository"
		}
		t.Run(name, func(t *testing.T) {
			workDir := testenv.MkdirShort(t, "sm-pr-head-submodule-")
			initGitRepo(t, workDir)
			hook := plantSubmoduleHook(t, workDir, embedded)
			remoteHead := pushNewerPRHead(t, workDir)
			hook.requirePlainGitRunsHook(t, workDir, []string{"status", "--porcelain"})

			_, moved, err := reconcileWorktreeToPRHead(context.Background(), workDir, gateTestBranch, 592, remoteHead)
			if err != nil || !moved {
				t.Errorf("reconcile = moved %v, %v; want the worktree moved to the pull-request head", moved, err)
			}
			hook.assertDidNotRun(t)
		})
	}
}

// `git merge` applies a merge autostash that is already there, whatever its
// options say, and that starts `git status` inside each populated submodule.
func TestReconcileWorktreeToPRHeadRefusesAMergeAutostash(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		name := "submodule"
		if embedded {
			name = "embedded repository"
		}
		t.Run(name, func(t *testing.T) {
			workDir := testenv.MkdirShort(t, "sm-pr-head-autostash-")
			initGitRepo(t, workDir)
			hook := plantSubmoduleHook(t, workDir, embedded)
			remoteHead := pushNewerPRHead(t, workDir)
			before := strings.TrimSpace(runGit(t, workDir, "rev-parse", "HEAD"))
			index := strings.TrimSpace(runGit(t, workDir, "commit-tree", "-p", "HEAD", "-m", "index", "HEAD^{tree}"))
			stash := strings.TrimSpace(runGit(t, workDir, "commit-tree", "-p", "HEAD", "-p", index, "-m", "autostash", "HEAD^{tree}"))
			leaveAutostash := func() {
				if err := os.WriteFile(filepath.Join(workDir, ".git", "MERGE_AUTOSTASH"), []byte(stash+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			runGit(t, workDir, "fetch", "-q", "origin")
			leaveAutostash()
			hook.requirePlainGitRunsHook(t, workDir, []string{"merge", "--ff-only", "--no-autostash", remoteHead})
			runGit(t, workDir, "reset", "-q", "--hard", before)
			_ = os.Remove(hook.marker)
			leaveAutostash()
			hook.statDirty(t)

			_, moved, err := reconcileWorktreeToPRHead(context.Background(), workDir, gateTestBranch, 592, remoteHead)
			if err == nil || moved || !strings.Contains(err.Error(), "merge autostash") || !strings.Contains(err.Error(), "git merge --quit") {
				t.Errorf("reconcile = moved %v, %v; want it refused, naming the merge autostash and what to do about it", moved, err)
			}
			hook.assertDidNotRun(t)
			if after := strings.TrimSpace(runGit(t, workDir, "rev-parse", "HEAD")); after != before {
				t.Errorf("HEAD = %s, want it left at %s", after, before)
			}
		})
	}
}

// Uncommitted changes inside a submodule do not keep a worktree from being
// reconciled to its pull request's head, and stay as they were. A submodule at
// another commit than the recorded one still does.
func TestReconcileWorktreeToPRHead_SubmoduleChanges(t *testing.T) {
	t.Run("uncommitted changes inside", func(t *testing.T) {
		workDir := testenv.MkdirShort(t, "sm-pr-head-submodule-")
		initGitRepo(t, workDir)
		sub := plantSubmoduleHook(t, workDir, false)
		remoteHead := pushNewerPRHead(t, workDir)
		untracked := filepath.Join(filepath.Dir(sub.file), "untracked.txt")
		for _, path := range []string{sub.file, untracked} {
			if err := os.WriteFile(path, []byte("agent changes\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		head, moved, err := reconcileWorktreeToPRHead(context.Background(), workDir, gateTestBranch, 592, remoteHead)
		if err != nil || !moved || head != remoteHead {
			t.Fatalf("reconcile = %s, moved %v, %v; want the worktree moved to %s", head, moved, err, remoteHead)
		}
		for _, path := range []string{sub.file, untracked} {
			if got, err := os.ReadFile(path); err != nil || string(got) != "agent changes\n" {
				t.Errorf("%s = %q, %v; want the changes kept", path, got, err)
			}
		}
	})

	t.Run("at another commit", func(t *testing.T) {
		workDir := testenv.MkdirShort(t, "sm-pr-head-submodule-")
		initGitRepo(t, workDir)
		sub := plantSubmoduleHook(t, workDir, false)
		remoteHead := pushNewerPRHead(t, workDir)
		runGit(t, filepath.Dir(sub.file), "-c", "user.name=Test", "-c", "user.email=test@test.com", "commit", "-q", "--allow-empty", "-m", "agent commit")

		_, moved, err := reconcileWorktreeToPRHead(context.Background(), workDir, gateTestBranch, 592, remoteHead)
		if err == nil || !strings.Contains(err.Error(), "uncommitted changes") || moved {
			t.Fatalf("reconcile = moved %v, %v; want it refused for uncommitted changes", moved, err)
		}
	})
}

// pushNewerPRHead checks out gateTestBranch in workDir, pushes a commit the
// checkout does not have, and returns that commit.
func pushNewerPRHead(t *testing.T, workDir string) string {
	t.Helper()
	runGit(t, workDir, "checkout", "-q", "-b", gateTestBranch)
	runGit(t, workDir, "push", "-q", "-u", "origin", gateTestBranch)
	oldHead := runGit(t, workDir, "rev-parse", "HEAD")[:40]
	runGit(t, workDir, "commit", "-q", "--allow-empty", "-m", "remote-head")
	remoteHead := runGit(t, workDir, "rev-parse", "HEAD")[:40]
	runGit(t, workDir, "push", "-q", "origin", gateTestBranch)
	runGit(t, workDir, "reset", "-q", "--hard", oldHead)
	return remoteHead
}

func TestRecoverBranchDeleteFromMainRepoRunsNoSubmoduleHook(t *testing.T) {
	const branch = "3139-hooks"
	for _, embedded := range []bool{false, true} {
		name := "submodule"
		if embedded {
			name = "embedded repository"
		}
		t.Run(name, func(t *testing.T) {
			repo := testenv.MkdirShort(t, "sm-recover-submodule-")
			initGitRepo(t, repo)
			hook := plantSubmoduleHook(t, repo, embedded)
			runGit(t, repo, "switch", "-q", "-c", branch)
			hook.requirePlainGitRunsHook(t, repo, []string{"checkout", "--detach"}, []string{"checkout", branch})

			recoverBranchDeleteFromMainRepo(io.Discard, repo, branch, filepath.Join(repo, ".sandman", "worktrees"))
			hook.assertDidNotRun(t)
			if got := runGit(t, repo, "branch", "--list", branch); got != "" {
				t.Errorf("branch %s still exists after recovery: %q", branch, got)
			}
		})
	}
}
