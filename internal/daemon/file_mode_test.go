package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestWriteRunManifestCreatesOwnerOnlyRunFolder(t *testing.T) {
	testenv.ClearUmask(t)
	batchDir := filepath.Join(t.TempDir(), "batches", "batch")

	if err := WriteRunManifest(batchDir, "row", batchindex.RunManifest{RunID: "row"}); err != nil {
		t.Fatal(err)
	}

	testenv.RequireMode(t, RunFolder(batchDir, "row"), 0o700)
}

func TestRenewRunWaitCreatesOwnerOnlyRunFolder(t *testing.T) {
	testenv.ClearUmask(t)
	layout := layoutForBaseDir(t.TempDir())
	batch := layout.LocateBatch("batch", "")
	record := RunWait{Protocol: "run-wait/v1", RunID: "row", BatchID: "batch", Issue: 42,
		Branch: "42-fix", BaseBranch: "main", OperationID: "ci:17:head", OperationDeadline: time.Now().Add(time.Minute)}

	if err := RenewRunWait(layout, batch, record, time.Now()); err != nil {
		t.Fatal(err)
	}

	testenv.RequireMode(t, RunFolder(batch.Dir, "row"), 0o700)
}

// archiveOneRow archives a finished row whose run folder this package created,
// and returns the archive directory of the repository.
func archiveOneRow(t *testing.T, repoRoot string) string {
	t.Helper()
	batchDir := filepath.Join(repoRoot, ".sandman", "batches", "batch")
	if err := WriteRunManifest(batchDir, "row", batchindex.RunManifest{RunID: "row", BatchID: "batch"}); err != nil {
		t.Fatal(err)
	}
	entry := &batchindex.Batch{ID: "batch", Path: batchDir}
	if _, err := ArchiveRow(repoRoot, entry, "row", archiveLifecycle("row")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(repoRoot, ".sandman", "archive")
}

func TestArchiveRowCreatesOwnerOnlyArchiveDirectories(t *testing.T) {
	testenv.ClearUmask(t)

	archive := archiveOneRow(t, t.TempDir())

	for _, dir := range []string{"", "batch", "batch/runs", "batch/runs/row"} {
		testenv.RequireMode(t, filepath.Join(archive, dir), 0o700)
	}
}

// An archive directory that already exists keeps its mode, also when it is a
// symbolic link to a directory elsewhere.
func TestArchiveRowKeepsModeOfExistingArchiveDirectory(t *testing.T) {
	testenv.ClearUmask(t)
	repoRoot := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Chmod(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repoRoot, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(repoRoot, ".sandman", "archive")); err != nil {
		t.Fatal(err)
	}

	archiveOneRow(t, repoRoot)

	testenv.RequireMode(t, elsewhere, 0o755)
	testenv.RequireMode(t, filepath.Join(elsewhere, "batch"), 0o700)
}
