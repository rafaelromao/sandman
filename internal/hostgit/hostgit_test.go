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

// A subcommand that would check each submodule for uncommitted changes gets
// the option that stops the check, right after the subcommand.
func TestCommandStopsTheSubmoduleCheck(t *testing.T) {
	for _, tc := range []struct {
		args, want []string
	}{
		{args: []string{"status", "--porcelain"}, want: []string{"status", "--ignore-submodules=dirty", "--porcelain"}},
		{args: []string{"-C", "sub", "status"}, want: []string{"-C", "sub", "status", "--ignore-submodules=dirty"}},
		{args: []string{"diff", "--quiet", "HEAD"}, want: []string{"diff", "--ignore-submodules=dirty", "--quiet", "HEAD"}},
		{args: []string{"diff-index", "HEAD"}, want: []string{"diff-index", "--ignore-submodules=dirty", "HEAD"}},
		{args: []string{"diff-files"}, want: []string{"diff-files", "--ignore-submodules=dirty"}},
		{args: []string{"checkout", "--detach"}, want: []string{"checkout", "-q", "--detach"}},
		{args: []string{"switch", "--detach", "main"}, want: []string{"switch", "-q", "--detach", "main"}},
		{args: []string{"merge", "--ff-only", "origin/main"}, want: []string{"merge", "--ff-only", "origin/main"}},
		{args: []string{"branch", "-D", "status"}, want: []string{"branch", "-D", "status"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got := hardenedArgs(nil, tc.args)
			want := append(append([]string(nil), wantHardening...), tc.want...)
			if !slices.Equal(got, want) {
				t.Fatalf("args = %q, want %q", got, want)
			}
		})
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
		"dir":       Command(repo, "status"),
		"-C option": Command("", "-C", repo, "status"),
		"context":   CommandContext(t.Context(), repo, "status"),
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

	for name, cmd := range map[string]*exec.Cmd{
		"outside a repository": Command(t.TempDir(), "status"),
		"read-only subcommand": Command(repo, "rev-parse", "HEAD"),
	} {
		if got := cmd.Args[1+len(wantHardening)]; got == want[0] || cmd.Env != nil {
			t.Errorf("%s: option %q, environment set %v; want neither", name, got, cmd.Env != nil)
		}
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
	ran := runRepositoryCommands(t, repo, planted, markers, "plain", plain)
	for _, want := range []string{"default-post-checkout", "configured-post-checkout", "fsmonitor"} {
		if !slices.Contains(ran, want) {
			t.Fatalf("plain git ran %q, want %s too: the test cannot show it is disabled", ran, want)
		}
	}
	if !slices.Contains(ran, "config-hook") {
		t.Logf("this Git does not run hooks defined in configuration")
	}

	hardened := func(args ...string) *exec.Cmd { return Command(repo, args...) }
	for _, name := range runRepositoryCommands(t, repo, planted, markers, "hardened", hardened) {
		t.Errorf("repository command ran: %s", name)
	}
}

// runRepositoryCommands checks out a branch and reads the status, first with
// the default hooks directory and then with core.hooksPath set to planted, and
// returns the markers the repository's commands left, clearing them.
func runRepositoryCommands(t *testing.T, repo, planted, markers, prefix string, command func(args ...string) *exec.Cmd) []string {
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
	run("checkout", "-q", "-b", prefix+"-default-hooks")
	run("status", "--porcelain")
	git(t, repo, "config", "core.hooksPath", planted)
	run("checkout", "-q", "-b", prefix+"-configured-hooks")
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

// Git reads an include file only where its condition holds, and the Git
// processes a command starts can run where it holds while the command's own
// directory does not: `worktree add -b feature/x` checks out the new branch in
// a new linked worktree. So hostgit disables the hooks of every file the
// repository's configuration includes, whatever its condition, following
// nested includes and resolving their paths as Git does.
func TestCommandDisablesHooksFromEveryIncludedFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	sub := filepath.Join(repo, "sub")
	writeFile(t, filepath.Join(sub, "file.txt"), "")
	writeFile(t, filepath.Join(repo, "cfg", "branch.cfg"), "[hook \"onbranch\"]\n\tcommand = true\n[includeIf \"gitdir:/nowhere/\"]\n\tpath = nested.cfg\n")
	writeFile(t, filepath.Join(repo, "cfg", "nested.cfg"), "[hook \"nested\"]\n\tevent = post-checkout\n")
	writeFile(t, filepath.Join(home, "home.cfg"), "[hook \"home\"]\n\tcommand = true\n")
	elsewhere := filepath.Join(t.TempDir(), "worktrees.cfg")
	writeFile(t, elsewhere, "[hook \"worktrees\"]\n\tcommand = true\n")
	git(t, repo, "config", "includeIf.onbranch:feature/**.path", "../cfg/branch.cfg")
	git(t, repo, "config", "includeIf.gitdir:/nowhere/.path", "~/home.cfg")
	git(t, repo, "config", "includeIf.gitdir:**/worktrees/**.path", elsewhere)
	// The operator's own configuration is not the agent's to write, so an
	// include it names but whose condition does not hold is left alone.
	writeFile(t, filepath.Join(home, ".gitconfig"), "[includeIf \"gitdir:/nowhere/\"]\n\tpath = ~/global.cfg\n")
	writeFile(t, filepath.Join(home, "global.cfg"), "[hook \"global\"]\n\tcommand = true\n")
	want := []string{"home", "nested", "onbranch", "worktrees"}

	for name, cmd := range map[string]*exec.Cmd{
		"repository root":               Command(repo, "worktree", "add", "-b", "feature/x", "../x", "main"),
		"subdirectory":                  Command(sub, "status"),
		"-C option from a subdirectory": Command(repo, "-C", "sub", "status"),
	} {
		t.Run(name, func(t *testing.T) {
			got := disabledHookNames(cmd.Args)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("disabled hooks = %q, want %q", got, want)
			}
		})
	}
}

// A hook that a conditional include defines for the new linked worktree runs
// under plain `git worktree add`, and not under hostgit, however the include
// spells the file's path. Git builds that path without cleaning it, so the
// system follows a symbolic link before each "..".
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

			hardened := Command(repo, "worktree", "add", "-q", "-b", "feature/hardened", filepath.Join(t.TempDir(), "hardened"), "main")
			if out, err := hardened.CombinedOutput(); err != nil {
				t.Fatalf("hostgit worktree add: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(markers, "included-hook")); err == nil {
				t.Error("hostgit's worktree add ran the hook a conditional include defines")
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

// Git counts depth along each chain of includes. A file first reached at the
// depth limit is reached again closer to the repository's configuration,
// where Git can read what it includes.
func TestCommandDisablesHooksOfAFileReachedAgainCloserToTheConfiguration(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	gitDir := filepath.Join(repo, ".git")
	for n := 1; n < maxIncludeDepth; n++ {
		next := "chain" + strconv.Itoa(n+1) + ".cfg"
		if n+1 == maxIncludeDepth {
			next = "target.cfg"
		}
		writeFile(t, filepath.Join(gitDir, "chain"+strconv.Itoa(n)+".cfg"), "[include]\n\tpath = "+next+"\n")
	}
	writeFile(t, filepath.Join(gitDir, "target.cfg"), "[include]\n\tpath = deep.cfg\n")
	writeFile(t, filepath.Join(gitDir, "deep.cfg"), "[hook \"deep\"]\n\tcommand = true\n")
	git(t, repo, "config", "includeIf.gitdir:/nowhere/.path", "chain1.cfg")
	git(t, repo, "config", "includeIf.onbranch:feature/**.path", "target.cfg")

	got := disabledHookNames(Command(repo, "worktree", "add", "-b", "feature/x", "../x", "main").Args)
	if !slices.Equal(got, []string{"deep"}) {
		t.Fatalf("disabled hooks = %q, want [deep]", got)
	}
}

// When hostgit cannot tell which file a relative include names, it cannot
// know the hooks defined there, so the command fails without running.
func TestCommandRefusesToRunWhenAnIncludeCannotBeLocated(t *testing.T) {
	lookup := &hookLookup{baseErr: errors.New("no repository location")}
	_, err := lookup.resolve(include{declaring: ".git/config", path: "agent.cfg"})
	if err == nil {
		t.Fatal("resolve of a relative include with no known base returned no error")
	}
	cmd := finish(exec.Command("git", "status"), t.TempDir(), err)
	if runErr := cmd.Run(); !errors.Is(runErr, err) {
		t.Fatalf("Run = %v, want the lookup error %v", runErr, err)
	}
	if cmd.Process != nil {
		t.Fatal("the command started")
	}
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
