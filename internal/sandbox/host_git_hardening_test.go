package sandbox

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// In container sandbox modes the agent can write .git/config and plant
// hooks, so Sandman's own Git commands on the host must run none of the
// commands a repository names as hooks or fsmonitor (issue #3139).

var repositoryHooks = []string{"post-checkout", "post-merge", "reference-transaction", "post-index-change"}

// plantRepositoryCommands installs marker-writing hooks in the repository's
// default hooks directory, or in a directory core.hooksPath names, plus a hook
// defined in configuration (Git 2.54) and a core.fsmonitor command. Plain git
// runs them first, so a missing marker later means Sandman disabled them. When
// the repository tracks a file, plain git status also writes the index after
// the file gets a new modification time, which runs post-index-change; the
// file is left with yet another one, so Sandman's commands write the index
// too. It returns the directory the markers appear in, empty.
func plantRepositoryCommands(t *testing.T, repo string, viaHooksPath bool) string {
	t.Helper()
	markers := t.TempDir()
	tracked := strings.Fields(runGit(t, repo, "ls-files"))
	statDirty := func(n int) {
		if len(tracked) == 0 {
			return
		}
		mtime := time.Now().Add(-time.Hour).Add(time.Duration(n) * time.Second)
		if err := os.Chtimes(filepath.Join(repo, tracked[0]), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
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

	statDirty(1)
	runGit(t, repo, "update-ref", "refs/sandman-control", "HEAD")
	runGit(t, repo, "status", "--porcelain")
	runGit(t, repo, "update-ref", "-d", "refs/sandman-control")
	required := []string{"reference-transaction", "fsmonitor"}
	if len(tracked) > 0 {
		required = append(required, "post-index-change")
	}
	for _, want := range required {
		if _, err := os.Stat(filepath.Join(markers, want)); err != nil {
			t.Fatalf("plain git did not run the planted %s, so the test cannot show it is disabled: %v", want, err)
		}
	}
	statDirty(2)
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

// plantIncludedConfigHook defines a marker-writing hook in a file that the
// repository's configuration includes only under condition, which does not
// hold in the main checkout. Git reads that file in a linked worktree a
// command creates, where the condition can hold. With throughSymlink the
// include names the file as link/../agent-hooks.cfg, where link is a symbolic
// link into a subdirectory: Git opens that path uncleaned, so it reaches a
// file the cleaned path does not. It returns the directory the marker
// appears in.
func plantIncludedConfigHook(t *testing.T, repo, condition string, throughSymlink bool) string {
	t.Helper()
	markers := t.TempDir()
	hook := filepath.Join(t.TempDir(), "included-hook")
	writeMarkerScript(t, hook, filepath.Join(markers, "included-hook"), 0)
	content := "[hook \"agent\"]\n\tcommand = " + hook + "\n"
	for _, event := range repositoryHooks {
		content += "\tevent = " + event + "\n"
	}
	gitDir := filepath.Join(repo, ".git")
	dir, includePath := gitDir, "agent-hooks.cfg"
	if throughSymlink {
		dir, includePath = filepath.Join(gitDir, "included"), "link/../agent-hooks.cfg"
		if err := os.MkdirAll(filepath.Join(dir, "deep"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("included", "deep"), filepath.Join(gitDir, "link")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-hooks.cfg"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if condition != "" {
		runGit(t, repo, "config", "includeIf."+condition+".path", includePath)
	}
	return markers
}

// setCoreWorktree and setCoreBare change the directory Git runs in, which the
// path it gives for the repository's configuration is relative to.
func setCoreWorktree(t *testing.T, repo string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(repo, ".git", "elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "config", "core.worktree", "elsewhere")
}

func setCoreBare(t *testing.T, repo string) {
	t.Helper()
	runGit(t, repo, "config", "core.bare", "true")
}

// includeFromCopiedWorktreeConfig includes the planted file from the main
// checkout's config.worktree. `git worktree add` copies that file to
// .git/worktrees/<name>, and only from there does the path name the file.
func includeFromCopiedWorktreeConfig(t *testing.T, repo string) {
	t.Helper()
	runGit(t, repo, "config", "extensions.worktreeConfig", "true")
	writeGitFile(t, filepath.Join(repo, ".git"), "config.worktree", "[include]\n\tpath = ../../agent-hooks.cfg\n")
}

// includeFromCopiedSparseCheckout does the same through info/sparse-checkout,
// which `git worktree add` also copies.
func includeFromCopiedSparseCheckout(t *testing.T, repo string) {
	t.Helper()
	runGit(t, repo, "config", "extensions.worktreeConfig", "true")
	runGit(t, repo, "config", "core.sparseCheckout", "true")
	info := filepath.Join(repo, ".git", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		t.Fatal(err)
	}
	writeGitFile(t, filepath.Join(repo, ".git"), "config.worktree", "[include]\n\tpath = info/sparse-checkout\n")
	writeGitFile(t, info, "sparse-checkout", "[include]\n\tpath = ../../../agent-hooks.cfg\n")
}

// requirePlainWorktreeAddRunsIncludedHook shows that plain `git worktree add`
// with the arguments add returns runs the included hook, so a missing marker
// later means Sandman disabled it. It removes that worktree and the marker.
func requirePlainWorktreeAddRunsIncludedHook(t *testing.T, repo, markers string, add func(path string) []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control")
	runGit(t, repo, append([]string{"worktree", "add"}, add(path)...)...)
	if err := os.Remove(filepath.Join(markers, "included-hook")); err != nil {
		t.Fatalf("plain git did not run the included hook, so the test cannot show it is disabled: %v", err)
	}
	runGit(t, repo, "worktree", "remove", "--force", path)
	if err := os.RemoveAll(markers); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(markers, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeSandboxStartRunsNoHookFromAConditionalInclude(t *testing.T) {
	for _, tc := range []struct {
		name           string
		condition      string
		existingBranch bool
		throughSymlink bool
		configure      func(t *testing.T, repo string)
	}{
		{name: "new branch, onbranch include", condition: "onbranch:3139-*"},
		{name: "new branch, linked worktree gitdir include", condition: "gitdir:**/worktrees/**"},
		{name: "new branch, gitdir include through a symbolic link", condition: "gitdir:**/worktrees/**", throughSymlink: true},
		{name: "existing branch reattached, onbranch include", condition: "onbranch:3139-*", existingBranch: true},
		{name: "existing branch reattached, onbranch include through a symbolic link", condition: "onbranch:3139-*", existingBranch: true, throughSymlink: true},
		{name: "new branch, core.worktree elsewhere", condition: "gitdir:**/worktrees/**", configure: setCoreWorktree},
		{name: "existing branch reattached, core.worktree elsewhere", condition: "gitdir:**/worktrees/**", existingBranch: true, configure: setCoreWorktree},
		{name: "new branch, core.bare", condition: "gitdir:**/worktrees/**", configure: setCoreBare},
		{name: "existing branch reattached, core.bare", condition: "gitdir:**/worktrees/**", existingBranch: true, configure: setCoreBare},
		{name: "new branch, include in the copied config.worktree", configure: includeFromCopiedWorktreeConfig},
		{name: "existing branch reattached, include in the copied config.worktree", existingBranch: true, configure: includeFromCopiedWorktreeConfig},
		{name: "new branch, include in the copied sparse-checkout file", configure: includeFromCopiedSparseCheckout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			initGitRepoWithRemote(t, repo)
			markers := plantIncludedConfigHook(t, repo, tc.condition, tc.throughSymlink)
			add := func(path string) []string { return []string{"-b", "3139-control", path, "main"} }
			if tc.existingBranch {
				runGit(t, repo, "branch", "3139-hooks", "main")
				add = func(path string) []string { return []string{path, "3139-hooks"} }
			}
			if tc.configure != nil {
				tc.configure(t, repo)
			}
			requirePlainWorktreeAddRunsIncludedHook(t, repo, markers, add)

			s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "3139-hooks", "main")
			if err := s.Start(SandboxStart{StrandedReconcile: true, Override: tc.existingBranch}); err != nil {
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

// With the main checkout on another branch, the base branch is fast-forwarded
// in a temporary linked worktree, where an onbranch include for it holds.
func TestSyncBaseBranchRunsNoHookFromAConditionalInclude(t *testing.T) {
	for _, tc := range []struct {
		name           string
		condition      string
		throughSymlink bool
		configure      func(t *testing.T, repo string)
	}{
		{name: "relative include", condition: "onbranch:main"},
		{name: "include through a symbolic link", condition: "onbranch:main", throughSymlink: true},
		{name: "core.worktree elsewhere", condition: "gitdir:**/worktrees/**", configure: setCoreWorktree},
		{name: "core.bare", condition: "gitdir:**/worktrees/**", configure: setCoreBare},
		{name: "include in the copied config.worktree", configure: includeFromCopiedWorktreeConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDir := t.TempDir()
			remoteDir := initGitRepoWithRemote(t, seedDir)
			commitGitFile(t, seedDir, "tracked.txt", "before\n", "initial tracked file")
			runGit(t, seedDir, "push", "origin", "main")

			localDir := t.TempDir()
			runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
			runGit(t, localDir, "switch", "-c", "other")
			commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
			runGit(t, seedDir, "push", "origin", "main")
			markers := plantIncludedConfigHook(t, localDir, tc.condition, tc.throughSymlink)
			if tc.configure != nil {
				tc.configure(t, localDir)
			}
			requirePlainWorktreeAddRunsIncludedHook(t, localDir, markers, func(path string) []string { return []string{path, "main"} })

			if err := SyncBaseBranchWithLog(localDir, "main", io.Discard); err != nil {
				t.Fatalf("sync base branch: %v", err)
			}

			localMain := strings.TrimSpace(runGit(t, localDir, "rev-parse", "refs/heads/main"))
			originMain := strings.TrimSpace(runGit(t, localDir, "rev-parse", "refs/remotes/origin/main"))
			if localMain != originMain {
				t.Fatalf("main = %s, want origin/main %s: the sync did not fast-forward", localMain, originMain)
			}
			assertNoRepositoryCommandRan(t, markers)
		})
	}
}

// Sandman's own Git commands do not recurse into submodules, whose own
// configuration the agent can write under .git/modules. Syncing a checked-out
// base branch with recursion turned on in the repository's configuration runs
// no hook the submodule defines and leaves the submodule where it was.
func TestSyncBaseBranchDoesNotRecurseIntoSubmodules(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	subUpstream := t.TempDir()
	initGitRepo(t, subUpstream)
	seedDir := t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	runGit(t, seedDir, "submodule", "add", subUpstream, "sm")
	runGit(t, seedDir, "commit", "-m", "add submodule")
	runGit(t, seedDir, "push", "origin", "main")

	localDir := t.TempDir()
	runGit(t, localDir, "clone", "--recurse-submodules", "-b", "main", remoteDir, ".")
	runGit(t, localDir, "config", "fetch.recurseSubmodules", "true")
	runGit(t, localDir, "config", "submodule.recurse", "true")
	sm := filepath.Join(localDir, "sm")
	markers := t.TempDir()
	hook := filepath.Join(t.TempDir(), "submodule-hook")
	writeMarkerScript(t, hook, filepath.Join(markers, "submodule-hook"), 0)
	runGit(t, sm, "config", "hook.sub.command", hook)
	for _, event := range repositoryHooks {
		runGit(t, sm, "config", "--add", "hook.sub.event", event)
	}

	commitGitFile(t, subUpstream, "sub.txt", "for plain git\n", "sub change for plain git")
	runGit(t, localDir, "fetch", "origin")
	if err := os.Remove(filepath.Join(markers, "submodule-hook")); err != nil {
		t.Fatalf("plain git did not run the submodule's hook, so the test cannot show it is stopped: %v", err)
	}

	commitGitFile(t, subUpstream, "sub.txt", "for the sync\n", "sub change for the sync")
	runGit(t, seedDir, "submodule", "update", "--remote", "sm")
	runGit(t, seedDir, "commit", "-am", "record new submodule commit")
	runGit(t, seedDir, "push", "origin", "main")
	smBefore := strings.TrimSpace(runGit(t, sm, "rev-parse", "HEAD"))

	if err := SyncBaseBranchWithLog(localDir, "main", io.Discard); err != nil {
		t.Fatalf("sync base branch: %v", err)
	}

	localHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
	originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
	if localHead != originHead {
		t.Fatalf("checked-out base HEAD = %s, want origin/main %s: the sync did not fast-forward", localHead, originHead)
	}
	assertNoRepositoryCommandRan(t, markers)
	if smAfter := strings.TrimSpace(runGit(t, sm, "rev-parse", "HEAD")); smAfter != smBefore {
		t.Errorf("submodule HEAD = %s, want %s: the sync updated the submodule", smAfter, smBefore)
	}
}
