package batch

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

type rowDriverExecutorFake struct {
	gotRun            RunSpec
	gotCursor         ContinuationCursor
	cursors           []ContinuationCursor
	result            AgentRunResult
	started           bool
	results           []AgentRunResult
	observations      []lifecycleVerdict
	onObserve         func()
	events            *[]string
	observeCalls      int
	executeCalls      int
	awaitObserveCalls int
}

func (f *rowDriverExecutorFake) ExecuteRun(_ context.Context, run RunSpec, cursor ContinuationCursor) (AgentRunResult, bool) {
	f.gotRun, f.gotCursor = run, cursor
	f.cursors = append(f.cursors, cursor)
	f.executeCalls++
	f.record("execute")
	if len(f.results) > 0 {
		result := f.results[0]
		f.results = f.results[1:]
		return result, f.started
	}
	return f.result, f.started
}

func (f *rowDriverExecutorFake) ObserveRun(context.Context, RunSpec, ContinuationCursor) lifecycleVerdict {
	f.observeCalls++
	f.record("observe")
	if f.onObserve != nil {
		f.onObserve()
	}
	if len(f.observations) == 0 {
		return lifecycleVerdict{}
	}
	verdict := f.observations[0]
	f.observations = f.observations[1:]
	return verdict
}

func (f *rowDriverExecutorFake) ObserveAwaitingRun(ctx context.Context, run RunSpec, cursor ContinuationCursor) lifecycleVerdict {
	f.awaitObserveCalls++
	return f.ObserveRun(ctx, run, cursor)
}

func (f *rowDriverExecutorFake) PersistAwait(context.Context, RunSpec, ContinuationCursor, map[string]any) error {
	f.record("persist-await")
	return nil
}

func (f *rowDriverExecutorFake) FinishObserved(_ context.Context, _ RunSpec, _ ContinuationCursor, verdict lifecycleVerdict) AgentRunResult {
	f.record("finish")
	return AgentRunResult{Status: verdict.status()}
}

func (f *rowDriverExecutorFake) record(event string) {
	if f.events != nil {
		*f.events = append(*f.events, event)
	}
}

type rowDriverGateFake struct {
	acquires       int
	releases       int
	paused         bool
	pauseChecks    int
	waitErr        error
	onWait         func()
	onAcquire      func()
	afterWaitQuota func()
	clock          *rowDriverClockFake
	events         *[]string
	readyEvidence  []map[string]any
	readyRetries   []*ordinaryRetryState
}

func (f *rowDriverGateFake) Acquire(_ context.Context, _ bool, opportunity awaitOpportunity, observe func() (rowObservationOutcome, error), _ time.Duration) (awaitOpportunity, rowObservationOutcome, error) {
	f.acquires++
	f.record("acquire")
	if observe != nil {
		outcome, err := observe()
		if err != nil || outcome.Kind != rowObservationNone {
			return opportunity, outcome, err
		}
	}
	if f.onAcquire != nil {
		f.onAcquire()
	}
	return opportunity, rowObservationOutcome{}, nil
}

func (f *rowDriverGateFake) Release(bool) { f.releases++; f.record("release") }

func (f *rowDriverGateFake) QuotaPaused() bool {
	f.pauseChecks++
	f.record("quota-check")
	return f.paused && f.pauseChecks == 1
}

func (f *rowDriverGateFake) WaitQuota(_ context.Context, observe func() (rowObservationOutcome, error), _ time.Duration) (rowObservationOutcome, error) {
	f.record("quota-wait")
	var result rowObservationOutcome
	var resultErr error
	if observe != nil {
		outcome, err := observe()
		if err != nil || outcome.Kind != rowObservationNone {
			result, resultErr = outcome, err
		}
	}
	if f.afterWaitQuota != nil {
		f.afterWaitQuota()
	}
	f.paused = false
	return result, resultErr
}

func (f *rowDriverGateFake) Wait(ctx context.Context, interval time.Duration) error {
	f.record("wait")
	if f.clock != nil {
		f.clock.now = f.clock.now.Add(interval)
	}
	if f.onWait != nil {
		f.onWait()
	}
	if f.waitErr != nil {
		return f.waitErr
	}
	return ctx.Err()
}

func (f *rowDriverGateFake) RecordQuotaPaused(RunSpec, ContinuationCursor, bool, bool, time.Time) error {
	f.record("record-quota-paused")
	return nil
}

func (f *rowDriverGateFake) RecordReady(_ RunSpec, _ ContinuationCursor, evidence map[string]any, selectedRetry *ordinaryRetryState, _ time.Time) error {
	copy := make(map[string]any, len(evidence))
	for key, value := range evidence {
		copy[key] = value
	}
	f.readyEvidence = append(f.readyEvidence, copy)
	if selectedRetry == nil {
		f.readyRetries = append(f.readyRetries, nil)
	} else {
		selected := *selectedRetry
		f.readyRetries = append(f.readyRetries, &selected)
	}
	if evidence["reason"] == "quota-probe-ready" {
		f.record("record-quota-ready")
	} else {
		f.record("record-ready")
	}
	return nil
}

func (f *rowDriverGateFake) Checkpoint(_ RunSpec, _ ContinuationCursor, ready bool, _ time.Duration) error {
	if ready {
		f.record("checkpoint-ready")
	} else {
		f.record("checkpoint-await")
	}
	return nil
}

func (f *rowDriverGateFake) Report(AgentRunResult, bool) {}

func (f *rowDriverGateFake) record(event string) {
	if f.events != nil {
		*f.events = append(*f.events, event)
	}
}

type rowDriverClockFake struct{ now time.Time }

func (f *rowDriverClockFake) Now() time.Time { return f.now }

type rowDriverAbortFake struct {
	calls  int
	events *[]string
}

func (f *rowDriverAbortFake) Abort(_ context.Context, run RunSpec, _ ContinuationCursor, result AgentRunResult) AgentRunResult {
	f.calls++
	if f.events != nil {
		*f.events = append(*f.events, "abort")
	}
	result.IssueNumber, result.RunID, result.Branch, result.Status = run.IssueNumber, run.RunID, run.Branch, "aborted"
	return result
}

func TestRowDriverPassesRunIdentityAndContinuationCursor(t *testing.T) {
	ctx := context.Background()
	run := RunSpec{
		RunID: "run-42", IssueNumber: 42, BatchID: "batch-a",
		Branch: "42-fix-row-driver", BaseBranch: "main",
	}
	cursor := ContinuationCursor{
		Mode: ModeContinue, ReuseSession: true,
		PreviousRunID: "run-42", PreviousRunBatchID: "batch-before",
	}
	want := AgentRunResult{IssueNumber: 42, RunID: run.RunID, Branch: run.Branch, Status: "success"}
	executor := &rowDriverExecutorFake{result: want, started: true}
	gates := &rowDriverGateFake{}
	clock := &rowDriverClockFake{now: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)}

	got := newRowDriver(executor, gates, clock).Drive(ctx, run, cursor)
	if !reflect.DeepEqual(got.Result, want) || !got.Started {
		t.Fatalf("Drive = %+v, want result %+v and started", got, want)
	}
	if executor.gotRun != run {
		t.Fatalf("executor Run spec = %+v, want unchanged identity %+v", executor.gotRun, run)
	}
	if executor.gotCursor != cursor {
		t.Fatalf("executor cursor = %+v, want %+v", executor.gotCursor, cursor)
	}
	if gates.acquires != 1 || gates.releases != 1 {
		t.Fatalf("gate acquire/release = %d/%d, want one admitted execution", gates.acquires, gates.releases)
	}
}

func TestRowDriverAdvancesCursorWithoutChangingRunIdentity(t *testing.T) {
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	executor := &rowDriverExecutorFake{
		started: true,
		results: []AgentRunResult{
			{IssueNumber: 42, RunID: run.RunID, Branch: run.Branch, Status: "await"},
			{IssueNumber: 42, RunID: run.RunID, Branch: run.Branch, Status: "success"},
		},
		observations: []lifecycleVerdict{{Action: lifecycleResume}, {Action: lifecycleResume}},
	}
	gates := &rowDriverGateFake{}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}).Drive(context.Background(), run, ContinuationCursor{
		Mode: ModeFresh,
	}, rowDriverOptions{
		ReleaseAwaitCapacity: true,
		PollInterval:         func(int) time.Duration { return time.Nanosecond },
	})

	if got.Result.Status != "success" || executor.executeCalls != 2 {
		t.Fatalf("Drive = %+v, executions = %d; want same Run resumed to success", got, executor.executeCalls)
	}
	if executor.gotRun != run {
		t.Fatalf("Run spec changed across re-entry: %+v, want %+v", executor.gotRun, run)
	}
	if executor.gotCursor.Mode != ModeContinue || executor.gotCursor.PreviousRunID != run.RunID || executor.gotCursor.PreviousRunBatchID != run.BatchID || !executor.gotCursor.ReuseSession {
		t.Fatalf("continuation cursor = %+v, want mode/reuse/prior identity advanced", executor.gotCursor)
	}
}

func TestRowDriverMarksFreshOrdinaryRetryAsSelectedReadinessEvidence(t *testing.T) {
	want := ordinaryRetryState{PreviousStatus: "failure", AttemptsCompleted: 1, MaxAttempts: 2}
	executor := &rowDriverExecutorFake{
		started: true,
		results: []AgentRunResult{{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"}},
		observations: []lifecycleVerdict{
			{
				Action: lifecycleResume, Kind: lifecycleVerdictOrdinaryRetry,
				Evidence: map[string]any{ordinaryRetryKey: want.payload()},
			},
			{Action: lifecycleResume},
		},
	}
	gates := &rowDriverGateFake{}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Nanosecond },
	})
	if got.Result.Status != "success" || len(gates.readyRetries) != 1 || gates.readyRetries[0] == nil || *gates.readyRetries[0] != want {
		t.Fatalf("Drive = %+v, selected readiness retry = %#v; want success with %+v", got, gates.readyRetries, want)
	}
}

func TestRowDriverAcceptsAwaitResumeThenQuotaReadyAdmission(t *testing.T) {
	var events []string
	now := &rowDriverClockFake{now: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)}
	gates := &rowDriverGateFake{paused: true, clock: now, events: &events}
	executor := &rowDriverExecutorFake{
		started: true, events: &events,
		result: AgentRunResult{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"},
		results: []AgentRunResult{
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "await", UsageLimitReached: true, UsageLimitDeadline: now.now.Add(usageLimitRetryWindow)},
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"},
		},
		observations: []lifecycleVerdict{
			{Action: lifecycleAwait, Evidence: map[string]any{"gate": "review"}},
			{Action: lifecycleResume, Evidence: map[string]any{"gate": "review"}},
			{Action: lifecycleResume}, // quota wait observation
			{Action: lifecycleResume}, // admission observation
			{Action: lifecycleResume}, // quota probe observation
		},
	}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	cursor := ContinuationCursor{Mode: ModeContinue}
	got := newRowDriver(executor, gates, now).Drive(context.Background(), run, cursor, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})

	if got.Result.Status != "success" || !got.Started {
		t.Fatalf("Drive = %+v, want successful started result", got)
	}
	if executor.awaitObserveCalls == 0 {
		t.Fatal("row driver did not use the awaiting-row observation path")
	}
	if got.Cursor.Mode != ModeContinue || got.Cursor.PreviousRunID != run.RunID || got.Cursor.PreviousRunBatchID != run.BatchID || !got.Cursor.ReuseSession {
		t.Fatalf("terminal cursor = %+v, want same-Run continuation identity", got.Cursor)
	}
	wantEvents := []string{
		"observe", "persist-await", "checkpoint-await", "wait",
		"observe", "record-ready", "checkpoint-ready",
		"quota-check", "record-quota-paused", "checkpoint-ready", "quota-wait", "observe",
		"quota-check", "acquire", "observe", "quota-check", "execute", "release",
		"checkpoint-await", "wait", "record-quota-ready", "checkpoint-ready",
		"observe", "acquire", "execute", "release",
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("driver event order = %v, want %v", events, wantEvents)
	}
	if len(gates.readyEvidence) != 2 || gates.readyEvidence[1]["usage_limit_waited_seconds"] != int(usageLimitPollInterval/time.Second) || gates.readyEvidence[1]["usage_limit_probe"] != true {
		t.Fatalf("ready evidence = %#v, want completed quota-poll evidence after await/resume", gates.readyEvidence)
	}
}

func TestRowDriverDoesNotChargeInterruptedProviderResetWait(t *testing.T) {
	now := &rowDriverClockFake{now: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)}
	gates := &rowDriverGateFake{clock: now, waitErr: errors.New("wait interrupted")}
	executor := &rowDriverExecutorFake{
		started: true,
		results: []AgentRunResult{{
			IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "await",
			UsageLimitReached: true, UsageLimitDeadline: now.now.Add(usageLimitRetryWindow),
			UsageLimitResetAt: now.now.Add(37 * time.Minute),
		}},
	}
	abort := &rowDriverAbortFake{}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, now, abort).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		ReleaseAwaitCapacity: true,
	})
	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v aborts = %d, want immediate abort after interrupted wait", got, abort.calls)
	}
	if waited := got.Cursor.quotaAllowance.waited; waited != 0 {
		t.Fatalf("interrupted provider wait charged %v, want zero", waited)
	}
}

func TestRowDriverPastQuotaRecoveryCheckpointProbesImmediately(t *testing.T) {
	now := &rowDriverClockFake{now: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)}
	resetAt := now.now.Add(30 * time.Minute)
	waitForNextReset := resetAt.Sub(now.now)
	var events []string
	var waits []time.Duration
	gates := &rowDriverWaitRecorder{
		rowDriverGateFake: &rowDriverGateFake{clock: now, events: &events},
		waits:             &waits,
	}
	executor := &rowDriverExecutorFake{
		started: true,
		events:  &events,
		results: []AgentRunResult{
			{
				IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "await",
				UsageLimitReached: true, UsageLimitDeadline: now.now.Add(time.Hour),
				UsageLimitResetAt: resetAt,
			},
			{IssueNumber: 42, RunID: "run-42", Branch: "42-fix", Status: "success"},
		},
		observations: []lifecycleVerdict{{Action: lifecycleResume}, {Action: lifecycleResume}},
	}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	cursor := ContinuationCursor{
		Mode: ModeContinue, ReuseSession: true,
		quotaAllowance: usageLimitAllowance{
			probe: true, waited: 4 * time.Hour, providerReset: resetAt,
		},
	}

	got := newRowDriver(executor, gates, now).Drive(context.Background(), run, cursor, rowDriverOptions{
		Awaiting: true, Recovering: true, NextPollAt: now.now.Add(-time.Minute),
		ReleaseAwaitCapacity: true,
	})
	if got.Result.Status != "success" || executor.executeCalls != 2 {
		t.Fatalf("Drive = %+v executions=%d; want immediate quota probe then success", got, executor.executeCalls)
	}
	executeAt, waitAt := -1, -1
	for index, event := range events {
		if event == "execute" && executeAt == -1 {
			executeAt = index
		}
		if event == "wait" && waitAt == -1 {
			waitAt = index
		}
	}
	if executeAt == -1 || waitAt == -1 || executeAt >= waitAt {
		t.Fatalf("event order = %v; expired recovery checkpoint must probe before scheduling another wait", events)
	}
	if len(waits) != 1 || waits[0] != waitForNextReset {
		t.Fatalf("scheduled waits = %v; want one fresh wait until provider reset after probe", waits)
	}
	if len(gates.readyEvidence) != 1 || gates.readyEvidence[0]["usage_limit_waited_seconds"] != int((4*time.Hour+30*time.Minute)/time.Second) {
		t.Fatalf("quota-ready evidence = %#v; want completed post-probe wait accounting", gates.readyEvidence)
	}
}

// Issue #2938: a GitHub recovery wait sleeps until its next scheduled attempt
// instead of re-observing every poll interval, and holds no execution slot.
func TestRowDriverGitHubRecoveryWaitSleepsUntilNextAttempt(t *testing.T) {
	now := &rowDriverClockFake{now: time.Date(2026, time.October, 30, 3, 0, 0, 0, time.UTC)}
	recovery := githubRecovery{WindowStarted: now.now, NextAttempt: now.now.Add(githubRecoveryInterval)}
	wait := githubRecoveryAwait(nil, "42-fix", recovery)
	var waits []time.Duration
	gates := &rowDriverGateFake{clock: now}
	executor := &rowDriverExecutorFake{observations: []lifecycleVerdict{wait, {Action: lifecycleFailure}}}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	recorder := &rowDriverWaitRecorder{rowDriverGateFake: gates, waits: &waits}
	got := newRowDriver(executor, recorder, now).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})
	if got.Result.Status != "failure" || len(waits) != 1 || waits[0] != githubRecoveryInterval {
		t.Fatalf("Drive = %+v waits = %v, want one sleep until the next scheduled attempt", got.Result, waits)
	}
	if gates.acquires != 0 || executor.executeCalls != 0 {
		t.Fatalf("recovery wait admitted execution: acquires=%d executions=%d", gates.acquires, executor.executeCalls)
	}
}

func TestRowDriverCIRecoveryWaitSleepsUntilNextAttempt(t *testing.T) {
	now := &rowDriverClockFake{now: time.Date(2026, time.November, 23, 3, 0, 0, 0, time.UTC)}
	recovery := recoveryWindow{WindowStarted: now.now, NextAttempt: now.now.Add(ciRecoveryInterval)}
	wait := ciRecoveryAwait(nil, "42-fix", ciRecoveryState{Window: recovery})
	var waits []time.Duration
	gates := &rowDriverGateFake{clock: now}
	executor := &rowDriverExecutorFake{observations: []lifecycleVerdict{wait, {Action: lifecycleFailure}}}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	recorder := &rowDriverWaitRecorder{rowDriverGateFake: gates, waits: &waits}
	got := newRowDriver(executor, recorder, now).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})
	if got.Result.Status != "failure" || len(waits) != 1 || waits[0] != ciRecoveryInterval {
		t.Fatalf("Drive = %+v waits = %v, want one sleep until the next hourly CI recovery attempt", got.Result, waits)
	}
	if gates.acquires != 0 || executor.executeCalls != 0 {
		t.Fatalf("CI recovery wait admitted execution: acquires=%d executions=%d", gates.acquires, executor.executeCalls)
	}
}

type rowDriverWaitRecorder struct {
	*rowDriverGateFake
	waits *[]time.Duration
}

func (r *rowDriverWaitRecorder) Wait(ctx context.Context, interval time.Duration) error {
	*r.waits = append(*r.waits, interval)
	return r.rowDriverGateFake.Wait(ctx, interval)
}

func TestRowDriverAbortFenceStopsAfterWaitFailure(t *testing.T) {
	var events []string
	gates := &rowDriverGateFake{waitErr: errors.New("wait interrupted"), events: &events}
	executor := &rowDriverExecutorFake{
		events:       &events,
		observations: []lifecycleVerdict{{Action: lifecycleAwait, Evidence: map[string]any{"gate": "review"}}},
	}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}, abort).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})

	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v, abort calls %d; want one terminal abort", got, abort.calls)
	}
	if executor.observeCalls != 1 || executor.executeCalls != 0 || gates.acquires != 0 {
		t.Fatalf("post-abort work: observations=%d executions=%d admissions=%d", executor.observeCalls, executor.executeCalls, gates.acquires)
	}
	if got := events[len(events)-1]; got != "abort" {
		t.Fatalf("last event = %q, want abort fence", got)
	}
}

func TestRowDriverExplicitAbortDuringWaitStopsFurtherWork(t *testing.T) {
	var events []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gates := &rowDriverGateFake{events: &events, onWait: cancel}
	executor := &rowDriverExecutorFake{
		events:       &events,
		observations: []lifecycleVerdict{{Action: lifecycleAwait, Evidence: map[string]any{"gate": "review"}}},
	}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}, abort).Drive(ctx, run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})

	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v, abort calls %d; want one explicit terminal abort", got, abort.calls)
	}
	if executor.observeCalls != 1 || executor.executeCalls != 0 || gates.acquires != 0 {
		t.Fatalf("post-abort work: observations=%d executions=%d admissions=%d", executor.observeCalls, executor.executeCalls, gates.acquires)
	}
	if got := events[len(events)-1]; got != "abort" {
		t.Fatalf("last event = %q, want abort fence", got)
	}
}

func TestRowTurnControllerRunsAbortCallbackOutsideTurnLock(t *testing.T) {
	mu := &sync.Mutex{}
	servingTurn := 0
	controller := &rowTurnController{
		enabled:        true,
		turn:           1,
		mu:             mu,
		cond:           sync.NewCond(mu),
		servingTurn:    &servingTurn,
		completedTurns: map[int]struct{}{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	aborted := false
	callbackHeldLock := false
	continued := controller.Wait(ctx, func() {
		aborted = true
		callbackHeldLock = !mu.TryLock()
		if !callbackHeldLock {
			mu.Unlock()
		}
	})

	if continued || !aborted {
		t.Fatalf("Wait = %t, abort callback called = %t; want abort", continued, aborted)
	}
	if callbackHeldLock {
		t.Fatal("abort callback ran while the shared turn lock was held")
	}
}

func TestRowDriverExplicitAbortDuringQuotaProbeObservation(t *testing.T) {
	var events []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := &rowDriverExecutorFake{
		onObserve:    cancel,
		events:       &events,
		observations: []lifecycleVerdict{{Action: lifecycleSuccess}},
	}
	gates := &rowDriverGateFake{events: &events}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}, abort).Drive(ctx, run, ContinuationCursor{
		quotaAllowance: usageLimitAllowance{probe: true},
	})

	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v, abort calls %d; want explicit abort to win over observed success", got, abort.calls)
	}
	if executor.observeCalls != 1 || executor.executeCalls != 0 || gates.acquires != 0 {
		t.Fatalf("post-abort work: observations=%d executions=%d admissions=%d", executor.observeCalls, executor.executeCalls, gates.acquires)
	}
	for _, event := range events {
		if event == "finish" {
			t.Fatal("finished an observed verdict after explicit cancellation")
		}
	}
}

func TestRowDriverExplicitAbortAfterAdmissionPreventsLaunch(t *testing.T) {
	var events []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gates := &rowDriverGateFake{events: &events, onAcquire: cancel}
	executor := &rowDriverExecutorFake{events: &events, started: true}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}, abort).Drive(ctx, run, ContinuationCursor{})

	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v, abort calls %d; want one explicit terminal abort", got, abort.calls)
	}
	if executor.executeCalls != 0 || gates.acquires != 1 || gates.releases != 1 {
		t.Fatalf("launch fence: executions=%d admissions=%d releases=%d", executor.executeCalls, gates.acquires, gates.releases)
	}
	if got := events[len(events)-1]; got != "abort" {
		t.Fatalf("last event = %q, want abort fence", got)
	}
}

func TestRowDriverExplicitAbortAfterQuotaObservationPreventsFinish(t *testing.T) {
	var events []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gates := &rowDriverGateFake{paused: true, events: &events, afterWaitQuota: cancel}
	executor := &rowDriverExecutorFake{
		events:       &events,
		observations: []lifecycleVerdict{{Action: lifecycleSuccess}},
	}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{}, abort).Drive(ctx, run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, Ready: true, ReleaseAwaitCapacity: true,
	})

	if got.Result.Status != "aborted" || abort.calls != 1 {
		t.Fatalf("Drive = %+v, abort calls %d; want explicit abort to win over observed success", got, abort.calls)
	}
	if executor.observeCalls != 1 || executor.executeCalls != 0 || gates.acquires != 0 {
		t.Fatalf("post-abort work: observations=%d executions=%d admissions=%d", executor.observeCalls, executor.executeCalls, gates.acquires)
	}
	for _, event := range events {
		if event == "finish" {
			t.Fatal("finished an observed verdict after explicit cancellation")
		}
	}
}

func TestRowDriverShortageRecoveryWaitSleepsWithoutExecution(t *testing.T) {
	now := &rowDriverClockFake{now: time.Date(2026, time.December, 1, 3, 0, 0, 0, time.UTC)}
	state := ciShortageRecoveryState{Window: recoveryWindow{WindowStarted: now.now, NextAttempt: now.now}}
	observer := &lifecycleObserver{runSession: &runSession{opts: runSessionOptions{now: func() time.Time { return now.now }}}}
	wait := observer.ciShortageAwait(lifecycleVerdict{}, state, now.now.Add(time.Hour))
	var waits []time.Duration
	gates := &rowDriverGateFake{clock: now}
	executor := &rowDriverExecutorFake{observations: []lifecycleVerdict{wait, {Action: lifecycleFailure}}}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	recorder := &rowDriverWaitRecorder{rowDriverGateFake: gates, waits: &waits}
	got := newRowDriver(executor, recorder, now).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})
	if got.Result.Status != "failure" || len(waits) != 1 || waits[0] != time.Hour {
		t.Fatalf("Drive = %+v waits = %v, want one sleep until the next runner-shortage request", got.Result, waits)
	}
	if gates.acquires != 0 || executor.executeCalls != 0 {
		t.Fatalf("runner-shortage wait admitted execution: acquires=%d executions=%d", gates.acquires, executor.executeCalls)
	}
}

func TestRowDriverAbortDuringShortageRecoveryLaunchesNothing(t *testing.T) {
	var events []string
	start := time.Date(2026, time.December, 1, 3, 0, 0, 0, time.UTC)
	state := ciShortageRecoveryState{Window: recoveryWindow{WindowStarted: start, NextAttempt: start}}
	observer := &lifecycleObserver{runSession: &runSession{opts: runSessionOptions{now: func() time.Time { return start }}}}
	gates := &rowDriverGateFake{waitErr: errors.New("wait interrupted"), events: &events}
	executor := &rowDriverExecutorFake{
		events:       &events,
		observations: []lifecycleVerdict{observer.ciShortageAwait(lifecycleVerdict{}, state, start.Add(time.Hour))},
	}
	abort := &rowDriverAbortFake{events: &events}
	run := RunSpec{RunID: "run-42", IssueNumber: 42, BatchID: "batch-a", Branch: "42-fix", BaseBranch: "main"}
	got := newRowDriver(executor, gates, &rowDriverClockFake{now: start}, abort).Drive(context.Background(), run, ContinuationCursor{}, rowDriverOptions{
		Awaiting: true, ReleaseAwaitCapacity: true,
		PollInterval: func(int) time.Duration { return time.Minute },
	})
	if got.Result.Status != "aborted" || executor.observeCalls != 1 || executor.executeCalls != 0 || gates.acquires != 0 {
		t.Fatalf("Drive = %+v observations=%d executions=%d admissions=%d, want an abort without further work",
			got.Result, executor.observeCalls, executor.executeCalls, gates.acquires)
	}
}
