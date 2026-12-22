package events

import "strings"

// Event types. The log is append-only and other tools read it, so an existing
// value never changes. Code outside this package names a type through these
// constants; a guard test rejects a literal.
const (
	// TypeRunStarted: the agent run began.
	TypeRunStarted = "run.started"
	// TypeRunContinued: the agent run resumed from stored context.
	TypeRunContinued = "run.continued"
	// TypeRunQueued: the work item is waiting on blockers or capacity.
	TypeRunQueued = "run.queued"
	// TypeRunCapacityQueued: a resolved continuation is ready but waiting for
	// an execution slot.
	TypeRunCapacityQueued = "run.capacity_queued"
	// TypeRunBlocked: one or more BlockedBy work items failed in the batch.
	TypeRunBlocked = "run.blocked"
	// TypeRunRetry: the orchestrator is about to start the next attempt of a
	// retry loop.
	TypeRunRetry = "run.retry"
	// TypeRunIdleTimeout: the heartbeat watchdog detected inactivity. It is
	// diagnostic; TypeRunAborted carries the terminal status.
	TypeRunIdleTimeout = "run.idle_timeout"
	// TypeRunWarning: a non-fatal problem during sandbox cleanup.
	TypeRunWarning = "run.warning"
	// TypeRunAwait: the run stayed active, awaiting recoverable lifecycle work
	// (CI, review, mergeability or decision publication).
	TypeRunAwait = "run.await"
	// TypeRunResumed: the run relaunched its agent session in-session with
	// review evidence.
	TypeRunResumed = "run.resumed"
	// TypeRunFinished: the agent run completed; the payload's status tells
	// success from failure.
	TypeRunFinished = "run.finished"
	// TypeRunAborted: the run was stopped before it completed, by a
	// cancellation, by an abort of its blocker, or by recovery after its
	// process died. The run may never have started.
	TypeRunAborted = "run.aborted"
	// TypeRunCancelled is the earlier name of TypeRunAborted. Nothing writes
	// it any more; it is read from old logs.
	TypeRunCancelled = "run.cancelled"

	// TypeCIRecoveryStatusCheck: diagnosed CI recovery read the GitHub status
	// and decided to attempt or skip a rerun.
	TypeCIRecoveryStatusCheck = "ci.recovery.status_check"
	// TypeCIRecoveryRerunIntent: written before the failed job is rerun, so a
	// possibly committed request is never replayed.
	TypeCIRecoveryRerunIntent = "ci.recovery.rerun_intent"
	// TypeCIRecoveryRerunOutcome: what the read-back showed for an intent.
	TypeCIRecoveryRerunOutcome = "ci.recovery.rerun_outcome"

	// TypeCIShortageWindowOpened: a verified runner shortage opened its
	// recovery window.
	TypeCIShortageWindowOpened = "ci.shortage_recovery.window_opened"
	// TypeCIShortageStatusCheck: runner-shortage recovery read the GitHub
	// status and decided to attempt or skip a rerun.
	TypeCIShortageStatusCheck = "ci.shortage_recovery.status_check"
	// TypeCIShortageRerunIntent: written before the failed jobs are rerun, so
	// a possibly committed request is never replayed.
	TypeCIShortageRerunIntent = "ci.shortage_recovery.rerun_intent"
	// TypeCIShortageRerunOutcome: what GitHub answered to an intent.
	TypeCIShortageRerunOutcome = "ci.shortage_recovery.rerun_outcome"
	// TypeCIShortageBindingRetired: the pull request's base or CI identity
	// changed, so the window opened for the old one no longer counts.
	TypeCIShortageBindingRetired = "ci.shortage_recovery.binding_retired"
)

// StartsExecution reports whether the event admits a Run to execution, freshly
// or as a continuation. For a projected Run use RunState.HasStarted.
func (e Event) StartsExecution() bool {
	return e.Type == TypeRunStarted || e.Type == TypeRunContinued
}

// EndsExecution reports whether the event records that a Run completed or was
// stopped, including a Run stopped before it started. A run.blocked event and a
// run.queued placeholder finish a projected Run too, but do not count here.
func (e Event) EndsExecution() bool {
	switch e.Type {
	case TypeRunFinished, TypeRunAborted, TypeRunCancelled:
		return true
	}
	return false
}

// IsCIShortageRecovery reports whether the event belongs to runner-shortage
// recovery, including a type a later version may add.
func (e Event) IsCIShortageRecovery() bool {
	return strings.HasPrefix(e.Type, "ci.shortage_recovery.")
}
