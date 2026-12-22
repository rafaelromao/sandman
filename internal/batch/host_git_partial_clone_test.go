package batch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// In a partial clone Git fetches an object it lacks when a command reads it,
// by starting `git fetch`, which runs reference-transaction hooks. An agent
// can make any repository a partial clone in .git/config and point a ref at a
// commit it lacks. The pre-filter oracle then reads that commit on the host
// (issue #3139).

func TestPreFilterOracleRunsNoHookWhenGitFetchesAMissingCommit(t *testing.T) {
	upstream, repo := newPartialCloneUpstream(t), filepath.Join(t.TempDir(), "repo")
	runGit(t, upstream, "clone", "-q", "file://"+upstream, repo)
	marker := plantFetchHook(t, repo)
	makePartialClone(t, repo)
	pointOriginMainAtMissingCommit := func() {
		runGit(t, upstream, "commit", "-q", "--allow-empty", "-m", "only upstream")
		missing := strings.TrimSpace(runGit(t, upstream, "rev-parse", "HEAD"))
		ref := filepath.Join(repo, ".git", "refs", "remotes", "origin", "main")
		if err := os.WriteFile(ref, []byte(missing+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pointOriginMainAtMissingCommit()
	runGit(t, repo, "rev-parse", "refs/remotes/origin/main^{commit}")
	requireFetchHookRan(t, marker)

	pointOriginMainAtMissingCommit()
	requirePreFilterVerdict(t, repo)
	assertFetchHookDidNotRun(t, marker)
}

// With diff.submodule set to diff or log, Git reads the submodule's commits
// for a changed submodule, so a missing object starts the fetch inside the
// submodule, whose configuration can define hooks of its own.
func TestPreFilterOracleRunsNoHookOfAChangedSubmodule(t *testing.T) {
	for _, format := range []string{"diff", "log"} {
		t.Run(format, func(t *testing.T) {
			subUpstream := newPartialCloneUpstream(t)
			for _, content := range []string{"1\n", "2\n", "3\n"} {
				if err := os.WriteFile(filepath.Join(subUpstream, "f"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, subUpstream, "add", "f")
				runGit(t, subUpstream, "commit", "-q", "-m", "content "+content)
			}
			repo := t.TempDir()
			initGitRepo(t, repo)
			// A clone of the first commit only, so the others are missing.
			embedded := filepath.Join(repo, "emb")
			runGit(t, repo, "clone", "-q", "--depth=1", "file://"+subUpstream, embedded)
			record := func(commit string) {
				runGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+commit+",emb")
				runGit(t, repo, "commit", "-q", "-m", "record "+commit)
			}
			commitAt := func(rev string) string { return strings.TrimSpace(runGit(t, subUpstream, "rev-parse", rev)) }
			record(commitAt("HEAD~2"))
			runGit(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
			record(commitAt("HEAD~1"))
			runGit(t, repo, "config", "diff.submodule", format)
			makePartialClone(t, embedded)
			marker := plantFetchHook(t, embedded)

			pristine := filepath.Join(t.TempDir(), "emb")
			if err := os.CopyFS(pristine, os.DirFS(embedded)); err != nil {
				t.Fatal(err)
			}
			runGit(t, repo, "diff", "HEAD~1", "HEAD")
			requireFetchHookRan(t, marker)
			if err := os.RemoveAll(embedded); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(pristine, embedded); err != nil {
				t.Fatal(err)
			}

			requirePreFilterVerdict(t, repo)
			assertFetchHookDidNotRun(t, marker)
		})
	}
}

func newPartialCloneUpstream(t *testing.T) string {
	t.Helper()
	upstream := t.TempDir()
	initGitRepo(t, upstream)
	runGit(t, upstream, "config", "uploadpack.allowAnySHA1InWant", "true")
	runGit(t, upstream, "config", "uploadpack.allowFilter", "true")
	return upstream
}

func makePartialClone(t *testing.T, repo string) {
	t.Helper()
	runGit(t, repo, "config", "core.repositoryformatversion", "1")
	runGit(t, repo, "config", "extensions.partialClone", "origin")
	runGit(t, repo, "config", "remote.origin.promisor", "true")
}

// plantFetchHook defines a marker-writing reference-transaction hook in the
// repository's configuration and returns the marker's path.
func plantFetchHook(t *testing.T, repo string) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "fetch-hook")
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "config", "hook.agent.command", hook)
	runGit(t, repo, "config", "hook.agent.event", "reference-transaction")
	return marker
}

func requireFetchHookRan(t *testing.T, marker string) {
	t.Helper()
	if err := os.Remove(marker); err != nil {
		t.Fatalf("plain git did not run the planted hook, so the test cannot show it is stopped: %v", err)
	}
}

func assertFetchHookDidNotRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		t.Error("the pre-filter oracle ran a hook the repository defines")
	}
}

// requirePreFilterVerdict runs the oracle, and fails when Git could not read
// the commits, which would hide a hook that never got the chance to run.
func requirePreFilterVerdict(t *testing.T, repo string) {
	t.Helper()
	_, check, err := (&PreFilterOracle{}).Run(VerifyInput{WorkDir: repo, BaseBranch: "main"})
	if err != nil || check.Details["error"] != nil {
		t.Fatalf("pre-filter oracle: %v, details %v", err, check.Details)
	}
}
