package batch

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotOriginalTaskPublishesAtomicReplacement(t *testing.T) {
	worktree := t.TempDir()
	source := filepath.Join(worktree, ".sandman", "task.md")
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("new snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}

	runFolder := t.TempDir()
	target := filepath.Join(runFolder, "task.md")
	if err := os.WriteFile(target, []byte("previous snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if err := snapshotOriginalTask(worktree, runFolder); err != nil {
		t.Fatal(err)
	}
	// A reader that opened the previous snapshot before publication must not
	// see its file truncated or rewritten.
	previous, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(previous) != "previous snapshot" {
		t.Fatalf("open reader saw %q, want the previous snapshot", previous)
	}
	current, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != "new snapshot" {
		t.Fatalf("fresh reader saw %q, want the new snapshot", current)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("published snapshot mode = %o, want 600", got)
	}
}
