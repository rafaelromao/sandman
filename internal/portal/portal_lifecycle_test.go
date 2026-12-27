package portal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
)

func TestPortal_LifecycleIsNotInferredFromDeadArtifacts(t *testing.T) {
	root := t.TempDir()
	batchID := "260618113825-abcd-42+1"
	id := "260618113825-abcd-42"
	batchDir := filepath.Join(root, ".sandman", "batches", batchID)
	created := time.Now().UTC().Add(-time.Minute)
	if err := os.MkdirAll(batchDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteManifest(batchDir, daemon.BatchManifest{Issues: []int{42, 43}, CreatedAt: created, RunTS: "260618113825", RunShortID: "abcd"}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.WriteRunManifest(batchDir, id, batchindex.RunManifest{RunID: id, BatchID: batchID, Status: batchindex.RunManifestStatusSuccess}); err != nil {
		t.Fatal(err)
	}
	addBatchToIndex(t, root, batchID, batchDir, []int{42, 43})
	list := []events.Event{{Type: "run.started", RunID: id, Issue: 42, Timestamp: created.Add(time.Second), Payload: map[string]any{"batch_id": batchID}}}
	rows, err := (&portalRunsView{}).computeFromEvents(root, list)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[int]portalRun)
	for _, row := range rows {
		seen[row.IssueNumber] = row
	}
	if row := seen[42]; row.Status != "running" || row.FinishedAt != nil {
		t.Fatalf("dead artifacts invented terminal outcome: %+v", row)
	}
	if row := seen[43]; row.Status != "unknown" || row.FinishedAt != nil {
		t.Fatalf("missing events invented lifecycle: %+v", row)
	}
}

func TestPortal_QueuedTerminalityControlsReviewPromotion(t *testing.T) {
	for _, phase := range []string{"run.queued", "run.capacity_queued"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			at := time.Now().UTC()
			list := []events.Event{
				{Type: "run.started", RunID: "parent", Issue: 42, Timestamp: at, Payload: map[string]any{"batch_id": "implementation"}},
				{Type: phase, RunID: "parent", Issue: 42, Timestamp: at.Add(time.Second), Payload: map[string]any{"batch_id": "implementation"}},
				{Type: "run.started", RunID: "review", Issue: 42, Timestamp: at.Add(2 * time.Second), Payload: map[string]any{"batch_id": "review-batch", "review": true, "pr_number": 99}},
			}
			rows, err := (&portalRunsView{}).computeFromEvents(root, list)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.RunID != "parent" {
					continue
				}
				// Neither readiness nor stale initial-queue evidence terminalizes
				// a started parent or hides its associated live review.
				want := "reviewing"
				if row.Status != want {
					t.Fatalf("phase %s parent=%+v, want %s", phase, row, want)
				}
				return
			}
			t.Fatal("missing implementation parent")
		})
	}
}

func TestPortal_TerminalQueuedReviewRetainsOutcome(t *testing.T) {
	root := t.TempDir()
	id := "260618113825-abcd-42-PR99"
	batchID := "260618113825-abcd-PR99"
	at := time.Now().UTC()
	list := []events.Event{{Type: "run.queued", RunID: id, Issue: 42, Timestamp: at, Payload: map[string]any{"batch_id": batchID, "review": true, "pr_number": 99, "terminal_placeholder": true}}}
	view := &portalRunsView{}
	rows, err := view.computeWithActiveRuns(root, list, view.groupEventsByRun(list), []portalActiveRun{{
		Key: id, RunID: id, BatchID: batchID, IssueNumber: 42, IssueNumbers: []int{42}, PRNumber: 99, StartedAt: at,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != "queued" || rows[0].FinishedAt == nil {
		t.Fatalf("review queue outcome revised: %+v", rows)
	}
}
