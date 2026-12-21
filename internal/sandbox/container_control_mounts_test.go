package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/paths"
)

// startRunArgs starts a container through the execFn seam and returns the
// arguments of its `run` command.
func startRunArgs(t *testing.T, repo string, opts StartOptions) ([]string, error) {
	t.Helper()
	rt := NewContainerRuntime("podman")
	var runArgs []string
	rt.execFn = func(name string, arg ...string) *exec.Cmd {
		if len(arg) > 0 && arg[0] == "run" {
			runArgs = append([]string(nil), arg...)
		}
		return exec.Command("echo", "abc123")
	}
	_, err := rt.Start(t.Context(), "alpine", repo, opts)
	return runArgs, err
}

// volumeMounts returns the values of every -v option, in order.
func volumeMounts(args []string) []string {
	var mounts []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-v" {
			mounts = append(mounts, args[i+1])
		}
	}
	return mounts
}

// controlRepo creates a repository root with a real .git and .sandman.
func controlRepo(t *testing.T, dirs ...string) string {
	t.Helper()
	repo := t.TempDir()
	for _, dir := range append([]string{".git", ".sandman"}, dirs...) {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

func resolvedPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func mustStartRunArgs(t *testing.T, repo string, opts StartOptions) []string {
	t.Helper()
	args, err := startRunArgs(t, repo, opts)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return args
}

func TestContainerRuntimeStartMountsControlPathsReadOnlyAndWorktreesWritable(t *testing.T) {
	repo := controlRepo(t, ".git/hooks", ".sandman/worktrees")

	args := mustStartRunArgs(t, repo, StartOptions{})

	want := []string{
		repo + ":/workspace",
		repo + "/.git/hooks:/workspace/.git/hooks:ro",
		repo + "/.sandman:/workspace/.sandman:ro",
		resolvedPath(t, repo) + "/.sandman/worktrees:/workspace/.sandman/worktrees",
	}
	mounts := volumeMounts(args)
	if len(mounts) < len(want) || !slices.Equal(mounts[len(mounts)-len(want):], want) {
		t.Fatalf("mounts = %q, want them to end with %q", mounts, want)
	}
	if got := strings.Join(args[len(args)-4:], " "); got != "alpine tail -f /dev/null" {
		t.Fatalf("run args end with %q, want the image and idle command after the mounts", got)
	}
}

func TestContainerRuntimeStartCreatesMissingHooksAndWorktreeDirectories(t *testing.T) {
	repo := controlRepo(t)

	mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{}))

	for _, dir := range []string{".git/hooks", ".sandman/worktrees"} {
		if !isRealDir(filepath.Join(repo, dir)) {
			t.Errorf("Start did not create %s", dir)
		}
	}
	for _, want := range []string{
		repo + "/.git/hooks:/workspace/.git/hooks:ro",
		resolvedPath(t, repo) + "/.sandman/worktrees:/workspace/.sandman/worktrees",
	} {
		if !slices.Contains(mounts, want) {
			t.Errorf("mounts = %q, want %q", mounts, want)
		}
	}
}

func TestContainerRuntimeStartMountsConfiguredWorktreeDirectoryAtItsResolvedPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		worktreeDir func(t *testing.T, repo string) string
		wantRel     string
	}{
		{"relative", func(*testing.T, string) string { return ".sandman/runs" }, ".sandman/runs"},
		{"absolute", func(_ *testing.T, repo string) string { return filepath.Join(repo, ".sandman", "runs") }, ".sandman/runs"},
		{"symlink into .sandman", func(t *testing.T, repo string) string {
			if err := os.MkdirAll(filepath.Join(repo, ".sandman", "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(".sandman", "real"), filepath.Join(repo, "link")); err != nil {
				t.Fatal(err)
			}
			return "link"
		}, ".sandman/real"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := controlRepo(t)

			mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{WorktreeDir: tc.worktreeDir(t, repo)}))

			want := resolvedPath(t, repo) + "/" + tc.wantRel + ":/workspace/" + tc.wantRel
			if !slices.Contains(mounts, want) || !slices.Contains(mounts, repo+"/.sandman:/workspace/.sandman:ro") {
				t.Fatalf("mounts = %q, want read-only .sandman and %q", mounts, want)
			}
		})
	}
}

func TestContainerRuntimeStartMountsWorktreesWritableForRepositoryReachedThroughSymlink(t *testing.T) {
	repo := controlRepo(t)
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}

	mounts := volumeMounts(mustStartRunArgs(t, link, StartOptions{}))

	want := resolvedPath(t, repo) + "/.sandman/worktrees:/workspace/.sandman/worktrees"
	if !slices.Contains(mounts, want) {
		t.Fatalf("mounts = %q, want %q", mounts, want)
	}
}

func TestContainerRuntimeStartAddsNoWorktreeMountOutsideSandmanDirectory(t *testing.T) {
	for _, tc := range []struct {
		name        string
		worktreeDir func(t *testing.T, repo string) string
	}{
		{"inside the repository", func(*testing.T, string) string { return "worktrees" }},
		{"outside the repository", func(t *testing.T, _ string) string { return filepath.Join(t.TempDir(), "worktrees") }},
		{"symlink out of .sandman", func(t *testing.T, repo string) string {
			if err := os.Mkdir(filepath.Join(repo, "elsewhere"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(repo, "elsewhere"), filepath.Join(repo, ".sandman", "worktrees")); err != nil {
				t.Fatal(err)
			}
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := controlRepo(t)
			worktreeDir := tc.worktreeDir(t, repo)

			mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{WorktreeDir: worktreeDir}))

			want := []string{repo + ":/workspace", repo + "/.git/hooks:/workspace/.git/hooks:ro", repo + "/.sandman:/workspace/.sandman:ro"}
			if !slices.Equal(mounts[len(mounts)-len(want):], want) {
				t.Fatalf("mounts = %q, want them to end with %q", mounts, want)
			}
			if worktreeDir != "" {
				if _, err := os.Lstat(paths.NewLayout(&config.Config{WorktreeDir: worktreeDir}, repo).WorktreeDir); !os.IsNotExist(err) {
					t.Fatalf("worktree directory outside .sandman was created or touched: %v", err)
				}
			}
		})
	}
}

func TestContainerRuntimeStartLeavesSandmanWritableWhenItIsTheWorktreeDirectory(t *testing.T) {
	repo := controlRepo(t)

	mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{WorktreeDir: ".sandman"}))

	for _, mount := range mounts {
		if strings.Contains(mount, ":/workspace/.sandman") {
			t.Fatalf("mounts = %q, want no mount over .sandman", mounts)
		}
	}
}

func TestContainerRuntimeStartSkipsHooksMountUnlessHooksIsARealDirectory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, hooks string) error
	}{
		{"file", func(_ *testing.T, hooks string) error { return os.WriteFile(hooks, nil, 0o644) }},
		{"symlink", func(t *testing.T, hooks string) error { return os.Symlink(t.TempDir(), hooks) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := controlRepo(t)
			if err := tc.plant(t, filepath.Join(repo, ".git", "hooks")); err != nil {
				t.Fatal(err)
			}

			mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{}))

			for _, mount := range mounts {
				if strings.Contains(mount, ":/workspace/.git/hooks") {
					t.Fatalf("mounts = %q, want no hooks mount", mounts)
				}
			}
		})
	}
}

func TestContainerRuntimeStartProtectsOnlyRealControlDirectories(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, path string) error
	}{
		{"missing", func(*testing.T, string) error { return nil }},
		{"file", func(_ *testing.T, path string) error {
			return os.WriteFile(path, []byte("gitdir: /elsewhere\n"), 0o644)
		}},
		{"symlink", func(t *testing.T, path string) error { return os.Symlink(t.TempDir(), path) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			for _, dir := range []string{".git", ".sandman"} {
				if err := tc.plant(t, filepath.Join(repo, dir)); err != nil {
					t.Fatal(err)
				}
			}
			before := treeListing(t, repo)

			mounts := volumeMounts(mustStartRunArgs(t, repo, StartOptions{}))

			if !slices.Equal(mounts, []string{repo + ":/workspace"}) {
				t.Fatalf("mounts = %q, want only the repository mount", mounts)
			}
			if after := treeListing(t, repo); !slices.Equal(after, before) {
				t.Fatalf("Start changed the repository: before %q, after %q", before, after)
			}
		})
	}
}

func TestContainerRuntimeStartFailsWhenWorktreeDirectoryCannotBeCreated(t *testing.T) {
	repo := controlRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".sandman", "worktrees"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	args, err := startRunArgs(t, repo, StartOptions{})

	if err == nil || !strings.Contains(err.Error(), "worktree directory") {
		t.Fatalf("Start error = %v, want a worktree directory error", err)
	}
	if args != nil {
		t.Fatalf("container was started: %q", args)
	}
}

// treeListing returns every path below root, without following symlinks.
func treeListing(t *testing.T, root string) []string {
	t.Helper()
	var listing []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		listing = append(listing, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return listing
}

// Inside a real container the agent cannot change hooks or Sandman's files,
// but can still edit its worktree and use the repository's Git database.
func TestContainerRuntimeStartKeepsControlPathsReadOnlyInsideContainer(t *testing.T) {
	if !podmanAvailable(t) {
		return
	}
	repo := t.TempDir()
	initGitRepo(t, repo)
	protected := map[string]string{
		".git/hooks/post-checkout": "#!/bin/sh\n",
		".sandman/config.yaml":     "sandbox: podman\n",
		".sandman/Dockerfile":      "FROM alpine\n",
		".sandman/agent-bin/git":   "#!/bin/sh\n",
		".sandman/events.jsonl":    "{}\n",
	}
	for rel, content := range protected {
		path := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".sandman", "worktrees")); !os.IsNotExist(err) {
		t.Fatalf(".sandman/worktrees exists before Start: %v", err)
	}

	c, err := NewContainerRuntime("podman").Start(t.Context(), DefaultContainerImage, repo, StartOptions{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	waitForContainer(t, c.ID())
	// The worktree base is created on the host after the container starts,
	// as WorktreeSandbox.Start does.
	worktree := filepath.Join(repo, ".sandman", "worktrees", "3139-run")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	inContainer := func(script string) (string, error) {
		out, err := exec.Command("podman", "exec", c.ID(), "sh", "-c", script).CombinedOutput()
		return string(out), err
	}

	for rel := range protected {
		if _, err := inContainer("echo planted >> /workspace/" + rel); err == nil {
			t.Errorf("container wrote %s, want it read-only", rel)
		}
	}
	for _, rel := range []string{".git/hooks/pre-push", ".sandman/new-file"} {
		if _, err := inContainer("echo planted > /workspace/" + rel); err == nil {
			t.Errorf("container created %s, want it read-only", rel)
		}
		if _, err := os.Lstat(filepath.Join(repo, rel)); !os.IsNotExist(err) {
			t.Errorf("%s exists on the host: %v", rel, err)
		}
	}
	for rel, content := range protected {
		if got, err := os.ReadFile(filepath.Join(repo, rel)); err != nil || string(got) != content {
			t.Errorf("host %s = %q, %v; want it unchanged", rel, got, err)
		}
	}

	for _, script := range []string{
		"echo edited > /workspace/.sandman/worktrees/3139-run/file",
		"touch /workspace/.git/objects/probe",
		"echo '# probe' >> /workspace/.git/config",
	} {
		if out, err := inContainer(script); err != nil {
			t.Errorf("%q failed inside the container: %v\n%s", script, err, out)
		}
	}
	if got, err := os.ReadFile(filepath.Join(worktree, "file")); err != nil || string(got) != "edited\n" {
		t.Errorf("host worktree file = %q, %v; want the container's edit", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, ".git", "config")); err != nil || !strings.Contains(string(got), "# probe") {
		t.Errorf("host .git/config = %q, %v; want the container's edit", got, err)
	}
}
