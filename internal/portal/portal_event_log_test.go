package portal

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
)

func TestPortalMappedRewriteRevokesArchiveEligibility(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	layout := paths.NewLayout(nil, root)
	runID := fixtureRunID("42")
	batch := batchindex.Batch{ID: runID, Path: filepath.Join(layout.BatchesDir, runID), Kind: batchindex.KindIssue, Status: batchindex.StatusActive, Issues: []int{42}}
	live := filepath.Join(batch.Path, "runs", runID)
	if err := os.MkdirAll(live, 0700); err != nil {
		t.Fatal(err)
	}
	idx := &batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{batch}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}
	started := time.Unix(1760000000, 0).UTC()
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: events.TypeRunStarted, RunID: runID, Issue: 42, Timestamp: started, Payload: map[string]any{"branch": "42-fix"}},
		{Type: events.TypeRunFinished, RunID: runID, Issue: 42, Timestamp: started.Add(time.Minute), Payload: map[string]any{"status": "success", "branch": "42-fix"}},
	})
	f, err := os.OpenFile(layout.EventsLogPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	data, err := unix.Mmap(int(f.Fd()), 0, int(info.Size()), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(data)
	pos := bytes.Index(data, []byte(`"run.finished"`))
	if pos < 0 {
		t.Fatal("missing terminal event")
	}
	// Dirty this page before the initial read. Another store to the same
	// mapping need not advance either file timestamp.
	data[pos] = '"'
	time.Sleep(1100 * time.Millisecond)
	log := events.NewIncrementalLog(&events.JSONLLogger{Path: layout.EventsLogPath})
	server := newPortalServerWithLog(root, DefaultHost, log)
	before, err := server.runsIndex.SummarySnapshot(t.Context(), "")
	if err != nil || len(before.Runs) != 1 || before.Runs[0].Status != "success" || before.ETag == "" {
		t.Fatalf("initial summary = %+v, %v", before, err)
	}
	copy(data[pos:], `"run.await"   `)
	after, err := server.runsIndex.SummarySnapshot(t.Context(), before.ETag)
	if err != nil || after.NotModified || after.ETag == before.ETag || len(after.Runs) != 1 || after.Runs[0].Status != "waiting" {
		t.Fatalf("mapped rewrite summary = %+v, %v", after, err)
	}
	got, err := events.ReadRunStates(log)
	if err != nil {
		t.Fatal(err)
	}
	want, err := events.ReadRunStates(&events.JSONLLogger{Path: layout.EventsLogPath})
	if err != nil || !reflect.DeepEqual(got, want) || !got[runID].IsAwaiting() {
		t.Fatalf("read = %+v, full = %+v, %v", got, want, err)
	}
	var conflict *portalArchiveError
	if _, err := server.archivePortalRun(runID); !errors.As(err, &conflict) || conflict.status != http.StatusConflict {
		t.Fatalf("portal archive = %v", err)
	}
	var nonterminal *daemon.NonTerminalRowError
	if _, err := daemon.ArchiveRow(root, &batch, runID, log); !errors.As(err, &nonterminal) {
		t.Fatalf("direct archive = %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal(err)
	}
}

func TestPortalRejectsNonRegularEventLog(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "injected.jsonl")
	log := events.NewIncrementalLog(&events.JSONLLogger{Path: path})
	if err := log.Log(events.Event{RunID: fixtureRunID("42"), Type: events.TypeRunStarted, Issue: 42}); err != nil {
		t.Fatal(err)
	}
	server := newPortalServerWithLog(root, DefaultHost, log)
	before, err := server.runsIndex.SummarySnapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	terminal := portalSavedLogTerminal(log, fixtureRunID("42"))
	if done, err := terminal(t.Context()); err != nil || done {
		t.Fatalf("started stream: %v, %v", done, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if done, err := terminal(t.Context()); err == nil || done {
		t.Fatalf("stream certified a FIFO: %v, %v", done, err)
	}
	if _, err := log.Read(); err == nil {
		t.Error("Read accepted a FIFO as an empty log")
	}
	if _, err := events.ReadRunStates(log); err == nil {
		t.Error("ReadRunStates accepted a FIFO")
	}
	if _, err := server.runsIndex.Snapshot(t.Context()); err == nil {
		t.Error("served a stale view after FIFO replacement")
	}
	if _, err := server.runsIndex.SummarySnapshot(t.Context(), before.ETag); err == nil {
		t.Error("served a stale summary after FIFO replacement")
	}
}
