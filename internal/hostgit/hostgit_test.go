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

// A repository the agent could write to names hooks in both places Git looks:
// the default hooks directory and core.hooksPath. Neither may run, and neither
// may an fsmonitor command from the repository's configuration.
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

	run := func(args ...string) {
		t.Helper()
		if out, err := Command(repo, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	run("checkout", "-q", "-b", "default-hooks")
	run("status", "--porcelain")
	git(t, repo, "config", "core.hooksPath", planted)
	run("checkout", "-q", "-b", "configured-hooks")
	run("status", "--porcelain")

	entries, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("repository command ran: %s", entry.Name())
	}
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
