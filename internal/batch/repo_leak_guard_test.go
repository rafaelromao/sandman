package batch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runOutsideRepository runs the package tests so that none of them can leave
// anything in the repository the suite runs in, which other checkouts share.
//
// Git commands started in the package directory find no repository, so a test
// without its own cannot create a worktree or a branch in the real one. The run
// also fails when a test writes to .sandman in the package directory. This is
// checked once at the end, which covers tests that run in parallel or keep
// working after they return, so the failure names the files and not the test.
func runOutsideRepository(m *testing.M) int {
	pkgDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: %v\n", err)
		return 1
	}
	// Getwd may preserve a symlink in PWD. Git walks the physical parents.
	pkgDir, err = filepath.EvalSymlinks(pkgDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: resolve package directory: %v\n", err)
		return 1
	}
	// The ceiling only limits discovery. Git aliases and hooks can also
	// export explicit paths into the source repository, even after Chdir.
	local, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: list repository variables: %v\n", err)
		return 1
	}
	for _, key := range strings.Fields(string(local)) {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintf(os.Stderr, "leak guard: unset %s: %v\n", key, err)
			return 1
		}
	}
	if err := os.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(pkgDir)); err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: %v\n", err)
		return 1
	}
	// Check before running even a filtered subset that omits the guard tests.
	probe := exec.Command("git", "rev-parse", "--git-dir")
	probe.Env = append(os.Environ(), "LC_ALL=C")
	var exit *exec.ExitError
	if _, err := probe.Output(); !errors.As(err, &exit) || exit.ExitCode() != 128 ||
		!strings.Contains(string(exit.Stderr), "not a git repository") {
		fmt.Fprintln(os.Stderr, "leak guard: cannot confirm Git isolation in the package directory")
		return 1
	}
	before, err := sandmanEntries(pkgDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: %v\n", err)
		return 1
	}

	code := m.Run()

	after, err := sandmanEntries(pkgDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: %v\n", err)
		return 1
	}
	leaked := changedEntries(before, after)
	if len(leaked) == 0 {
		return code
	}
	const shown = 20
	fmt.Fprintf(os.Stderr, "leak guard: tests wrote %d entries to .sandman in %s:\n", len(leaked), pkgDir)
	for _, path := range leaked[:min(shown, len(leaked))] {
		fmt.Fprintf(os.Stderr, "  %s\n", path)
	}
	if len(leaked) > shown {
		fmt.Fprintf(os.Stderr, "  and %d more\n", len(leaked)-shown)
	}
	fmt.Fprintln(os.Stderr, "Call chdirTempRepo(t) first in the test that starts the Run, then remove these files.")
	return max(code, 1)
}

// sandmanEntries lists everything under dir/.sandman with a stamp that changes
// when a file is rewritten, so leftovers of an earlier run do not hide a leak.
func sandmanEntries(dir string) (map[string]string, error) {
	entries := map[string]string{}
	err := filepath.WalkDir(filepath.Join(dir, ".sandman"), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			entries[rel] = "directory"
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		entries[rel] = fmt.Sprintf("%d bytes at %d", info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return entries, err
}

// changedEntries returns the sorted paths that after adds to before or changes.
func changedEntries(before, after map[string]string) []string {
	var changed []string
	for path, stamp := range after {
		if before[path] != stamp {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

func TestLeakGuard_ReportsOnlyWhatTestsWrote(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, ".sandman", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entries := func() map[string]string {
		t.Helper()
		got, err := sandmanEntries(dir)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	clean := entries()
	if len(clean) != 0 {
		t.Fatalf("entries without .sandman = %v, want none", clean)
	}

	write("prompt.md", "old")
	write("state/kept", "same")
	if got, want := changedEntries(clean, entries()), []string{
		".sandman", ".sandman/prompt.md", ".sandman/state", ".sandman/state/kept",
	}; !slices.Equal(got, want) {
		t.Fatalf("new entries = %v, want %v", got, want)
	}

	leftovers := entries()
	if got := changedEntries(leftovers, entries()); len(got) != 0 {
		t.Fatalf("untouched leftovers reported as leaked: %v", got)
	}
	write("prompt.md", "rewritten")
	if got, want := changedEntries(leftovers, entries()), []string{".sandman/prompt.md"}; !slices.Equal(got, want) {
		t.Fatalf("rewritten entries = %v, want %v", got, want)
	}
}

func TestLeakGuard_HidesTheRepositoryFromGit(t *testing.T) {
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Errorf("inherited %s", key)
		}
	}
	if root, err := gitTopLevel("."); err == nil {
		t.Fatalf("git in the package directory found the repository %s", root)
	}
}

// A Git alias in a linked worktree can pass an absolute GIT_DIR to go test.
// Exercise TestMain in a child process with only a disposable repository in scope.
func TestLeakGuard_IgnoresInheritedRepository(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLeakGuard_HidesTheRepositoryFromGit$")
	cmd.Env = append(os.Environ(),
		"GIT_DIR="+filepath.Join(dir, ".git"),
		"GIT_COMMON_DIR="+filepath.Join(dir, ".git"),
		"GIT_WORK_TREE="+dir,
		"GIT_INDEX_FILE="+filepath.Join(dir, ".git", "index"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package guard with inherited repository: %v\n%s", err, out)
	}
}

func TestLeakGuard_UsesPhysicalPackageDirectory(t *testing.T) {
	root := t.TempDir()
	initGitRepo(t, root)
	pkg := filepath.Join(root, "internal", "batch")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "package")
	if err := os.Symlink(pkg, link); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestLeakGuard_HidesTheRepositoryFromGit$")
	cmd.Dir = link
	cmd.Env = append(os.Environ(), "PWD="+link)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package guard through symlink: %v\n%s", err, out)
	}
}
