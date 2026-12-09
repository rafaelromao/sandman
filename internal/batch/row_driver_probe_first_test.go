package batch

import (
	"context"
	"testing"
	"time"
)

type probeFirstCheckpointRecorder struct {
	*rowDriverWaitRecorder
	probeFirst *[]bool
}

func (r *probeFirstCheckpointRecorder) Checkpoint(run RunSpec, cursor ContinuationCursor, ready bool, interval time.Duration) error {
	*r.probeFirst = append(*r.probeFirst, cursor.quotaAllowance.probeFirstPending())
	return r.rowDriverGateFake.Checkpoint(run, cursor, ready, interval)
}

type probeFirstScenario struct {
	now        *rowDriverClockFake
	events     []string
	waits      []time.Duration
	probeFirst []bool
	gates      *probeFirstCheckpointRecorder
}

func newProbeFirstScenario() *probeFirstScenario {
	s := &probeFirstScenario{now: &rowDriverClockFake{now: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)}}
	s.gates = &probeFirstCheckpointRecorder{
		rowDriverWaitRecorder: &rowDriverWaitRecorder{
			rowDriverGateFake: &rowDriverGateFake{clock: s.now, events: &s.events},
			waits:             &s.waits,
		},
		probeFirst: &s.probeFirst,
	}
	return s
}

// recoveredQuotaCursor is a quota wait recovered by a new continuation: one
// hour of completed polling, a provider reset three hours away, and the
// probe-first claim the orchestrator grants a new batch.
func recoveredQuotaCursor(now time.Time, probeFirst bool) ContinuationCursor {
	allowance := usageLimitAllowance{probe: true, waited: time.Hour, providerReset: now.Add(3 * time.Hour)}
	if probeFirst {
		allowance = allowance.withProbeFirst()
	}
	return ContinuationCursor{Mode: ModeContinue, ReuseSession: true, quotaAllowance: allowance}
}

func (s *probeFirstScenario) drive(t *testing.T, executor *rowDriverExecutorFake, cursor ContinuationCursor) rowDriverOutcome {
	t.Helper()
	executor.events = &s.events
	executor.started = true
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-b", Branch: "42-fix", BaseBranch: "main"}
	return newRowDriver(executor, s.gates, s.now).Drive(context.Background(), run, cursor, rowDriverOptions{
		Awaiting: true, Recovering: true, NextPollAt: s.now.now.Add(3 * time.Hour),
		ReleaseAwaitCapacity: true,
	})
}

func firstIndex(events []string, event string) int {
	for index, got := range events {
		if got == event {
			return index
		}
	}
	return -1
}

func TestRowDriverProbeFirstLaunchesBeforeAFutureProviderReset(t *testing.T) {
	s := newProbeFirstScenario()
	executor := &rowDriverExecutorFake{
		results:      []AgentRunResult{{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"}},
		observations: []lifecycleVerdict{{Action: lifecycleResume}},
	}

	got := s.drive(t, executor, recoveredQuotaCursor(s.now.now, true))

	if got.Result.Status != "success" || executor.executeCalls != 1 {
		t.Fatalf("Drive = %+v executions=%d; want one immediate successful probe", got, executor.executeCalls)
	}
	if len(s.waits) != 0 {
		t.Fatalf("waits = %v; a probe-first continuation must not honor the recorded reset", s.waits)
	}
	if !executor.cursors[0].quotaAllowance.probing() || executor.cursors[0].quotaAllowance.waited != time.Hour {
		t.Fatalf("probe cursor allowance = %+v; want the restored probe with its one hour, the skipped wait uncharged", executor.cursors[0].quotaAllowance)
	}
	if executor.cursors[0].quotaAllowance.probeFirstPending() {
		t.Fatal("the probe launched with its probe-first claim still pending")
	}
	if !executor.cursors[0].ReuseSession {
		t.Fatal("the probe-first launch dropped session reuse")
	}
}

func TestRowDriverFailedProbeFirstRearmsFromTheNewProviderReset(t *testing.T) {
	s := newProbeFirstScenario()
	newReset := s.now.now.Add(40 * time.Minute)
	executor := &rowDriverExecutorFake{
		results: []AgentRunResult{
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "await", UsageLimitReached: true, UsageLimitDeadline: s.now.now.Add(4 * time.Hour), UsageLimitResetAt: newReset},
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"},
		},
		observations: []lifecycleVerdict{{Action: lifecycleResume}, {Action: lifecycleResume}},
	}

	got := s.drive(t, executor, recoveredQuotaCursor(s.now.now, true))

	if got.Result.Status != "success" || executor.executeCalls != 2 {
		t.Fatalf("Drive = %+v executions=%d; want probe, re-armed wait, then success", got, executor.executeCalls)
	}
	if executeAt, waitAt := firstIndex(s.events, "execute"), firstIndex(s.events, "wait"); executeAt == -1 || waitAt == -1 || executeAt > waitAt {
		t.Fatalf("events = %v; the probe must run before any wait", s.events)
	}
	if len(s.waits) != 1 || s.waits[0] != 40*time.Minute {
		t.Fatalf("waits = %v; want one wait until the new provider reset", s.waits)
	}
	second := executor.cursors[1]
	if second.quotaAllowance.waited != time.Hour+40*time.Minute {
		t.Fatalf("waited = %v; want 1h40m (the skipped three-hour wait is not charged)", second.quotaAllowance.waited)
	}
	if !second.ReuseSession || second.quotaAllowance.probeFirstPending() {
		t.Fatalf("second launch cursor = %+v; want session reuse kept and no second probe-first", second)
	}
	for index, pending := range s.probeFirst {
		if pending {
			t.Fatalf("checkpoint %d still records probe-first after the probe: %v", index, s.probeFirst)
		}
	}
}

func TestRowDriverFailedProbeFirstWithoutResetFallsBackToTenMinutes(t *testing.T) {
	s := newProbeFirstScenario()
	executor := &rowDriverExecutorFake{
		results: []AgentRunResult{
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "await", UsageLimitReached: true, UsageLimitDeadline: s.now.now.Add(4 * time.Hour)},
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"},
		},
		observations: []lifecycleVerdict{{Action: lifecycleResume}, {Action: lifecycleResume}},
	}

	s.drive(t, executor, recoveredQuotaCursor(s.now.now, true))

	if len(s.waits) != 1 || s.waits[0] != usageLimitPollInterval {
		t.Fatalf("waits = %v; want the ten-minute fallback after a probe without reset evidence", s.waits)
	}
}

// Without a probe-first claim (a re-entry within the same continuation) the
// recovered schedule is honored.
func TestRowDriverWithoutProbeFirstHonorsTheRecoveredSchedule(t *testing.T) {
	s := newProbeFirstScenario()
	executor := &rowDriverExecutorFake{
		results:      []AgentRunResult{{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"}},
		observations: []lifecycleVerdict{{Action: lifecycleResume}, {Action: lifecycleResume}},
	}

	s.drive(t, executor, recoveredQuotaCursor(s.now.now, false))

	if len(s.waits) == 0 || s.waits[0] != 3*time.Hour {
		t.Fatalf("waits = %v; want the recovered three-hour schedule honored", s.waits)
	}
	if executeAt, waitAt := firstIndex(s.events, "execute"), firstIndex(s.events, "wait"); executeAt < waitAt {
		t.Fatalf("events = %v; launched before the recovered schedule", s.events)
	}
}
