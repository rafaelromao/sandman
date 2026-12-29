package cmd

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestArchiveSubcommandsCreateOwnerOnlyArchiveDirectories(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		archived string
	}{
		{args: []string{"batch", "dead-1"}, archived: "dead-1"},
		{args: []string{"older-than", "0"}, archived: "dead-1/runs/dead-1"},
		{args: []string{"stale"}, archived: "dead-1/runs/dead-1"},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			testenv.ClearUmask(t)
			dir := newSandmanDir(t)
			t.Chdir(dir)
			// The folders are made the way a batch makes them.
			session := daemon.NewRunSession(filepath.Join(dir, ".sandman"), "dead-1")
			created := time.Now().Add(-time.Hour)
			if err := session.Prepare(daemon.BatchManifest{BatchId: "dead-1", CreatedAt: created}); err != nil {
				t.Fatal(err)
			}
			batchDir := daemon.BatchDir(filepath.Join(dir, ".sandman"), "dead-1")
			if err := daemon.WriteRunManifest(batchDir, "dead-1", batchindex.RunManifest{RunID: "dead-1", BatchID: "dead-1", CreatedAt: created}); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			cmd := NewArchiveCmd(terminalArchiveDeps(t, dir, "dead-1"))
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}

			archive := filepath.Join(dir, ".sandman", "archive")
			testenv.RequireMode(t, archive, 0o700)
			testenv.RequireMode(t, filepath.Join(archive, tc.archived), 0o700)
		})
	}
}
