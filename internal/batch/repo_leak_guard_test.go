package batch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	if err := os.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(pkgDir)); err != nil {
		fmt.Fprintf(os.Stderr, "leak guard: %v\n", err)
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
	if root, err := gitTopLevel("."); err == nil {
		t.Fatalf("git in the package directory found the repository %s", root)
	}
}
