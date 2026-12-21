package sandbox

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// In container sandbox modes the agent can write .git/config and plant
// hooks, so Sandman's own Git commands on the host must run none of the
// commands a repository names as hooks or fsmonitor (issue #3139).

var repositoryHooks = []string{"post-checkout", "post-merge", "reference-transaction"}

// plantRepositoryCommands installs marker-writing hooks in the repository's
// default hooks directory, or in a directory core.hooksPath names, plus a hook
// defined in configuration (Git 2.54) and a core.fsmonitor command. Plain git
// runs them first, so a missing marker later means Sandman disabled them. It
// returns the directory the markers appear in, empty.
func plantRepositoryCommands(t *testing.T, repo string, viaHooksPath bool) string {
	t.Helper()
	markers := t.TempDir()
	hooksDir := filepath.Join(repo, ".git", "hooks")
	if viaHooksPath {
		hooksDir = t.TempDir()
		runGit(t, repo, "config", "core.hooksPath", hooksDir)
	}
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, hook := range repositoryHooks {
		writeMarkerScript(t, filepath.Join(hooksDir, hook), filepath.Join(markers, hook), 0)
	}
	fsmonitor := filepath.Join(t.TempDir(), "fsmonitor")
	writeMarkerScript(t, fsmonitor, filepath.Join(markers, "fsmonitor"), 1)
	runGit(t, repo, "config", "core.fsmonitor", fsmonitor)
	configHook := filepath.Join(t.TempDir(), "config-hook")
	writeMarkerScript(t, configHook, filepath.Join(markers, "config-hook"), 0)
	runGit(t, repo, "config", "hook.agent.command", configHook)
	for _, hook := range repositoryHooks {
		runGit(t, repo, "config", "--add", "hook.agent.event", hook)
	}

	runGit(t, repo, "update-ref", "refs/sandman-control", "HEAD")
	runGit(t, repo, "status", "--porcelain")
	runGit(t, repo, "update-ref", "-d", "refs/sandman-control")
	for _, want := range []string{"reference-transaction", "fsmonitor"} {
		if _, err := os.Stat(filepath.Join(markers, want)); err != nil {
			t.Fatalf("plain git did not run the planted %s, so the test cannot show it is disabled: %v", want, err)
		}
	}
	entries, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(markers, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return markers
}

func writeMarkerScript(t *testing.T, path, marker string, status int) {
	t.Helper()
	script := "#!/bin/sh\necho ran >> '" + marker + "'\nexit " + strconv.Itoa(status) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func assertNoRepositoryCommandRan(t *testing.T, markers string) {
	t.Helper()
	entries, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("Sandman's host git ran the repository's %s", entry.Name())
	}
}

func TestWorktreeSandboxStartRunsNoRepositoryHook(t *testing.T) {
	for _, tc := range []struct {
		name         string
		viaHooksPath bool
	}{
		{name: "default hooks directory"},
		{name: "core.hooksPath", viaHooksPath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			initGitRepoWithRemote(t, repo)
			markers := plantRepositoryCommands(t, repo, tc.viaHooksPath)

			s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "3139-hooks", "main")
			if err := s.Start(SandboxStart{StrandedReconcile: true}); err != nil {
				t.Fatalf("start worktree: %v", err)
			}
			t.Cleanup(func() {
				if err := s.Stop(); err != nil {
					t.Errorf("stop worktree: %v", err)
				}
			})
			if !s.workDirIsValidWorktree() {
				t.Fatalf("worktree %s was not created", s.WorkDir())
			}
			assertNoRepositoryCommandRan(t, markers)
		})
	}
}

// Fast-forwarding a clean checked-out base branch reads its status and merges
// in that checkout, which can be the operator's main checkout.
func TestSyncBaseBranchRunsNoRepositoryHookOrFsmonitor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		viaHooksPath bool
	}{
		{name: "default hooks directory"},
		{name: "core.hooksPath", viaHooksPath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDir := t.TempDir()
			remoteDir := initGitRepoWithRemote(t, seedDir)
			commitGitFile(t, seedDir, "tracked.txt", "before\n", "initial tracked file")
			runGit(t, seedDir, "push", "origin", "main")

			localDir := t.TempDir()
			runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
			commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
			runGit(t, seedDir, "push", "origin", "main")
			markers := plantRepositoryCommands(t, localDir, tc.viaHooksPath)

			if err := SyncBaseBranchWithLog(localDir, "main", io.Discard); err != nil {
				t.Fatalf("sync base branch: %v", err)
			}

			localHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
			originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
			if localHead != originHead {
				t.Fatalf("checked-out base HEAD = %s, want origin/main %s: the sync did not fast-forward", localHead, originHead)
			}
			assertNoRepositoryCommandRan(t, markers)
		})
	}
}
