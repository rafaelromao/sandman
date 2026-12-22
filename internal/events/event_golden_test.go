package events

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// eventGoldenPath holds one serialized line per event type. The log is
// append-only and outlives the binary that wrote it, so these bytes are a
// contract: add a line for a new type, and never edit an existing one unless
// the schema is meant to change.
const eventGoldenPath = "testdata/event_types.golden.jsonl"

// goldenEvents returns one representative event per type, in the order of the
// golden file. Payloads have the shapes the runtime writes, and the envelopes
// cover an issue, a null issue, no RunID and no payload.
func goldenEvents() []Event {
	const (
		runID   = "260618113825-abcd-42"
		batchID = "260618113825-abcd"
		headSHA = "1111111111111111111111111111111111111111"
	)
	issue := 42
	at := time.Date(2026, 6, 18, 11, 38, 25, 123456789, time.UTC)
	event := func(eventType string, payload map[string]any) Event {
		return Event{Type: eventType, Timestamp: at, RunID: runID, Issue: issue, IssueRef: &issue, Payload: payload}
	}
	ciRecovery := map[string]any{
		"protocol": "ci-recovery/v1", "window_started_unix_seconds": int64(1781782705), "status_checks": 1,
		"pull_request": 7, "head_sha": headSHA, "failed_checks": []any{map[string]any{"workflow": "CI", "name": "build"}},
	}
	shortage := map[string]any{
		"protocol": "ci-shortage-recovery/v1", "window_started_unix_seconds": int64(1781782705), "rerun_requests": 1,
		"shortage_checks": []string{"CI / build"}, "source": map[string]any{"run_id": int64(9876543210), "attempt": 1},
	}
	return []Event{
		event("run.started", map[string]any{
			"batch_id": batchID, "branch": "42-fix-bug", "base_branch": "main", "issue_title": "Fix <bug> & \"quote\"",
			"parallel": 1, "retries": 1, "review_timeout": 1800, "container_capacity_set": false,
			"prompt_args": map[string]string{"EXTRA": "value"},
		}),
		event("run.continued", map[string]any{
			"batch_id": batchID, "branch": "42-fix-bug", "previous_run_id": "260617090000-aaaa-42",
			"review": true, "pr_number": 7, "issue_number": 42, "review_focus": "",
		}),
		event("run.queued", map[string]any{"blocked_by": []int{40, 41}, "initial_admission": true}),
		event("run.capacity_queued", map[string]any{
			"ready_continuation": true, "reuse_session": true, "usage_limit_waited_seconds": int64(600),
			"review_request": map[string]any{"head_sha": headSHA, "response_count": 0},
		}),
		event("run.blocked", map[string]any{"blocked_by": []int{40}, "batch_id": batchID}),
		event("run.retry", map[string]any{
			"attempt": 2, "max_attempts": 2, "previous_status": "failure", "reason": "agent-failed",
			"branch": "42-fix-bug", "last_log_lines": []string{"line 1", "line 2"},
		}),
		event("run.idle_timeout", map[string]any{
			"issue": 42, "idle_seconds": 3600.25, "idle_timeout_seconds": 3600, "attempt": 1,
			"reason": "run_idle_timeout", "last_log_lines": []string(nil),
		}),
		{Type: "run.warning", Timestamp: at, Issue: issue, IssueRef: &issue, Payload: map[string]any{
			"branch": "42-fix-bug", "message": "restore worktree git paths: exit status 128",
		}},
		event("run.await", map[string]any{
			"await": true, "await_reason": "pending", "gate": "pending", "retries_total": 1,
			"ci_wait": map[string]any{"head_sha": headSHA, "deadline_unix_seconds": int64(1781784505)},
		}),
		event("run.resumed", map[string]any{"reason": "feedback", "gate": "actionable-feedback", "run_id": runID}),
		event("run.finished", map[string]any{
			"status": "success", "branch": "42-fix-bug", "base_branch": "main", "worktree_state": "cleaned",
			"retries_total": 1, "retries_done": 0,
		}),
		{Type: "run.aborted", Timestamp: at, RunID: "fix-bug-1781782705", Payload: map[string]any{
			"status": "aborted", "aborted_by": []int{40},
		}},
		{Type: "run.cancelled", Timestamp: at, RunID: runID, Issue: issue},
		event("ci.recovery.status_check", map[string]any{"ci_recovery": ciRecovery, "status_decision": "attempt"}),
		event("ci.recovery.rerun_intent", map[string]any{
			"ci_recovery": ciRecovery, "mutation_intent": map[string]any{"id": "intent-1", "job_id": int64(555), "workflow_attempt": 1},
		}),
		event("ci.recovery.rerun_outcome", map[string]any{
			"ci_recovery": ciRecovery, "intent_id": "intent-1", "rerun_outcome": "confirmed", "workflow_attempt": 2,
		}),
		event("ci.shortage_recovery.window_opened", map[string]any{"ci_shortage_recovery": shortage}),
		event("ci.shortage_recovery.status_check", map[string]any{"ci_shortage_recovery": shortage, "status_decision": "skip"}),
		event("ci.shortage_recovery.rerun_intent", map[string]any{"ci_shortage_recovery": shortage, "batch_id": batchID}),
		event("ci.shortage_recovery.rerun_outcome", map[string]any{
			"ci_shortage_recovery": shortage, "intent_id": "intent-2", "rerun_outcome": "accepted-unconfirmed",
		}),
		event("ci.shortage_recovery.binding_retired", map[string]any{"ci_shortage_recovery": shortage, "base_branch": "main"}),
	}
}

// writeEventLog returns the bytes a real log file holds after list is logged.
func writeEventLog(t *testing.T, list []Event) []byte {
	t.Helper()
	logger := &JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	for _, event := range list {
		if err := logger.Log(event); err != nil {
			t.Fatalf("log %s: %v", event.Type, err)
		}
	}
	data, err := os.ReadFile(logger.Path)
	if err != nil {
		t.Fatalf("read event log: %v", err)
	}
	return data
}

func assertGoldenLines(t *testing.T, got []byte) {
	t.Helper()
	want, err := os.ReadFile(eventGoldenPath)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if bytes.Equal(got, want) {
		return
	}
	gotLines, wantLines := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := range max(len(gotLines), len(wantLines)) {
		var gotLine, wantLine []byte
		if i < len(gotLines) {
			gotLine = gotLines[i]
		}
		if i < len(wantLines) {
			wantLine = wantLines[i]
		}
		if !bytes.Equal(gotLine, wantLine) {
			t.Errorf("line %d:\n got %s\nwant %s", i+1, gotLine, wantLine)
		}
	}
}

func TestEventSerializationGolden(t *testing.T) {
	t.Parallel()
	assertGoldenLines(t, writeEventLog(t, goldenEvents()))
}

// A log written by any version must survive a read and rewrite unchanged.
func TestEventSerializationGolden_ReadAndRewrite(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(eventGoldenPath)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, golden, 0o644); err != nil {
		t.Fatalf("seed event log: %v", err)
	}
	list, err := (&JSONLLogger{Path: path}).Read()
	if err != nil {
		t.Fatalf("read event log: %v", err)
	}
	assertGoldenLines(t, writeEventLog(t, list))
}
