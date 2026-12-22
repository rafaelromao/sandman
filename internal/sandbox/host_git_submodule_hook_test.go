package sandbox

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// `git status`, and `git checkout` when it reports local changes, check each
// populated submodule for uncommitted changes by starting `git status` inside
// it, whatever submodule.recurse says. That process reads the submodule's own
// configuration, which an agent can write: under .git/modules for a
// submodule, or in an embedded repository it records in the index. Git runs
// post-index-change there when that process writes the submodule's index.

// plantedSubmodule is a populated submodule whose own configuration defines a
// marker-writing hook for post-index-change and the other repository hooks.
type plantedSubmodule struct {
	file    string // a tracked file in the submodule
	markers string
	touches int
}

// plantSubmoduleHook defines the hook in the configuration of the submodule
// whose working tree is worktree.
func plantSubmoduleHook(t *testing.T, worktree string) *plantedSubmodule {
	t.Helper()
	markers := t.TempDir()
	hook := filepath.Join(t.TempDir(), "submodule-hook")
	writeMarkerScript(t, hook, filepath.Join(markers, "submodule-hook"), 0)
	runGit(t, worktree, "config", "hook.sub.command", hook)
	for _, event := range repositoryHooks {
		runGit(t, worktree, "config", "--add", "hook.sub.event", event)
	}
	return &plantedSubmodule{file: filepath.Join(worktree, "sub.txt"), markers: markers}
}

// statDirty gives the submodule's tracked file a new modification time, so a
// `git status` inside the submodule refreshes and writes its index.
func (p *plantedSubmodule) statDirty(t *testing.T) {
	t.Helper()
	p.touches++
	mtime := time.Now().Add(-time.Hour).Add(time.Duration(p.touches) * time.Second)
	if err := os.Chtimes(p.file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// requirePlainGitRunsSubmoduleHook shows that each plain git command in repo
// runs the submodule's hook, so a missing marker later means Sandman's command
// did not. The submodule is stat-dirty again afterwards.
func (p *plantedSubmodule) requirePlainGitRunsSubmoduleHook(t *testing.T, repo string, commands ...[]string) {
	t.Helper()
	for _, args := range commands {
		p.statDirty(t)
		runGit(t, repo, args...)
		if err := os.Remove(filepath.Join(p.markers, "submodule-hook")); err != nil {
			t.Fatalf("plain git %s did not run the submodule's hook, so the test cannot show it is stopped: %v", strings.Join(args, " "), err)
		}
	}
	p.statDirty(t)
}

func (p *plantedSubmodule) assertHookDidNotRun(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(p.markers, "submodule-hook")); err == nil {
		t.Error("Sandman's git command ran the hook the submodule's own configuration defines")
	}
}

// allowFileSubmodules lets `git submodule add` use a local path.
func allowFileSubmodules(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
}

// addSubmodule commits a submodule at path in repo.
func addSubmodule(t *testing.T, repo, path string) {
	t.Helper()
	upstream := t.TempDir()
	initGitRepo(t, upstream)
	commitGitFile(t, upstream, "sub.txt", "sub\n", "sub file")
	runGit(t, repo, "submodule", "add", upstream, path)
	runGit(t, repo, "commit", "-m", "add submodule")
}

// addEmbeddedRepository commits a gitlink for a repository at emb in repo,
// with no .gitmodules entry, as an agent can by writing the index.
func addEmbeddedRepository(t *testing.T, repo string) string {
	t.Helper()
	emb := filepath.Join(repo, "emb")
	if err := os.Mkdir(emb, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, emb)
	commitGitFile(t, emb, "sub.txt", "sub\n", "sub file")
	head := strings.TrimSpace(runGit(t, emb, "rev-parse", "HEAD"))
	runGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",emb")
	runGit(t, repo, "commit", "-m", "add embedded repository")
	return emb
}

func TestSyncBaseBranchRunsNoSubmoduleHook(t *testing.T) {
	for _, tc := range []struct {
		name       string
		embedded   bool
		ignoreNone bool
	}{
		{name: "submodule"},
		{name: "submodule with ignore=none", ignoreNone: true},
		{name: "embedded repository", embedded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seedDir, localDir, smPath string
			if tc.embedded {
				seedDir, localDir = t.TempDir(), t.TempDir()
				remoteDir := initGitRepoWithRemote(t, seedDir)
				addEmbeddedRepository(t, seedDir)
				runGit(t, seedDir, "push", "origin", "main")
				runGit(t, localDir, "clone", "-b", "main", remoteDir, ".")
				smPath = filepath.Join(localDir, "emb")
				runGit(t, localDir, "clone", "-q", filepath.Join(seedDir, "emb"), smPath)
			} else {
				seedDir, localDir = cloneWithSubmodule(t, "sm")
				smPath = filepath.Join(localDir, "sm")
			}
			if tc.ignoreNone {
				runGit(t, localDir, "config", "submodule.sm.ignore", "none")
				runGit(t, localDir, "config", "diff.ignoreSubmodules", "none")
			}
			sm := plantSubmoduleHook(t, smPath)
			sm.requirePlainGitRunsSubmoduleHook(t, localDir, []string{"status", "--porcelain"})
			commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
			runGit(t, seedDir, "push", "origin", "main")

			if err := SyncBaseBranchWithLog(localDir, "main", io.Discard); err != nil {
				t.Fatalf("sync base branch: %v", err)
			}
			sm.assertHookDidNotRun(t)
		})
	}
}

// Uncommitted changes inside a submodule do not keep a checked-out base branch
// from fast-forwarding, and the fast-forward leaves them alone, even when it
// removes the submodule.
func TestSyncBaseBranchIgnoresUncommittedChangesInsideASubmodule(t *testing.T) {
	for _, tc := range []struct {
		name            string
		removeSubmodule bool
	}{
		{name: "origin keeps the submodule"},
		{name: "origin removes the submodule", removeSubmodule: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDir, localDir := cloneWithSubmodule(t, "sm")
			sm := filepath.Join(localDir, "sm")
			writeGitFile(t, sm, "sub.txt", "user changes\n")
			writeGitFile(t, sm, "untracked.txt", "user file\n")
			if tc.removeSubmodule {
				runGit(t, seedDir, "rm", "-q", "-f", "sm")
				runGit(t, seedDir, "commit", "-m", "remove submodule")
			} else {
				commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
			}
			runGit(t, seedDir, "push", "origin", "main")

			var warning strings.Builder
			if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
				t.Fatalf("sync base branch: %v", err)
			}

			localHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))
			originHead := strings.TrimSpace(runGit(t, localDir, "rev-parse", "origin/main"))
			if localHead != originHead {
				t.Errorf("checked-out base HEAD = %s, want origin/main %s; warning: %q", localHead, originHead, warning.String())
			}
			for name, want := range map[string]string{"sub.txt": "user changes\n", "untracked.txt": "user file\n"} {
				if got, err := os.ReadFile(filepath.Join(sm, name)); err != nil || string(got) != want {
					t.Errorf("%s in the submodule = %q, %v; want the user's %q kept", name, got, err, want)
				}
			}
		})
	}
}

// A submodule checked out at another commit than the recorded one still makes
// a checked-out base branch dirty.
func TestSyncBaseBranchLeavesBaseWithSubmoduleAtAnotherCommitAndWarns(t *testing.T) {
	seedDir, localDir := cloneWithSubmodule(t, "sm")
	sm := filepath.Join(localDir, "sm")
	runGit(t, sm, "-c", "user.name=Test", "-c", "user.email=test@test.com", "commit", "--allow-empty", "-m", "user commit")
	commitGitFile(t, seedDir, "tracked.txt", "after\n", "update tracked file")
	runGit(t, seedDir, "push", "origin", "main")
	before := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))

	var warning strings.Builder
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync base branch: %v", err)
	}

	if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD")); got != before {
		t.Errorf("checked-out base HEAD moved from %s to %s", before, got)
	}
	if !strings.Contains(warning.String(), "origin/main") {
		t.Errorf("warning = %q, want it to say that origin/main will be used", warning.String())
	}
}

// Git deletes a submodule's working tree, or a directory in it, when a
// fast-forward puts a file in its place, and says nothing about the user's
// work there. Sandman no longer looks for that work, so it leaves the base
// branch where it is instead.
func TestSyncBaseBranchLeavesBaseWhenOriginOverwritesASubmoduleAndWarns(t *testing.T) {
	replaceWithFile := func(path string) func(t *testing.T, seedDir string) {
		return func(t *testing.T, seedDir string) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(seedDir, path)), 0o755); err != nil {
				t.Fatal(err)
			}
			writeGitFile(t, seedDir, path, "from origin\n")
			runGit(t, seedDir, "add", path)
		}
	}
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, seedDir string)
	}{
		{name: "file at the submodule path", replace: replaceWithFile("libs/sm")},
		{name: "symlink at the submodule path", replace: func(t *testing.T, seedDir string) {
			if err := os.MkdirAll(filepath.Join(seedDir, "libs"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", filepath.Join(seedDir, "libs", "sm")); err != nil {
				t.Fatal(err)
			}
			runGit(t, seedDir, "add", "libs/sm")
		}},
		{name: "file at a parent directory", replace: replaceWithFile("libs")},
		{name: "file inside the submodule path", replace: replaceWithFile("libs/sm/notes")},
		{name: "file at the submodule path in another case", replace: replaceWithFile("libs/SM")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDir, localDir := cloneWithSubmodule(t, "libs/sm")
			notes := filepath.Join(localDir, "libs", "sm", "notes")
			if err := os.Mkdir(notes, 0o755); err != nil {
				t.Fatal(err)
			}
			writeGitFile(t, notes, "untracked.txt", "user file\n")
			runGit(t, seedDir, "rm", "-q", "-r", "-f", "libs")
			if err := os.RemoveAll(filepath.Join(seedDir, "libs")); err != nil {
				t.Fatal(err)
			}
			tc.replace(t, seedDir)
			runGit(t, seedDir, "commit", "-m", "replace submodule")
			runGit(t, seedDir, "push", "origin", "main")
			before := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD"))

			var warning strings.Builder
			if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
				t.Fatalf("sync base branch: %v", err)
			}

			if got, err := os.ReadFile(filepath.Join(notes, "untracked.txt")); err != nil || string(got) != "user file\n" {
				t.Errorf("the user's file in the submodule = %q, %v; want it kept", got, err)
			}
			if got := strings.TrimSpace(runGit(t, localDir, "rev-parse", "HEAD")); got != before {
				t.Errorf("checked-out base HEAD moved from %s to %s", before, got)
			}
			if !strings.Contains(warning.String(), "libs/sm") || !strings.Contains(warning.String(), "origin/main") {
				t.Errorf("warning = %q, want it to name the submodule and origin/main", warning.String())
			}
		})
	}
}

// A submodule that was never populated holds no work to lose.
func TestSyncBaseBranchFastForwardsOverAnUnpopulatedSubmodule(t *testing.T) {
	seedDir, localDir := cloneWithSubmodule(t, "sm")
	runGit(t, localDir, "submodule", "deinit", "-f", "sm")
	runGit(t, seedDir, "rm", "-q", "-f", "sm")
	commitGitFile(t, seedDir, "sm", "from origin\n", "replace submodule")
	runGit(t, seedDir, "push", "origin", "main")

	var warning strings.Builder
	if err := SyncBaseBranchWithLog(localDir, "main", &warning); err != nil {
		t.Fatalf("sync base branch: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(localDir, "sm")); err != nil || string(got) != "from origin\n" {
		t.Errorf("sm = %q, %v; want the file from origin; warning: %q", got, err, warning.String())
	}
}

// cloneWithSubmodule returns a repository whose pushed main has a submodule at
// path, and a clone of its remote with main checked out and the submodule
// populated.
func cloneWithSubmodule(t *testing.T, path string) (seedDir, localDir string) {
	t.Helper()
	allowFileSubmodules(t)
	seedDir = t.TempDir()
	remoteDir := initGitRepoWithRemote(t, seedDir)
	addSubmodule(t, seedDir, path)
	runGit(t, seedDir, "push", "origin", "main")
	localDir = t.TempDir()
	runGit(t, localDir, "clone", "--recurse-submodules", "-b", "main", remoteDir, ".")
	return seedDir, localDir
}

// Each path that detaches a checkout's HEAD to release a branch.
func TestDetachingHEADRunsNoSubmoduleHook(t *testing.T) {
	const branch = "3139-hooks"
	plainDetach := [][]string{{"checkout", "--detach"}, {"checkout", branch}}
	for _, tc := range []struct {
		name   string
		detach func(t *testing.T, repo string) error
	}{
		{name: "ReleaseBranchInWorktree", detach: func(t *testing.T, repo string) error {
			return ReleaseBranchInWorktree(repo)
		}},
		{name: "stranded branch reconciliation", detach: func(t *testing.T, repo string) error {
			return defaultReconcileStrandedBranch(repo, filepath.Join(repo, ".sandman", "worktrees"), branch, "main")
		}},
		{name: "WorktreeSandbox.Start reattaching the checked-out branch", detach: func(t *testing.T, repo string) error {
			s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), branch, "main")
			if err := s.Start(SandboxStart{StrandedReconcile: true, Override: true}); err != nil {
				return err
			}
			t.Cleanup(func() {
				if err := s.Stop(); err != nil {
					t.Errorf("stop worktree: %v", err)
				}
			})
			return nil
		}},
	} {
		for _, embedded := range []bool{false, true} {
			name := tc.name + ", submodule"
			if embedded {
				name = tc.name + ", embedded repository"
			}
			t.Run(name, func(t *testing.T) {
				allowFileSubmodules(t)
				repo := t.TempDir()
				initGitRepoWithRemote(t, repo)
				smPath := filepath.Join(repo, "sm")
				if embedded {
					smPath = addEmbeddedRepository(t, repo)
				} else {
					addSubmodule(t, repo, "sm")
				}
				runGit(t, repo, "switch", "-c", branch)
				sm := plantSubmoduleHook(t, smPath)
				sm.requirePlainGitRunsSubmoduleHook(t, repo, plainDetach...)

				if err := tc.detach(t, repo); err != nil {
					t.Fatalf("detach: %v", err)
				}
				sm.assertHookDidNotRun(t)
			})
		}
	}
}
