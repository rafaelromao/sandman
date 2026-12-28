// Package sandboxtest puts config snapshots into states that other packages
// cannot reach through package sandbox alone.
package sandboxtest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/sandbox"
)

// AbandonSnapshot makes the directory dir look like a config snapshot whose
// owner, a process of this host, is gone. What dir holds stays as it is.
func AbandonSnapshot(t testing.TB, dir string) {
	t.Helper()
	parentDir := t.TempDir()
	_, cleanup, err := sandbox.ResolveConfigMounts(parentDir, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	// A snapshot of nothing holds only what its owner marked it with. The copy
	// has the mark, but not the lock.
	marked := filepath.Join(parentDir, sandbox.SnapshotDirName)
	entries, err := os.ReadDir(marked)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("this host does not mark config snapshots")
	}
	for _, entry := range entries {
		mark, err := os.ReadFile(filepath.Join(marked, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, entry.Name()), mark, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
