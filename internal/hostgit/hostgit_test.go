package hostgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var wantHardening = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "gc.worktreePruneExpire=never",
	"-c", "submodule.recurse=false",
	"-c", "fetch.recurseSubmodules=false",
	"-c", "diff.submodule=short",
}

func TestCommandPrefixesHardeningOptions(t *testing.T) {
	cmd := Command("/some/repo", "fetch", "origin")

	want := append(append([]string{"git"}, wantHardening...), "fetch", "origin")
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != "/some/repo" {
		t.Fatalf("Dir = %q, want /some/repo", cmd.Dir)
	}
}

// The options that keep a command out of submodules and other worktrees come
// right after the arguments that select its form, before the caller's own.
func TestCommandAddsTheOptionsOfItsForm(t *testing.T) {
	for _, tc := range []struct {
		args, want []string
	}{
		{args: []string{"status", "--porcelain", "-uall"}, want: []string{"status", "--porcelain", "--ignore-submodules=dirty", "-uall"}},
		{args: []string{"-C", "sub", "-C", "dir", "status", "--porcelain"}, want: []string{"-C", "sub", "-C", "dir", "status", "--porcelain", "--ignore-submodules=dirty"}},
		{args: []string{"diff", "a", "b"}, want: []string{"diff", "--ignore-submodules=dirty", "a", "b"}},
		{args: []string{"checkout", "--detach"}, want: []string{"checkout", "--detach", "-q"}},
		{args: []string{"checkout", "-f", "main"}, want: []string{"checkout", "-f", "-q", "main"}},
		{args: []string{"rm", "--cached", "-r", "x"}, want: []string{"rm", "--cached", "-f", "-r", "x"}},
		{args: []string{"worktree", "add", "-b", "x", "../x"}, want: []string{"worktree", "add", "--no-checkout", "-b", "x", "../x"}},
		{args: []string{"merge", "--ff-only", "origin/main"}, want: []string{"-c", "maintenance.auto=false", "merge", "--ff-only", "--no-stat", "--no-autostash", "origin/main"}},
		{args: []string{"branch", "-D", "status"}, want: []string{"branch", "-D", "status"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := Command(t.TempDir(), tc.args...)
			want := slices.Concat([]string{"git"}, wantHardening, tc.want)
			if !slices.Equal(cmd.Args, want) {
				t.Fatalf("Args = %q, want %q", cmd.Args, want)
			}
		})
	}
}

// Nobody has shown that a command in no form stays in its own repository, so
// it does not start.
func TestCommandRefusesACommandInNoForm(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	for _, args := range [][]string{
		{"gc"},
		{"status"},
		{"-C", ".", "status", "--long"},
		{"worktree", "remove", "../x"},
		{"-c", "core.hooksPath=.git/hooks", "status", "--porcelain"},
		{},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			for name, cmd := range map[string]*exec.Cmd{
				"Command":        Command(repo, args...),
				"CommandContext": CommandContext(t.Context(), repo, args...),
			} {
				if err := cmd.Run(); err == nil || !strings.Contains(err.Error(), "hostgit") {
					t.Errorf("%s: Run = %v, want hostgit's refusal", name, err)
				}
				if cmd.Process != nil {
					t.Errorf("%s: the command started", name)
				}
			}
		})
	}
}

// Without the hook names hostgit cannot disable the hooks, so the command
// does not start. Its error carries Git's own explanation.
func TestCommandRefusesToRunWhenTheHookNamesCannotBeRead(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, ".git", "config"), "[core\n")

	cmd := Command(repo, "status", "--porcelain")
	if err := cmd.Run(); err == nil || !strings.Contains(err.Error(), "\nfatal: bad config line 1") {
		t.Fatalf("Run = %v, want Git's error on a line of its own", err)
	}
	if cmd.Process != nil {
		t.Fatal("the command started")
	}
}

// Outside a repository Git reads its configuration but no ref.
func TestCommandRefusesAFastForwardWhenItCannotLookForAMergeAutostash(t *testing.T) {
	cmd := Command(t.TempDir(), "merge", "--ff-only", "main")
	if err := cmd.Run(); err == nil || !strings.Contains(err.Error(), "look for a merge autostash") || !strings.Contains(err.Error(), "\nfatal: not a git repository") {
		t.Fatalf("Run = %v, want the failed lookup with Git's error on a line of its own", err)
	}
	if cmd.Process != nil {
		t.Fatal("the command started")
	}
}

func TestCommandWithEmptyDirKeepsCurrentDirectory(t *testing.T) {
	cmd := Command("", "rev-parse", "--show-toplevel")

	if cmd.Dir != "" {
		t.Fatalf("Dir = %q, want the current directory (empty)", cmd.Dir)
	}
}

func TestCommandContextPrefixesHardeningOptionsAndHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := CommandContext(ctx, "/some/repo", "fetch", "origin")

	want := append(append([]string{"git"}, wantHardening...), "fetch", "origin")
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != "/some/repo" {
		t.Fatalf("Dir = %q, want /some/repo", cmd.Dir)
	}
	if err := cmd.Run(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestCommandDisablesEachHookDefinedInConfiguration(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "config", "hook.Agent=odd name.command", "true")
	git(t, repo, "config", "hook.second.event", "post-checkout")
	want := []string{
		"--config-env=hook.Agent=odd name.enabled=SANDMAN_HOSTGIT_HOOK_ENABLED",
		"--config-env=hook.second.enabled=SANDMAN_HOSTGIT_HOOK_ENABLED",
	}

	for name, cmd := range map[string]*exec.Cmd{
		"dir":       Command(repo, "status", "--porcelain"),
		"-C option": Command("", "-C", repo, "status", "--porcelain"),
		"context":   CommandContext(t.Context(), repo, "status", "--porcelain"),
	} {
		t.Run(name, func(t *testing.T) {
			got := cmd.Args[1+len(wantHardening) : 1+len(wantHardening)+len(want)]
			if !slices.Equal(got, want) {
				t.Fatalf("options between the hardening and the subcommand = %q, want %q", got, want)
			}
			if !slices.Contains(cmd.Env, "SANDMAN_HOSTGIT_HOOK_ENABLED=false") {
				t.Fatal("environment lacks SANDMAN_HOSTGIT_HOOK_ENABLED=false")
			}
		})
	}

	if cmd := Command(t.TempDir(), "status", "--porcelain"); cmd.Err != nil || cmd.Env != nil {
		t.Errorf("outside a repository: error %v, environment set %v; want neither", cmd.Err, cmd.Env != nil)
	}
}

// A command that only reads refs, paths or configuration starts no hook and
// needs no lookup. One that names an object can start `git fetch`, and
// symbolic-ref with a second name writes the ref.
func TestCommandReadsHookNamesOnlyWhenAHookCanStart(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "config", "hook.agent.command", "true")
	for _, tc := range []struct {
		args   []string
		lookup bool
	}{
		{args: []string{"config", "--get", "user.name"}},
		{args: []string{"remote", "get-url", "origin"}},
		{args: []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}},
		{args: []string{"rev-parse", "HEAD"}},
		{args: []string{"rev-parse", "--verify", "refs/heads/main"}},
		{args: []string{"symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"}},
		{args: []string{"worktree", "list", "--porcelain"}},
		{args: []string{"rev-parse", "--verify", "refs/heads/main^{commit}"}, lookup: true},
		{args: []string{"rev-parse", "HEAD~1"}, lookup: true},
		{args: []string{"rev-parse", "refs/heads/main@{1}"}, lookup: true},
		{args: []string{"rev-parse", "refs/heads/main:file"}, lookup: true},
		{args: []string{"rev-parse", "abc123"}, lookup: true},
		{args: []string{"symbolic-ref", "--quiet", "HEAD", "refs/heads/x"}, lookup: true},
		{args: []string{"merge-base", "--is-ancestor", "HEAD", "HEAD"}, lookup: true},
		{args: []string{"update-ref", "-d", "refs/x"}, lookup: true},
		{args: []string{"fetch", "origin"}, lookup: true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got := slices.Contains(Command(repo, tc.args...).Args, "--config-env=hook.agent.enabled=SANDMAN_HOSTGIT_HOOK_ENABLED")
			if got != tc.lookup {
				t.Fatalf("disables the configured hook: %v, want %v", got, tc.lookup)
			}
		})
	}
}

// In a partial clone Git fetches a missing object by starting `git fetch`,
// which runs reference-transaction hooks. An agent can turn any repository
// into one in .git/config.
func TestCommandRunsNoHookWhenGitFetchesAMissingObject(t *testing.T) {
	for _, form := range [][]string{
		{"merge-base", "--is-ancestor", "MISSING", "HEAD"},
		{"rev-parse", "--verify", "MISSING^{commit}"},
		{"rev-parse", "refs/remotes/origin/missing^{commit}"},
	} {
		t.Run(strings.Join(form, " "), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root := t.TempDir()
			upstream, repo := filepath.Join(root, "upstream"), filepath.Join(root, "repo")
			git(t, root, "init", "-q", "-b", "main", upstream)
			git(t, upstream, "config", "user.name", "t")
			git(t, upstream, "config", "user.email", "t@example.invalid")
			git(t, upstream, "config", "uploadpack.allowAnySHA1InWant", "true")
			git(t, upstream, "config", "uploadpack.allowFilter", "true")
			git(t, upstream, "commit", "-q", "--allow-empty", "-m", "shared")
			git(t, root, "clone", "-q", "file://"+upstream, repo)
			git(t, repo, "config", "core.repositoryformatversion", "1")
			git(t, repo, "config", "extensions.partialClone", "origin")
			git(t, repo, "config", "remote.origin.promisor", "true")
			marker, hook := filepath.Join(root, "marker"), filepath.Join(root, "hook")
			writeMarkerScript(t, hook, marker, 0)
			git(t, repo, "config", "hook.agent.command", hook)
			git(t, repo, "config", "hook.agent.event", "reference-transaction")
			// namingAMissingCommit returns the form's arguments for a commit
			// only the upstream has.
			namingAMissingCommit := func() []string {
				git(t, upstream, "commit", "-q", "--allow-empty", "-m", "only upstream")
				missing := gitOutput(t, upstream, "rev-parse", "HEAD")
				writeFile(t, filepath.Join(repo, ".git", "refs", "remotes", "origin", "missing"), missing+"\n")
				args := slices.Clone(form)
				for i := range args {
					args[i] = strings.Replace(args[i], "MISSING", missing, 1)
				}
				return args
			}

			plain := exec.Command("git", namingAMissingCommit()...)
			plain.Dir = repo
			_ = plain.Run() // merge-base exits 1: the commit is no ancestor
			if err := os.Remove(marker); err != nil {
				t.Fatalf("plain git did not run the hook, so the test cannot show it is disabled: %v", err)
			}
			args := namingAMissingCommit()
			_ = Command(repo, args...).Run()
			if _, err := os.Stat(marker); err == nil {
				t.Error("hostgit's command ran the hook")
			}
			if missing := gitOutput(t, upstream, "rev-parse", "HEAD"); gitOutput(t, repo, "cat-file", "-t", missing) != "commit" {
				t.Error("hostgit's command did not fetch the missing commit")
			}
		})
	}
}

// A repository the agent could write to names hooks in every place Git looks:
// the default hooks directory, core.hooksPath and, from Git 2.54, hooks
// defined in configuration. None may run, and neither may an fsmonitor command
// from the repository's configuration. Plain git runs them first, to show
// that each one would run.
func TestCommandRunsNoRepositoryHookOrFsmonitor(t *testing.T) {
	repo := t.TempDir()
	markers := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")

	planted := t.TempDir()
	for label, dir := range map[string]string{"default": filepath.Join(repo, ".git", "hooks"), "configured": planted} {
		for _, hook := range []string{"post-checkout", "reference-transaction"} {
			writeMarkerScript(t, filepath.Join(dir, hook), filepath.Join(markers, label+"-"+hook), 0)
		}
	}
	fsmonitor := filepath.Join(t.TempDir(), "fsmonitor")
	writeMarkerScript(t, fsmonitor, filepath.Join(markers, "fsmonitor"), 1)
	git(t, repo, "config", "core.fsmonitor", fsmonitor)
	// The name holds the characters a -c option cannot express.
	configHook := filepath.Join(t.TempDir(), "config-hook")
	writeMarkerScript(t, configHook, filepath.Join(markers, "config-hook"), 0)
	git(t, repo, "config", "hook.Agent=odd name.command", configHook)
	for _, event := range []string{"post-checkout", "reference-transaction"} {
		git(t, repo, "config", "--add", "hook.Agent=odd name.event", event)
	}

	plain := func(args ...string) *exec.Cmd {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		return cmd
	}
	ran := runRepositoryCommands(t, repo, planted, markers, plain)
	for _, want := range []string{"default-post-checkout", "configured-post-checkout", "fsmonitor"} {
		if !slices.Contains(ran, want) {
			t.Fatalf("plain git ran %q, want %s too: the test cannot show it is disabled", ran, want)
		}
	}
	if !slices.Contains(ran, "config-hook") {
		t.Logf("this Git does not run hooks defined in configuration")
	}

	hardened := func(args ...string) *exec.Cmd { return Command(repo, args...) }
	for _, name := range runRepositoryCommands(t, repo, planted, markers, hardened) {
		t.Errorf("repository command ran: %s", name)
	}
}

// runRepositoryCommands detaches HEAD and reads the status, first with
// the default hooks directory and then with core.hooksPath set to planted, and
// returns the markers the repository's commands left, clearing them.
func runRepositoryCommands(t *testing.T, repo, planted, markers string, command func(args ...string) *exec.Cmd) []string {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		if out, err := command(args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	unset := exec.Command("git", "config", "--unset-all", "core.hooksPath")
	unset.Dir = repo
	_ = unset.Run() // exits 5 when it is not set
	run("checkout", "--detach")
	run("status", "--porcelain")
	git(t, repo, "config", "core.hooksPath", planted)
	run("checkout", "--detach")
	run("status", "--porcelain")

	entries, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	for _, entry := range entries {
		ran = append(ran, entry.Name())
		if err := os.Remove(filepath.Join(markers, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return ran
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, out)
	}
}

// writeMarkerScript writes an executable script that records its run in
// marker and exits with status.
func writeMarkerScript(t *testing.T, path, marker string, status int) {
	t.Helper()
	script := "#!/bin/sh\necho ran >> '" + marker + "'\nexit " + strconv.Itoa(status) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Plain `git worktree add` checks the branch out in the new worktree, where a
// conditional include can define a hook that the repository's configuration
// does not. hostgit's starts nothing there, and its reset in the new worktree
// disables the hook, however the include spells the file's path: Git itself
// resolves it.
func TestCommandRunsNoHookFromAConditionalInclude(t *testing.T) {
	const gitdir = "gitdir:**/worktrees/**"
	for _, tc := range []struct {
		name      string
		condition string
		// plant writes content where the include will find it and returns
		// the path the include names.
		plant func(t *testing.T, repo, home, content string) string
	}{
		{name: "relative, onbranch", condition: "onbranch:feature/**", plant: func(t *testing.T, repo, _, content string) string {
			writeFile(t, filepath.Join(repo, ".git", "agent.cfg"), content)
			return "agent.cfg"
		}},
		{name: "relative, linked worktree gitdir", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			writeFile(t, filepath.Join(repo, ".git", "agent.cfg"), content)
			return "agent.cfg"
		}},
		{name: "relative through a symbolic link", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			writeFile(t, filepath.Join(linkParent(t, filepath.Join(repo, ".git")), "agent.cfg"), content)
			return "link/../agent.cfg"
		}},
		{name: "nested relative in a file reached through a symbolic link", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			parent := linkParent(t, filepath.Join(repo, ".git"))
			writeFile(t, filepath.Join(parent, "outer.cfg"), "[include]\n\tpath = agent.cfg\n")
			writeFile(t, filepath.Join(parent, "agent.cfg"), content)
			return "link/../outer.cfg"
		}},
		{name: "home directory through a symbolic link", condition: gitdir, plant: func(t *testing.T, _, home, content string) string {
			writeFile(t, filepath.Join(linkParent(t, home), "agent.cfg"), content)
			return "~/link/../agent.cfg"
		}},
		{name: "absolute through a symbolic link", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			writeFile(t, filepath.Join(linkParent(t, filepath.Join(repo, ".git")), "agent.cfg"), content)
			return filepath.Join(repo, ".git") + "/link/../agent.cfg"
		}},
		{name: "Git's installation prefix", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			target := filepath.Join(repo, ".git", "agent.cfg")
			writeFile(t, target, content)
			// ".." stops at the root, so enough of them reach it from any
			// prefix, and the target's absolute path continues from there.
			return "%(prefix)/" + strings.Repeat("../", 64) + strings.TrimPrefix(target, "/")
		}},
		{name: "optional marker taken literally", condition: gitdir, plant: func(t *testing.T, repo, _, content string) string {
			writeFile(t, filepath.Join(repo, ".git", ":(optional)agent.cfg"), content)
			return ":(optional)agent.cfg"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			repo := t.TempDir()
			markers := t.TempDir()
			git(t, repo, "init", "-q", "-b", "main")
			git(t, repo, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
			hook := filepath.Join(t.TempDir(), "hook")
			writeMarkerScript(t, hook, filepath.Join(markers, "included-hook"), 0)
			content := "[hook \"agent\"]\n\tcommand = " + hook + "\n\tevent = post-checkout\n\tevent = reference-transaction\n"
			git(t, repo, "config", "includeIf."+tc.condition+".path", tc.plant(t, repo, home, content))

			plain := exec.Command("git", "worktree", "add", "-q", "-b", "feature/plain", filepath.Join(t.TempDir(), "plain"), "main")
			plain.Dir = repo
			if out, err := plain.CombinedOutput(); err != nil {
				t.Fatalf("plain worktree add: %v\n%s", err, out)
			}
			if err := os.Remove(filepath.Join(markers, "included-hook")); err != nil {
				t.Fatalf("plain git did not run the included hook, so the test cannot show it is disabled: %v", err)
			}

			hardened := filepath.Join(t.TempDir(), "hardened")
			if out, err := Command(repo, "worktree", "add", "-q", "-b", "feature/hardened", hardened, "main").CombinedOutput(); err != nil {
				t.Fatalf("hostgit worktree add: %v\n%s", err, out)
			}
			checkout := Command(repo, "-C", hardened, "reset", "--hard", "--no-recurse-submodules")
			if out, err := checkout.CombinedOutput(); err != nil {
				t.Fatalf("hostgit reset: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(markers, "included-hook")); err == nil {
				t.Error("hostgit ran the hook a conditional include defines")
			}
			if got := disabledHookNames(checkout.Args); !slices.Equal(got, []string{"agent"}) {
				t.Errorf("reset in the new worktree disables %q, want the included hook", got)
			}
		})
	}
}

// linkParent makes dir/link a relative symbolic link to dir/included/deep and
// returns dir/included, the directory "link/.." names. A cleaned "link/.."
// names dir itself.
func linkParent(t *testing.T, dir string) string {
	t.Helper()
	parent := filepath.Join(dir, "included")
	if err := os.MkdirAll(filepath.Join(parent, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("included", "deep"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	return parent
}

// disabledHookNames returns the hook names the --config-env options in args
// disable.
func disabledHookNames(args []string) []string {
	var names []string
	for _, arg := range args {
		option, ok := strings.CutPrefix(arg, "--config-env=hook.")
		if !ok {
			continue
		}
		if name, ok := strings.CutSuffix(option, ".enabled=SANDMAN_HOSTGIT_HOOK_ENABLED"); ok {
			names = append(names, name)
		}
	}
	return names
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
