package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/sandbox/sandboxtest"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// sweepFixture is a .sandman directory with a real event log. Folders are
// named by their slash-separated path in it.
type sweepFixture struct {
	t       *testing.T
	baseDir string
	log     events.EventLog
}

type unreadableLog struct{ events.EventLog }

func (unreadableLog) Read() ([]events.Event, error) { return nil, errors.New("disk error") }

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	baseDir := testenv.MkdirShort(t, "sm-daemon-")
	return &sweepFixture{t: t, baseDir: baseDir, log: &events.JSONLLogger{Path: filepath.Join(baseDir, "events.jsonl")}}
}

func (f *sweepFixture) path(rel string) string {
	return filepath.Join(f.baseDir, filepath.FromSlash(rel))
}

func (f *sweepFixture) write(rel, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.path(rel)), 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.path(rel), []byte(content), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// batch creates the folder and manifest of a batch.
func (f *sweepFixture) batch(rel string, issues ...int) {
	f.t.Helper()
	if err := os.MkdirAll(f.path(rel), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := WriteManifest(f.path(rel), BatchManifest{Issues: issues, CreatedAt: time.Now()}); err != nil {
		f.t.Fatal(err)
	}
}

// index records a batch in batches.json.
func (f *sweepFixture) index(batch batchindex.Batch) {
	f.t.Helper()
	err := batchindex.Update(f.path("batches.json"), func(idx *batchindex.Index) error {
		idx.Batches = append(idx.Batches, batch)
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// legacySnapshot creates a snapshot as earlier releases left it.
func (f *sweepFixture) legacySnapshot(folder string) {
	f.t.Helper()
	f.write(folder+"/config/.ssh/id_test", "fake key")
}

// abandonedSnapshot creates a snapshot whose owner process is gone.
func (f *sweepFixture) abandonedSnapshot(folder string) {
	f.t.Helper()
	f.legacySnapshot(folder)
	sandboxtest.AbandonSnapshot(f.t, f.path(folder+"/config"))
}

// ownedSnapshot creates a snapshot in use by this process.
func (f *sweepFixture) ownedSnapshot(folder string) {
	f.t.Helper()
	source := filepath.Join(f.t.TempDir(), "auth.json")
	if err := os.WriteFile(source, []byte("{}"), 0600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(f.path(folder), 0700); err != nil {
		f.t.Fatal(err)
	}
	_, cleanup, err := sandbox.ResolveConfigMounts(f.path(folder), nil, []string{source}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(cleanup)
}

// listen gives a batch folder the live control socket of a running batch.
func (f *sweepFixture) listen(batch string) {
	f.t.Helper()
	socket := NewControlSocket(f.path(batch), NewBroadcaster())
	if err := socket.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { socket.Stop() })
}

func (f *sweepFixture) event(kind, batchID, runID string, issue int) {
	f.t.Helper()
	event := events.Event{Type: kind, Timestamp: time.Now(), RunID: runID, Issue: issue, Payload: map[string]any{"batch_id": batchID}}
	if issue != 0 {
		event.IssueRef = &issue
	}
	if kind == events.TypeRunFinished {
		event.Payload["status"] = "success"
	}
	if err := f.log.Log(event); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sweepFixture) finishedRun(batchID, runID string, issue int) {
	f.t.Helper()
	f.event(events.TypeRunStarted, batchID, runID, issue)
	f.event(events.TypeRunFinished, batchID, runID, issue)
}

// sweep runs the cleanup and checks which snapshots it removed: every other
// file has to be the same as before.
func (f *sweepFixture) sweep(removed ...string) error {
	f.t.Helper()
	return f.sweepWith(func() (int, error) { return CleanupStaleRunSnapshots(f.baseDir, f.log) }, removed...)
}

func (f *sweepFixture) sweepWith(clean func() (int, error), removed ...string) error {
	f.t.Helper()
	before := f.files()
	count, err := clean()
	if count != len(removed) {
		f.t.Errorf("removed %d snapshots, want %d", count, len(removed))
	}
	after := f.files()
	for path := range before {
		gone := false
		for _, folder := range removed {
			gone = gone || path == folder+"/config" || strings.HasPrefix(path, folder+"/config/")
		}
		if gone && after[path] {
			f.t.Errorf("%s is still there", path)
		}
		if !gone && !after[path] {
			f.t.Errorf("%s is gone", path)
		}
	}
	return err
}

func (f *sweepFixture) files() map[string]bool {
	f.t.Helper()
	files := map[string]bool{}
	err := filepath.WalkDir(f.baseDir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(f.baseDir, path)
		files[filepath.ToSlash(rel)] = true
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return files
}

// reports checks that err has exactly one line for each path, in any order.
func (f *sweepFixture) reports(err error, paths ...string) {
	f.t.Helper()
	var lines []string
	if err != nil {
		lines = strings.Split(err.Error(), "\n")
	}
	if len(lines) != len(paths) {
		f.t.Errorf("reported %d lines, want %d:\n%v", len(lines), len(paths), err)
	}
	for _, path := range paths {
		found := false
		for _, line := range lines {
			found = found || strings.Contains(line, f.path(path)+":") || strings.Contains(line, f.path(path)+" ")
		}
		if !found {
			f.t.Errorf("%s is not reported:\n%v", path, err)
		}
	}
}

func TestCleanupStaleRunSnapshots_NothingToDo(t *testing.T) {
	f := newSweepFixture(t)
	f.reports(f.sweep())
	f.batch("batches/without-snapshot", 1)
	f.write("batches/.DS_Store", "")
	f.write("batches/without-snapshot/runs/r1/run.log", "log")
	f.reports(f.sweep())
}

func TestCleanupStaleRunSnapshots_OwnerDecides(t *testing.T) {
	t.Run("crashed Runs", func(t *testing.T) {
		f := newSweepFixture(t)
		f.batch("batches/no-event", 1)
		f.abandonedSnapshot("batches/no-event")
		f.batch("batches/started", 2)
		f.event(events.TypeRunStarted, "started", "started-2", 2)
		f.abandonedSnapshot("batches/started")
		f.batch("batches/review")
		f.write("batches/review/runs/review-1/run.log", "log")
		f.event(events.TypeRunStarted, "review", "review-1", 0)
		f.abandonedSnapshot("batches/review/runs/review-1")
		f.reports(f.sweep("batches/no-event", "batches/started", "batches/review/runs/review-1"))
	})
	t.Run("finished Run whose process still uses the snapshot", func(t *testing.T) {
		f := newSweepFixture(t)
		f.batch("batches/closing", 1)
		f.finishedRun("closing", "closing-1", 1)
		f.ownedSnapshot("batches/closing")
		f.batch("batches/review")
		f.finishedRun("review", "review-1", 0)
		f.ownedSnapshot("batches/review/runs/review-1")
		f.reports(f.sweep())
	})
	// The process that listens for a batch is the one that made its snapshots,
	// so a live socket contradicts a free lock. The Run lifecycle settles it.
	t.Run("unlocked snapshots in a live batch", func(t *testing.T) {
		f := newSweepFixture(t)
		f.batch("batches/live", 1)
		f.listen("batches/live")
		f.finishedRun("live", "finished", 1)
		f.event(events.TypeRunStarted, "live", "running", 2)
		f.ownedSnapshot("batches/live/runs/owned")
		f.abandonedSnapshot("batches/live")
		f.abandonedSnapshot("batches/live/runs/finished")
		f.abandonedSnapshot("batches/live/runs/running")
		f.abandonedSnapshot("batches/live/runs/no-event")
		f.reports(f.sweep("batches/live/runs/finished"))
	})
}

func TestCleanupStaleRunSnapshots_WithoutOwnerFileNeedsTerminalRuns(t *testing.T) {
	const batch = "batches/b1"
	const run = "batches/b1/runs/r1"
	for _, tt := range []struct {
		name            string
		prepare         func(f *sweepFixture)
		removed, report []string
	}{
		{"finished batch", func(f *sweepFixture) {
			f.batch(batch, 1, 2)
			f.finishedRun("b1", "r1", 1)
			f.finishedRun("b1", "r2", 2)
			f.legacySnapshot(batch)
		}, []string{batch}, nil},
		{"finished Run", func(f *sweepFixture) {
			f.batch(batch)
			f.finishedRun("b1", "r1", 0)
			f.legacySnapshot(run)
		}, []string{run}, nil},
		{"aborted by recovery", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.event(events.TypeRunStarted, "b1", "r1", 1)
			f.event(events.TypeRunAborted, "b1", "r1", 1)
			f.legacySnapshot(batch)
		}, []string{batch}, nil},
		{"finished Run next to an unfinished one", func(f *sweepFixture) {
			f.batch(batch)
			f.finishedRun("b1", "r1", 0)
			f.event(events.TypeRunStarted, "b1", "r2", 0)
			f.legacySnapshot(batch)
			f.legacySnapshot(run)
			f.legacySnapshot("batches/b1/runs/r2")
		}, []string{run}, []string{batch + "/config", "batches/b1/runs/r2/config"}},
		{"live batch with finished Runs", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.listen(batch)
			f.finishedRun("b1", "r1", 1)
			f.legacySnapshot(batch)
			f.legacySnapshot(run)
		}, nil, nil},
		{"started Run", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.event(events.TypeRunStarted, "b1", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"Run that waits for review", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.event(events.TypeRunStarted, "b1", "r1", 1)
			f.event(events.TypeRunAwait, "b1", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"Run that another batch continued", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.event(events.TypeRunStarted, "b1", "r1", 1)
			f.event(events.TypeRunContinued, "b2", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"issue without a Run", func(f *sweepFixture) {
			f.batch(batch, 1, 2)
			f.finishedRun("b1", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"Run folder without events", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.finishedRun("b1", "r1", 1)
			f.write("batches/b1/runs/r2/run.log", "log")
			f.legacySnapshot(batch)
			f.legacySnapshot("batches/b1/runs/r2")
		}, nil, []string{batch + "/config", "batches/b1/runs/r2/config"}},
		{"indexed Run without events", func(f *sweepFixture) {
			f.batch(batch, 1)
			f.index(batchindex.Batch{ID: "b1", Path: f.path(batch), Status: batchindex.StatusActive, Runs: []batchindex.RunRecord{{RunID: "r1"}, {RunID: "r2"}}})
			f.finishedRun("b1", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"no Run at all", func(f *sweepFixture) {
			f.batch(batch)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
		{"no manifest", func(f *sweepFixture) {
			f.finishedRun("b1", "r1", 1)
			f.legacySnapshot(batch)
		}, nil, []string{batch + "/config"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newSweepFixture(t)
			tt.prepare(f)
			f.reports(f.sweep(tt.removed...), tt.report...)
		})
	}
}

// What the report says has to be enough for the operator to act on.
func TestCleanupStaleRunSnapshots_ReportSaysWhyAndWhatToDo(t *testing.T) {
	const recovery = "sandman clean --stale"
	for _, tt := range []struct {
		name       string
		prepare    func(f *sweepFixture)
		want       []string
		canRecover bool
	}{
		{"unfinished Run", func(f *sweepFixture) { f.event(events.TypeRunStarted, "b1", "r1", 1) }, []string{"Run r1", "delete"}, true},
		// Recovery reads the event log, so it cannot help a Run without events.
		{"issue without a Run", func(f *sweepFixture) { f.finishedRun("b1", "r2", 2) }, []string{"issue #1", "delete"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newSweepFixture(t)
			f.batch("batches/b1", 1)
			tt.prepare(f)
			f.legacySnapshot("batches/b1")
			report := fmt.Sprint(f.sweep())
			for _, want := range tt.want {
				if !strings.Contains(report, want) {
					t.Errorf("report does not mention %q: %s", want, report)
				}
			}
			if got := strings.Contains(report, recovery); got != tt.canRecover {
				t.Errorf("report names %q: %t, want %t: %s", recovery, got, tt.canRecover, report)
			}
			if strings.Contains(report, "fake key") {
				t.Errorf("report has the content of a credential: %s", report)
			}
		})
	}
}

func TestCleanupStaleRunSnapshots_UnreadableEvidenceStopsOnlyWhatNeedsIt(t *testing.T) {
	const other = "batches/abandoned"
	for _, tt := range []struct {
		name            string
		prepare         func(f *sweepFixture)
		removed, report []string
	}{
		{"manifest", func(f *sweepFixture) {
			f.write("batches/b1/batch.json", "{")
		}, []string{other}, []string{"batches/b1/config"}},
		{"index", func(f *sweepFixture) {
			f.write("batches.json", "{")
		}, []string{other}, []string{"batches.json", "batches/b1/config"}},
		{"event log", func(f *sweepFixture) {
			f.log = unreadableLog{f.log}
		}, []string{other}, []string{"batches/b1/config"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newSweepFixture(t)
			f.batch("batches/b1", 1)
			f.finishedRun("b1", "r1", 1)
			f.legacySnapshot("batches/b1")
			f.batch(other, 2)
			f.abandonedSnapshot(other)
			tt.prepare(f)
			f.reports(f.sweep(tt.removed...), tt.report...)
		})
	}
}

func TestCleanupStaleRunSnapshots_FailedRemovalIsReportedAndStaysRemovable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from every directory")
	}
	f := newSweepFixture(t)
	for _, name := range []string{"a", "b", "c"} {
		f.batch("batches/"+name, 1)
		f.abandonedSnapshot("batches/" + name)
	}
	f.write("batches/b/config/.agent/auth.json", "fake token")
	locked := []string{f.path("batches/b/config/.ssh"), f.path("batches/b/config/.agent")}
	for _, dir := range locked {
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	}

	err := f.sweep("batches/a", "batches/c")
	f.reports(err, "batches/b/config")
	if report := fmt.Sprint(err); strings.Contains(report, "fake") || strings.Contains(report, "\n") {
		t.Errorf("report has the content of a credential, or more than a line for one snapshot: %s", report)
	}

	for _, dir := range locked {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.reports(f.sweep("batches/b"))
}

// Everything in the snapshot can go while the folder around it cannot change.
func TestCleanupStaleRunSnapshots_RemovesTheEmptyRestOfAFailedRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from every directory")
	}
	f := newSweepFixture(t)
	f.batch("batches/b1", 1)
	f.event(events.TypeRunStarted, "b1", "r1", 1)
	f.abandonedSnapshot("batches/b1")
	if err := os.Chmod(f.path("batches/b1"), 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.path("batches/b1"), 0700) })
	_, err := CleanupStaleRunSnapshots(f.baseDir, f.log)
	f.reports(err, "batches/b1/config")

	if err := os.Chmod(f.path("batches/b1"), 0700); err != nil {
		t.Fatal(err)
	}
	f.reports(f.sweep("batches/b1"))
}

// Another sweep, or a batch that reuses the folder, must find it taken.
func TestCleanupStaleRunSnapshots_HoldsASnapshotWhileItRemovesIt(t *testing.T) {
	f := newSweepFixture(t)
	f.batch("batches/b1")
	f.abandonedSnapshot("batches/b1")
	probed := false
	_, err := cleanupStaleRunSnapshots(f.baseDir, f.log, func(path string) {
		probed = true
		snapshot, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		owner, release := sandbox.ProbeSnapshotOwner(snapshot)
		defer release()
		if owner != sandbox.SnapshotInUse {
			t.Error("the snapshot is free while the sweep is about to remove it")
		}
	})
	if err != nil || !probed {
		t.Fatalf("sweep: removal seen %t, error %v", probed, err)
	}
}

func TestCleanupStaleRunSnapshots_NeverFollowsALink(t *testing.T) {
	link := func(f *sweepFixture, target, rel string) {
		f.t.Helper()
		if err := os.MkdirAll(filepath.Dir(f.path(rel)), 0700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Symlink(target, f.path(rel)); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, level := range []struct{ name, link, target string }{
		{"batch", "batches/linked", "."},
		{"runs", "batches/linked/runs", "runs"},
		{"run", "batches/linked/runs/r1", "runs/r1"},
		{"batch config", "batches/linked/config", "config"},
		{"run config", "batches/linked/runs/r1/config", "runs/r1/config"},
	} {
		t.Run(level.name, func(t *testing.T) {
			// The target would be removed if it were swept by its own name.
			outside := newSweepFixture(t)
			outside.abandonedSnapshot("target")
			outside.abandonedSnapshot("target/runs/r1")
			before := outside.files()

			f := newSweepFixture(t)
			link(f, filepath.Join(outside.path("target"), level.target), level.link)
			f.reports(f.sweep(), level.link)
			if after := outside.files(); len(after) != len(before) {
				t.Errorf("the sweep changed the target outside the batches directory: %v", after)
			}
		})
		t.Run(level.name+" to a sibling", func(t *testing.T) {
			f := newSweepFixture(t)
			f.batch("batches/sibling")
			f.ownedSnapshot("batches/sibling")
			f.ownedSnapshot("batches/sibling/runs/r1")
			// Relative, because os.Root follows such a link inside its tree.
			target, err := filepath.Rel(filepath.Dir(f.path(level.link)), filepath.Join(f.path("batches/sibling"), level.target))
			if err != nil {
				t.Fatal(err)
			}
			link(f, target, level.link)
			f.reports(f.sweep(), level.link)
		})
	}
}

// The directories are swapped after the sweep decided to remove the snapshot,
// which is the moment a check by path could not cover.
func TestCleanupStaleRunSnapshots_SwapBeforeRemovalLeavesTheTargetAlone(t *testing.T) {
	for _, swapped := range []string{"batches/b1", "batches/b1/runs", "batches/b1/runs/r1", "batches/b1/runs/r1/config"} {
		t.Run(swapped, func(t *testing.T) {
			f := newSweepFixture(t)
			f.batch("batches/b1")
			f.abandonedSnapshot("batches/b1/runs/r1")
			outside := newSweepFixture(t)
			outside.abandonedSnapshot("batches/b1/runs/r1")
			before := outside.files()

			_, err := cleanupStaleRunSnapshots(f.baseDir, f.log, func(string) {
				if err := os.Rename(f.path(swapped), f.path("moved")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside.path(swapped), f.path(swapped)); err != nil {
					t.Fatal(err)
				}
			})
			if after := outside.files(); len(after) != len(before) {
				t.Errorf("the sweep deleted through the link: %v", after)
			}
			if _, statErr := os.Lstat(f.path(swapped)); statErr != nil {
				t.Errorf("the sweep removed the link: %v", statErr)
			}
			if swapped == "batches/b1/runs/r1/config" {
				f.reports(err, swapped)
			}
		})
	}
}

func TestCleanupStaleRunSnapshots_CoversRelocatedAndArchivedBatches(t *testing.T) {
	f := newSweepFixture(t)
	f.batch("relocated/moved", 1)
	f.index(batchindex.Batch{ID: "public-id", Path: f.path("relocated/moved"), Status: batchindex.StatusActive})
	f.finishedRun("public-id", "r1", 1)
	f.legacySnapshot("relocated/moved")
	f.abandonedSnapshot("relocated/moved/runs/r1")

	f.batch("archive/whole", 2)
	f.index(batchindex.Batch{ID: "whole", Path: f.path("archive/whole"), Status: batchindex.StatusArchived})
	f.finishedRun("whole", "r2", 2)
	f.legacySnapshot("archive/whole")

	f.batch("batches/partly", 3, 4)
	f.finishedRun("partly", "r3", 3)
	f.event(events.TypeRunStarted, "partly", "r4", 4)
	f.legacySnapshot("archive/partly/runs/r3")
	f.legacySnapshot("batches/partly")

	f.batch("relocated/unfinished", 5)
	f.index(batchindex.Batch{ID: "other-id", Path: f.path("relocated/unfinished"), Status: batchindex.StatusActive})
	f.event(events.TypeRunStarted, "other-id", "r5", 5)
	f.legacySnapshot("relocated/unfinished")

	f.reports(f.sweep("relocated/moved", "relocated/moved/runs/r1", "archive/whole", "archive/partly/runs/r3"),
		"batches/partly/config", "relocated/unfinished/config")
}

func TestCleanupStaleRunSnapshots_LeavesFoldersOutsideSandmanAlone(t *testing.T) {
	outside := newSweepFixture(t)
	outside.abandonedSnapshot("elsewhere")
	outside.abandonedSnapshot("elsewhere/runs/r1")
	f := newSweepFixture(t)
	f.index(batchindex.Batch{ID: "elsewhere", Path: outside.path("elsewhere"), Status: batchindex.StatusActive})
	f.index(batchindex.Batch{ID: "gone", Path: outside.path("gone"), Status: batchindex.StatusActive})

	err := outside.sweepWith(func() (int, error) { return CleanupStaleRunSnapshots(f.baseDir, f.log) })
	outside.reports(err, "elsewhere/config", "elsewhere/runs/r1/config")
}

// A repository can keep .sandman, or a directory in it, on another disk.
func TestCleanupStaleRunSnapshots_WorksThroughALinkedSandmanDir(t *testing.T) {
	for name, indexThroughLink := range map[string]bool{"index has the link": true, "index has the target": false} {
		t.Run(name, func(t *testing.T) {
			f := newSweepFixture(t)
			linked := filepath.Join(testenv.MkdirShort(t, "sm-daemon-"), ".sandman")
			if err := os.Symlink(f.baseDir, linked); err != nil {
				t.Fatal(err)
			}
			indexed := f.path("relocated/moved")
			if indexThroughLink {
				indexed = filepath.Join(linked, "relocated", "moved")
			}
			f.index(batchindex.Batch{ID: "public-id", Path: indexed, Status: batchindex.StatusActive})
			f.batch("relocated/moved", 1)
			f.finishedRun("public-id", "r1", 1)
			f.legacySnapshot("relocated/moved")
			f.batch("batches/b1", 2)
			f.abandonedSnapshot("batches/b1")

			f.reports(f.sweepWith(func() (int, error) { return CleanupStaleRunSnapshots(linked, f.log) }, "relocated/moved", "batches/b1"))
		})
	}
}
