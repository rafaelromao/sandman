package hostgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

var wantHardening = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "gc.worktreePruneExpire=never",
}

func TestCommandPrefixesHardeningOptions(t *testing.T) {
	cmd := Command("/some/repo", "status", "--porcelain")

	want := append(append([]string{"git"}, wantHardening...), "status", "--porcelain")
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != "/some/repo" {
		t.Fatalf("Dir = %q, want /some/repo", cmd.Dir)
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
