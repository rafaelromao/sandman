package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// writeSnapshot creates a config snapshot in a batch or Run folder. Without an
// owner file it looks like one from an earlier release.
func writeSnapshot(t *testing.T, folder string, abandoned bool) string {
	t.Helper()
	snapshot := filepath.Join(folder, "config")
	if err := os.MkdirAll(snapshot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshot, "hosts.yml"), []byte("fake token"), 0600); err != nil {
		t.Fatal(err)
	}
	if !abandoned {
		return snapshot
	}
	// The owner file of a snapshot that is still locked, without the lock.
	owned := t.TempDir()
	_, cleanup, err := sandbox.ResolveConfigMounts(owned, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	record, err := os.ReadFile(filepath.Join(owned, "config", ".sandman-owner"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshot, ".sandman-owner"), record, 0600); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func snapshotExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

type batchRunnerFunc func(context.Context, batch.Request) (*batch.Result, error)

func (f batchRunnerFunc) RunBatch(ctx context.Context, req batch.Request) (*batch.Result, error) {
	return f(ctx, req)
}

func TestRun_ReportsRemovedAndKeptSnapshotsBeforeTheBatch(t *testing.T) {
	var abandoned, unproven string
	launched := false
	deps := newRunDeps(t, batchRunnerFunc(func(context.Context, batch.Request) (*batch.Result, error) {
		launched = true
		if snapshotExists(t, abandoned) {
			t.Error("the abandoned snapshot is still there when the batch starts")
		}
		return &batch.Result{}, nil
	}))
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeBatchManifest(t, dir, "crashed", []int{7}, now)
	abandoned = writeSnapshot(t, filepath.Join(dir, ".sandman", "batches", "crashed"), true)
	writeBatchManifest(t, dir, "earlier-release", []int{8}, now)
	unproven = writeSnapshot(t, filepath.Join(dir, ".sandman", "batches", "earlier-release"), false)

	var stdout, stderr bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"42"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if !launched {
		t.Error("the batch did not start")
	}
	if !snapshotExists(t, unproven) {
		t.Error("a snapshot that may be in use was removed")
	}
	if want := "Cleaned 1 stale run-owned config snapshots from previous runs\n"; !strings.Contains(stdout.String(), want) {
		t.Errorf("stdout = %q, want %q", stdout.String(), want)
	}
	if got := stderr.String(); !strings.Contains(got, "warning: cleanup stale run snapshots: ") || !strings.Contains(got, filepath.Join("earlier-release", "config")) {
		t.Errorf("stderr does not name the snapshot that was kept: %q", got)
	}
}

func TestClean_RemovesTheSnapshotsOfTheRunsItRecovers(t *testing.T) {
	for _, args := range [][]string{{"--stale"}, {"--all"}, {"--all", "--dry-run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			deps := newRunDepsAuto(t, &fakeBatchRunner{})
			dir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			created := time.Now().Add(-time.Hour)
			writeBatchManifest(t, dir, "dead", []int{42}, created)
			snapshot := writeSnapshot(t, filepath.Join(dir, ".sandman", "batches", "dead"), false)
			log := &events.JSONLLogger{Path: filepath.Join(dir, ".sandman", "events.jsonl")}
			if err := log.Log(events.Event{Type: events.TypeRunStarted, RunID: "run-42", Issue: 42, Timestamp: created.Add(time.Minute), Payload: map[string]any{"batch_id": "dead"}}); err != nil {
				t.Fatal(err)
			}
			deps.ConfigStore = &fakeStore{config: &config.Config{WorktreeDir: filepath.Join(dir, ".sandman", "worktrees")}}
			deps.EventLog = log
			deps.GitRunner = &fakeGitRunner{}
			deps.TempCleaner = &fakeTempCleaner{}

			var stdout, stderr bytes.Buffer
			cmd := NewCleanCmd(deps)
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}

			if snapshotExists(t, snapshot) {
				t.Errorf("the snapshot of a recovered Run is still there; stderr: %s", stderr.String())
			}
			if !strings.HasPrefix(stdout.String(), "Recovered 1 stale runs as aborted across 1 dead directories.\n") {
				t.Errorf("stdout = %q", stdout.String())
			}
			if strings.Contains(stdout.String(), "snapshot") || stderr.Len() != 0 {
				t.Errorf("unexpected output about snapshots: stdout %q, stderr %q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestClean_SweepsSnapshotsEvenWhenRecoveryFails(t *testing.T) {
	for name, tt := range map[string]struct {
		log     *fakeEventLog
		corrupt bool
		want    string
	}{
		"unreadable event log":     {log: &fakeEventLog{err: errors.New("disk error")}, want: "read event log: disk error"},
		"malformed batch manifest": {log: &fakeEventLog{}, corrupt: true, want: "recover stale runs: "},
	} {
		for _, flag := range []string{"--stale", "--all"} {
			t.Run(name+" "+flag, func(t *testing.T) {
				deps := newRunDepsAuto(t, &fakeBatchRunner{})
				dir, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				batches := filepath.Join(dir, ".sandman", "batches")
				writeBatchManifest(t, dir, "crashed", []int{7}, time.Now())
				snapshot := writeSnapshot(t, filepath.Join(batches, "crashed"), true)
				if tt.corrupt {
					writeBatchManifest(t, dir, "corrupt", nil, time.Now())
					if err := os.WriteFile(filepath.Join(batches, "corrupt", "batch.json"), []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				deps.ConfigStore = &fakeStore{config: &config.Config{WorktreeDir: filepath.Join(dir, ".sandman", "worktrees")}}
				deps.EventLog = tt.log
				deps.GitRunner = &fakeGitRunner{}
				deps.TempCleaner = &fakeTempCleaner{}

				var output bytes.Buffer
				cmd := NewCleanCmd(deps)
				cmd.SetOut(&output)
				cmd.SetErr(&output)
				cmd.SetArgs([]string{flag})
				if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error = %v, want %q", err, tt.want)
				}
				if snapshotExists(t, snapshot) {
					t.Error("the abandoned snapshot is still there")
				}
			})
		}
	}
}
