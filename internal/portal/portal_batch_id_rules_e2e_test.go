//go:build e2e

package portal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// The batch ID rules a Portal user can see: which ID a row shows, which log it
// serves, and which row an archive or abort request reaches. The rules of the
// run and archive commands are in internal/cmd/batch_id_rules_e2e_test.go.

const (
	portalRulesTS      = "260618113825"
	portalRulesShortID = "abcd"
)

// portalRulesBatchID returns the ID of a batch with that many issues, issue 42
// being the first.
func portalRulesBatchID(issues int) string {
	return runid.NewBatchID(runid.KindIssue, issues, "42", portalRulesTS, portalRulesShortID)
}

func requireBatchIDRulesGate(t *testing.T) {
	t.Helper()
	if !testenv.E2EGateAllowed(testenv.E2EScenarioBatchIDRules) {
		t.Skip("set SANDMAN_E2E_GATES=batch_id_rules (or all) to run e2e tests")
	}
}

// TestBatchIDRules_PortalBatchLabelAndDetailsRenderPublicBatchId covers
// behavior 6: the portal's /api/runs row must surface the public
// BatchId (the batch folder basename, including the "+N" suffix for
// multi-issue batches) on the Batch label and the Details tab
// payload, not the per-row RunID. Issue #1954 closed that ordering;
// this test pins it end-to-end.
func TestBatchIDRules_PortalBatchLabelAndDetailsRenderPublicBatchId(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := testenv.MkdirShort(t, "sm-slice10-p-")
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()

	ts := portalRulesTS
	shortid := portalRulesShortID
	batchID := runid.NewBatchID(runid.KindIssue, 2, "42", ts, shortid)
	rowRunID := runid.NewRunID(runid.KindIssue, "42", ts, shortid)

	if batchID == rowRunID {
		t.Fatalf("setup: multi-issue batch id %q must differ from row RunID %q", batchID, rowRunID)
	}
	if !strings.Contains(batchID, "+") {
		t.Fatalf("setup: multi-issue batch id %q must contain '+'", batchID)
	}

	batchDir := filepath.Join(layout.BatchesDir, batchID)
	runDir := filepath.Join(batchDir, "runs", rowRunID)
	if err := os.MkdirAll(runDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.log"), []byte("log line\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Wire a control socket under batchDir so the portal detects the
	// active row and surfaces it (issue #1924 contract:
	// active rows surface via control socket).
	createUnixRunSocket(t, filepath.Join(batchDir, "batch.sock"))

	// Write the manifest under the batch dir with the PUBLIC BatchId
	// (== batch dir basename, with "+N" for multi-issue).
	// confirmed batchKeyForActive prefers manifest.BatchId over Key.
	if err := daemon.WriteManifest(batchDir, daemon.BatchManifest{
		BatchId:   batchID,
		RunKind:   string(batchindex.KindIssue),
		Issues:    []int{42},
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	startedAt := now
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: startedAt, RunID: rowRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": batchID}},
	})

	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: batchID, Path: batchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	runs := readPortalRuns(t, server.URL)
	if len(runs) < 1 {
		t.Fatalf("expected at least 1 portal run, got %d: %#v", len(runs), runs)
	}
	var got portalRun
	for _, r := range runs {
		if r.RunID == rowRunID {
			got = r
			break
		}
	}
	if got.RunID == "" {
		t.Fatalf("missing portal run with RunID=%q (got %#v)", rowRunID, runs)
	}

	if got.RunID != rowRunID {
		t.Errorf("RunID = %q, want %q (per-row RunID is preserved for per-row actions)", got.RunID, rowRunID)
	}
	if got.BatchKey != batchID {
		t.Errorf("BatchKey = %q, want %q (portal Batch label / Details tab use public BatchId)", got.BatchKey, batchID)
	}

	resp, err := http.Get(server.URL + "/api/runs?runKey=" + rowRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /api/runs?runKey=..., got %d", resp.StatusCode)
	}
	var detail struct {
		Run portalRun `json:"run"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Run.BatchKey != batchID {
		t.Errorf("Details tab run.BatchKey = %q, want %q", detail.Run.BatchKey, batchID)
	}
}

// TestBatchIDRules_PortalLiveVsSavedVsArchivedLog covers behavior 7: the
// portal must serve the live tail for an active row, the saved log
// for a terminal row, and the archived log for a historical row.
// This test pins the live/saved/archived log resolution end-to-end
// through the public /api/runs endpoint.
func TestBatchIDRules_PortalLiveVsSavedVsArchivedLog(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()

	ts := portalRulesTS
	shortid := portalRulesShortID

	activeBatchID := runid.NewBatchID(runid.KindIssue, 1, "42", ts, shortid)
	activeRowID := runid.NewRunID(runid.KindIssue, "42", ts, shortid)
	activeBatchDir := filepath.Join(layout.BatchesDir, activeBatchID)
	activeRunDir := filepath.Join(activeBatchDir, "runs", activeRowID)
	if err := os.MkdirAll(activeRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	liveContent := "[live] first line\n[live] second line\n"
	if err := os.WriteFile(filepath.Join(activeRunDir, "run.log"), []byte(liveContent), 0644); err != nil {
		t.Fatal(err)
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-time.Minute), RunID: activeRowID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": activeBatchID}},
	})

	terminalBatchID := runid.NewBatchID(runid.KindIssue, 1, "43", ts, shortid)
	terminalRowID := runid.NewRunID(runid.KindIssue, "43", ts, shortid)
	terminalBatchDir := filepath.Join(layout.BatchesDir, terminalBatchID)
	terminalRunDir := filepath.Join(terminalBatchDir, "runs", terminalRowID)
	if err := os.MkdirAll(terminalRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	savedContent := "[saved] terminal first line\n[saved] terminal second line\n"
	if err := os.WriteFile(filepath.Join(terminalRunDir, "run.log"), []byte(savedContent), 0644); err != nil {
		t.Fatal(err)
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-2 * time.Minute), RunID: terminalRowID, Issue: 43, Payload: map[string]any{"branch": "43-fix", "batch_id": terminalBatchID}},
		{Type: "run.finished", Timestamp: now.Add(-time.Minute), RunID: terminalRowID, Issue: 43, Payload: map[string]any{"status": "success", "branch": "43-fix", "batch_id": terminalBatchID}},
	})

	archivedBatchID := runid.NewBatchID(runid.KindIssue, 1, "99", ts, shortid)
	archivedRowID := runid.NewRunID(runid.KindIssue, "99", ts, shortid)
	archiveDir := filepath.Join(layout.ArchiveDir, archivedBatchID)
	archivedRunDir := filepath.Join(archiveDir, "runs", archivedRowID)
	if err := os.MkdirAll(archivedRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	archivedContent := "[archived] historical first line\n[archived] historical second line\n"
	if err := os.WriteFile(filepath.Join(archivedRunDir, "run.log"), []byte(archivedContent), 0644); err != nil {
		t.Fatal(err)
	}
	archivedAt := now.Add(-time.Hour)
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-3 * time.Hour), RunID: archivedRowID, Issue: 99, Payload: map[string]any{"branch": "99-fix", "batch_id": archivedBatchID}},
		{Type: "run.finished", Timestamp: now.Add(-2 * time.Hour), RunID: archivedRowID, Issue: 99, Payload: map[string]any{"status": "success", "branch": "99-fix", "batch_id": archivedBatchID}},
	})

	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: activeBatchID, Path: activeBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42}},
		{ID: terminalBatchID, Path: terminalBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{43}},
		{ID: archivedBatchID, Path: archiveDir, Kind: batchindex.KindIssue, Status: batchindex.StatusArchived, CreatedAt: now, ArchivedAt: &archivedAt, Issues: []int{99}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	rowsByID := map[string]portalRun{}
	for _, row := range readPortalRuns(t, server.URL) {
		rowsByID[row.RunID] = row
	}
	active, ok := rowsByID[activeRowID]
	if !ok {
		t.Fatalf("missing active row %q", activeRowID)
	}
	if active.Archived {
		t.Errorf("active row marked Archived=true; want false")
	}
	if !active.SourceExists {
		t.Errorf("active row SourceExists=false; want true")
	}
	if strings.TrimSpace(active.Log) == "" {
		t.Errorf("active row Log is empty; want live tail")
	}
	if active.LogURL == "" {
		t.Errorf("active row LogURL is empty; want live URL")
	}

	terminal, ok := rowsByID[terminalRowID]
	if !ok {
		t.Fatalf("missing terminal row %q", terminalRowID)
	}
	if terminal.Archived {
		t.Errorf("terminal row marked Archived=true; want false")
	}
	if !terminal.SourceExists {
		t.Errorf("terminal row SourceExists=false; want true")
	}
	if !strings.Contains(terminal.Log, "terminal") {
		t.Errorf("terminal row Log = %q, want saved terminal content", terminal.Log)
	}

	hist, ok := rowsByID[archivedRowID]
	if !ok {
		t.Fatalf("missing historical row %q", archivedRowID)
	}
	if !hist.Archived {
		t.Errorf("historical row marked Archived=false; want true")
	}
	if !strings.Contains(hist.Log, "historical") {
		t.Errorf("historical row Log = %q, want archived log content", hist.Log)
	}
}

// TestBatchIDRules_ArchiveRunAlreadyArchivedReturns409 pins behavior 8e:
// re-archiving an already-archived row returns 409 with the existing
// ArchivePath echoed in the error body. The portal HTTP path is
// exercised end-to-end so the structured 409 body (carrying
// `archivePath`) is pinned; the CLI path surfaces the same status.
func TestBatchIDRules_ArchiveRunAlreadyArchivedReturns409(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := testenv.MkdirShort(t, "sm-slice10-a-")
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	runID := portalRulesBatchID(1)
	recordFinishedRuns(t, repoRoot, runID)
	batchDir := filepath.Join(repoRoot, ".sandman", "batches", runID)
	now := time.Now()
	if err := daemon.WriteRunManifest(batchDir, runID, batchindex.RunManifest{
		RunID: runID, BatchID: runID, Issue: 42, Kind: batchindex.KindIssue, CreatedAt: now, Status: batchindex.RunManifestStatusSuccess,
	}); err != nil {
		t.Fatal(err)
	}
	addBatchToIndex(t, repoRoot, runID, batchDir, []int{42})

	// Pre-create the archive target so the portal handler hits the
	// "already archived" branch.
	archiveRunDir := filepath.Join(repoRoot, ".sandman", "archive", runID, "runs", runID)
	if err := os.MkdirAll(archiveRunDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Stub the liveness probe so the portal treats the batch as
	// terminal (the on-disk batch.sock does not exist in this test).
	prevProbe := portalRunLivenessProbe
	t.Cleanup(func() { portalRunLivenessProbe = prevProbe })
	portalRunLivenessProbe = func(string) bool { return false }

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	body := `{"runId":"` + runID + `"}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/runs/archive", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", resp.StatusCode, respBody)
	}

	var payload struct {
		Error       string `json:"error"`
		ArchivePath string `json:"archivePath"`
	}
	if err := json.Unmarshal(respBody, &payload); err != nil {
		t.Fatalf("unmarshal 409 body: %v: %s", err, respBody)
	}
	if payload.Error == "" {
		t.Errorf("expected non-empty error message in 409 body, got %q", payload.Error)
	}
	// The portal handler surfaces the on-disk archive path (relative
	// to repoRoot) in the 409 body so the operator can inspect it.
	wantArchivePath := filepath.Join(".sandman", "archive", runID, "runs", runID)
	if payload.ArchivePath != wantArchivePath {
		t.Errorf("archivePath = %q, want %q (existing archive path must be echoed)", payload.ArchivePath, wantArchivePath)
	}
}

// TestBatchIDRules_ContinueSubjectPickerExposesPreviousRun pins behavior
// 9f: the portal subject picker exposes the previous run as a sibling
// entry on the continuation row. The picker derives its options from
// the per-row RunIDs visible on the continuation batch — both the
// new run and the prior run appear as options.
func TestBatchIDRules_ContinueSubjectPickerExposesPreviousRun(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()
	prevRunID := "prev-ts-abcd-42"
	newRunID := "new-ts-abcd-42"
	prevBatchID := prevRunID
	newBatchID := newRunID

	prevBatchDir := filepath.Join(layout.BatchesDir, prevBatchID)
	prevRunDir := filepath.Join(prevBatchDir, "runs", prevRunID)
	if err := os.MkdirAll(prevRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(prevRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prevRunDir, "run.log"), []byte("prev run log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	newBatchDir := filepath.Join(layout.BatchesDir, newBatchID)
	newRunDir := filepath.Join(newBatchDir, "runs", newRunID)
	if err := os.MkdirAll(newRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(newRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newRunDir, "run.log"), []byte("new run log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-time.Hour), RunID: prevRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.finished", Timestamp: now.Add(-30 * time.Minute), RunID: prevRunID, Issue: 42, Payload: map[string]any{"status": "success", "branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.continued", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"previous_run_id": prevRunID, "branch": "42-fix", "batch_id": newBatchID}},
		{Type: "run.started", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": newBatchID}},
	})

	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: prevBatchID, Path: prevBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now.Add(-time.Hour), Issues: []int{42}},
		{ID: newBatchID, Path: newBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	runs := readPortalRuns(t, server.URL)
	byID := map[string]portalRun{}
	for _, row := range runs {
		byID[row.RunID] = row
	}
	if _, ok := byID[newRunID]; !ok {
		t.Fatalf("missing new run row %q in portal runs", newRunID)
	}
	if _, ok := byID[prevRunID]; !ok {
		t.Fatalf("missing previous run row %q in portal runs (must be exposed as sibling on continuation)", prevRunID)
	}
}

// TestBatchIDRules_ContinuePickerSwitchesToPreviousRun pins behavior 9g:
// the previous run is selectable in the picker; switching to it shows
// the previous run's log and details. The /api/runs?runKey= endpoint
// is the picker switch seam; the response must echo the previous
// run's content.
func TestBatchIDRules_ContinuePickerSwitchesToPreviousRun(t *testing.T) {
	requireBatchIDRulesGate(t)
	prevStale := portalStaleCleaner
	portalStaleCleaner = func(string) error { return nil }
	t.Cleanup(func() { portalStaleCleaner = prevStale })
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()
	prevRunID := "prev-ts-abcd-42"
	newRunID := "new-ts-abcd-42"
	prevBatchID := prevRunID
	newBatchID := newRunID

	prevBatchDir := filepath.Join(layout.BatchesDir, prevBatchID)
	prevRunDir := filepath.Join(prevBatchDir, "runs", prevRunID)
	if err := os.MkdirAll(prevRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(prevRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	prevLogContent := "previous run log line one\nprevious run log line two\n"
	if err := os.WriteFile(filepath.Join(prevRunDir, "run.log"), []byte(prevLogContent), 0644); err != nil {
		t.Fatal(err)
	}
	newBatchDir := filepath.Join(layout.BatchesDir, newBatchID)
	newRunDir := filepath.Join(newBatchDir, "runs", newRunID)
	if err := os.MkdirAll(newRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(newRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newRunDir, "run.log"), []byte("new run log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-time.Hour), RunID: prevRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.finished", Timestamp: now.Add(-30 * time.Minute), RunID: prevRunID, Issue: 42, Payload: map[string]any{"status": "success", "branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.continued", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"previous_run_id": prevRunID, "branch": "42-fix", "batch_id": newBatchID}},
		{Type: "run.started", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": newBatchID}},
	})

	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: prevBatchID, Path: prevBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now.Add(-time.Hour), Issues: []int{42}},
		{ID: newBatchID, Path: newBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/runs?runKey=" + prevRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Run portalRun `json:"run"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, body)
	}
	if detail.Run.RunID != prevRunID {
		t.Errorf("picker switch RunID = %q, want %q (previous run selected)", detail.Run.RunID, prevRunID)
	}
	if !strings.Contains(detail.Run.Log, "previous run log line one") {
		t.Errorf("picker switch log = %q, want previous run log content", detail.Run.Log)
	}
}

// TestBatchIDRules_ContinueDoesNotRenderContinuationChip pins behavior 9h:
// no new "Continuation" chip is rendered. The portalRun struct has
// no `Continuation` field; the JSON envelope for /api/runs must not
// carry a "continuation" key for the continuation row either. We
// pin the absence by inspecting the raw JSON payload: a future
// regression that adds a chip field would surface here as an
// unexpected key.
func TestBatchIDRules_ContinueDoesNotRenderContinuationChip(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := testenv.MkdirShort(t, "sm-slice10-c-")
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()
	prevRunID := "prev-ts-abcd-42"
	newRunID := "new-ts-abcd-42"
	prevBatchID := prevRunID
	newBatchID := newRunID

	prevBatchDir := filepath.Join(layout.BatchesDir, prevBatchID)
	prevRunDir := filepath.Join(prevBatchDir, "runs", prevRunID)
	if err := os.MkdirAll(prevRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(prevRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	newBatchDir := filepath.Join(layout.BatchesDir, newBatchID)
	newRunDir := filepath.Join(newBatchDir, "runs", newRunID)
	if err := os.MkdirAll(newRunDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(newRunDir, daemon.BatchManifest{Issues: []int{42}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now.Add(-time.Hour), RunID: prevRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.finished", Timestamp: now.Add(-30 * time.Minute), RunID: prevRunID, Issue: 42, Payload: map[string]any{"status": "success", "branch": "42-fix", "batch_id": prevBatchID}},
		{Type: "run.continued", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"previous_run_id": prevRunID, "branch": "42-fix", "batch_id": newBatchID}},
		{Type: "run.started", Timestamp: now, RunID: newRunID, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": newBatchID}},
	})

	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: prevBatchID, Path: prevBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now.Add(-time.Hour), Issues: []int{42}},
		{ID: newBatchID, Path: newBatchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	// Fetch the raw /api/runs JSON. A future regression that adds a
	// chip-style field (e.g. "Continuation", "IsContinuation",
	// "continuedFrom") would surface as an unexpected JSON key
	// here.
	resp, err := http.Get(server.URL + "/api/runs")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(body))
	for _, forbidden := range []string{`"continuation":`, `"iscontinuation":`, `"continuedfrom":`, `"continued":`} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("portal /api/runs payload contains forbidden %q chip field (no Continuation chip must be rendered):\n%s", forbidden, string(body))
		}
	}
}

// TestBatchIDRules_AbortResolvesByRunID pins behavior 10: the portal abort
// endpoint resolves the targeted row by RunID. Two siblings live in
// the same batch; aborting one leaves the other untouched.
func TestBatchIDRules_AbortResolvesByRunID(t *testing.T) {
	requireBatchIDRulesGate(t)
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}

	layout := paths.NewLayout(nil, repoRoot)
	now := time.Now()
	firstRow := runid.NewRunID(runid.KindIssue, "42", portalRulesTS, portalRulesShortID)
	secondRow := runid.NewRunID(runid.KindIssue, "43", portalRulesTS, portalRulesShortID)
	batchID := portalRulesBatchID(2)
	batchDir := filepath.Join(layout.BatchesDir, batchID)

	for _, row := range []string{firstRow, secondRow} {
		runDir := filepath.Join(batchDir, "runs", row)
		if err := os.MkdirAll(runDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := daemon.WriteManifest(runDir, daemon.BatchManifest{Issues: []int{42, 43}, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	writePortalLog(t, layout.EventsLogPath, []events.Event{
		{Type: "run.started", Timestamp: now, RunID: firstRow, Issue: 42, Payload: map[string]any{"branch": "42-fix", "batch_id": batchID}},
		{Type: "run.started", Timestamp: now, RunID: secondRow, Issue: 43, Payload: map[string]any{"branch": "43-fix", "batch_id": batchID}},
	})
	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{
		{ID: batchID, Path: batchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusActive, CreatedAt: now, Issues: []int{42, 43}},
	}}
	if err := idx.Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}

	prevAborter := portalRunAborter
	t.Cleanup(func() { portalRunAborter = prevAborter })
	portalRunAborter = func(ctx context.Context, repoRootArg, runKey string, issueNumber int) error {
		if runKey != firstRow {
			t.Errorf("expected aborter called with first-row RunID %q, got %q", firstRow, runKey)
		}
		if issueNumber != 42 {
			t.Errorf("expected aborter called with issue 42, got %d", issueNumber)
		}
		return (&events.JSONLLogger{Path: filepath.Join(repoRootArg, ".sandman", "events.jsonl")}).Log(events.Event{Type: "run.aborted", Timestamp: time.Now(), RunID: firstRow, Issue: 42, Payload: map[string]any{"status": "aborted", "branch": "42-fix", "batch_id": batchID}})
	}

	server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
	defer server.Close()

	body := `{"runKey":"` + firstRow + `","issue":42}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/runs/abort", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		got, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, got)
	}

	if _, err := os.Stat(filepath.Join(batchDir, "runs", secondRow)); err != nil {
		t.Errorf("sibling run dir %q must remain after aborting first row, got: %v", filepath.Join(batchDir, "runs", secondRow), err)
	}
}
