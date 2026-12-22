package hostgit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Sandman's own Git commands do not recurse into submodules. A recursion
// starts a Git process that reads the submodule's own configuration, which
// the agent can write under .git/modules, so plain git runs a hook defined
// there and hostgit does not start that process.
func TestCommandDoesNotRecurseIntoSubmodules(t *testing.T) {
	t.Run("fetch with fetch.recurseSubmodules", func(t *testing.T) {
		f := newSubmoduleFixture(t)
		git(t, f.repo, "config", "fetch.recurseSubmodules", "true")

		git(t, f.upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub change for plain git")
		f.requirePlainGitRunsSubmoduleHook(t, "fetch", "-q", "origin")

		git(t, f.upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub change for hostgit")
		if out, err := Command(f.repo, "fetch", "-q", "origin").CombinedOutput(); err != nil {
			t.Fatalf("hostgit fetch: %v\n%s", err, out)
		}
		f.assertNoSubmoduleHookRan(t)
	})

	t.Run("checkout with submodule.recurse", func(t *testing.T) {
		f := newSubmoduleFixture(t)
		git(t, f.repo, "config", "submodule.recurse", "true")
		before := gitOutput(t, f.sm, "rev-parse", "HEAD")

		f.requirePlainGitRunsSubmoduleHook(t, "checkout", "-q", "--detach", "HEAD~1")
		git(t, f.repo, "checkout", "-q", "main")
		f.clearMarkers(t)

		if out, err := Command(f.repo, "checkout", "-q", "--detach", "HEAD~1").CombinedOutput(); err != nil {
			t.Fatalf("hostgit checkout: %v\n%s", err, out)
		}
		f.assertNoSubmoduleHookRan(t)
		if after := gitOutput(t, f.sm, "rev-parse", "HEAD"); after != before {
			t.Errorf("submodule HEAD = %s, want %s: hostgit's checkout updated the submodule", after, before)
		}
	})
}

// submoduleFixture is a clone whose populated submodule sm defines a
// marker-writing hook in its own configuration. The superproject has two
// commits that record different submodule commits.
type submoduleFixture struct {
	repo, sm, upstreamSub, markers string
}

func newSubmoduleFixture(t *testing.T) submoduleFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	writeFile(t, filepath.Join(home, ".gitconfig"), "[protocol \"file\"]\n\tallow = always\n[user]\n\temail = t@example.invalid\n\tname = t\n")
	upstreamSub := t.TempDir()
	git(t, upstreamSub, "init", "-q", "-b", "main")
	git(t, upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub first")
	upstream := t.TempDir()
	git(t, upstream, "init", "-q", "-b", "main")
	git(t, upstream, "submodule", "add", "-q", upstreamSub, "sm")
	git(t, upstream, "commit", "-q", "-m", "record sub first")
	git(t, upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub second")
	git(t, upstream, "submodule", "update", "-q", "--remote", "sm")
	git(t, upstream, "commit", "-q", "-am", "record sub second")
	repo := filepath.Join(t.TempDir(), "repo")
	git(t, filepath.Dir(repo), "clone", "-q", "--recurse-submodules", upstream, repo)

	f := submoduleFixture{repo: repo, sm: filepath.Join(repo, "sm"), upstreamSub: upstreamSub, markers: t.TempDir()}
	hook := filepath.Join(t.TempDir(), "hook")
	writeMarkerScript(t, hook, filepath.Join(f.markers, "submodule-hook"), 0)
	git(t, f.sm, "config", "hook.sub.command", hook)
	git(t, f.sm, "config", "--add", "hook.sub.event", "reference-transaction")
	git(t, f.sm, "config", "--add", "hook.sub.event", "post-checkout")
	return f
}

// requirePlainGitRunsSubmoduleHook shows that plain git with args runs the
// submodule's hook, so a missing marker later means hostgit stopped it.
func (f submoduleFixture) requirePlainGitRunsSubmoduleHook(t *testing.T, args ...string) {
	t.Helper()
	plain := exec.Command("git", args...)
	plain.Dir = f.repo
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("plain git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	if _, err := os.Stat(filepath.Join(f.markers, "submodule-hook")); err != nil {
		t.Fatalf("plain git %s did not run the submodule's hook, so the test cannot show it is stopped: %v", strings.Join(args, " "), err)
	}
	f.clearMarkers(t)
}

func (f submoduleFixture) clearMarkers(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.markers, "submodule-hook")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func (f submoduleFixture) assertNoSubmoduleHookRan(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.markers, "submodule-hook")); err == nil {
		t.Error("hostgit's command recursed into the submodule and ran its hook")
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}
