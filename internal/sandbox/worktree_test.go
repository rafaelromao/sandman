package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/shellenv"
)

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.email", "test@test.com"},
		{"git", "config", "user.name", "Test"},
		{"git", "checkout", "-b", "main"},
		{"git", "commit", "--allow-empty", "-m", "init"},
	}
	for _, cmd := range cmds {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

func initGitRepoWithRemote(t *testing.T, dir string) string {
	t.Helper()
	initGitRepo(t, dir)
	remoteDir := t.TempDir()
	runGit(t, remoteDir, "init", "--bare")
	runGit(t, dir, "remote", "add", "origin", remoteDir)
	runGit(t, dir, "push", "-u", "origin", "main")
	return remoteDir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeGitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func commitGitFile(t *testing.T, dir, name, content, message string) {
	t.Helper()
	writeGitFile(t, dir, name, content)
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-m", message)
}

func removeBranch(t *testing.T, dir, branch string) {
	t.Helper()
	list := exec.Command("git", "branch", "--list", branch)
	list.Dir = dir
	out, err := list.CombinedOutput()
	if err != nil {
		t.Fatalf("git branch --list %s: %v: %s", branch, err, out)
	}
	if strings.TrimSpace(string(out)) == "" {
		return
	}
	deleteCmd := exec.Command("git", "branch", "-D", branch)
	deleteCmd.Dir = dir
	out, err = deleteCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git branch -D %s: %v: %s", branch, err, out)
	}
}

func TestWorktreeSandbox_CreatesBranchFromSourceBranchWithTrackedFilesOnly(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "initial\n", "first tracked file")
	commitGitFile(t, seedDir, "another.txt", "data\n", "second tracked file")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	writeGitFile(t, localDir, "untracked.txt", "should not appear\n")

	if err := SyncBaseBranch(localDir, "main"); err != nil {
		t.Fatalf("sync error: %v", err)
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-test", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start error: %v", err)
	}

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir(), "another.txt")); err != nil {
		t.Errorf("expected another.txt in worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir(), "untracked.txt")); !os.IsNotExist(err) {
		t.Errorf("expected untracked.txt to NOT be in worktree, got %v", err)
	}

	branchesOut := runGit(t, localDir, "branch", "--list", "99-test")
	if branchesOut == "" {
		t.Error("expected branch 99-test to exist")
	}
}

// TestWorktreeSandbox_CutsWorktreeFromCustomFeatureBranch pins the
// "feature branch as base" contract: when WorktreeSandbox is constructed
// with a non-main sourceBranch, the new worktree must be forked from
// that branch's tip, not from `main` or the default config base. This
// is the contract the `--base-branch` CLI flag relies on — the CLI
// passes the operator's chosen reference through to the sandbox as
// sourceBranch, and the sandbox must use it as the worktree add
// start-point without falling back to a hard-coded default.
func TestWorktreeSandbox_CutsWorktreeFromCustomFeatureBranch(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "shared.txt", "shared ancestry\n", "shared commit")
	runGit(t, seedDir, "push", "origin", "main")
	runGit(t, seedDir, "checkout", "-b", "feature-x")
	commitGitFile(t, seedDir, "feature.txt", "from feature\n", "feature commit")
	runGit(t, seedDir, "push", "origin", "feature-x")
	runGit(t, seedDir, "checkout", "main")
	commitGitFile(t, seedDir, "main-only.txt", "from main only\n", "main-only commit")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	runGit(t, localDir, "fetch", "origin", "feature-x")
	runGit(t, localDir, "checkout", "-b", "feature-x", "origin/feature-x")

	mainTip := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	featureTip := strings.TrimSpace(runGit(t, localDir, "rev-parse", "feature-x"))
	if mainTip == featureTip {
		t.Fatalf("test precondition: main and feature-x must differ, both = %q", mainTip)
	}

	if err := SyncBaseBranch(localDir, "feature-x"); err != nil {
		t.Fatalf("sync error: %v", err)
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "42-fix-bug", "feature-x")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, localDir, "42-fix-bug")
	})

	wtTip := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	if wtTip != featureTip {
		t.Errorf("worktree tip = %s, want feature-x tip %s (main tip was %s)", wtTip, featureTip, mainTip)
	}
	if wtTip == mainTip {
		t.Errorf("worktree tip %s equals main tip %s — the sandbox fell back to main instead of feature-x", wtTip, mainTip)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir(), "feature.txt")); err != nil {
		t.Errorf("expected feature.txt from feature-x base, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir(), "main-only.txt")); !os.IsNotExist(err) {
		t.Errorf("expected main-only.txt to be absent (worktree was cut from feature-x, not main), got err=%v", err)
	}
}

func TestWorktreeSandbox_StartCreatesWorktree(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	worktreePath := s.WorkDir()
	if worktreePath == "" {
		t.Fatal("expected workdir to be set")
	}

	if _, err := os.Stat(worktreePath); err != nil {
		t.Errorf("worktree directory does not exist: %v", err)
	}
}

func TestWorktreeSandboxDoesNotFallBackToLocalBaseWithoutOriginRef(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	s := NewWorktreeSandbox(dir, worktreeBase, "99-no-origin", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err == nil {
		if stopErr := s.Stop(); stopErr != nil {
			t.Errorf("stop incorrectly created worktree: %v", stopErr)
		}
		removeBranch(t, dir, "99-no-origin")
		t.Fatal("expected worktree creation to refuse the local base without origin/main")
	} else if !strings.Contains(err.Error(), "origin/main") {
		t.Fatalf("expected missing-origin error, got %v", err)
	}
}

func TestSyncBaseBranchFastForwardsBaseBranchBeforeAddingWorktree(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "base\n", "base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	runGit(t, localDir, "checkout", "-b", "feature")
	commitGitFile(t, localDir, "feature-only.txt", "feature\n", "feature")
	writeGitFile(t, localDir, "untracked.txt", "keep me out of the worktree\n")
	removeBranch(t, localDir, "42-fix-bug")
	worktrees := runGit(t, localDir, "worktree", "list", "--porcelain")
	if strings.Contains(worktrees, "branch refs/heads/main") {
		t.Fatalf("test precondition: main should not be checked out before sync:\n%s", worktrees)
	}

	commitGitFile(t, seedDir, "tracked.txt", "remote\n", "remote update")
	runGit(t, seedDir, "push", "origin", "main")

	if err := SyncBaseBranch(localDir, "main"); err != nil {
		t.Fatalf("unexpected sync error: %v", err)
	}

	localMain := runGit(t, localDir, "rev-parse", "main")
	remoteMain := runGit(t, remoteDir, "rev-parse", "main")
	if localMain != remoteMain {
		t.Fatalf("expected local main to sync to remote main, got %q and %q", localMain, remoteMain)
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, localDir, "42-fix-bug")
	})

	trackedPath := filepath.Join(s.WorkDir(), "tracked.txt")
	data, err := os.ReadFile(trackedPath)
	if err != nil {
		t.Fatalf("read synced tracked file: %v", err)
	}
	if string(data) != "remote\n" {
		t.Fatalf("expected worktree to be created from synced default branch, got %q", string(data))
	}

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected untracked file to stay out of the worktree, got %v", err)
	}
}

func TestSyncBaseBranchFastForwardsCleanCheckedOutBaseAndStartsRunsFromOrigin(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "before\n", "initial tracked file")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")

	commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
	commitGitFile(t, seedDir, "remote-only.txt", "from origin\n", "add remote file")
	runGit(t, seedDir, "push", "origin", "main")

	if err := SyncBaseBranch(localDir, "main"); err != nil {
		t.Fatalf("sync error: %v", err)
	}

	localHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if localHead != originHead {
		t.Fatalf("checked-out HEAD = %s, want origin/main %s", localHead, originHead)
	}
	indexTree := strings.TrimSpace(runGit(t, localDir, "write-tree"))
	originTree := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main^{tree}"))
	if indexTree != originTree {
		t.Fatalf("index tree = %s, want origin/main tree %s", indexTree, originTree)
	}
	if status := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain")); status != "" {
		t.Fatalf("checked-out worktree is not clean after sync:\n%s", status)
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-origin-base", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-origin-base")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	if worktreeHead != originHead {
		t.Fatalf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, originHead)
	}
}

// The wrapper injects the Git diagnostic observed in release CI at its
// original read, while the rest of synchronization uses real Git.
func TestSyncBaseBranchWorktreeReadRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		read       string
		diagnostic string
		persistent bool
		wantCalls  int
		wantError  bool
	}{
		{"status cleanup race", "status", "fatal: Invalid path '/example/.git/worktrees': No such file or directory", false, 2, false},
		{"status persistent error", "status", "fatal: Invalid path '/example/.git/worktrees': No such file or directory", true, 2, true},
		{"hook lookup cleanup race", "lookup", "fatal: Invalid path '/example/.git/worktrees': No such file or directory", false, 2, false},
		{"hook lookup persistent error", "lookup", "fatal: Invalid path '/example/.git/worktrees': No such file or directory", true, 2, true},
		{"status unrelated error", "status", "fatal: Invalid path '/example/unrelated/.git/index': No such file or directory", false, 1, true},
		{"list cleanup race", "list", "fatal: failed to read '.git/worktrees/7-independent/locked': No such file or directory", false, 2, false},
		{"list persistent error", "list", "fatal: failed to read '/example/.git/worktrees/7-independent/locked': No such file or directory", true, 2, true},
		{"list unrelated path", "list", "fatal: failed to read '.git/modules/7-independent/locked': No such file or directory", false, 1, true},
		{"list commondir registration race", "list", "fatal: failed to read .git/worktrees/7-independent/commondir: Success", false, 2, false},
		{"list persistent commondir error", "list", "fatal: failed to read /example/.git/worktrees/7-independent/commondir: No such file or directory", true, 2, true},
		{"list unrelated commondir path", "list", "fatal: failed to read .git/modules/7-independent/commondir: Success", false, 1, true},
		{"list permission error", "list", "fatal: failed to read '.git/worktrees/7-independent/locked': Permission denied", false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := t.TempDir()
			remote := initGitRepoWithRemote(t, seed)
			local := t.TempDir()
			runGit(t, local, "clone", "-b", "main", remote, ".")
			before := strings.TrimSpace(runGit(t, local, "rev-parse", "HEAD"))
			commitGitFile(t, seed, "tracked.txt", "from origin", "advance origin")
			runGit(t, seed, "push", "origin", "main")
			want := strings.TrimSpace(runGit(t, seed, "rev-parse", "HEAD"))

			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			shimDir := t.TempDir()
			calls := filepath.Join(shimDir, "read-calls")
			t.Setenv("SANDMAN_TEST_REAL_GIT", realGit)
			t.Setenv("SANDMAN_TEST_READ_COMMAND", tc.read)
			t.Setenv("SANDMAN_TEST_READ_CALLS", calls)
			t.Setenv("SANDMAN_TEST_READ_DIAGNOSTIC", tc.diagnostic)
			t.Setenv("SANDMAN_TEST_READ_PERSISTENT", strconv.FormatBool(tc.persistent))
			// Sandman's host git commands start with -c options; match the
			// subcommand after them. hostgit looks up the hook names before
			// status; that is the first lookup after the first list, and its
			// retry the second. Later lookups are for other commands.
			shim := `#!/bin/sh
is_read() {
  while [ "${1-}" = -c ]; do shift 2; done
  case "$SANDMAN_TEST_READ_COMMAND" in
  status) [ "${1-}" = status ] && [ "${2-}" = --porcelain ] ;;
  list) [ "${1-}" = worktree ] && [ "${2-}" = list ] && [ "${3-}" = --porcelain ] ;;
  lookup)
    if [ "${1-}" = worktree ]; then touch "$SANDMAN_TEST_READ_CALLS.listed"; fi
    [ -f "$SANDMAN_TEST_READ_CALLS.listed" ] && [ "${1-}" = config ] && [ "${4-}" = --get-regexp ] &&
      [ "$(cat "$SANDMAN_TEST_READ_CALLS" 2>/dev/null | wc -l)" -lt 2 ] ;;
  esac
}
if is_read "$@"; then
    previous=
    if [ -f "$SANDMAN_TEST_READ_CALLS" ]; then previous=yes; fi
    echo read >> "$SANDMAN_TEST_READ_CALLS"
    if [ -z "$previous" ] || [ "$SANDMAN_TEST_READ_PERSISTENT" = true ]; then
        if [ "$SANDMAN_TEST_READ_COMMAND" = list ]; then
            printf 'worktree /obsolete/path\nbranch refs/heads/main\n\n'
        fi
        printf '%s\n' "$SANDMAN_TEST_READ_DIAGNOSTIC" >&2
        exit 128
    fi
fi
exec "$SANDMAN_TEST_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			err = SyncBaseBranch(local, "main")
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("want Git read error, got %v", err)
				}
				want = before
			} else if err != nil {
				t.Fatalf("sync: %v", err)
			}
			gotCalls, err := os.ReadFile(calls)
			if err != nil || strings.Count(string(gotCalls), "read") != tc.wantCalls {
				t.Fatalf("Git read calls = %q, error %v; want %d attempts", gotCalls, err, tc.wantCalls)
			}
			if got := strings.TrimSpace(runGit(t, local, "rev-parse", "HEAD")); got != want {
				t.Fatalf("HEAD = %s, want %s", got, want)
			}
		})
	}
}

func TestSyncBaseBranchLeavesDirtyCheckedOutBaseAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "before\n", "initial tracked file")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	writeGitFile(t, localDir, "tracked.txt", "user changes\n")

	commitGitFile(t, seedDir, "tracked.txt", "origin update\n", "remote update")
	runGit(t, seedDir, "push", "origin", "main")

	localHeadBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
	indexBefore := strings.TrimSpace(runGit(t, localDir, "write-tree"))
	statusBefore := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain"))
	worktreeBefore, err := os.ReadFile(filepath.Join(localDir, "tracked.txt"))
	if err != nil {
		t.Fatalf("read dirty file before sync: %v", err)
	}

	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync error: %v", err)
	}

	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD")); got != localHeadBefore {
		t.Errorf("checked-out HEAD changed from %s to %s", localHeadBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "write-tree")); got != indexBefore {
		t.Errorf("index tree changed from %s to %s", indexBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain")); got != statusBefore {
		t.Errorf("worktree status changed from %q to %q", statusBefore, got)
	}
	worktreeAfter, err := os.ReadFile(filepath.Join(localDir, "tracked.txt"))
	if err != nil {
		t.Fatalf("read dirty file after sync: %v", err)
	}
	if !bytes.Equal(worktreeAfter, worktreeBefore) {
		t.Errorf("dirty file changed from %q to %q", worktreeBefore, worktreeAfter)
	}
	if !strings.Contains(warning.String(), "main") || !strings.Contains(warning.String(), "origin/main") {
		t.Errorf("expected warning to explain that origin/main will be used, got %q", warning.String())
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-dirty-base", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-dirty-base")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if worktreeHead != originHead {
		t.Errorf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, originHead)
	}
}

func TestSyncBaseBranchLeavesAheadCheckedOutBaseAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "origin\n", "origin base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	commitGitFile(t, localDir, "local-only.txt", "keep this commit\n", "local ahead commit")

	localHeadBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
	indexBefore := strings.TrimSpace(runGit(t, localDir, "write-tree"))
	statusBefore := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain"))
	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync error: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD")); got != localHeadBefore {
		t.Errorf("ahead checked-out HEAD changed from %s to %s", localHeadBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "write-tree")); got != indexBefore {
		t.Errorf("index tree changed from %s to %s", indexBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain")); got != statusBefore {
		t.Errorf("worktree status changed from %q to %q", statusBefore, got)
	}
	if !strings.Contains(warning.String(), "ahead") || !strings.Contains(warning.String(), "origin/main") {
		t.Errorf("expected an ahead-of-origin warning, got %q", warning.String())
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-ahead-base", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-ahead-base")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if worktreeHead != originHead {
		t.Errorf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, originHead)
	}
}

func TestSyncBaseBranchLeavesDivergedCheckedOutBaseAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "base.txt", "shared base\n", "shared base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	commitGitFile(t, localDir, "local-only.txt", "keep local commit\n", "local divergence")
	commitGitFile(t, seedDir, "remote-only.txt", "origin commit\n", "remote divergence")
	runGit(t, seedDir, "push", "origin", "main")

	localHeadBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
	indexBefore := strings.TrimSpace(runGit(t, localDir, "write-tree"))
	statusBefore := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain"))
	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync error: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD")); got != localHeadBefore {
		t.Errorf("diverged checked-out HEAD changed from %s to %s", localHeadBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "write-tree")); got != indexBefore {
		t.Errorf("index tree changed from %s to %s", indexBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain")); got != statusBefore {
		t.Errorf("worktree status changed from %q to %q", statusBefore, got)
	}
	if _, err := os.Stat(filepath.Join(localDir, "local-only.txt")); err != nil {
		t.Errorf("local-only commit was lost: %v", err)
	}
	if !strings.Contains(warning.String(), "diverged") || !strings.Contains(warning.String(), "origin/main") {
		t.Errorf("expected a divergence warning, got %q", warning.String())
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-diverged-base", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-diverged-base")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if worktreeHead != originHead {
		t.Errorf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, originHead)
	}
}

func TestSyncBaseBranchLeavesMultipleCheckedOutBaseWorktreesAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "before\n", "initial tracked file")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	secondWorktree := filepath.Join(t.TempDir(), "second-main")
	runGit(t, localDir, "worktree", "add", "--force", secondWorktree, "main")

	commitGitFile(t, seedDir, "tracked.txt", "after\n", "remote update")
	runGit(t, seedDir, "push", "origin", "main")

	mainHeadBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "main"))
	mainTreeBefore := strings.TrimSpace(runGit(t, localDir, "-C", localDir, "write-tree"))
	secondTreeBefore := strings.TrimSpace(runGit(t, secondWorktree, "write-tree"))
	mainStatusBefore := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain"))
	secondStatusBefore := strings.TrimSpace(runGit(t, secondWorktree, "status", "--porcelain"))

	tracePath := filepath.Join(t.TempDir(), "git-commands.log")
	t.Setenv("GIT_TRACE", tracePath)
	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync error: %v", err)
	}
	trace, err := os.ReadFile(tracePath)
	if err == nil && strings.Contains(string(trace), "update-ref refs/heads/main") {
		t.Errorf("sync called update-ref on checked-out main:\n%s", trace)
	}
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read git command trace: %v", err)
	}
	if !strings.Contains(warning.String(), "multiple worktrees") {
		t.Errorf("expected a multiple-worktree warning, got %q", warning.String())
	}
	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "main")); got != mainHeadBefore {
		t.Errorf("main ref changed from %s to %s", mainHeadBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "write-tree")); got != mainTreeBefore {
		t.Errorf("main index tree changed from %s to %s", mainTreeBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, secondWorktree, "write-tree")); got != secondTreeBefore {
		t.Errorf("second worktree index tree changed from %s to %s", secondTreeBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "status", "--porcelain")); got != mainStatusBefore {
		t.Errorf("main worktree status changed from %q to %q", mainStatusBefore, got)
	}
	if got := strings.TrimSpace(runGit(t, secondWorktree, "status", "--porcelain")); got != secondStatusBefore {
		t.Errorf("second worktree status changed from %q to %q", secondStatusBefore, got)
	}
}

func TestSyncBaseBranchPreservesUnheldDivergedBaseAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "base\n", "base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	commitGitFile(t, localDir, "local-only.txt", "local\n", "local divergence")
	localMainBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "main"))
	runGit(t, localDir, "checkout", "-b", "feature")

	commitGitFile(t, seedDir, "remote-only.txt", "remote\n", "remote divergence")
	runGit(t, seedDir, "push", "origin", "main")

	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("expected sync to preserve local divergence, got %v", err)
	}

	mainHead, err := gitRevParse(localDir, "refs/heads/main")
	if err != nil {
		t.Fatalf("failed to get main ref: %v", err)
	}
	remoteMain, err := gitRevParse(remoteDir, "refs/heads/main")
	if err != nil {
		t.Fatalf("failed to get remote main: %v", err)
	}
	if mainHead != localMainBefore {
		t.Fatalf("expected local main to remain at %s, got %s", localMainBefore[:7], mainHead[:7])
	}
	if mainHead == remoteMain {
		t.Fatalf("test precondition: diverged local main unexpectedly equals remote %s", remoteMain[:7])
	}
	if !strings.Contains(warning.String(), "diverged") || !strings.Contains(warning.String(), "origin/main") {
		t.Fatalf("expected a divergence warning, got %q", warning.String())
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-diverged-unheld", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-diverged-unheld")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	if worktreeHead != remoteMain {
		t.Errorf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, remoteMain)
	}
}

func TestSyncBaseBranchLeavesUnheldAheadBaseAndWarns(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "origin\n", "origin base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	commitGitFile(t, localDir, "local-only.txt", "keep this commit\n", "local ahead commit")
	localMainBefore := strings.TrimSpace(runGit(t, localDir, "rev-parse", "main"))
	runGit(t, localDir, "checkout", "-b", "feature")

	var warning bytes.Buffer
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync error: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "main")); got != localMainBefore {
		t.Errorf("unheld ahead branch changed from %s to %s", localMainBefore, got)
	}
	if !strings.Contains(warning.String(), "ahead") || !strings.Contains(warning.String(), "origin/main") {
		t.Errorf("expected an ahead-of-origin warning, got %q", warning.String())
	}

	s := NewWorktreeSandbox(localDir, filepath.Join(localDir, ".sandman", "worktrees"), "99-ahead-unheld", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("start worktree: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("stop worktree: %v", err)
		}
		removeBranch(t, localDir, "99-ahead-unheld")
	})
	worktreeHead := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if worktreeHead != originHead {
		t.Errorf("new run worktree HEAD = %s, want origin/main %s", worktreeHead, originHead)
	}
}

func TestSyncBaseBranchAheadOfRemote(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	commitGitFile(t, seedDir, "tracked.txt", "base\n", "base")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")
	// Add a commit locally that exists only on local, not on remote.
	commitGitFile(t, localDir, "local-only.txt", "local\n", "local ahead")

	if err := SyncBaseBranch(localDir, "main"); err != nil {
		t.Fatalf("expected sync to succeed when local is ahead of remote, got: %v", err)
	}
}

func TestSyncBaseBranchAtSameCommit(t *testing.T) {
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "user.email", "test@test.com")
	runGit(t, localDir, "config", "user.name", "Test")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	// Sandman's host git commands start with -c options; match the
	// subcommand after them.
	const shim = `#!/bin/sh
is_status() {
  while [ "${1-}" = -c ]; do shift 2; done
  [ "${1-}" = status ]
}
if is_status "$@" && [ ! -e "$SANDMAN_TEST_STATUS_SEEN" ]; then
  touch "$SANDMAN_TEST_STATUS_SEEN"
  printf "fatal: Invalid path '%s/.sandman/worktrees/removed-sibling': No such file or directory\n" "$PWD" >&2
  exit 128
fi
exec "$SANDMAN_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDMAN_TEST_REAL_GIT", realGit)
	t.Setenv("SANDMAN_TEST_STATUS_SEEN", filepath.Join(shimDir, "status-seen"))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := SyncBaseBranch(localDir, "main"); err != nil {
		t.Fatalf("expected sync to succeed when local equals remote, got: %v", err)
	}
}

func TestWorktreeSandbox_StartFailsOutsideGitRepo(t *testing.T) {
	dir := t.TempDir()

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err == nil {
		t.Fatal("expected error when not inside a git repo")
	}
}

func TestWorktreeSandbox_WorkDirBeforeStart(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	want := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if s.WorkDir() != want {
		t.Errorf("workdir before Start = %q, want %q", s.WorkDir(), want)
	}
}

func TestWorktreeSandbox_StopReclaimsExistingWorktreeBeforeStart(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	worktreePath := filepath.Join(worktreeBase, "42-fix-bug")
	runGit(t, dir, "worktree", "add", "-b", "42-fix-bug", worktreePath, "main")

	s := NewWorktreeSandbox(dir, worktreeBase, "42-fix-bug", "main")
	if err := s.Stop(); err != nil {
		t.Fatalf("stop existing worktree before Start: %v", err)
	}
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("worktree checkout still exists: %v", err)
	}
	list := runGit(t, dir, "worktree", "list", "--porcelain")
	if strings.Contains(list, "worktree "+worktreePath) {
		t.Fatalf("worktree registration still exists:\n%s", list)
	}
}

func TestWorktreeSandbox_StopRejectsInvalidCanonicalPath(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	for _, branch := range []string{"", "../outside", filepath.Join(worktreeBase, "outside")} {
		s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
		if err := s.Stop(); err == nil {
			t.Fatalf("branch %q: expected invalid canonical worktree path to fail closed", branch)
		}
	}
}

func TestWorktreeSandbox_WritePrompt(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	content := "hello prompt"
	if err := s.WritePrompt(content); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	promptPath := filepath.Join(s.WorkDir(), ".sandman", "task.md")
	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	if string(data) != content {
		t.Errorf("expected %q, got %q", content, string(data))
	}
}

func TestWorktreeSandbox_StopRemovesWorktree(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	worktreePath := s.WorkDir()
	if err := s.Stop(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Errorf("expected worktree to be removed, but it still exists")
	}
}

func TestWorktreeSandbox_StartReusesExistingWorktree(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	worktreePath := s.WorkDir()
	if err := os.WriteFile(filepath.Join(worktreePath, "marker.txt"), []byte("preserved"), 0644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on second start: %v", err)
	}

	if s2.WorkDir() != worktreePath {
		t.Errorf("expected same workdir, got %q", s2.WorkDir())
	}

	data, err := os.ReadFile(filepath.Join(worktreePath, "marker.txt"))
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if string(data) != "preserved" {
		t.Errorf("expected preserved marker, got %q", string(data))
	}
}

func TestWorktreeSandbox_OverrideRecreatesDirtyWorktreeFromScratch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	markerPath := filepath.Join(s.WorkDir(), "stale-marker.txt")
	if err := os.WriteFile(markerPath, []byte("stale\n"), 0644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected no error with --override, got: %v", err)
	}

	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale marker to be removed by --override, got: %v", err)
	}
	if status := runGit(t, s2.WorkDir(), "status", "--short"); strings.Contains(status, "stale-marker.txt") {
		t.Fatalf("expected stale marker to be absent from worktree status after --override, got:\n%s", status)
	}
}

func TestWorktreeSandbox_StartFailsWhenBranchAlreadyExists(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	removeBranch(t, dir, "42-fix-bug")
	runGit(t, dir, "checkout", "-b", "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	err := s.Start(SandboxStart{StrandedReconcile: true})
	if err == nil {
		t.Fatal("expected error when branch already exists")
	}
	want := `branch "42-fix-bug" already exists`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("expected error to contain %q, got %q", want, err.Error())
	}
	if !strings.Contains(err.Error(), `git branch -D 42-fix-bug`) {
		t.Errorf("expected error to contain actionable delete command, got %q", err.Error())
	}
	runGit(t, dir, "checkout", "main")
	t.Cleanup(func() { removeBranch(t, dir, "42-fix-bug") })
}

func TestBranchExists(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	if BranchExists(dir, "42-fix-bug") {
		t.Fatal("expected missing branch to return false")
	}

	runGit(t, dir, "checkout", "-b", "42-fix-bug")
	if !BranchExists(dir, "42-fix-bug") {
		t.Fatal("expected existing branch to return true")
	}
}

func TestWorktreeSandbox_ExecInteractive_RunsCommand(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	if err := s.ExecInteractive(context.Background(), "touch interactive-ran.txt"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	markerPath := filepath.Join(s.WorkDir(), "interactive-ran.txt")
	if _, err := os.Stat(markerPath); err != nil {
		t.Errorf("expected interactive marker file to exist: %v", err)
	}
}

// TestWorktreeSandbox_ExecInteractive_IsProcessGroupLeader asserts that
// ExecInteractive spawns its command as a process-group leader (PGID == PID),
// so waitCmd's negative-PID SIGKILL on context cancel targets only the
// agent's group. Regression for #1782.
func TestWorktreeSandbox_ExecInteractive_IsProcessGroupLeader(t *testing.T) {
	if err := exec.Command("sh", "-c", "true").Run(); err != nil {
		t.Skipf("sh not available: %v", err)
	}

	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// Publish the readiness marker only after the PID has been written.
	// Opening the final path for redirection can expose an empty file.
	pendingPIDFile := shellenv.Quote(pidFile + ".tmp")
	command := fmt.Sprintf("echo $$ > %s && mv %s %s && sleep 30", pendingPIDFile, pendingPIDFile, shellenv.Quote(pidFile))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.ExecInteractive(ctx, command)
	}()

	waitForChildReadyFileTB(t, pidFile, 2*time.Second)
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", strings.TrimSpace(string(pidBytes)), err)
	}

	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatalf("getpgid(%d): %v", pid, err)
	}
	if pgid != pid {
		t.Fatalf("expected spawned shell PID %d to equal its PGID (be a process-group leader); got PGID %d — missing Setpgid on WorktreeSandbox.ExecInteractive?", pid, pgid)
	}

	cancel()
	select {
	case <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("ExecInteractive did not return within 3s of cancel")
	}
}

func waitForChildReadyFileTB(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWorktreeSandbox_Start_RecreatesOrphanWorktreeDirectory(t *testing.T) {
	// Simulate a previous run that crashed inside `git worktree add` after the
	// directory was created but before git registered it. The directory exists
	// on disk with throwaway content; git has no record of it. Start() must
	// detect this and re-create a real worktree. See #545.
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"
	orphanPath := filepath.Join(worktreeBase, branch)
	if err := os.MkdirAll(orphanPath, 0755); err != nil {
		t.Fatalf("create orphan dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphanPath, "stale.txt"), []byte("left over from a previous run\n"), 0644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphanPath, "README.md"), []byte("# orphan\n"), 0644); err != nil {
		t.Fatalf("write README: %v", err)
	}

	listCmd := exec.Command("git", "worktree", "list")
	listCmd.Dir = dir
	if out, err := listCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree list: %v: %s", err, out)
	} else if strings.Contains(string(out), orphanPath) {
		t.Fatalf("git should not know about the orphan dir, got:\n%s", out)
	}

	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start() failed on orphan dir: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("expected stale orphan content to be gone, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt from source branch, got err=%v", err)
	}
	revParse := exec.Command("git", "rev-parse", "--git-dir")
	revParse.Dir = s.WorkDir()
	if out, err := revParse.CombinedOutput(); err != nil {
		t.Fatalf("worktree dir is not a real git worktree: %v: %s", err, out)
	}
}

func TestWorktreeSandbox_StartErrorsOnWrongBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	runGit(t, s.WorkDir(), "checkout", "-b", "wrong-branch")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	err := s2.Start(SandboxStart{StrandedReconcile: true})
	if err == nil {
		t.Fatal("expected error when worktree is on wrong branch")
	}
	if !strings.Contains(err.Error(), "wrong-branch") {
		t.Errorf("expected error to contain actual branch name 'wrong-branch', got: %v", err)
	}
	if !strings.Contains(err.Error(), "42-fix-bug") {
		t.Errorf("expected error to contain expected branch name '42-fix-bug', got: %v", err)
	}
	if !strings.Contains(err.Error(), s.WorkDir()) {
		t.Errorf("expected error to contain worktree path %q, got: %v", s.WorkDir(), err)
	}
	if !strings.Contains(err.Error(), "--override") {
		t.Errorf("expected error to contain '--override' hint, got: %v", err)
	}

	headRef := runGit(t, s.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, "wrong-branch") {
		t.Errorf("expected worktree HEAD to remain on wrong-branch, got %q", headRef)
	}
}

func TestWorktreeSandbox_OverrideFalseStillErrorsOnWrongBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	runGit(t, s.WorkDir(), "checkout", "-b", "wrong-branch")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	err := s2.Start(SandboxStart{StrandedReconcile: true})
	if err == nil {
		t.Fatal("expected error when override is false")
	}
	if !strings.Contains(err.Error(), "wrong-branch") {
		t.Errorf("expected error to contain wrong branch name, got: %v", err)
	}
}

func TestWorktreeSandbox_StartErrorsOnDetachedHead(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	runGit(t, s.WorkDir(), "checkout", "--detach", "HEAD")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	err := s2.Start(SandboxStart{StrandedReconcile: true})
	if err == nil {
		t.Fatal("expected error when worktree HEAD is detached")
	}
	if !strings.Contains(err.Error(), "not on a branch") {
		t.Errorf("expected error to mention detached HEAD, got: %v", err)
	}
	if !strings.Contains(err.Error(), s.WorkDir()) {
		t.Errorf("expected error to contain worktree path %q, got: %v", s.WorkDir(), err)
	}
	if !strings.Contains(err.Error(), "--override") {
		t.Errorf("expected error to contain '--override' hint, got: %v", err)
	}

	headRef := runGit(t, s.WorkDir(), "rev-parse", "--short", "HEAD")
	if headRef == "" {
		t.Error("expected HEAD to still point to a commit after error")
	}
}

func TestWorktreeSandbox_StartSelfHealsBrokenWorktreeWithStaleDotGitFile(t *testing.T) {
	// A stale .git gitlink (pointing to non-existent gitdir) is detected
	// and the worktree is recreated from scratch when override is set.
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	// Create a real worktree first so the branch exists in the parent repo.
	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	// Corrupt the .git gitlink to simulate a stale gitdir (e.g. container destroyed).
	gitPath := filepath.Join(s1.WorkDir(), ".git")
	if err := os.WriteFile(gitPath, []byte("gitdir: /tmp/nonexistent-worktree-gitdir\n"), 0644); err != nil {
		t.Fatalf("corrupt .git file: %v", err)
	}

	// Now try Start() with override, simulating the review daemon's behavior.
	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	err := s2.Start(SandboxStart{Override: true, StrandedReconcile: true})
	if err != nil {
		t.Fatalf("Start() should self-heal stale gitlink, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, branch)
	})

	// Verify the worktree was recreated properly.
	if _, err := os.Stat(filepath.Join(s2.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt from source branch, got err=%v", err)
	}
	newGitlink, err := os.ReadFile(filepath.Join(s2.WorkDir(), ".git"))
	if err != nil {
		t.Fatalf("read new gitlink: %v", err)
	}
	if strings.Contains(string(newGitlink), "nonexistent-worktree") {
		t.Error("expected new gitlink to point to valid gitdir, got corrupted gitlink")
	}
	revParse := exec.Command("git", "rev-parse", "--git-dir")
	revParse.Dir = s2.WorkDir()
	if out, err := revParse.CombinedOutput(); err != nil {
		t.Fatalf("worktree dir is not a real git worktree: %v: %s", err, out)
	}
}

func TestWorktreeSandbox_OverrideReconcileWrongBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	runGit(t, s.WorkDir(), "checkout", "-b", "wrong-branch")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected no error with --override, got: %v", err)
	}

	headRef := runGit(t, s2.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, "42-fix-bug") {
		t.Errorf("expected HEAD to be on 42-fix-bug after force-checkout, got %q", headRef)
	}
}

// TestWorktreeSandbox_OverrideBypassesContinueRefusal pins that
// --override combined with --continue still enters the override
// reconciliation path. The continue-mode pre-validation is gated on
// `continueRun && !override` so a user explicitly opting into override
// can recover even from a preserved worktree that would otherwise be
// refused by continue alone. Issue #2189.
func TestWorktreeSandbox_OverrideBypassesContinueRefusal(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	runGit(t, s.WorkDir(), "checkout", "-b", "wrong-branch")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{Override: true, Continue: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected --continue --override to succeed via override reconciliation, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	headRef := runGit(t, s2.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, "42-fix-bug") {
		t.Errorf("expected HEAD to be on 42-fix-bug after override reconciliation, got %q", headRef)
	}
}

func TestWorktreeSandbox_OverrideReconcileMissingBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
	})

	runGit(t, s.WorkDir(), "checkout", "-b", "wrong-branch")

	runGit(t, dir, "branch", "-D", "42-fix-bug")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{Override: true, StrandedReconcile: false}); err != nil {
		t.Fatalf("expected no error with --override, got: %v", err)
	}

	headRef := runGit(t, s2.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, "42-fix-bug") {
		t.Errorf("expected HEAD to be on 42-fix-bug after recreation, got %q", headRef)
	}
}

func TestWorktreeSandbox_OverrideReconcileDetachedHead(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	removeBranch(t, dir, "42-fix-bug")

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("unexpected error on first start: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, "42-fix-bug")
	})

	runGit(t, s.WorkDir(), "checkout", "--detach", "HEAD")

	s2 := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := s2.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected no error with --override on detached HEAD, got: %v", err)
	}

	headRef := runGit(t, s2.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, "42-fix-bug") {
		t.Errorf("expected HEAD to be on 42-fix-bug after force-checkout, got %q", headRef)
	}
}

func TestWorktreeSandbox_StartPreservesErrorWhenReconcileDisabled(t *testing.T) {
	// The previous behavior was: when the main repo holds the
	// target branch and `git branch -D` refuses, the override
	// path surfaced that error if `StrandedReconcile` was
	// disabled. The new behavior (PR #2377) reuses the
	// existing branch via `git worktree add -f <path> <branch>`
	// instead of deleting-and-recreating, so there is no
	// "delete stale branch" error to surface. The override
	// path now succeeds whether the operator enables
	// `StrandedReconcile` or not.
	dir := t.TempDir()
	initGitRepo(t, dir)
	const branch = "42-fix-bug"
	runGit(t, dir, "checkout", "-b", branch)

	s := NewWorktreeSandbox(dir, filepath.Join(dir, ".sandman", "worktrees"), branch, "main")

	// Override with the parent on the branch. The override
	// path now detaches the parent and reuses the existing
	// branch — no error regardless of `StrandedReconcile`.
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: false}); err != nil {
		t.Fatalf("expected override to succeed by reusing the existing branch, got: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	// Verify the operator's branch was preserved (not deleted
	// and re-created from source). The override reused the
	// branch instead of dropping it.
	revCmd := exec.Command("git", "-C", dir, "rev-parse", "--verify", "refs/heads/"+branch)
	if _, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("expected refs/heads/%s to be preserved, got: %v", branch, err)
	}
	// Verify the worktree was created and is on the branch.
	wtHead := runGit(t, s.WorkDir(), "symbolic-ref", "--quiet", "HEAD")
	if strings.TrimSpace(wtHead) != "refs/heads/"+branch {
		t.Errorf("expected worktree to be on %s, got %q", "refs/heads/"+branch, strings.TrimSpace(wtHead))
	}
}

func TestWorktreeSandbox_RecoversFromMainRepoBranch_StrandedWorktreePath(t *testing.T) {
	// The main repo is checked out on the branch we need to delete. A
	// stranded worktree lives at <worktreeBase>/<branch> on a different
	// branch. Start() should detect the stranded worktree, run
	// `git -C <strandedPath> branch -D <branch>` from inside the worktree,
	// and then create the worktree as normal. The main repo must remain
	// on the issue branch (the fix preserves the operator's HEAD commit
	// — see TestWorktreeSandbox_StartPreservesMainRepoBranch).
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}
	branch := "42-fix-bug"
	const otherBranch = "9-other"

	runGit(t, dir, "branch", branch)
	runGit(t, dir, "branch", otherBranch)
	addStrandedWorktree(t, dir, worktreeBase, branch, otherBranch)

	runGit(t, dir, "checkout", branch)

	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")

	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected stranded-worktree recovery to succeed, got: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
		removeBranch(t, dir, otherBranch)
	})

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in worktree after recovery, got: %v", err)
	}
	headRef := runGit(t, s.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, branch) {
		t.Errorf("expected worktree HEAD to be on %q, got %q", branch, headRef)
	}
	parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved during Start(): before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}
	symRefCmd := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
	symRefOut, _ := symRefCmd.CombinedOutput()
	if strings.TrimSpace(string(symRefOut)) == "refs/heads/main" {
		t.Errorf("parent repo HEAD moved to source branch refs/heads/main — the buggy behaviour we are fixing")
	}
}

func TestWorktreeSandbox_RecoversFromMainRepoBranch_MainRepoCheckoutPath(t *testing.T) {
	// The main repo is checked out on the branch we need to delete, and
	// there is NO stranded worktree at <worktreeBase>/<branch>. Start()
	// should detach HEAD in the parent repo (preserving the working-tree
	// commit) and drop the stray ref, then create the worktree as
	// normal. The parent repo must NOT be moved to the source branch
	// (the fix preserves the operator's HEAD commit — see
	// TestWorktreeSandbox_StartPreservesMainRepoBranch).
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}
	branch := "42-fix-bug"

	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", branch)

	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")

	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("expected main-repo-checkout recovery to succeed, got: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in worktree after recovery, got: %v", err)
	}
	headRef := runGit(t, s.WorkDir(), "symbolic-ref", "HEAD")
	if !strings.Contains(headRef, branch) {
		t.Errorf("expected worktree HEAD to be on %q, got %q", branch, headRef)
	}
	parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved during Start(): before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}
	symRefCmd := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
	symRefOut, _ := symRefCmd.CombinedOutput()
	if strings.TrimSpace(string(symRefOut)) == "refs/heads/main" {
		t.Errorf("parent repo HEAD moved to source branch refs/heads/main — the buggy behaviour we are fixing")
	}
}

func TestIsBranchCheckedOutError_OnlyMatchesCheckedOutOrWorktreeMessages(t *testing.T) {
	// The recovery loop must only trigger on the "checked out at" /
	// "used by worktree at" patterns. A generic branch-deletion error
	// (for example, a permission denied, a missing ref, or an I/O
	// failure) must not be classified as recoverable, otherwise the
	// recovery loop would silently swallow unrelated failures.
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{
			name: "modern checked out message",
			out:  "error: Cannot delete branch '42-fix-bug' checked out at '/tmp/repo'\n",
			want: true,
		},
		{
			name: "legacy used by worktree message",
			out:  "error: cannot delete branch '42-fix-bug' used by worktree at '/tmp/repo'\n",
			want: true,
		},
		{
			name: "branch not found",
			out:  "error: branch '42-fix-bug' not found.\n",
			want: false,
		},
		{
			name: "permission denied",
			out:  "error: cannot remove '.git/refs/heads/42-fix-bug': Permission denied\n",
			want: false,
		},
		{
			name: "empty output",
			out:  "",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBranchCheckedOutError([]byte(tc.out)); got != tc.want {
				t.Errorf("isBranchCheckedOutError(%q) = %v, want %v", tc.out, got, tc.want)
			}
		})
	}
}

// TestParseCheckedOutPath_ExtractsWorktreePath pins issue #2140: the
// override path uses this helper to recover from `git branch -D` failures
// caused by the branch being checked out in a foreign worktree. The
// helper must extract the worktree path from both modern and legacy
// error message formats so it can be passed to ReleaseBranchInWorktree.
func TestParseCheckedOutPath_ExtractsWorktreePath(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{
			name: "modern checked out message",
			out:  "error: Cannot delete branch '30-foo' checked out at '/tmp/repo/.sandman/worktrees/review-148'\n",
			want: "/tmp/repo/.sandman/worktrees/review-148",
			ok:   true,
		},
		{
			name: "legacy used by worktree message",
			out:  "error: cannot delete branch '30-foo' used by worktree at '/tmp/repo/.sandman/worktrees/review-148'\n",
			want: "/tmp/repo/.sandman/worktrees/review-148",
			ok:   true,
		},
		{
			name: "branch not found",
			out:  "error: branch '30-foo' not found.\n",
			want: "",
			ok:   false,
		},
		{
			name: "permission denied",
			out:  "error: cannot remove '.git/refs/heads/30-foo': Permission denied\n",
			want: "",
			ok:   false,
		},
		{
			name: "empty output",
			out:  "",
			want: "",
			ok:   false,
		},
		{
			name: "path with spaces inside quotes",
			out:  "error: Cannot delete branch '30-foo' checked out at '/tmp/path with spaces/wt'\n",
			want: "/tmp/path with spaces/wt",
			ok:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseCheckedOutPath([]byte(tc.out))
			if ok != tc.ok {
				t.Errorf("parseCheckedOutPath(%q) ok = %v, want %v", tc.out, ok, tc.ok)
			}
			if got != tc.want {
				t.Errorf("parseCheckedOutPath(%q) = %q, want %q", tc.out, got, tc.want)
			}
		})
	}
}

// TestWorktreeSandbox_OverrideReclaimsForeignStrandedWorktree pins the
// regression guard for issues #2140 and #2187: when a foreign live
// worktree (e.g. a leftover review worktree) holds the target branch
// at a path that differs from the canonical <worktreeBase>/<branch>,
// `Start()` with --override must:
//
//  1. Detach HEAD in the foreign worktree so the branch becomes
//     deletable. The foreign worktree's directory, `.git` gitlink,
//     and `.git/worktrees/<dir>` registration all stay intact.
//  2. Delete the branch from the main repo.
//  3. Create a fresh canonical worktree holding the new branch on
//     the source branch.
//
// The #2140 contract had `Start()` force-remove the foreign worktree
// entirely. That destroyed sibling worktrees in parallel sandbox runs
// because all runs share the same `.git` bind mount. The #2187
// contract preserves the foreign worktree and only detaches its HEAD.
func TestWorktreeSandbox_OverrideReclaimsForeignStrandedWorktree(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	const branch = "30-foo"
	runGit(t, repoDir, "branch", branch)

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	// Foreign worktree at a path that does NOT match worktreeBase/branch.
	foreignPath := filepath.Join(worktreeBase, "review-148-foreign")
	runGit(t, repoDir, "worktree", "add", foreignPath, branch)

	// Sanity: branch is currently held by the foreign worktree.
	info, ok := ForeignStrandedWorktree(repoDir, worktreeBase, branch)
	if !ok {
		t.Fatalf("precondition: expected ForeignStrandedWorktree to detect the foreign worktree at %q, got info=%+v", foreignPath, info)
	}

	// Override-start: must release the branch from the foreign worktree
	// (without destroying it) and create a fresh worktree at the
	// canonical path.
	sb := NewWorktreeSandbox(repoDir, worktreeBase, branch, "main")
	if err := sb.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start with --override failed to reclaim foreign worktree: %v", err)
	}

	// After Start, the canonical worktree exists and points at branch.
	canonicalPath := filepath.Join(worktreeBase, branch)
	if _, err := os.Stat(canonicalPath); err != nil {
		t.Fatalf("expected canonical worktree dir at %q after Start, got: %v", canonicalPath, err)
	}
	headRef := strings.TrimSpace(runGit(t, canonicalPath, "symbolic-ref", "--quiet", "HEAD"))
	if !strings.HasSuffix(headRef, branch) {
		t.Errorf("expected canonical worktree HEAD on %q, got %q", branch, headRef)
	}

	// Issue #2187: foreign worktree must still exist (scoped recovery).
	if _, err := os.Stat(foreignPath); err != nil {
		t.Errorf("expected foreign worktree dir to remain at %q under scoped recovery, got err=%v", foreignPath, err)
	}
	// Foreign worktree registration must still exist.
	listAfter := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(listAfter, foreignPath) {
		t.Errorf("expected foreign worktree registration at %q to remain, list after=\n%s", foreignPath, listAfter)
	}
	// Foreign worktree's HEAD must now be detached (the branch has been
	// released from there). The branch is then re-created at the
	// canonical path via `git worktree add -b <branch>` below, so we
	// assert the foreign's HEAD is detached rather than asserting the
	// branch is gone from the repo.
	detachedCmd := exec.Command("git", "symbolic-ref", "--quiet", "HEAD")
	detachedCmd.Dir = foreignPath
	detachedOut, _ := detachedCmd.CombinedOutput()
	if strings.TrimSpace(string(detachedOut)) != "" {
		t.Errorf("expected foreign worktree HEAD to be detached after recovery, got %q", strings.TrimSpace(string(detachedOut)))
	}
}

func TestStrandedWorktree_ResolvesRelativeWorktreeBase(t *testing.T) {
	// The StrandedWorktree helper resolves a relative worktreeBase
	// against repoPath internally, so callers can pass the configured
	// (typically relative) WorktreeDir directly. Without this, the
	// stranded-worktree recovery in WorktreeSandbox.Start silently
	// never fires in default deployments where the configured
	// WorktreeDir is relative (`.sandman/worktrees`).
	dir := t.TempDir()
	initGitRepo(t, dir)

	worktreeBase := ".sandman/worktrees"
	if err := os.MkdirAll(filepath.Join(dir, worktreeBase), 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	const expected = "907-foo"
	const actual = "42-other-branch"
	runGit(t, dir, "branch", expected)
	runGit(t, dir, "branch", actual)
	strandedPath := addStrandedWorktree(t, dir, filepath.Join(dir, worktreeBase), expected, actual)

	info, stranded := StrandedWorktree(dir, worktreeBase, expected)
	if !stranded {
		t.Fatalf("expected stranded=true for relative worktreeBase, got info=%+v", info)
	}
	if info.Path != strandedPath {
		t.Errorf("Path: got %q, want %q", info.Path, strandedPath)
	}
}

// An override start on a parent that is on the branch detaches the parent and
// reuses the branch (PR #2377). Deleting and re-creating the branch would open
// a window in which another worktree can lose it. Git drops the reflog of a
// branch it deletes, so the entries from before the start prove that nothing
// did.
func TestWorktreeSandbox_OverrideStartReusesTheBranchTheParentHolds(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	const branch = "42-fix-bug"
	runGit(t, dir, "checkout", "-b", branch)
	commitGitFile(t, dir, "work.txt", "work\n", "work on the branch")
	tip := runGit(t, dir, "rev-parse", branch)
	history := runGit(t, dir, "reflog", "show", "--format=%H %gs", branch)

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")

	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start with override on parent holding the branch should succeed via reuse: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	if got := runGit(t, dir, "rev-parse", branch); got != tip {
		t.Errorf("branch tip = %s, want %s", got, tip)
	}
	if got := runGit(t, dir, "reflog", "show", "--format=%H %gs", branch); !strings.HasSuffix(got, history) {
		t.Errorf("the branch was deleted and re-created; reflog:\n%s\nwant it to end with:\n%s", got, history)
	}
	if head := strings.TrimSpace(runGit(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); head != "HEAD" {
		t.Errorf("parent HEAD = %s, want it detached", head)
	}
	if head := strings.TrimSpace(runGit(t, s.WorkDir(), "rev-parse", "--abbrev-ref", "HEAD")); head != branch {
		t.Errorf("worktree HEAD = %s, want %s", head, branch)
	}
}

func TestWorktreeSandbox_StartReattachesPrunableWorktree_DirIntact(t *testing.T) {
	// A worktree exists and is registered, but its .git gitlink points to a
	// non-existent gitdir, making it show as "prunable" in git worktree list.
	// Start() must detect the prunable registration, prune it, re-register the
	// existing directory (no -b flag), preserve content, and return success.
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	branchTipBefore := runGit(t, dir, "rev-parse", "refs/heads/"+branch)

	uncommittedPath := filepath.Join(s1.WorkDir(), "uncommitted.txt")
	if err := os.WriteFile(uncommittedPath, []byte("work in progress\n"), 0644); err != nil {
		t.Fatalf("write uncommitted file: %v", err)
	}

	gitPath := filepath.Join(s1.WorkDir(), ".git")
	if err := os.WriteFile(gitPath, []byte("gitdir: /tmp/nonexistent-worktree-gitdir\n"), 0644); err != nil {
		t.Fatalf("corrupt .git file: %v", err)
	}

	if _, reclaimable := ReclaimableWorktree(dir, worktreeBase, branch); !reclaimable {
		t.Fatalf("expected ReclaimableWorktree to return true after gitlink corruption")
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("Start() should reattach prunable worktree, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, branch)
	})

	if _, err := os.Stat(filepath.Join(s2.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in reattached worktree, got err=%v", err)
	}

	if _, err := os.Stat(uncommittedPath); err != nil {
		t.Errorf("expected uncommitted.txt to be preserved in reattached worktree, got err=%v", err)
	}

	branchTipAfter := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
	if branchTipAfter != branchTipBefore {
		t.Errorf("branch tip changed: before=%q, after=%q", branchTipBefore, branchTipAfter)
	}

	revParse := exec.Command("git", "rev-parse", "--git-dir")
	revParse.Dir = s2.WorkDir()
	if out, err := revParse.CombinedOutput(); err != nil {
		t.Fatalf("worktree dir is not a real git worktree: %v: %s", err, out)
	}
}

func TestWorktreeSandbox_StartReattachesPrunableWorktree_DirGone(t *testing.T) {
	// A worktree registration exists (prunable due to broken gitlink) but the
	// worktree directory itself has been deleted from disk. Start() must
	// detect the prunable registration, prune it, and create a fresh worktree
	// on the existing branch tip. No error, branch tip preserved.
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	branchTipBefore := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
	worktreePath := s1.WorkDir()

	gitPath := filepath.Join(worktreePath, ".git")
	if err := os.WriteFile(gitPath, []byte("gitdir: /tmp/nonexistent-worktree-gitdir\n"), 0644); err != nil {
		t.Fatalf("corrupt .git file: %v", err)
	}

	if _, reclaimable := ReclaimableWorktree(dir, worktreeBase, branch); !reclaimable {
		t.Fatalf("expected ReclaimableWorktree to return true after gitlink corruption")
	}

	if err := os.RemoveAll(worktreePath); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("Start() should recreate prunable worktree with dir gone, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, branch)
	})

	if _, err := os.Stat(filepath.Join(s2.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in recreated worktree, got err=%v", err)
	}

	branchTipAfter := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
	if branchTipAfter != branchTipBefore {
		t.Errorf("branch tip changed: before=%q, after=%q", branchTipBefore, branchTipAfter)
	}

	revParse := exec.Command("git", "rev-parse", "--git-dir")
	revParse.Dir = s2.WorkDir()
	if out, err := revParse.CombinedOutput(); err != nil {
		t.Fatalf("worktree dir is not a real git worktree: %v: %s", err, out)
	}
}

func TestWorktreeSandbox_StartSkipsPrunableReattachWhenReconcileDisabled(t *testing.T) {
	// A worktree exists and is registered, but its .git gitlink points to a
	// non-existent gitdir, making it show as "prunable" in git worktree list.
	// With SandboxStart{StrandedReconcile: false}, Start() must NOT attempt
	// reattach; instead it must fall through to the "branch already exists"
	// error, preserving the fail-loudly contract for operators who pass
	// --no-reconcile-stranded.
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}
	t.Cleanup(func() {
		s1.Stop()
		removeBranch(t, dir, branch)
	})

	gitPath := filepath.Join(s1.WorkDir(), ".git")
	if err := os.WriteFile(gitPath, []byte("gitdir: /tmp/nonexistent-worktree-gitdir\n"), 0644); err != nil {
		t.Fatalf("corrupt .git file: %v", err)
	}

	if _, reclaimable := ReclaimableWorktree(dir, worktreeBase, branch); !reclaimable {
		t.Fatalf("expected ReclaimableWorktree to return true after gitlink corruption")
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	err := s2.Start(SandboxStart{StrandedReconcile: false})
	if err == nil {
		t.Fatal("expected error when reconcile is disabled and worktree is prunable")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("expected 'already exists' error, got: %v", err)
	}
}

// TestReleaseBranchInWorktree_NoOpOnMissingPath pins acceptance criterion
// #8: a missing path is a no-op (returns nil, writes nothing). This is
// the safety guarantee that lets the recovery code call the helper
// without checking whether a foreign worktree directory still exists.
func TestReleaseBranchInWorktree_NoOpOnMissingPath(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist")

	if err := ReleaseBranchInWorktree(missing); err != nil {
		t.Fatalf("expected nil for missing path, got: %v", err)
	}

	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("expected missing path to remain non-existent, got err=%v", err)
	}
}

// TestReleaseBranchInWorktree_DetachesBranchWithoutRemovingWorktree
// pins the core behaviour: calling ReleaseBranchInWorktree detaches
// the worktree's HEAD so `git branch -D` becomes legal from the main
// repo, while leaving the worktree directory, `.git` gitlink, and
// `.git/worktrees/<dir>` registration intact.
func TestReleaseBranchInWorktree_DetachesBranchWithoutRemovingWorktree(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	const branch = "2187-release-target"
	runGit(t, repoDir, "branch", branch)

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}
	wtPath := filepath.Join(worktreeBase, "foreign-2187-review")
	runGit(t, repoDir, "worktree", "add", wtPath, branch)

	listBefore := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(listBefore, wtPath) {
		t.Fatalf("precondition: expected worktree list to include %q, got:\n%s", wtPath, listBefore)
	}

	if err := ReleaseBranchInWorktree(wtPath); err != nil {
		t.Fatalf("ReleaseBranchInWorktree failed: %v", err)
	}

	if _, err := os.Stat(wtPath); err != nil {
		t.Errorf("expected worktree directory to remain at %q, got: %v", wtPath, err)
	}

	listAfter := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(listAfter, wtPath) {
		t.Errorf("expected worktree registration at %q to remain, list after=\n%s", wtPath, listAfter)
	}

	detachedCmd := exec.Command("git", "symbolic-ref", "--quiet", "HEAD")
	detachedCmd.Dir = wtPath
	detachedOut, _ := detachedCmd.CombinedOutput()
	if strings.TrimSpace(string(detachedOut)) != "" {
		t.Errorf("expected HEAD to be detached after release, got %q", strings.TrimSpace(string(detachedOut)))
	}

	deleteCmd := exec.Command("git", "branch", "-D", branch)
	deleteCmd.Dir = repoDir
	if out, err := deleteCmd.CombinedOutput(); err != nil {
		t.Errorf("expected `git branch -D %s` to succeed after release, got: %v\n%s", branch, err, out)
	}
}

// TestWorktreeSandbox_OverrideDoesNotDeleteForeignLiveWorktree pins
// acceptance criterion #5 from issue #2187: a foreign live worktree
// that holds the target branch on a NON-canonical path must NOT be
// deleted by `WorktreeSandbox.Start(override)`. Only the branch needs
// to be released from the foreign (via detached HEAD) so the canonical
// worktree can be created.
func TestWorktreeSandbox_OverrideDoesNotDeleteForeignLiveWorktree(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	const branch = "2187-foreign-live"
	runGit(t, repoDir, "branch", branch)

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	// Foreign live worktree at non-canonical path, holds the branch.
	foreignPath := filepath.Join(worktreeBase, "review-2187-foreign-live")
	runGit(t, repoDir, "worktree", "add", foreignPath, branch)

	// Capture foreign worktree state to confirm it survives Start.
	listBefore := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(listBefore, foreignPath) {
		t.Fatalf("precondition: foreign worktree at %q must be registered, list=\n%s", foreignPath, listBefore)
	}

	// Override Start — this is the recovery path that previously
	// destroyed the foreign worktree via `git worktree remove --force`.
	sb := NewWorktreeSandbox(repoDir, worktreeBase, branch, "main")
	if err := sb.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start with override failed: %v", err)
	}
	t.Cleanup(func() {
		sb.Stop()
		removeBranch(t, repoDir, branch)
	})

	// 1. Foreign worktree directory MUST still exist.
	if _, err := os.Stat(foreignPath); err != nil {
		t.Errorf("foreign worktree at %q must still exist after Start, got: %v", foreignPath, err)
	}

	// 2. Foreign worktree .git gitlink MUST still point to a valid dir.
	gitPath := filepath.Join(foreignPath, ".git")
	data, err := os.ReadFile(gitPath)
	if err != nil {
		t.Errorf("foreign worktree .git gitlink must still be readable at %q, got: %v", gitPath, err)
	}
	if !strings.HasPrefix(string(data), "gitdir: ") {
		t.Errorf("foreign worktree .git content unexpected: %q", string(data))
	}

	// 3. Foreign worktree registration MUST still exist in
	// .git/worktrees/<dir>.
	wtName := filepath.Base(foreignPath)
	regPath := filepath.Join(repoDir, ".git", "worktrees", wtName)
	if _, err := os.Stat(regPath); err != nil {
		t.Errorf("foreign worktree registration at %q must still exist, got: %v", regPath, err)
	}

	// 4. HEAD in foreign worktree MUST now be detached.
	detachedCmd := exec.Command("git", "symbolic-ref", "--quiet", "HEAD")
	detachedCmd.Dir = foreignPath
	detachedOut, _ := detachedCmd.CombinedOutput()
	if strings.TrimSpace(string(detachedOut)) != "" {
		t.Errorf("expected foreign worktree HEAD to be detached, got %q", strings.TrimSpace(string(detachedOut)))
	}
}

// TestWorktreeSandbox_OverrideDoesNotPruneUnrelatedWorktrees pins
// acceptance criterion #6: a foreign worktree that holds a DIFFERENT
// branch from `s.branch` must be left completely untouched by the
// override recovery path. No reattach, no prune, no removal.
// TestWorktreeSandbox_OverrideForeignReleaseFailed_ParentHEADPreserved
// pins the failed-release fallback added in response to PR #2377
// review feedback. When the foreign-worktree release in Start() fails
// (e.g. because the foreign's `.git` gitlink was corrupted out-of-band),
// the subsequent `git branch -D` retry fails with "checked out at"
// and the recovery loop falls through to `defaultReconcileStrandedBranch`.
// The parent-HEAD guard inside that seam must then refuse to detach the
// parent and refuse to drop the ref — even though the foreign still
// holds the branch — so the operator's working-tree commit is preserved
// and the foreign worktree's symbolic HEAD does not dangle.
//
// Regression test for the safety contract pinned in the PR #2377 review.
func TestWorktreeSandbox_OverrideForeignReleaseFailed_ParentHEADPreserved(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	const branch = "2377-failed-release"
	runGit(t, repoDir, "branch", branch)

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	// Foreign worktree at a non-canonical path, holding the branch.
	foreignPath := filepath.Join(worktreeBase, "review-2377-foreign")
	runGit(t, repoDir, "worktree", "add", foreignPath, branch)

	// Sabotage the foreign worktree's .git gitlink so the
	// `git -C <foreignPath> checkout --detach` call inside
	// ReleaseBranchInWorktree cannot reach the foreign worktree's
	// gitdir. The foreign worktree registration under
	// `.git/worktrees/<name>` is left intact, so `ForeignStrandedWorktree`
	// still detects the holder — but the release fails when called.
	gitlinkPath := filepath.Join(foreignPath, ".git")
	if err := os.WriteFile(gitlinkPath, []byte("gitdir: /tmp/sandman-nonexistent-gitdir-2377\n"), 0644); err != nil {
		t.Fatalf("sabotage foreign .git: %v", err)
	}
	t.Cleanup(func() {
		// Restore the gitlink so worktree cleanup can find the gitdir.
		_ = os.RemoveAll(repoDir)
	})

	// Sanity: ForeignStrandedWorktree still detects the foreign.
	info, ok := ForeignStrandedWorktree(repoDir, worktreeBase, branch)
	if !ok {
		t.Fatalf("precondition: expected ForeignStrandedWorktree to detect the foreign at %q, got info=%+v", foreignPath, info)
	}

	parentCommitBefore := runGit(t, repoDir, "rev-parse", "HEAD")

	// Sanity: the parent's symbolic HEAD must point to refs/heads/main,
	// not refs/heads/<branch>. If it did point to <branch>, the
	// recovery would correctly fire the parent-HEAD guard for a
	// different reason (parent HEAD matches target) and the test
	// would not exercise the "foreign holder race" path.
	symRefCmd := exec.Command("git", "-C", repoDir, "symbolic-ref", "--quiet", "HEAD")
	symRefOut, _ := symRefCmd.CombinedOutput()
	if strings.TrimSpace(string(symRefOut)) != "refs/heads/main" {
		t.Fatalf("precondition: parent repo HEAD should be refs/heads/main, got %q", strings.TrimSpace(string(symRefOut)))
	}

	sb := NewWorktreeSandbox(repoDir, worktreeBase, branch, "main")
	_ = sb.Start(SandboxStart{Override: true, StrandedReconcile: true})

	// Regardless of whether Start() ultimately succeeds or fails
	// (the foreign still holds the branch, so `git branch -D` and
	// `git worktree add` may both fail), the parent HEAD commit
	// must NOT have been mutated.
	parentCommitAfter := runGit(t, repoDir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved despite failed-release fallback: before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}
}

func TestWorktreeSandbox_OverrideDoesNotPruneUnrelatedWorktrees(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	runGit(t, repoDir, "branch", "2187-target")
	runGit(t, repoDir, "branch", "2187-unrelated")

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	// Foreign worktree on an UNRELATED branch at non-canonical path.
	foreignPath := filepath.Join(worktreeBase, "review-2187-unrelated")
	runGit(t, repoDir, "worktree", "add", foreignPath, "2187-unrelated")

	beforeDirInfo, err := os.Stat(foreignPath)
	if err != nil {
		t.Fatalf("foreign path missing: %v", err)
	}
	beforeList := runGit(t, repoDir, "worktree", "list", "--porcelain")
	beforeBranch := runGit(t, foreignPath, "symbolic-ref", "HEAD")

	// Override Start on the TARGET branch. The unrelated foreign
	// worktree must be invisible to the recovery logic.
	sb := NewWorktreeSandbox(repoDir, worktreeBase, "2187-target", "main")
	if err := sb.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start with override failed: %v", err)
	}
	t.Cleanup(func() {
		sb.Stop()
		// Tear down the unrelated foreign worktree before removing
		// its branch.
		wtCmd := exec.Command("git", "worktree", "remove", "--force", foreignPath)
		wtCmd.Dir = repoDir
		_, _ = wtCmd.CombinedOutput()
		removeBranch(t, repoDir, "2187-target")
		removeBranch(t, repoDir, "2187-unrelated")
	})

	// Foreign worktree directory MUST be unchanged (mtime preserved).
	afterDirInfo, err := os.Stat(foreignPath)
	if err != nil {
		t.Fatalf("foreign worktree disappeared: %v", err)
	}
	if beforeDirInfo.ModTime() != afterDirInfo.ModTime() {
		t.Errorf("foreign worktree mtime changed: before=%v after=%v", beforeDirInfo.ModTime(), afterDirInfo.ModTime())
	}

	// Foreign worktree registration MUST be in the worktree list.
	afterList := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(afterList, foreignPath) {
		t.Errorf("foreign worktree at %q was removed from list:\nbefore:\n%s\nafter:\n%s", foreignPath, beforeList, afterList)
	}

	// HEAD ref MUST be unchanged.
	afterBranch := runGit(t, foreignPath, "symbolic-ref", "HEAD")
	if beforeBranch != afterBranch {
		t.Errorf("foreign worktree HEAD changed: before=%q after=%q", beforeBranch, afterBranch)
	}
}

// TestWorktreeSandbox_ParallelStartsDoNotDestroyEachOther pins the
// regression guard for issue #2187: two parallel `WorktreeSandbox.Start`
// cycles on different branches in the same repo must not destroy each
// other's `.git/worktrees/<otherBranch>` registration. This is the
// behavioural contract that protects batch `260713123820-89cd-2165+11`
// and similar from the prunable-entry symptom.
func TestWorktreeSandbox_ParallelStartsDoNotDestroyEachOther(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir)

	const branchA = "2187-parallel-a"
	const branchB = "2187-parallel-b"
	runGit(t, repoDir, "branch", branchA)
	runGit(t, repoDir, "branch", branchB)

	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")

	// Run A's Start on branchA with override. Assert worktree A is
	// registered, then immediately run B's Start on branchB with
	// override. Neither run should remove the other's registration.
	sbA := NewWorktreeSandbox(repoDir, worktreeBase, branchA, "main")
	if err := sbA.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start A failed: %v", err)
	}

	wtAPath := sbA.WorkDir()
	if _, err := os.Stat(filepath.Join(repoDir, ".git", "worktrees", filepath.Base(wtAPath))); err != nil {
		t.Fatalf("expected A registration to exist after A.Start, got: %v", err)
	}

	sbB := NewWorktreeSandbox(repoDir, worktreeBase, branchB, "main")
	if err := sbB.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start B failed: %v", err)
	}

	wtBPath := sbB.WorkDir()

	// A's registration must still be present after B's Start.
	if _, err := os.Stat(filepath.Join(repoDir, ".git", "worktrees", filepath.Base(wtAPath))); err != nil {
		t.Errorf("expected A registration at .git/worktrees/%s to survive B.Start, got: %v",
			filepath.Base(wtAPath), err)
	}
	// B's registration must be present after B's Start.
	if _, err := os.Stat(filepath.Join(repoDir, ".git", "worktrees", filepath.Base(wtBPath))); err != nil {
		t.Errorf("expected B registration at .git/worktrees/%s after B.Start, got: %v",
			filepath.Base(wtBPath), err)
	}

	// A's worktree HEAD must still point at branchA.
	listAll := runGit(t, repoDir, "worktree", "list", "--porcelain")
	if !strings.Contains(listAll, branchA) || !strings.Contains(listAll, branchB) {
		t.Errorf("expected both branchA and branchB in worktree list, got:\n%s", listAll)
	}
}

func TestRemoveWorktreeRegistration_MatchesStoredPath(t *testing.T) {
	repoDir := t.TempDir()
	registrations := filepath.Join(repoDir, ".git", "worktrees")
	if err := os.MkdirAll(registrations, 0755); err != nil {
		t.Fatal(err)
	}

	sibling := filepath.Join(repoDir, ".sandman", "worktrees", "topic")
	target := filepath.Join(repoDir, ".sandman", "worktrees", "operator", "topic")
	for name, worktreePath := range map[string]string{
		"topic":  sibling,
		"topic1": target,
	} {
		registration := filepath.Join(registrations, name)
		if err := os.Mkdir(registration, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(registration, "gitdir"), []byte(filepath.Join(worktreePath, ".git")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := RemoveWorktreeRegistration(repoDir, target); err != nil {
		t.Fatalf("RemoveWorktreeRegistration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(registrations, "topic1")); !os.IsNotExist(err) {
		t.Fatalf("target registration still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(registrations, "topic")); err != nil {
		t.Fatalf("sibling registration was removed: %v", err)
	}
}

// TestWorktreeSandbox_ContinueNormalizesWorkspaceGitlink pins behavior 1 of
// issue #2189: when a preserved worktree's `.git` file points at a
// `/workspace/...` gitdir (left over from a container attempt that exited
// before its RestoreHostPaths ran), a continue-mode Start() must rewrite
// the pointer back to the host-visible gitdir before any other validation.
func TestWorktreeSandbox_ContinueNormalizesWorkspaceGitlink(t *testing.T) {
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}
	t.Cleanup(func() {
		s1.Stop()
		removeBranch(t, dir, branch)
	})

	absRepo, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve repo path: %v", err)
	}
	worktreePath := s1.WorkDir()
	worktreeDirName := filepath.Base(worktreePath)
	containerGitdir := "/workspace/.git/worktrees/" + worktreeDirName
	hostGitdir := filepath.Join(absRepo, ".git", "worktrees", worktreeDirName)

	gitlinkPath := filepath.Join(worktreePath, ".git")
	if err := os.WriteFile(gitlinkPath, []byte("gitdir: "+containerGitdir+"\n"), 0644); err != nil {
		t.Fatalf("rewrite .git to container-visible path: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true, Continue: true}); err != nil {
		t.Fatalf("continue-mode Start() should normalize and succeed, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
	})

	rewritten, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("read .git after continue Start: %v", err)
	}
	if !strings.Contains(string(rewritten), hostGitdir) {
		t.Errorf("expected .git to point at host gitdir %q, got %q", hostGitdir, string(rewritten))
	}
	if strings.Contains(string(rewritten), "/workspace") {
		t.Errorf("expected .git to no longer contain /workspace, got %q", string(rewritten))
	}
}

// TestWorktreeSandbox_ContinueReusesPreservedWorktree pins behavior 2 of
// issue #2189: when normalization succeeds, the continue-mode Start() must
// reuse the existing worktree and branch without deleting the branch,
// removing the worktree, pruning sibling registrations, or recreating the
// worktree directory. A marker file written into the worktree before the
// second Start() must survive untouched.
func TestWorktreeSandbox_ContinueReusesPreservedWorktree(t *testing.T) {
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	branchTipBefore := runGit(t, dir, "rev-parse", "refs/heads/"+branch)

	markerPath := filepath.Join(s1.WorkDir(), "preserved-marker.txt")
	if err := os.WriteFile(markerPath, []byte("untouched\n"), 0644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	worktreeDirName := filepath.Base(s1.WorkDir())
	containerGitdir := "/workspace/.git/worktrees/" + worktreeDirName
	if err := os.WriteFile(filepath.Join(s1.WorkDir(), ".git"), []byte("gitdir: "+containerGitdir+"\n"), 0644); err != nil {
		t.Fatalf("rewrite .git to /workspace: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true, Continue: true}); err != nil {
		t.Fatalf("continue-mode Start() should reuse preserved worktree, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, branch)
	})

	if s2.WorkDir() != s1.WorkDir() {
		t.Errorf("expected reused workdir %q, got %q", s1.WorkDir(), s2.WorkDir())
	}

	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("expected preserved marker to survive, got: %v", err)
	}
	if string(data) != "untouched\n" {
		t.Errorf("expected marker contents untouched, got %q", string(data))
	}

	branchTipAfter := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
	if branchTipAfter != branchTipBefore {
		t.Errorf("expected branch tip unchanged (%q), got %q", branchTipBefore, branchTipAfter)
	}

	if _, err := os.Stat(filepath.Join(s2.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt from preserved worktree, got: %v", err)
	}

	if _, reclaimable := ReclaimableWorktree(dir, worktreeBase, branch); !reclaimable {
		t.Error("expected preserved worktree to remain registered after reuse")
	}
}

// TestWorktreeSandbox_ContinueIsIdempotentOnHostVisibleGitlink pins behavior 4
// of issue #2189: a continue-mode run whose preserved worktree already has a
// host-visible `.git` pointer must not modify the file. The test must drive
// WorktreeSandbox.Start(SandboxStart{Continue: true}) (not call the free
// function directly) so the assertion proves Start()'s routing is idempotent.
func TestWorktreeSandbox_ContinueIsIdempotentOnHostVisibleGitlink(t *testing.T) {
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}
	t.Cleanup(func() {
		s1.Stop()
		removeBranch(t, dir, branch)
	})

	gitlinkPath := filepath.Join(s1.WorkDir(), ".git")
	beforeBytes, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("read .git: %v", err)
	}
	beforeInfo, err := os.Stat(gitlinkPath)
	if err != nil {
		t.Fatalf("stat .git: %v", err)
	}
	beforeMtime := beforeInfo.ModTime()

	time.Sleep(20 * time.Millisecond)

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true, Continue: true}); err != nil {
		t.Fatalf("continue-mode Start() with host-visible pointer should succeed, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
	})

	afterBytes, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("read .git after Start: %v", err)
	}
	if string(beforeBytes) != string(afterBytes) {
		t.Errorf("expected .git bytes unchanged, before=%q after=%q", string(beforeBytes), string(afterBytes))
	}
	afterInfo, err := os.Stat(gitlinkPath)
	if err != nil {
		t.Fatalf("stat .git after Start: %v", err)
	}
	if !afterInfo.ModTime().Equal(beforeMtime) {
		t.Errorf("expected .git mtime unchanged, before=%v after=%v", beforeMtime, afterInfo.ModTime())
	}
}

// TestWorktreeSandbox_ContinueRecoversFromCrashedContainerAttempt reproduces
// the exact sequence observed for issues #2186 / #2187: a container attempt
// rewrote the worktree's .git pointer to /workspace/... and exited before
// its RestoreHostPaths ran. The next --continue run must reuse the existing
// worktree and branch without invoking git branch -D, git worktree remove,
// git worktree prune, or recreating the worktree directory.
//
// This is the end-to-end regression for behavior 6 of issue #2189.
func TestWorktreeSandbox_ContinueRecoversFromCrashedContainerAttempt(t *testing.T) {
	dir := t.TempDir()
	initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	branch := "42-fix-bug"

	s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create initial worktree: %v", err)
	}

	branchTipBefore := runGit(t, dir, "rev-parse", "refs/heads/"+branch)

	markerPath := filepath.Join(s1.WorkDir(), "agent-marker.txt")
	if err := os.WriteFile(markerPath, []byte("agent was here\n"), 0644); err != nil {
		t.Fatalf("write agent marker: %v", err)
	}

	absRepo, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve repo path: %v", err)
	}
	worktreeDirName := filepath.Base(s1.WorkDir())
	containerGitdir := "/workspace/.git/worktrees/" + worktreeDirName
	hostGitdir := filepath.Join(absRepo, ".git", "worktrees", worktreeDirName)

	gitlinkPath := filepath.Join(s1.WorkDir(), ".git")
	if err := os.WriteFile(gitlinkPath, []byte("gitdir: "+containerGitdir+"\n"), 0644); err != nil {
		t.Fatalf("simulate crashed container rewrite of .git: %v", err)
	}

	s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s2.Start(SandboxStart{StrandedReconcile: true, Continue: true}); err != nil {
		t.Fatalf("--continue Start() after crashed container must reuse worktree, got: %v", err)
	}
	t.Cleanup(func() {
		s2.Stop()
		removeBranch(t, dir, branch)
	})

	if s2.WorkDir() != s1.WorkDir() {
		t.Errorf("expected reused workdir %q, got %q", s1.WorkDir(), s2.WorkDir())
	}

	afterGitlink, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("read .git after --continue: %v", err)
	}
	if !strings.Contains(string(afterGitlink), hostGitdir) {
		t.Errorf("expected .git to point at host gitdir %q after --continue, got %q", hostGitdir, string(afterGitlink))
	}
	if strings.Contains(string(afterGitlink), "/workspace") {
		t.Errorf("expected .git to no longer reference /workspace after --continue, got %q", string(afterGitlink))
	}

	markerData, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("expected agent marker to survive --continue, got: %v", err)
	}
	if string(markerData) != "agent was here\n" {
		t.Errorf("expected agent marker contents untouched, got %q", string(markerData))
	}

	branchTipAfter := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
	if branchTipAfter != branchTipBefore {
		t.Errorf("expected branch tip unchanged after --continue, before=%q after=%q", branchTipBefore, branchTipAfter)
	}

	listOutput := runGit(t, dir, "worktree", "list", "--porcelain")
	resolvedWorkDir, err := filepath.EvalSymlinks(s1.WorkDir())
	if err != nil {
		resolvedWorkDir = s1.WorkDir()
	}
	if !strings.Contains(listOutput, "worktree "+resolvedWorkDir) && !strings.Contains(listOutput, "worktree "+s1.WorkDir()) {
		t.Errorf("expected exactly one worktree entry for %q (or its symlink-resolved form %q) in porcelain, got:\n%s", s1.WorkDir(), resolvedWorkDir, listOutput)
	}
}

// TestWorktreeSandbox_ContinueReturnsTargetedErrorOnUncontinuableState pins
// behavior 3 of issue #2189: when normalization succeeds but the preserved
// worktree is uncontinuable, continue-mode Start() must return a targeted
// error before running any destructive reconciliation. --override remains
// the only recovery mode that bypasses the early return.
func TestWorktreeSandbox_ContinueReturnsTargetedErrorOnUncontinuableState(t *testing.T) {
	cases := []struct {
		name          string
		setup         func(t *testing.T, dir, worktreePath string)
		wantErrSubstr string
	}{
		{
			name: "missing registration",
			setup: func(t *testing.T, dir, worktreePath string) {
				name := filepath.Base(worktreePath)
				if err := os.RemoveAll(filepath.Join(dir, ".git", "worktrees", name)); err != nil {
					t.Fatalf("remove registration: %v", err)
				}
			},
			wantErrSubstr: "no live registration",
		},
		{
			name: "detached HEAD",
			setup: func(t *testing.T, dir, worktreePath string) {
				runGit(t, worktreePath, "checkout", "--detach")
			},
			wantErrSubstr: "detached HEAD",
		},
		{
			name: "wrong branch",
			setup: func(t *testing.T, dir, worktreePath string) {
				runGit(t, worktreePath, "checkout", "-b", "other-branch")
			},
			wantErrSubstr: "is checked out on branch \"other-branch\"",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			initGitRepoWithRemote(t, dir)
			commitGitFile(t, dir, "tracked.txt", "base\n", "base")
			runGit(t, dir, "push", "origin", "main")

			worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
			branch := "42-fix-bug"

			s1 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
			if err := s1.Start(SandboxStart{StrandedReconcile: true}); err != nil {
				t.Fatalf("create initial worktree: %v", err)
			}

			branchTipBefore := runGit(t, dir, "rev-parse", "refs/heads/"+branch)

			tc.setup(t, dir, s1.WorkDir())

			worktreeDirName := filepath.Base(s1.WorkDir())
			containerGitdir := "/workspace/.git/worktrees/" + worktreeDirName
			if err := os.WriteFile(filepath.Join(s1.WorkDir(), ".git"), []byte("gitdir: "+containerGitdir+"\n"), 0644); err != nil {
				t.Fatalf("rewrite .git to /workspace: %v", err)
			}

			s2 := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
			err := s2.Start(SandboxStart{StrandedReconcile: true, Continue: true})
			if err == nil {
				t.Fatalf("expected targeted error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("expected error to contain %q, got %q", tc.wantErrSubstr, err.Error())
			}

			branchTipAfter := runGit(t, dir, "rev-parse", "refs/heads/"+branch)
			if branchTipAfter != branchTipBefore {
				t.Errorf("expected branch tip unchanged in %s case (%q), got %q", tc.name, branchTipBefore, branchTipAfter)
			}

			t.Cleanup(func() {
				s1.Stop()
				removeBranch(t, dir, branch)
				removeBranch(t, dir, "other-branch")
			})
		})
	}
}

// TestWorktreeSandbox_StartPreservesMainRepoBranch pins the contract
// that WorktreeSandbox.Start MUST NOT silently switch the operator's
// working copy to a different branch. The stranded-reconcile flow used
// to recover a "branch checked out in the main repo" state by
// force-checking out the source branch in the parent repo
// (defaultReconcileStrandedBranch in worktree.go). That side effect
// was hostile to operators who keep their own working copy on a
// feature branch while orchestrating runs from the same checkout — the
// run silently moved their HEAD to the source branch underneath them.
//
// The fix replaces the in-parent-repo `git checkout -f <sourceBranch>`
// step with `git checkout --detach` followed by
// `git branch -D <branch>` (which re-checks worktree holders atomically
// with the delete). The working tree contents are untouched; the
// operator's view of their files does not change. The branch is
// re-used later in Start() by `git worktree add -f <path> <branch>`,
// so the operator can `git checkout
// <branch>` again from the detached HEAD to recover their branch.
// The test asserts three invariants:
//   - The parent repo's working-tree commit (HEAD's target) is
//     unchanged across Start().
//   - The parent's working-tree file set is unchanged.
//   - The parent repo is NOT checked out on the source branch after
//     Start() (this was the buggy behaviour we are fixing).
func TestWorktreeSandbox_StartPreservesMainRepoBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}
	branch := "42-fix-bug"

	// The operator has the parent repo checked out on the issue branch
	// (e.g. they were inspecting the branch in their editor before
	// triggering --override). This is the state that previously
	// triggered the "force checkout sourceBranch in main repo" path.
	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", branch)

	// Snapshot the parent's HEAD commit so we can prove the working
	// tree was not moved to a different commit.
	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")
	parentHeadRefBefore := strings.TrimSpace(runGit(t, dir, "symbolic-ref", "--quiet", "HEAD"))
	if parentHeadRefBefore != "refs/heads/"+branch {
		t.Fatalf("precondition: parent repo HEAD should be %q, got %q", branch, parentHeadRefBefore)
	}

	// Record the working-tree file set. The fix must not delete or
	// rewrite these files as part of detaching HEAD.
	trackedBytesBefore, err := os.ReadFile(filepath.Join(dir, "tracked.txt"))
	if err != nil {
		t.Fatalf("read tracked.txt before Start: %v", err)
	}

	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start() should succeed without mutating the parent repo's HEAD, got: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit changed during Start(): before=%q after=%q (operator's working copy was moved to a different commit)",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}

	// The parent repo should NOT have been moved to the source branch
	// (the buggy behaviour we are fixing). `git symbolic-ref` exits
	// non-zero on a detached HEAD, so use exec.Command directly.
	symRefCmd := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
	symRefOut, _ := symRefCmd.CombinedOutput()
	parentHeadRefAfter := strings.TrimSpace(string(symRefOut))
	if parentHeadRefAfter == "refs/heads/main" {
		t.Errorf("parent repo HEAD moved to source branch refs/heads/main — the buggy behaviour we are fixing")
	}

	trackedBytesAfter, err := os.ReadFile(filepath.Join(dir, "tracked.txt"))
	if err != nil {
		t.Fatalf("read tracked.txt after Start: %v", err)
	}
	if string(trackedBytesAfter) != string(trackedBytesBefore) {
		t.Errorf("parent repo working-tree contents changed during Start(): before=%q after=%q",
			string(trackedBytesBefore), string(trackedBytesAfter))
	}

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in worktree after recovery, got: %v", err)
	}
}

// TestWorktreeSandbox_StartPreservesMainRepoBranch_OnMainRepoBranch covers
// the inverse direction: the operator is on the source/base branch in the
// parent repo (the canonical `git status` state), and the issue branch
// exists as a stale ref that was never checked out anywhere. Start() must
// still not flip the parent repo onto the issue branch as a side effect of
// any recovery step.
func TestWorktreeSandbox_StartPreservesMainRepoBranch_OnMainRepoBranch(t *testing.T) {
	dir := t.TempDir()
	_ = initGitRepoWithRemote(t, dir)
	commitGitFile(t, dir, "tracked.txt", "base\n", "base")
	runGit(t, dir, "push", "origin", "main")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}
	branch := "42-fix-bug"

	// Parent repo is on main (the canonical operator state). The issue
	// branch exists as a stale ref from a prior run.
	runGit(t, dir, "branch", branch)

	parentHeadBefore := runGit(t, dir, "symbolic-ref", "HEAD")
	if strings.TrimSpace(parentHeadBefore) != "refs/heads/main" {
		t.Fatalf("precondition: parent repo HEAD should be refs/heads/main, got %q", parentHeadBefore)
	}

	s := NewWorktreeSandbox(dir, worktreeBase, branch, "main")
	if err := s.Start(SandboxStart{Override: true, StrandedReconcile: true}); err != nil {
		t.Fatalf("Start() should succeed, got: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		removeBranch(t, dir, branch)
	})

	parentHeadAfter := runGit(t, dir, "symbolic-ref", "HEAD")
	if strings.TrimSpace(parentHeadAfter) != "refs/heads/main" {
		t.Errorf("parent repo HEAD should remain on main, got %q (operator-facing worktree was mutated)", strings.TrimSpace(parentHeadAfter))
	}

	if _, err := os.Stat(filepath.Join(s.WorkDir(), "tracked.txt")); err != nil {
		t.Errorf("expected tracked.txt in worktree after Start(), got: %v", err)
	}
}

// TestDefaultReconcileStrandedBranch_RefusesWhenParentHEADMismatches pins
// the safety guard added in response to PR #2377 review feedback. When a
// foreign worktree holder race leaves the parent HEAD on a branch other
// than the target, the recovery loop must refuse to detach the parent
// (which would silently mutate the operator's HEAD) and refuse to drop
// the ref (which would leave the foreign worktree's symbolic HEAD
// dangling against a deleted ref).
func TestDefaultReconcileStrandedBranch_RefusesWhenParentHEADMismatches(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	const branch = "42-fix-bug"
	runGit(t, dir, "branch", branch)

	// Parent HEAD is on main (a foreign worktree is the simulated
	// holder — race condition). The branch ref exists but the parent
	// is on a different branch.
	parentHeadBefore := runGit(t, dir, "rev-parse", "HEAD")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	err := defaultReconcileStrandedBranch(dir, worktreeBase, branch, "main")
	if err == nil {
		t.Fatalf("expected defaultReconcileStrandedBranch to refuse when parent HEAD is %q and target branch is %q, got nil error", "refs/heads/main", branch)
	}
	if !strings.Contains(err.Error(), "main repo HEAD is") || !strings.Contains(err.Error(), "not the target branch") {
		t.Errorf("expected refusal-with-explanation error, got: %v", err)
	}

	// Parent HEAD commit must be unchanged after the refused call.
	parentHeadAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentHeadAfter) != strings.TrimSpace(parentHeadBefore) {
		t.Errorf("parent repo HEAD commit moved despite guard: before=%q after=%q",
			strings.TrimSpace(parentHeadBefore), strings.TrimSpace(parentHeadAfter))
	}

	// Branch ref must still exist (ref-drop was refused).
	revCmd := exec.Command("git", "-C", dir, "rev-parse", "--verify", "refs/heads/"+branch)
	if _, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("branch %q was dropped despite guard: %v", branch, err)
	}
}

// TestDefaultReconcileStrandedBranch_RefusesWhenParentHEADDetached pins
// the detached-HEAD guard added in response to PR #2377 review feedback.
// When the parent HEAD is already detached, we cannot tell whether the
// parent or a foreign worktree holds the branch, so the recovery loop
// must refuse to drop the ref (which would risk deleting a branch a
// foreign worktree still holds).
func TestDefaultReconcileStrandedBranch_RefusesWhenParentHEADDetached(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	const branch = "42-fix-bug"
	runGit(t, dir, "branch", branch)

	// Detach HEAD in the parent repo.
	runGit(t, dir, "checkout", "--detach")

	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	err := defaultReconcileStrandedBranch(dir, worktreeBase, branch, "main")
	if err == nil {
		t.Fatalf("expected defaultReconcileStrandedBranch to refuse when parent HEAD is detached, got nil error")
	}
	if !strings.Contains(err.Error(), "not a symbolic ref") {
		t.Errorf("expected refusal-with-explanation error, got: %v", err)
	}

	// Parent HEAD commit must be unchanged after the refused call.
	parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved despite guard: before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}

	// Branch ref must still exist (ref-drop was refused).
	revCmd := exec.Command("git", "-C", dir, "rev-parse", "--verify", "refs/heads/"+branch)
	if _, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("branch %q was dropped despite guard: %v", branch, err)
	}
}

// TestDefaultReconcileStrandedBranch_AcceptsForeignHolderAfterDetach pins
// the TOCTOU-race fix from PR #2377 review feedback. The recovery loop
// uses `git branch -D` (rather than raw `git update-ref -d`) after
// detaching the parent, so a sibling worktree that checks out the
// branch between the detach and the delete is preserved — `git branch
// -D` re-checks worktree holders atomically with the ref-drop.
//
// The test sets up the post-detach state directly (parent detached
// at the branch tip, foreign worktree holds the branch) and asserts
// that `git branch -D` from the parent fails with a worktree-holder
// error rather than silently dropping the ref. This is the safety
// guarantee the seam's `git branch -D` (rather than `git update-ref
// -d`) provides — if the test ever stops failing, the seam's safety
// guarantee is gone.
func TestDefaultReconcileStrandedBranch_AcceptsForeignHolderAfterDetach(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	const branch = "2377-toctou"
	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", branch)

	worktreeBase := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeBase, 0755); err != nil {
		t.Fatalf("mkdir worktreeBase: %v", err)
	}

	// Simulate the post-detach state: parent is detached at the
	// branch tip, and a foreign worktree now holds the branch.
	runGit(t, dir, "checkout", "--detach")
	foreignAbs := filepath.Join(dir, "foreign-toctou")
	if err := os.MkdirAll(foreignAbs, 0755); err != nil {
		t.Fatalf("mkdir foreign: %v", err)
	}
	addCmd := exec.Command("git", "worktree", "add", "--detach", foreignAbs, branch)
	addCmd.Dir = dir
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add (foreign): %v: %s", err, out)
	}
	symRefCmd := exec.Command("git", "symbolic-ref", "HEAD", "refs/heads/"+branch)
	symRefCmd.Dir = foreignAbs
	if out, err := symRefCmd.CombinedOutput(); err != nil {
		t.Fatalf("foreign symbolic-ref: %v: %s", err, out)
	}
	t.Cleanup(func() {
		exec.Command("git", "worktree", "remove", "--force", foreignAbs).Run()
	})

	// Now `git branch -D <branch>` from the parent cwd MUST fail
	// because the foreign worktree holds the branch. This is the
	// safety guarantee the seam's `git branch -D` (rather than
	// `git update-ref -d`) provides.
	delCmd := exec.Command("git", "branch", "-D", branch)
	delCmd.Dir = dir
	out, err := delCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected 'git branch -D' to fail when foreign worktree holds the branch (the safety guarantee the seam relies on); got success: %s", out)
	}
	if !isBranchCheckedOutError(out) {
		t.Errorf("expected 'checked out' error from 'git branch -D', got: %v: %s", err, out)
	}

	// Verify the foreign worktree's branch ref still resolves.
	revCmd := exec.Command("git", "-C", foreignAbs, "rev-parse", "--verify", "refs/heads/"+branch)
	if _, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("foreign worktree's branch ref was deleted out from under it: %v", err)
	}
}
