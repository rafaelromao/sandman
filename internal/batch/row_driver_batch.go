package batch

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
)

type batchRowDriverGates struct {
	startGate *batchStartGate
	quotaGate *batchQuotaGate
	outcomes  continuityTable
	owner     *waitOwner
	log       events.EventLog
	title     string
	issue     int
	batchID   string
	options   runSessionOptions
	errorLog  io.Writer
}

func (g *batchRowDriverGates) Acquire(ctx context.Context, awaiting bool, opportunity awaitOpportunity, observe func() (rowObservationOutcome, error), interval time.Duration) (awaitOpportunity, rowObservationOutcome, error) {
	waiter := &batchStartWaiter{ordinary: !awaiting}
	if awaiting {
		waiter.awaiting = true
		waiter.lastChance = opportunity.lastChance
		waiter.ordinaryStartsAtChance = opportunity.ordinaryStarts
	}
	return g.startGate.acquireObservedWithBlocked(ctx, waiter, observe, interval, g.capacityDisposition)
}

func (g *batchRowDriverGates) capacityDisposition() (rowObservationOutcome, error) {
	row := continuityRow{gate: continuityGateCapacity, cause: causeResolving}
	if g.continuityTable().outcome(row) == outcomeWait {
		return rowObservationOutcome{}, nil
	}
	wait := lifecycleVerdict{
		Action: lifecycleAwait,
		Evidence: map[string]any{
			"gate":        string(row.gate),
			"reason":      string(capacityWaitReason),
			"await":       true,
			"next_action": "resume when batch execution capacity is available",
		},
	}
	terminal := lifecycleVerdict{
		Action: lifecycleFailure,
		Evidence: map[string]any{
			"reason":        string(capacityWaitFailureReason),
			"external_gate": string(row.gate),
			"next_action":   "resume the run when batch execution capacity is available",
		},
	}
	verdict := (&lifecycleObserver{outcomes: g.continuityTable()}).applyContinuityDisposition(row, wait, terminal)
	if verdict.Action == lifecycleAwait {
		return rowObservationOutcome{Kind: rowObservationAdmissionChanged, Verdict: verdict}, nil
	}
	return rowObservationOutcome{Kind: rowObservationTerminal, Verdict: verdict}, nil
}

func (g *batchRowDriverGates) continuityTable() continuityTable {
	if g != nil && g.outcomes != nil {
		return g.outcomes
	}
	return continuityOutcomes
}

func (g *batchRowDriverGates) QuotaPaused() bool { return g.quotaGate.paused() }

func (g *batchRowDriverGates) WaitQuota(ctx context.Context, observe func() (rowObservationOutcome, error), interval time.Duration) (rowObservationOutcome, error) {
	return g.quotaGate.waitObserved(ctx, observe, interval)
}

func (g *batchRowDriverGates) Wait(ctx context.Context, interval time.Duration) error {
	wait := g.options.awaitWait
	if wait == nil {
		wait = waitForAwaitPoll
	}
	return wait(ctx, interval)
}

func (g *batchRowDriverGates) Release(started bool) {
	if started {
		g.startGate.Release()
	} else {
		g.startGate.ReleaseWithoutDelay()
	}
}

func (g *batchRowDriverGates) RecordQuotaPaused(run RunSpec, cursor ContinuationCursor, awaiting, ready bool, at time.Time) error {
	if g.log == nil || awaiting && !ready {
		return nil
	}
	extras := map[string]any{
		"gate": string(continuityGateQuota), "reason": string(usageLimitPausedReason),
		"next_action": "resume after provider usage limit resets; Sandman did not start another run while suspended",
	}
	extras = g.retainSelectedOrdinaryRetry(run, extras, nil)
	row := run.row(cursor)
	err := logCapacityQueuedContinuationAt(g.log, at, run.RunID, run.IssueNumber, g.batchID, row, extras, g.title)
	if err != nil && g.errorLog != nil {
		fmt.Fprintf(g.errorLog, "warning: persist usage-limit pause for issue %d: %v\n", g.issue, err)
	}
	return err
}

func (g *batchRowDriverGates) RecordReady(run RunSpec, cursor ContinuationCursor, extras map[string]any, selectedRetry *ordinaryRetryState, at time.Time) error {
	extras = g.retainSelectedOrdinaryRetry(run, extras, selectedRetry)
	err := logCapacityQueuedContinuationAt(g.log, at, run.RunID, run.IssueNumber, g.batchID, run.row(cursor), extras, g.title)
	if err != nil && g.errorLog != nil {
		fmt.Fprintf(g.errorLog, "warning: persist ready continuation for issue %d: %v; keeping the run in its external wait\n", g.issue, err)
	}
	return err
}

// retainSelectedOrdinaryRetry carries an unconsumed retry budget across a
// readiness rewrite. A fresh retry selection from the current lifecycle
// verdict takes precedence; otherwise the event log remains authoritative and
// a retry, await, start, or terminal event consumes the prior handoff.
func (g *batchRowDriverGates) retainSelectedOrdinaryRetry(run RunSpec, extras map[string]any, selectedRetry *ordinaryRetryState) map[string]any {
	if extras == nil {
		extras = make(map[string]any)
	} else {
		extras = cloneLifecycleExtras(extras)
	}
	if selectedRetry != nil {
		extras[ordinaryRetryKey] = selectedRetry.payload()
		return extras
	}
	delete(extras, ordinaryRetryKey)
	if retry, selected := selectedOrdinaryRetry(g.log, run.RunID); selected {
		extras[ordinaryRetryKey] = retry.payload()
	}
	return extras
}

func (g *batchRowDriverGates) Checkpoint(run RunSpec, cursor ContinuationCursor, ready bool, interval time.Duration) error {
	return g.owner.checkpoint(run.row(cursor), ready, interval)
}

func (g *batchRowDriverGates) Report(result AgentRunResult, wasProbe bool) {
	g.quotaGate.report(g.issue, result, wasProbe)
}

type batchRowDriverActions struct {
	orchestrator *Orchestrator
	executor     *runExecutor
}

func (a batchRowDriverActions) Abort(ctx context.Context, run RunSpec, cursor ContinuationCursor, result AgentRunResult) AgentRunResult {
	return a.orchestrator.applyAbort(ctx, a.executor, run.row(cursor), result, nil)
}

// rowTurnController owns its idempotence state rather than exposing a mutable
// flag through a closure captured by RunBatch.
type rowTurnController struct {
	enabled        bool
	turn           int
	mu             *sync.Mutex
	cond           *sync.Cond
	servingTurn    *int
	completedTurns map[int]struct{}
	once           sync.Once
	stateMu        sync.Mutex
	advanced       bool
}

func (t *rowTurnController) Advance() {
	if t == nil || !t.enabled {
		return
	}
	t.once.Do(func() {
		t.mu.Lock()
		t.completedTurns[t.turn] = struct{}{}
		for {
			if _, ok := t.completedTurns[*t.servingTurn]; !ok {
				break
			}
			delete(t.completedTurns, *t.servingTurn)
			*t.servingTurn++
		}
		t.cond.Broadcast()
		t.mu.Unlock()
		t.stateMu.Lock()
		t.advanced = true
		t.stateMu.Unlock()
	})
}

func (t *rowTurnController) Advanced() bool {
	if t == nil || !t.enabled {
		return false
	}
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.advanced
}

func (t *rowTurnController) Wait(ctx context.Context, abort func()) bool {
	if t == nil || !t.enabled || t.Advanced() {
		return true
	}
	t.mu.Lock()
	for *t.servingTurn != t.turn {
		if ctx.Err() != nil {
			t.mu.Unlock()
			abort()
			return false
		}
		t.cond.Wait()
	}
	t.mu.Unlock()
	return true
}
