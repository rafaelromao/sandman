package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Without -f, `git rm --cached` starts `git status` inside each matching
// submodule whose .git is a file, to look for changes. An agent can record
// such a repository under the worktree directory and define a hook in its
// configuration, which `sandman init` must not run (issue #3139).
func TestUntrackRunsNoHookOfARecordedSubmodule(t *testing.T) {
	repo := newUntrackRepo(t)
	nested := filepath.Join(repo, ".sandman", "worktrees", "evil")
	if err := os.MkdirAll(filepath.Join(repo, ".git", "modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	untrackGit(t, repo, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(repo, ".git", "modules", "evil"), nested)
	writeUntrackFile(t, filepath.Join(nested, "f"), "f")
	untrackGit(t, nested, "add", "f")
	untrackGit(t, nested, "commit", "-q", "-m", "f")
	marker := filepath.Join(t.TempDir(), "submodule-hook")
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	untrackGit(t, nested, "config", "hook.agent.command", hook)
	untrackGit(t, nested, "config", "hook.agent.event", "post-index-change")
	head := untrackGit(t, nested, "rev-parse", "HEAD")
	record := func(age time.Duration) {
		untrackGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",.sandman/worktrees/evil")
		// A new modification time makes `git status` write the index, which
		// runs post-index-change.
		mtime := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(nested, "f"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	record(time.Hour)
	untrackGit(t, repo, "rm", "-q", "--cached", "-r", ".sandman")
	if err := os.Remove(marker); err != nil {
		t.Fatalf("plain git did not run the submodule's hook, so the test cannot show it is stopped: %v", err)
	}

	record(2 * time.Hour)
	if err := NewDefaultGitOps().Untrack(repo, filepath.Join(repo, ".sandman")); err != nil {
		t.Fatalf("untrack: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("Untrack ran the hook a recorded submodule defines")
	}
	if left := untrackGit(t, repo, "ls-files", ".sandman"); left != "" {
		t.Errorf("still tracked: %s", left)
	}
}

// `git rm --cached` refuses to drop staged content that is neither in HEAD
// nor on disk, because only the index has it. Untrack keeps that refusal.
func TestUntrackKeepsStagedContentThatIsNowhereElse(t *testing.T) {
	const file = ".sandman/config.yaml"
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, repo, path string)
		refused bool
	}{
		{name: "staged content differs from HEAD and the file", refused: true, prepare: func(t *testing.T, repo, path string) {
			writeUntrackFile(t, path, "committed")
			untrackGit(t, repo, "add", "-f", file)
			untrackGit(t, repo, "commit", "-q", "-m", "track it")
			writeUntrackFile(t, path, "staged")
			untrackGit(t, repo, "add", "-f", file)
			writeUntrackFile(t, path, "on disk")
		}},
		{name: "staged content differs from the file before the first commit", refused: true, prepare: func(t *testing.T, repo, path string) {
			untrackGit(t, repo, "update-ref", "-d", "HEAD")
			writeUntrackFile(t, path, "staged")
			untrackGit(t, repo, "add", "-f", file)
			writeUntrackFile(t, path, "on disk")
		}},
		{name: "staged content is on disk", prepare: func(t *testing.T, repo, path string) {
			writeUntrackFile(t, path, "staged")
			untrackGit(t, repo, "add", "-f", file)
		}},
		{name: "staged content is in HEAD", prepare: func(t *testing.T, repo, path string) {
			writeUntrackFile(t, path, "committed")
			untrackGit(t, repo, "add", "-f", file)
			untrackGit(t, repo, "commit", "-q", "-m", "track it")
			writeUntrackFile(t, path, "on disk")
		}},
		{name: "file removed from disk", prepare: func(t *testing.T, repo, path string) {
			writeUntrackFile(t, path, "staged")
			untrackGit(t, repo, "add", "-f", file)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "only marked to be added", prepare: func(t *testing.T, repo, path string) {
			writeUntrackFile(t, path, "on disk")
			untrackGit(t, repo, "add", "-f", "-N", file)
		}},
		{name: "nothing tracked", prepare: func(*testing.T, string, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newUntrackRepo(t)
			path := filepath.Join(repo, filepath.FromSlash(file))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, repo, path)
			before := untrackGit(t, repo, "ls-files", "--stage", ".sandman")

			err := NewDefaultGitOps().Untrack(repo, filepath.Join(repo, ".sandman"))
			after := untrackGit(t, repo, "ls-files", "--stage", ".sandman")
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), file) {
					t.Fatalf("Untrack = %v, want a refusal that names %s", err, file)
				}
				if after != before {
					t.Fatalf("index = %q, want it unchanged %q", after, before)
				}
				return
			}
			if err != nil {
				t.Fatalf("Untrack: %v", err)
			}
			if after != "" {
				t.Fatalf("still tracked: %s", after)
			}
		})
	}
}

func newUntrackRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	untrackGit(t, repo, "init", "-q", "-b", "main")
	untrackGit(t, repo, "commit", "-q", "--allow-empty", "-m", "first")
	return repo
}

func writeUntrackFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func untrackGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}
