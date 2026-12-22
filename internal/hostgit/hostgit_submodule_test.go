package hostgit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

		if out, err := Command(f.repo, "checkout", "--detach", "HEAD~1").CombinedOutput(); err != nil {
			t.Fatalf("hostgit checkout: %v\n%s", err, out)
		}
		f.assertNoSubmoduleHookRan(t)
		if after := gitOutput(t, f.sm, "rev-parse", "HEAD"); after != before {
			t.Errorf("submodule HEAD = %s, want %s: hostgit's checkout updated the submodule", after, before)
		}
	})
}

// Git checks each populated submodule for uncommitted changes by starting
// `git status` inside it, whatever submodule.recurse says: from `status`,
// `diff`, `rm`, and `checkout` when it reports local changes.
// That process writes the submodule's index and runs post-index-change there.
// hostgit stops the check, even where the repository asks for it.
func TestCommandDoesNotCheckSubmodulesForChanges(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		restore []string
	}{
		{args: []string{"status", "--porcelain"}},
		{args: []string{"diff", "--quiet", "HEAD"}},
		{args: []string{"checkout", "--detach"}, restore: []string{"checkout", "-q", "main"}},
		{args: []string{"rm", "--cached", "sm"}, restore: []string{"reset", "-q"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			f := newSubmoduleFixture(t)
			git(t, f.repo, "config", "submodule.sm.ignore", "none")
			git(t, f.repo, "config", "diff.ignoreSubmodules", "none")
			f.statDirty(t, 1)
			plain := exec.Command("git", tc.args...)
			plain.Dir = f.repo
			_ = plain.Run() // diff --quiet exits 1 on a difference
			if _, err := os.Stat(filepath.Join(f.markers, "submodule-hook")); err != nil {
				t.Fatalf("plain git %s did not run the submodule's hook, so the test cannot show it is stopped: %v", strings.Join(tc.args, " "), err)
			}
			if tc.restore != nil {
				git(t, f.repo, tc.restore...)
			}
			f.clearMarkers(t)
			f.statDirty(t, 2)

			cmd := Command(f.repo, tc.args...)
			_ = cmd.Run()
			if cmd.Process == nil {
				t.Fatalf("hostgit did not start the command: %v", cmd.Err)
			}
			f.assertNoSubmoduleHookRan(t)
		})
	}
}

// Every command Sandman runs on the host runs here against a repository whose
// configuration asks Git to enter its submodule, and to start other work,
// wherever it can. No Git process may work in the submodule. Only fetch and
// worktree add may start another Git process at all, because they do it
// without having changed the checkout or the branch it is on.
func TestFormsStartNoGitProcessInASubmodule(t *testing.T) {
	f := newSubmoduleFixture(t)
	for _, setting := range [][]string{
		{"submodule.recurse", "true"},
		{"fetch.recurseSubmodules", "true"},
		{"submodule.sm.fetchRecurseSubmodules", "true"},
		{"submodule.sm.ignore", "none"},
		{"diff.ignoreSubmodules", "none"},
		{"diff.submodule", "diff"},
		{"status.submoduleSummary", "true"},
		{"merge.autoStash", "true"},
		{"merge.stat", "true"},
		{"maintenance.auto", "true"},
	} {
		git(t, f.repo, "config", setting[0], setting[1])
	}
	git(t, f.upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub third")
	upstreamSM := filepath.Join(f.upstream, "sm")
	git(t, upstreamSM, "pull", "-q", "origin", "main")
	git(t, f.upstream, "commit", "-q", "-am", "record sub third")
	git(t, f.repo, "update-ref", "refs/unwanted", "HEAD")
	git(t, f.repo, "branch", "unwanted")
	worktree := filepath.Join(t.TempDir(), "worktree")

	f.statDirty(t, 1)
	plain := exec.Command("git", "status", "--porcelain")
	plain.Dir = f.repo
	if !slices.Contains(tracedGitWorktrees(t, plain), realPath(t, f.sm)) {
		t.Fatal("plain git status started no Git process in the submodule, so the test cannot show that hostgit starts none")
	}
	f.clearMarkers(t)

	gitmodules := filepath.Join(f.repo, ".gitmodules")
	exercised := map[string]bool{}
	for i, args := range [][]string{
		{"branch", "wanted", "HEAD~1"},
		{"branch", "-D", "unwanted"},
		{"config", "--get", "submodule.recurse"},
		{"diff"},
		{"diff", "--cached"},
		{"diff", "HEAD~1", "HEAD"},
		{"fetch", "origin"},
		{"merge-base", "--is-ancestor", "HEAD~1", "HEAD"},
		{"remote", "get-url", "origin"},
		{"rev-parse", "--verify", "HEAD^{commit}"},
		{"status", "--porcelain", "--untracked-files=all"},
		{"symbolic-ref", "--quiet", "HEAD"},
		{"update-ref", "-d", "refs/unwanted"},
		{"worktree", "add", "-b", "linked", worktree, "HEAD"},
		{"-C", worktree, "reset", "--hard", "--no-recurse-submodules"},
		{"worktree", "list", "--porcelain"},
		{"worktree", "remove", "--force", worktree},
		{"checkout", "--detach"},
		{"checkout", "-f", "main"},
		{"rm", "--cached", "-r", "."},
		{"reset", "--hard", "--no-recurse-submodules"},
		// The merge comes last: it records another commit for the submodule,
		// and Git looks for changes inside one only at its recorded commit.
		{"merge", "--ff-only", "origin/main"},
	} {
		f.statDirty(t, i+2)
		if args[0] == "merge" {
			// A changed file, which merge.autoStash would stash.
			writeFile(t, gitmodules, readFile(t, gitmodules)+"# changed\n")
		}
		worktrees := tracedGitWorktrees(t, Command(f.repo, args...))
		if slices.Contains(worktrees, realPath(t, f.sm)) {
			t.Errorf("git %s started a Git process in the submodule", strings.Join(args, " "))
		}
		name := strings.Join(args, " ")
		if len(worktrees) != 1 && args[0] != "fetch" && !strings.HasPrefix(name, "worktree add ") {
			t.Errorf("git %s started %d more Git processes", name, len(worktrees)-1)
		}
		for _, form := range forms {
			if strings.Contains(" "+strings.Join(args, " ")+" ", " "+strings.Join(form.args, " ")+" ") {
				exercised[strings.Join(form.args, " ")] = true
			}
		}
	}
	f.assertNoSubmoduleHookRan(t)
	for _, form := range forms {
		if name := strings.Join(form.args, " "); !exercised[name] {
			t.Errorf("no case runs the form %q", name)
		}
	}
}

// tracedGitWorktrees runs cmd and returns the worktree of each Git process it
// was made of, its own included. A process outside a worktree gives "".
func tracedGitWorktrees(t *testing.T, cmd *exec.Cmd) []string {
	t.Helper()
	traces := t.TempDir()
	cmd.Env = append(cmd.Environ(), "GIT_TRACE2_EVENT="+traces)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("traced %q: %v\n%s", cmd.Args, err, out)
	}
	files, err := filepath.Glob(filepath.Join(traces, "*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("Git wrote no trace: %v", err)
	}
	var worktrees []string
	for _, file := range files {
		worktree := ""
		for line := range strings.Lines(readFile(t, file)) {
			var event struct {
				Event    string `json:"event"`
				Repo     int    `json:"repo"`
				Worktree string `json:"worktree"`
			}
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatalf("trace line %q: %v", line, err)
			}
			// Repository 1 is the one the process itself runs in.
			if event.Event == "def_repo" && event.Repo == 1 {
				worktree = event.Worktree
			}
		}
		worktrees = append(worktrees, worktree)
	}
	return worktrees
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// Stopping the check hides only changes inside a submodule: a submodule
// checked out at another commit than the recorded one still shows.
func TestStatusStillReportsASubmoduleAtAnotherCommit(t *testing.T) {
	f := newSubmoduleFixture(t)
	git(t, f.repo, "config", "submodule.sm.ignore", "none")
	writeFile(t, filepath.Join(f.sm, "untracked.txt"), "inside\n")
	if out := hostgitStatus(t, f.repo); out != "" {
		t.Fatalf("status = %q, want no change for an untracked file inside the submodule", out)
	}
	git(t, f.sm, "checkout", "-q", "--detach", "HEAD~1")
	if out := hostgitStatus(t, f.repo); out != " M sm" {
		t.Fatalf("status = %q, want the submodule at another commit reported as modified", out)
	}
}

func hostgitStatus(t *testing.T, repo string) string {
	t.Helper()
	out, err := Command(repo, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("hostgit status: %v", err)
	}
	return strings.TrimRight(string(out), "\n")
}

// submoduleFixture is a clone whose populated submodule sm defines a
// marker-writing hook in its own configuration. The superproject has two
// commits that record different submodule commits.
type submoduleFixture struct {
	repo, sm, upstream, upstreamSub, markers string
}

func newSubmoduleFixture(t *testing.T) submoduleFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	writeFile(t, filepath.Join(home, ".gitconfig"), "[protocol \"file\"]\n\tallow = always\n[user]\n\temail = t@example.invalid\n\tname = t\n")
	upstreamSub := t.TempDir()
	git(t, upstreamSub, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(upstreamSub, "sub.txt"), "sub\n")
	git(t, upstreamSub, "add", "sub.txt")
	git(t, upstreamSub, "commit", "-q", "-m", "sub first")
	upstream := t.TempDir()
	git(t, upstream, "init", "-q", "-b", "main")
	git(t, upstream, "submodule", "add", "-q", upstreamSub, "sm")
	git(t, upstream, "commit", "-q", "-m", "record sub first")
	git(t, upstreamSub, "commit", "-q", "--allow-empty", "-m", "sub second")
	git(t, upstream, "submodule", "update", "-q", "--remote", "sm")
	git(t, upstream, "commit", "-q", "-am", "record sub second")
	repo := filepath.Join(t.TempDir(), "repo")
	git(t, filepath.Dir(repo), "clone", "-q", "--recurse-submodules", upstream, repo)

	f := submoduleFixture{repo: repo, sm: filepath.Join(repo, "sm"), upstream: upstream, upstreamSub: upstreamSub, markers: t.TempDir()}
	hook := filepath.Join(t.TempDir(), "hook")
	writeMarkerScript(t, hook, filepath.Join(f.markers, "submodule-hook"), 0)
	git(t, f.sm, "config", "hook.sub.command", hook)
	git(t, f.sm, "config", "--add", "hook.sub.event", "reference-transaction")
	git(t, f.sm, "config", "--add", "hook.sub.event", "post-checkout")
	git(t, f.sm, "config", "--add", "hook.sub.event", "post-index-change")
	return f
}

// statDirty gives the submodule's tracked file the modification time an hour
// ago plus n seconds, so a `git status` inside it refreshes and writes its
// index.
func (f submoduleFixture) statDirty(t *testing.T, n int) {
	t.Helper()
	mtime := time.Now().Add(-time.Hour).Add(time.Duration(n) * time.Second)
	if err := os.Chtimes(filepath.Join(f.sm, "sub.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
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
