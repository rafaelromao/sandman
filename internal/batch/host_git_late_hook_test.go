package batch

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/sandbox"
)

// A command that switches branches or writes files can bring a hook into the
// configuration that hostgit could not see when it read the hook names. A Git
// process the command starts after that would run it, so the commands Sandman
// uses start none where an option can prevent it (issue #3139).

// writeLateHook writes a configuration file with a marker-writing hook to
// path and returns the marker's path. Nothing includes the file yet.
func writeLateHook(t *testing.T, path string) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "late-hook")
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "[hook \"late\"]\n\tcommand = " + hook + "\n\tevent = reference-transaction\n\tevent = pre-auto-gc\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return marker
}

// Without -q, checkout reports how the branch relates to its upstream once
// HEAD is on it. That reads the upstream commit, which a partial clone can
// lack, and the includes for the branch apply by then.
func TestReconcileWorktreeBranchRunsNoHookThatAppliesOnItsBranch(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	const branch = "42-fix-bug"
	_, repo, workDir, sb := stageReconcileWorktree(t, branch, "")
	upstream := newPartialCloneUpstream(t)
	runGit(t, repo, "remote", "set-url", "origin", "file://"+upstream)
	runGit(t, repo, "config", "branch."+branch+".remote", "origin")
	runGit(t, repo, "config", "branch."+branch+".merge", "refs/heads/main")
	makePartialClone(t, repo)
	late := filepath.Join(repo, ".git", "late.cfg")
	marker := writeLateHook(t, late)
	runGit(t, repo, "config", "includeIf.onbranch:"+branch+".path", late)
	leaveBranchWithMissingUpstream := func() {
		runGit(t, workDir, "checkout", "-q", "--detach")
		runGit(t, upstream, "commit", "-q", "--allow-empty", "-m", "only upstream")
		missing := strings.TrimSpace(runGit(t, upstream, "rev-parse", "HEAD"))
		if err := os.WriteFile(filepath.Join(repo, ".git", "refs", "remotes", "origin", "main"), []byte(missing+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(marker)
	}

	leaveBranchWithMissingUpstream()
	runGit(t, workDir, "checkout", "-f", branch)
	requireFetchHookRan(t, marker)

	leaveBranchWithMissingUpstream()
	var warnings bytes.Buffer
	s := &runSession{deps: runDeps{errorLog: &warnings}, branches: map[int]string{42: branch}}
	s.reconcileWorktreeBranch(sb, branch)
	if got := readWorktreeRef(t, workDir); got != branch || warnings.Len() > 0 {
		t.Fatalf("worktree on %q, warnings %q; want it back on %q", got, warnings.String(), branch)
	}
	assertLateHookDidNotRun(t, marker)
}

// The commits a fast-forward brings in can add the file the configuration
// includes. After writing it, plain `git merge` runs automatic maintenance
// and reads the old contents of the changed files for its summary, which a
// partial clone can lack.
func TestFastForwardRunsNoHookThatItBringsIn(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	reconcile := func(t *testing.T, repo, incoming string) {
		if _, moved, err := reconcileWorktreeToPRHead(context.Background(), repo, gateTestBranch, 592, incoming); err != nil || !moved {
			t.Fatalf("reconcile = moved %v, %v; want the worktree moved", moved, err)
		}
	}
	syncBase := func(t *testing.T, repo, _ string) {
		if err := sandbox.SyncBaseBranchWithLog(repo, "main", io.Discard); err != nil {
			t.Fatalf("sync base branch: %v", err)
		}
	}
	for _, tc := range []struct {
		name, branch string
		partialClone bool
		run          func(t *testing.T, repo, incoming string)
	}{
		{name: "maintenance during pull-request head reconciliation", branch: gateTestBranch, run: reconcile},
		{name: "summary during pull-request head reconciliation", branch: gateTestBranch, partialClone: true, run: reconcile},
		{name: "summary during base sync", branch: "main", partialClone: true, run: syncBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newPartialCloneUpstream(t)
			if tc.branch != "main" {
				runGit(t, upstream, "checkout", "-q", "-b", tc.branch)
			}
			tracked := filepath.Join(upstream, "tracked.txt")
			if err := os.WriteFile(tracked, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, upstream, "add", ".")
			runGit(t, upstream, "commit", "-q", "-m", "old")

			repo := filepath.Join(t.TempDir(), "repo")
			if tc.partialClone {
				cloneWithoutContents(t, upstream, repo, tc.branch, map[string]string{"tracked.txt": "old\n"})
			} else {
				runGit(t, upstream, "clone", "-q", "-b", tc.branch, "file://"+upstream, repo)
				makeMaintenanceDue(t, repo)
			}
			marker := writeLateHook(t, filepath.Join(upstream, "late.cfg"))
			if err := os.WriteFile(tracked, []byte("new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, upstream, "add", ".")
			runGit(t, upstream, "commit", "-q", "-m", "new")
			incoming := strings.TrimSpace(runGit(t, upstream, "rev-parse", "HEAD"))
			runGit(t, repo, "config", "include.path", "../late.cfg")

			plain := filepath.Join(t.TempDir(), "plain")
			if err := os.CopyFS(plain, os.DirFS(repo)); err != nil {
				t.Fatal(err)
			}
			runGit(t, plain, "fetch", "-q", "origin")
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("the hook ran before the fast-forward, so it is not one the fast-forward brings in")
			}
			runGit(t, plain, "merge", "--ff-only", incoming)
			requireFetchHookRan(t, marker)

			tc.run(t, repo, incoming)
			if got := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD")); got != incoming {
				t.Fatalf("HEAD = %s, want %s", got, incoming)
			}
			assertLateHookDidNotRun(t, marker)
		})
	}
}

// cloneWithoutContents clones branch without any file contents and writes the
// given files, which match the commit, so the checkout is clean.
func cloneWithoutContents(t *testing.T, upstream, repo, branch string, files map[string]string) {
	t.Helper()
	runGit(t, upstream, "clone", "-q", "--filter=blob:none", "--no-checkout", "-b", branch, "file://"+upstream, repo)
	runGit(t, repo, "read-tree", "HEAD")
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if status := runGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("status = %q, want a clean checkout", status)
	}
	if missing := runGit(t, repo, "rev-list", "--objects", "--missing=print", "HEAD"); !strings.Contains(missing, "\n?") {
		t.Fatalf("the clone lacks no object:\n%s", missing)
	}
}

// makeMaintenanceDue lets automatic maintenance find more packs than it
// allows, however often it runs: it keeps an unreachable object in a pack of
// its own. It runs in the foreground.
func makeMaintenanceDue(t *testing.T, repo string) {
	t.Helper()
	for _, setting := range [][]string{{"maintenance.strategy", "gc"}, {"gc.autoPackLimit", "1"}, {"gc.autoDetach", "false"}, {"maintenance.autoDetach", "false"}, {"fetch.unpackLimit", "1"}} {
		runGit(t, repo, "config", setting[0], setting[1])
	}
	unreachable := filepath.Join(t.TempDir(), "unreachable")
	if err := os.WriteFile(unreachable, []byte("unreachable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "hash-object", "-w", unreachable)
}

func assertLateHookDidNotRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook that became visible while the command ran was run")
	}
}
