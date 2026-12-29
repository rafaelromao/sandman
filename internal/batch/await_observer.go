package batch

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
)

// finishObserved applies an authoritative terminal observation without acquiring
// execution capacity or starting an agent/container. Cleanup uses the resolved
// sandbox policy; observation never re-arbitrates the selected lifecycle action.
func (e *runExecutor) finishObserved(ctx context.Context, row RowSpec, verdict lifecycleVerdict) AgentRunResult {
	return e.applyObserved(ctx, newRunSession(e, row), row, verdict)
}

// abortObserved applies an explicit abort decision through the same terminal
// application. The decision, not the context's state, selects run.aborted, so
// an abort requested by a phase that failed without cancellation is recorded
// the same way as one requested by cancellation. Extras carry the abort's
// attribution, such as a dependency cascade's aborted_by.
func (e *runExecutor) abortObserved(ctx context.Context, row RowSpec, extras map[string]any) AgentRunResult {
	session := newRunSession(e, row)
	session.explicitAbort = true
	return e.applyObserved(ctx, session, row, lifecycleVerdict{Action: lifecycleAborted, Evidence: extras})
}

func (e *runExecutor) applyObserved(ctx context.Context, session *runSession, row RowSpec, verdict lifecycleVerdict) AgentRunResult {
	branch := row.Branches[row.IssueNumber]
	factory := e.sbFactory
	if factory == nil {
		factory = defaultSandboxFactory{}
	}
	wt := factory.NewSandbox(session.repoRoot(), session.worktreeDir(), branch, row.BaseBranch, nil)
	result := AgentRunResult{IssueNumber: row.IssueNumber, Issue: issueRef(row.IssueNumber), Status: verdict.status(), Branch: branch}
	result.Status = session.finishDecidedTerminal(ctx, session.issueRunID(), result, verdict.Evidence, wt, branch)
	return result
}

// lifecycleObserverForRow prepares the observation module without acquiring an
// execution slot or starting a sandbox. A resolved gate can therefore be
// durably queued before the scheduler waits for capacity.
func (e *runExecutor) lifecycleObserverForRow(ctx context.Context, row RowSpec) (lifecycleObservation, lifecycleObservationRequest, bool) {
	if row.IssueNumber <= 0 || e.deps.github.client == nil {
		return nil, lifecycleObservationRequest{}, false
	}
	session := newRunSession(e, row)
	branch := strings.TrimSpace(row.Branches[row.IssueNumber])
	if branch == "" {
		return nil, lifecycleObservationRequest{}, false
	}
	runID := row.RunID
	if runID == "" {
		runID = buildRunID(row.IssueNumber, row.RunTS, row.RunShortID)
	}
	observer := newLifecycleObserver(session)
	_, _, recovering, recoveryUnknown := observer.ciRecoveryWindow(runID)
	ciRecoveryRequired := recovering
	if recoveryUnknown && !ciRecoveryRequired {
		ciRecoveryRequired = e.ciRecoveryWaitFromSidecar(row, runID)
	}
	if !recovering && !recoveryUnknown {
		if issue, err := e.deps.github.client.FetchIssue(ctx, row.IssueNumber); err == nil && issue != nil {
			session.issueState = issue.State
		}
	}
	workDir := filepath.Join(e.deps.layout.WorktreeDir, branch)
	return observer, lifecycleObservationRequest{
		WorkDir: workDir, Branch: branch, RunID: runID,
		HostPathsReady: true, AttemptStatus: "success", CIRecoveryRequired: ciRecoveryRequired,
	}, true
}

func (e *runExecutor) ciRecoveryWaitFromSidecar(row RowSpec, runID string) bool {
	if e == nil || e.deps.layout.StateDir == "" {
		return false
	}
	batchID := strings.TrimSpace(row.BatchID)
	if batchID == "" {
		batchID = batchIDFromRunID(runID)
	}
	if batchID == "" {
		return false
	}
	location := e.deps.layout.LocateBatch(batchID, row.BatchDir)
	wait, err := daemon.ReadRunWaitAt(e.deps.layout, location, runID)
	return err == nil && strings.HasPrefix(wait.OperationID, ciRecoverySpec.Operation+":")
}

func (e *runExecutor) observeRowLifecycle(ctx context.Context, row RowSpec) lifecycleVerdict {
	observer, request, ready := e.lifecycleObserverForRow(ctx, row)
	if !ready {
		return lifecycleVerdict{}
	}
	return observer.Observe(ctx, request)
}

// observeAwaitingRowLifecycle re-observes an already-admitted external wait.
// Re-observation is not an agent attempt: if CI has failed since the row
// yielded, implementation ownership resumes unless a previously selected,
// identity-valid workflow prerequisite still authorizes waiting.
func (e *runExecutor) observeAwaitingRowLifecycle(ctx context.Context, row RowSpec) lifecycleVerdict {
	observer, request, ready := e.lifecycleObserverForRow(ctx, row)
	if !ready {
		return lifecycleVerdict{}
	}
	return observer.Observe(ctx, request)
}

func (e *runExecutor) persistObservedAwait(ctx context.Context, row RowSpec, extras map[string]any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.deps.eventLog == nil {
		return nil
	}
	var previous map[string]any
	if states, err := events.ReadRunStates(e.deps.eventLog); err != nil {
		return err
	} else if state, ok := states[row.RunID]; ok && state.IsAwaiting() && !state.IsCapacityQueued() && state.AwaitEvent != nil {
		previous = state.AwaitEvent.Payload
		if partial, _ := extras[partialLedgerKey].(bool); partial {
			resolved, known, err := latestContinuityEvidence(e.deps.eventLog, row.RunID)
			if err != nil {
				return err
			}
			extras = mergePartialLedger(resolved, known, extras)
		}
		if !awaitOperationChanged(state.AwaitEvent.Payload, extras) && !continuityLedgerChanged(state.AwaitEvent.Payload, extras) {
			return nil
		}
	}
	delete(extras, partialLedgerKey)
	payload := mergeRetainedAwaitEvidence(previous, extras)
	payload["await"], payload["branch"], payload["base_branch"], payload["batch_id"] = true, row.Branches[row.IssueNumber], row.BaseBranch, row.BatchID
	if err := e.deps.eventLog.Log(events.Event{Type: events.TypeRunAwait, Timestamp: newRunSession(e, row).runtimeNow(), RunID: row.RunID, Issue: row.IssueNumber, IssueRef: issueRef(row.IssueNumber), Payload: payload}); err != nil {
		return err
	}
	e.issueStatusLabels(row).holdTransition(ctx, row.IssueNumber, continuityHoldPayload(previous), continuityHoldPayload(payload))
	return nil
}

// continuityLedgerChanged reports a change in what a continuity hold has
// recorded: its stalled signatures or its resolved merge-conflict review
// identity. Such a change is persisted even when the wait's operation is
// unchanged, so a later observer does not treat known evidence as new
// (#3051). An unchanged ledger writes nothing.
func continuityLedgerChanged(previous, observed map[string]any) bool {
	_, stamped := observed[mergeConflictSignatureKey]
	identityChanged := stamped && fmt.Sprint(previous[mergeConflictSignatureKey]) != fmt.Sprint(observed[mergeConflictSignatureKey])
	ledgerChanged := len(stalledResumes(observed)) > 0 && !slices.Equal(stalledResumes(previous), stalledResumes(observed))
	return identityChanged || ledgerChanged
}

func mergeRetainedAwaitEvidence(previous, observed map[string]any) map[string]any {
	payload := cloneLifecycleExtras(observed)
	for _, operation := range []string{"ci_wait", "review_request"} {
		if operation == "ci_wait" && events.PayloadFlag(observed, ciWaitSupersededKey) {
			continue
		}
		if operation == "ci_wait" && events.PayloadFlag(observed, daemon.CICompletedDuringReviewKey) {
			delete(payload, operation)
			continue
		}
		if operation == "review_request" {
			if _, expired := deferredReviewDiagnostic(observed); expired {
				// An expired request is retained as diagnostics, never restored
				// as an active deadline by partial evidence merging.
				continue
			}
		}
		if _, ok := awaitIdentitySignature(payload, operation); ok {
			continue
		}
		value, ok := previous[operation].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := awaitIdentitySignature(previous, operation); ok {
			payload[operation] = cloneLifecycleExtras(value)
		}
	}
	return payload
}

func awaitOperationChanged(previous, observed map[string]any) bool {
	if _, retainedCI := previous["ci_wait"]; retainedCI && events.PayloadFlag(observed, ciWaitSupersededKey) {
		if _, replacementCI := observed["ci_wait"]; !replacementCI {
			return true
		}
	}
	previousCIRecovery, previousCIRecovering := ciRecoverySignature(previous)
	observedCIRecovery, observedCIRecovering := ciRecoverySignature(observed)
	if previousCIRecovering || observedCIRecovering {
		return previousCIRecovering != observedCIRecovering || previousCIRecovery != observedCIRecovery
	}
	// A GitHub recovery wait changes only at a status check or lookup
	// attempt; a skipped observation returns the identical window.
	previousRecovery, previousRecovering := githubRecoverySignature(previous)
	observedRecovery, observedRecovering := githubRecoverySignature(observed)
	if previousRecovering || observedRecovering {
		return previousRecovering != observedRecovering || previousRecovery != observedRecovery
	}
	if _, retainedCI := previous["ci_wait"]; retainedCI && events.PayloadFlag(observed, daemon.CICompletedDuringReviewKey) {
		return true
	}
	if diagnostic, expired := deferredReviewDiagnostic(observed); expired {
		oldDiagnostic, wasExpired := deferredReviewDiagnostic(previous)
		if !wasExpired || events.PayloadFlag(oldDiagnostic, liveReviewResolverKey) != events.PayloadFlag(diagnostic, liveReviewResolverKey) {
			return true
		}
	}
	for _, key := range []string{ciRerunPrerequisiteKey, ciRerunActionKey} {
		previousValue, previousOK := previous[key]
		observedValue, observedOK := observed[key]
		if previousOK != observedOK {
			return true
		}
		if !previousOK {
			continue
		}
		previousData, previousErr := json.Marshal(previousValue)
		observedData, observedErr := json.Marshal(observedValue)
		if previousErr != nil || observedErr != nil || string(previousData) != string(observedData) {
			return true
		}
	}
	identityBound := false
	for _, operation := range []string{"ci_wait", "review_request"} {
		previousSignature, previousOK := awaitIdentitySignature(previous, operation)
		observedSignature, observedOK := awaitIdentitySignature(observed, operation)
		if !previousOK && !observedOK {
			continue
		}
		identityBound = true
		if previousOK && !observedOK {
			continue
		}
		if previousSignature != observedSignature {
			return true
		}
	}
	if identityBound {
		return false
	}
	previousSignature, previousOK := awaitDeadlineSignature(previous)
	observedSignature, observedOK := awaitDeadlineSignature(observed)
	return previousOK != observedOK || previousSignature != observedSignature
}

func awaitIdentitySignature(extras map[string]any, operation string) (string, bool) {
	value, ok := extras[operation].(map[string]any)
	if !ok {
		return "", false
	}
	fields := []string{"pull_request", "head_sha", "execution_id", "trigger_id", "deadline_unix_seconds", reviewQuotaPausedKey, reviewEffectiveDeadlineKey}
	signature := make(map[string]any, len(fields))
	for _, key := range fields {
		if field, present := value[key]; present {
			signature[key] = field
		}
	}
	if _, ok := signature["deadline_unix_seconds"]; !ok {
		return "", false
	}
	data, err := json.Marshal(signature)
	return string(data), err == nil
}

func awaitDeadlineSignature(extras map[string]any) (string, bool) {
	deadline, gate, ok := lifecycleDeadline(extras)
	if !ok {
		return "", false
	}
	data, err := json.Marshal(map[string]any{"gate": string(gate), "deadline_unix_seconds": deadline.Unix()})
	return string(data), err == nil
}

func (s *runSession) issueRunID() string {
	if s.runID == "" {
		s.runID = buildRunID(s.issueNumber, s.runTS, s.runShortID)
	}
	return s.runID
}

// managedObservationInterval is the default interval between observations of
// an ordinary managed external wait (current-head CI or a delegated-review
// request), from the very first poll. It applies to default and new waits; an
// explicit override and a valid retained plan keep their own meaning. It does
// not govern provider-quota polling, GitHub recovery attempts or the
// standalone review cycle.
const managedObservationInterval = 30 * time.Second

// awaitPollInterval is the batch wait interval before the poll-th
// re-observation. Only an explicit override changes the default; persisted
// review-request plans are consulted by the foreground path alone.
func awaitPollInterval(opts runSessionOptions, poll int) time.Duration {
	if len(opts.lifecyclePollPlan) > 0 {
		return opts.lifecyclePollPlan[min(poll, len(opts.lifecyclePollPlan)-1)]
	}
	return managedObservationInterval
}

func logCapacityQueuedContinuation(log events.EventLog, runID string, issue int, batchID string, row RowSpec, extras map[string]any, issueTitle string) error {
	return logCapacityQueuedContinuationAt(log, time.Now(), runID, issue, batchID, row, extras, issueTitle)
}

func logCapacityQueuedContinuationAt(log events.EventLog, timestamp time.Time, runID string, issue int, batchID string, row RowSpec, extras map[string]any, issueTitle string) error {
	if log == nil {
		return nil
	}
	branch := strings.TrimSpace(row.Branches[issue])
	previousRunID := strings.TrimSpace(row.PreviousRunIDs[issue])
	if previousRunID == "" {
		previousRunID = runID
	}
	previousBatchID := strings.TrimSpace(row.PreviousRunBatchIDs[issue])
	if previousBatchID == "" {
		previousBatchID = batchID
	}
	payload := map[string]any{
		"ready_continuation":    true,
		"branch":                branch,
		"base_branch":           row.BaseBranch,
		"batch_id":              batchID,
		"previous_run_id":       previousRunID,
		"previous_run_batch_id": previousBatchID,
		"reuse_session":         true,
		"issue_title":           issueTitle,
	}
	for _, key := range []string{"gate", "reason", "next_action", "review_request", "ci_wait", "pull_request", "head_sha", "usage_limit_probe", "usage_limit_waited_seconds", "usage_limit_deadline_unix_seconds", "usage_limit_provider_reset_unix_seconds", ordinaryRetryKey} {
		if value, ok := extras[key]; ok {
			payload[key] = value
		}
	}
	return log.Log(events.Event{
		Type:      events.TypeRunCapacityQueued,
		Timestamp: timestamp,
		RunID:     runID,
		Issue:     issue,
		IssueRef:  issueRef(issue),
		Payload:   payload,
	})
}
