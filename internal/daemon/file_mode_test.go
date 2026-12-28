package daemon

import (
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
