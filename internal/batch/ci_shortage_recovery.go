package batch

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// Runner-shortage recovery (issue #3036). A verified GitHub-hosted runner
// shortage is not a code defect: the managed runtime owns the rerun. It is a
// separate entry condition from receipt-based CI recovery and needs no
// implementor receipt. One rerun-failed-jobs request retries every failed job
// of the workflow attempt together. A durable intent keyed by the source
// workflow run and attempt is recorded before the request and is never
// replayed; a further write needs fresh shortage evidence on a newer attempt
// and is at most hourly. The 24-hour window reuses the generic recovery
// window mechanics.
const (
	ciShortageRecoveryKey         = "ci_shortage_recovery"
	ciShortageRecoveryProtocol    = "ci-shortage-recovery/v1"
	ciShortageRecoveryGate        = "ci-shortage-recovery"
	ciShortageRecoveryInterval    = time.Hour
	ciShortageRecoveryBound       = 24 * time.Hour
	ciShortageReadRetryInterval   = 30 * time.Second
	ciShortageEvidenceKey         = "managed_ci_shortage"
	ciRerunRefusedReason          = "CI_RERUN_REFUSED"
	ciShortageRecoveryStatusEvent = "ci.shortage_recovery.status_check"
	// ciShortageRecoveryIntentEvent is durable before the mutation.
	ciShortageRecoveryIntentEvent  = "ci.shortage_recovery.rerun_intent"
	ciShortageRecoveryOutcomeEvent = "ci.shortage_recovery.rerun_outcome"
)

var ciShortageRecoverySpec = recoverySpec{
	Key:        ciShortageRecoveryKey,
	Protocol:   ciShortageRecoveryProtocol,
	Gate:       ciShortageRecoveryGate,
	Operation:  "ci-shortage-recovery",
	Interval:   ciShortageRecoveryInterval,
	Bound:      ciShortageRecoveryBound,
	Components: []github.StatusComponent{github.ComponentActions},
}

// ciShortageMutationIntent targets a whole workflow attempt, not one job.
type ciShortageMutationIntent struct {
	ID                 string `json:"id"`
	WorkflowRunID      int64  `json:"workflow_run_id"`
	WorkflowAttempt    int    `json:"workflow_attempt"`
	StartedUnixSeconds int64  `json:"started_unix_seconds"`
}

// ciShortageDetail is the persisted recovery state beside the window.
type ciShortageDetail struct {
	Repository         string                            `json:"repository"`
	Issue              int                               `json:"issue"`
	Branch             string                            `json:"branch"`
	PullRequest        int                               `json:"pull_request"`
	HeadSHA            string                            `json:"head_sha"`
	Source             *github.ManagedCIExecution        `json:"source,omitempty"`
	ShortageEvidence   []github.ManagedCIFailureEvidence `json:"shortage_evidence,omitempty"`
	RerunAttempts      int                               `json:"rerun_attempts"`
	LastRerunOutcome   string                            `json:"last_rerun_outcome"`
	LastMutatedRunID   int64                             `json:"last_mutated_run_id,omitempty"`
	LastMutatedAttempt int                               `json:"last_mutated_attempt,omitempty"`
	NextWriteUnix      int64                             `json:"next_write_unix_seconds,omitempty"`
	MutationIntent     *ciShortageMutationIntent         `json:"mutation_intent,omitempty"`
	Replacement        *github.ManagedCIExecution        `json:"replacement,omitempty"`
	// EntryEvidence is the verified shortage that opened the window, kept so
	// exhaustion reports it even when every later read is inconclusive.
	EntryEvidence map[string]any `json:"entry_evidence,omitempty"`
}

type ciShortageRecoveryState struct {
	Window recoveryWindow
	ciShortageDetail
}

func (r ciShortageRecoveryState) bound() time.Time { return r.Window.bound(ciShortageRecoverySpec) }

func (r ciShortageRecoveryState) payload() map[string]any {
	payload := ciShortageRecoverySpec.payload(r.Window)
	payload["detail"] = r.ciShortageDetail
	return payload
}

func (r ciShortageRecoveryState) nextWrite() time.Time {
	if r.NextWriteUnix <= 0 {
		return time.Time{}
	}
	return time.Unix(r.NextWriteUnix, 0).UTC()
}

// sourceIsNewer reports whether source is strictly newer than every source
// execution this lineage has already mutated or attempted to mutate.
func (r ciShortageRecoveryState) sourceIsNewer(source github.ManagedCIExecution) bool {
	if r.LastMutatedRunID == 0 {
		return true
	}
	return source.RunID > r.LastMutatedRunID ||
		source.RunID == r.LastMutatedRunID && source.Attempt > r.LastMutatedAttempt
}

func ciShortageRecoveryFromEvidence(evidence map[string]any) (ciShortageRecoveryState, bool) {
	window, ok := ciShortageRecoverySpec.fromEvidence(evidence)
	if !ok {
		return ciShortageRecoveryState{}, false
	}
	value, _ := evidence[ciShortageRecoveryKey].(map[string]any)
	data, err := json.Marshal(value["detail"])
	if err != nil {
		return ciShortageRecoveryState{}, false
	}
	var detail ciShortageDetail
	if json.Unmarshal(data, &detail) != nil || detail.Issue <= 0 || detail.PullRequest <= 0 ||
		strings.TrimSpace(detail.Branch) == "" || strings.TrimSpace(detail.HeadSHA) == "" ||
		strings.TrimSpace(detail.Repository) == "" {
		return ciShortageRecoveryState{}, false
	}
	if intent := detail.MutationIntent; intent != nil &&
		(intent.ID == "" || intent.WorkflowRunID <= 0 || intent.WorkflowAttempt <= 0) {
		return ciShortageRecoveryState{}, false
	}
	return ciShortageRecoveryState{Window: window, ciShortageDetail: detail}, true
}

// Scheduling helpers shared by every receipt-based or shortage CI recovery
// wait: both sleep until their next attempt and are bounded scheduler
// operations.
func ciAnyRecoveryNextAttempt(evidence map[string]any) (time.Time, bool) {
	if next, ok := ciRecoveryNextAttempt(evidence); ok {
		return next, true
	}
	return ciShortageRecoverySpec.nextAttempt(evidence)
}

func ciAnyRecoveryOperation(evidence map[string]any) (string, time.Time, bool) {
	if id, deadline, ok := ciRecoveryOperation(evidence); ok {
		return id, deadline, true
	}
	return ciShortageRecoverySpec.operation(evidence)
}

func ciAnyRecoverySignature(evidence map[string]any) (string, bool) {
	if signature, ok := ciRecoverySignature(evidence); ok {
		return signature, true
	}
	return ciShortageRecoverySpec.signature(evidence)
}

func isCIRecoveryGate(gate string) bool {
	return gate == ciRecoveryGate || gate == ciShortageRecoveryGate
}

func isCIRecoveryOperationID(id string) bool {
	return strings.HasPrefix(id, ciRecoverySpec.Operation+":") ||
		strings.HasPrefix(id, ciShortageRecoverySpec.Operation+":")
}

// ciShortageRecoveryWindow returns the Run's open shortage window with its
// latest durable checkpoint: the await, or a later status, intent or outcome
// event of the same window.
func (o *lifecycleObserver) ciShortageRecoveryWindow(runID string) (ciShortageRecoveryState, map[string]any, bool, bool) {
	if runID == "" || o.deps.eventLog == nil {
		return ciShortageRecoveryState{}, nil, false, false
	}
	states, err := events.ReadRunStates(o.deps.eventLog)
	if err != nil {
		return ciShortageRecoveryState{}, nil, false, true
	}
	run := states[runID]
	if !run.IsAwaiting() || run.IsCapacityQueued() || run.AwaitEvent == nil ||
		stringEvidence(run.AwaitEvent.Payload, "gate") != ciShortageRecoveryGate {
		return ciShortageRecoveryState{}, nil, false, false
	}
	base := cloneLifecycleExtras(run.AwaitEvent.Payload)
	state, valid := ciShortageRecoveryFromEvidence(base)
	if !valid || state.Issue != run.IssueNumber() || state.Branch != run.Branch() {
		return ciShortageRecoveryState{}, base, false, true
	}
	history, err := o.deps.eventLog.Read()
	if err != nil {
		return ciShortageRecoveryState{}, base, false, true
	}
	awaitSeen := false
	for _, event := range history {
		if event.RunID != runID {
			continue
		}
		if event.Type == "run.await" && event.Timestamp.Equal(run.AwaitEvent.Timestamp) &&
			stringEvidence(event.Payload, "gate") == ciShortageRecoveryGate {
			awaitSeen = true
			continue
		}
		if !awaitSeen || !ciShortageEventType(event.Type) {
			continue
		}
		latest, ok := ciShortageRecoveryFromEvidence(event.Payload)
		if !ok {
			return ciShortageRecoveryState{}, base, false, true
		}
		if latest.Window.WindowStarted.Equal(state.Window.WindowStarted) {
			state = latest
		}
	}
	return state, base, true, false
}

func ciShortageEventType(eventType string) bool {
	switch eventType {
	case ciShortageRecoveryStatusEvent, ciShortageRecoveryIntentEvent, ciShortageRecoveryOutcomeEvent:
		return true
	}
	return false
}

// ciShortageLineage walks this Run and its explicit continuation
// predecessors. It returns the newest source execution any of them recorded an
// intent for, so no lineage member can replay a possibly committed request,
// and the latest checkpoint of this Run's own window so leaving and
// re-entering the window keeps its bound and hourly write cadence.
func ciShortageLineage(log events.EventLog, runID string, issue int, branch string) (lastRunID int64, lastAttempt int, nextWrite int64, own *ciShortageRecoveryState, err error) {
	if log == nil || strings.TrimSpace(runID) == "" || issue <= 0 || strings.TrimSpace(branch) == "" {
		return 0, 0, 0, nil, fmt.Errorf("CI shortage recovery history is unavailable")
	}
	history, err := log.Read()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	note := func(run int64, attempt int) {
		if run > lastRunID || run == lastRunID && attempt > lastAttempt {
			lastRunID, lastAttempt = run, attempt
		}
	}
	visited := make(map[string]bool)
	for current := runID; current != ""; {
		if visited[current] {
			return 0, 0, 0, nil, fmt.Errorf("CI shortage recovery history has cyclic continuation lineage")
		}
		visited[current] = true
		previous := ""
		for _, event := range history {
			if event.RunID != current || !eventHasIssue(event, issue) {
				continue
			}
			if event.Type == "run.continued" && stringField(event.Payload["branch"]) == branch {
				candidate := stringField(event.Payload["previous_run_id"])
				if candidate != "" && candidate != current {
					if previous != "" && previous != candidate {
						return 0, 0, 0, nil, fmt.Errorf("CI shortage recovery history has ambiguous continuation lineage")
					}
					previous = candidate
				}
			}
			if !ciShortageEventType(event.Type) && !(event.Type == "run.await" &&
				stringEvidence(event.Payload, "gate") == ciShortageRecoveryGate) {
				continue
			}
			state, ok := ciShortageRecoveryFromEvidence(event.Payload)
			if !ok {
				if event.Type == ciShortageRecoveryIntentEvent {
					return 0, 0, 0, nil, fmt.Errorf("CI shortage recovery intent evidence is invalid")
				}
				continue
			}
			if state.Branch != branch {
				continue
			}
			if state.MutationIntent != nil {
				note(state.MutationIntent.WorkflowRunID, state.MutationIntent.WorkflowAttempt)
			}
			if state.LastMutatedRunID > 0 {
				note(state.LastMutatedRunID, state.LastMutatedAttempt)
			}
			// The hourly write cadence spans the whole lineage.
			nextWrite = max(nextWrite, state.NextWriteUnix)
			if current == runID {
				copy := state
				own = &copy
			}
		}
		current = previous
	}
	return lastRunID, lastAttempt, nextWrite, own, nil
}

func (o *lifecycleObserver) ciShortageAwait(base map[string]any, branch string, recovery ciShortageRecoveryState, nextAction string) lifecycleVerdict {
	evidence := cloneLifecycleExtras(base)
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidence["gate"] = ciShortageRecoveryGate
	evidence["await_reason"] = ciShortageRecoveryGate
	evidence["reason"] = "CI_FAILURE"
	evidence["branch"] = branch
	evidence["pull_request"] = recovery.PullRequest
	evidence["head_sha"] = recovery.HeadSHA
	evidence[ciShortageRecoveryKey] = recovery.payload()
	if nextAction == "" {
		nextAction = "wait for the managed runner-shortage recovery"
	}
	evidence["next_action"] = nextAction
	for _, key := range []string{"ci_wait", "review_request", "continuity_hold", "resume_stalled", stalledReasonKey, stalledResumeKey, ciShortageEvidenceKey} {
		delete(evidence, key)
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: "CI_FAILURE", cause: causeResolving},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: evidence}, lifecycleVerdict{},
	)
}

func (o *lifecycleObserver) ciShortageExhausted(recovery ciShortageRecoveryState) lifecycleVerdict {
	evidence := map[string]any{
		"reason":              ciRecoveryExhaustedReason,
		"external_gate":       ciShortageRecoveryGate,
		"next_action":         "inspect the GitHub-hosted runner shortage on the current-head workflow and continue with `sandman run --continue`",
		"pull_request":        recovery.PullRequest,
		"head_sha":            recovery.HeadSHA,
		"last_rerun_outcome":  recovery.LastRerunOutcome,
		"last_lookup_error":   recovery.Window.LookupError,
		ciShortageEvidenceKey: recovery.EntryEvidence,
		ciShortageRecoveryKey: recovery.payload(),
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRecoveryExhaustedReason, cause: causeFailure},
		o.ciShortageAwait(nil, recovery.Branch, recovery, ""),
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

func (o *lifecycleObserver) ciShortageRefused(recovery ciShortageRecoveryState, intent ciShortageMutationIntent, cause error) lifecycleVerdict {
	evidence := map[string]any{
		"reason":        ciRerunRefusedReason,
		"external_gate": ciShortageRecoveryGate,
		"workflow_run":  intent.WorkflowRunID,
		"attempt":       intent.WorkflowAttempt,
		"cause":         cause.Error(),
		"next_action": fmt.Sprintf("GitHub refused to rerun the failed jobs of workflow run %d attempt %d; grant Actions write permission or rerun it manually, then continue with `sandman run --continue`",
			intent.WorkflowRunID, intent.WorkflowAttempt),
		"pull_request":        recovery.PullRequest,
		"head_sha":            recovery.HeadSHA,
		ciShortageRecoveryKey: recovery.payload(),
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRerunRefusedReason, cause: causeFailure},
		o.ciShortageAwait(nil, recovery.Branch, recovery, ""),
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

func (o *lifecycleObserver) ciShortageUnavailable(branch string) lifecycleVerdict {
	evidence := map[string]any{
		"gate": ciShortageRecoveryGate, "await_reason": ciShortageRecoveryGate, "branch": branch,
		"reason":            ciRecoveryStateUnavailableReason,
		"observation_error": "CI shortage recovery history could not be safely rehydrated",
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRecoveryStateUnavailableReason, cause: causeFailure},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: evidence},
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

// shortageEntryEvidence reports whether a CI repair verdict carries a
// verified current-head runner shortage.
func shortageEntryEvidence(verdict lifecycleVerdict) bool {
	if !verdict.ciRepairRequired || verdict.Action != lifecycleResume ||
		stringEvidence(verdict.Evidence, "reason") != "CI_FAILURE" {
		return false
	}
	_, ok := verdict.Evidence[ciShortageEvidenceKey].(map[string]any)
	return ok
}

// beginCIShortageRecovery opens (or, for a Run re-entering after a
// replacement, resumes) the shortage window and makes its first observation
// immediately, so the managed runtime owns the first rerun.
func (o *lifecycleObserver) beginCIShortageRecovery(ctx context.Context, request lifecycleObservationRequest, verdict lifecycleVerdict) (lifecycleVerdict, bool) {
	if o.deps.githubClient == nil || !shortageEntryEvidence(verdict) {
		return lifecycleVerdict{}, false
	}
	if _, ok := o.deps.githubClient.(github.CIShortageRerunClient); !ok {
		return lifecycleVerdict{}, false
	}
	if _, ok := o.deps.githubClient.(github.ManagedCIObserver); !ok {
		return lifecycleVerdict{}, false
	}
	issue := o.issueNumber
	lastRunID, lastAttempt, nextWrite, own, err := ciShortageLineage(o.deps.eventLog, request.RunID, issue, request.Branch)
	if err != nil {
		return lifecycleVerdict{}, false
	}
	shortage, _ := verdict.Evidence[ciShortageEvidenceKey].(map[string]any)
	repository := stringField(shortage["repository"])
	head := stringField(verdict.Evidence["head_sha"])
	prNumber := intValue(verdict.Evidence["pull_request"])
	if repository == "" || head == "" || prNumber <= 0 {
		return lifecycleVerdict{}, false
	}
	now := o.runtimeNow()
	recovery := ciShortageRecoveryState{Window: recoveryWindow{WindowStarted: now, NextAttempt: now}}
	if own != nil {
		// Leaving the window for a replacement's CI wait does not reset its
		// bound or the hourly write cadence.
		// A scheduled outage skip or read retry keeps its next attempt.
		recovery = *own
		if recovery.Window.NextAttempt.Before(now) {
			recovery.Window.NextAttempt = now
		}
	}
	recovery.NextWriteUnix = max(recovery.NextWriteUnix, nextWrite)
	recovery.EntryEvidence = cloneLifecycleExtras(shortage)
	recovery.Repository, recovery.Issue, recovery.Branch = repository, issue, request.Branch
	recovery.PullRequest, recovery.HeadSHA = prNumber, head
	recovery.LastMutatedRunID, recovery.LastMutatedAttempt = lastRunID, lastAttempt
	recovery.Replacement = nil
	if inconclusive, _ := verdict.Evidence["shortage_lookup_inconclusive"].(bool); inconclusive {
		return o.scheduleCIShortageRead(request, &recovery, nil, "lookup-inconclusive", ""), true
	}
	return o.observeCIShortageRecovery(ctx, request, &recovery, nil)
}

// shortageAssessment is one read-only look at the current PR and its latest
// workflow execution.
type shortageAssessment struct {
	pr           *github.PR
	leave        bool
	inconclusive bool
	lookupError  string
	source       github.ManagedCIExecution
	failures     []github.ManagedCIFailureEvidence
	replacement  *github.ManagedCIExecution
}

func (o *lifecycleObserver) assessCIShortage(ctx context.Context, branch string, recovery ciShortageRecoveryState) shortageAssessment {
	pr, err := o.lifecyclePRForBranch(ctx, branch)
	if err != nil || pr == nil {
		if err == nil {
			err = fmt.Errorf("pull request no longer resolves by branch")
		}
		return shortageAssessment{inconclusive: true, lookupError: err.Error()}
	}
	result := shortageAssessment{pr: pr}
	if !strings.EqualFold(strings.TrimSpace(pr.State), "open") || ciRecoveryMergeConflict(pr) ||
		pr.Number != recovery.PullRequest || !strings.EqualFold(strings.TrimSpace(pr.HeadRefOid), recovery.HeadSHA) {
		result.leave = true
		return result
	}
	switch strings.ToLower(strings.TrimSpace(pr.StatusCheckRollup)) {
	case "failure":
	case "pending", "in_progress", "queued", "success":
		// A running replacement is observed under the ordinary CI wait;
		// authoritative green needs no rerun.
		result.leave = true
		return result
	default:
		return shortageAssessment{pr: pr, inconclusive: true, lookupError: "current-head CI rollup is not yet reported"}
	}
	request, eligible := managedCIRequestForPR(pr, recovery.HeadSHA, recovery.Repository)
	if !eligible {
		result.leave = true
		return result
	}
	observer, ok := o.deps.githubClient.(github.ManagedCIObserver)
	if !ok {
		return shortageAssessment{pr: pr, inconclusive: true, lookupError: "managed CI observer is unavailable"}
	}
	observation, err := observer.ObserveManagedCI(ctx, request)
	if err != nil {
		return shortageAssessment{pr: pr, inconclusive: true, lookupError: err.Error()}
	}
	if !managedCIObservationMatchesRequest(observation, request) {
		return shortageAssessment{pr: pr, inconclusive: true, lookupError: "managed CI observation does not match the current pull request"}
	}
	if observation.Replacement != nil {
		result.replacement = observation.Replacement
		result.leave = true
		return result
	}
	independent, shortage, _ := managedCISourceFailureKinds(observation.Failures)
	if independent || !shortage {
		// A confirmed code/test failure is implementor repair; without a
		// verified shortage there is nothing for this recovery to do.
		result.leave = true
		return result
	}
	result.source, result.failures = observation.Source, observation.Failures
	return result
}

// observeCIShortageRecovery advances the shortage recovery by one
// observation. handled=false leaves the window to the ordinary lifecycle.
func (o *lifecycleObserver) observeCIShortageRecovery(ctx context.Context, request lifecycleObservationRequest, recovery *ciShortageRecoveryState, base map[string]any) (lifecycleVerdict, bool) {
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	_, canRerun := o.deps.githubClient.(github.CIShortageRerunClient)
	if request.Branch != recovery.Branch || o.issueNumber != recovery.Issue || !canRerun {
		// Without the rerun capability the window fails closed.
		return o.ciShortageUnavailable(request.Branch), true
	}
	now := o.runtimeNow()
	if now.Before(recovery.bound()) && now.Before(recovery.Window.NextAttempt) {
		return o.ciShortageAwait(base, request.Branch, *recovery, ""), true
	}
	if recovery.MutationIntent != nil {
		if verdict, handled, resolved := o.reconcileCIShortageIntent(ctx, request, recovery, base); !resolved {
			return verdict, handled
		}
	}
	assessment := o.assessCIShortage(ctx, request.Branch, *recovery)
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	if !now.Before(recovery.bound()) {
		// The final, read-only observation: no mutation at or after the bound.
		if assessment.leave {
			o.ciRecoveryPR = assessment.pr
			return lifecycleVerdict{}, false
		}
		if assessment.inconclusive {
			recovery.Window.LookupError = assessment.lookupError
		}
		return o.ciShortageExhausted(*recovery), true
	}
	if assessment.leave {
		o.ciRecoveryPR = assessment.pr
		return lifecycleVerdict{}, false
	}
	if assessment.inconclusive {
		return o.scheduleCIShortageRead(request, recovery, base, "lookup-inconclusive", assessment.lookupError), true
	}
	recovery.Source = &assessment.source
	recovery.ShortageEvidence = assessment.failures
	if !recovery.sourceIsNewer(assessment.source) {
		return o.scheduleCIShortageRead(request, recovery, base, "attempt-already-rerun", ""), true
	}
	if next := recovery.nextWrite(); !next.IsZero() && now.Before(next) {
		recovery.LastRerunOutcome = "awaiting-hourly-write"
		recovery.Window.NextAttempt = minTime(next, recovery.bound())
		return o.ciShortageAwait(base, request.Branch, *recovery, ""), true
	}

	allowAttempt := o.checkRecoveryStatus(ctx, ciShortageRecoverySpec, &recovery.Window, now)
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	if !allowAttempt {
		recovery.LastRerunOutcome = "skipped-github-actions-outage"
		recovery.Window.NextAttempt = minTime(now.Add(ciShortageRecoveryInterval), recovery.bound())
		_ = o.logCIShortageEvent(request, *recovery, ciShortageRecoveryStatusEvent, map[string]any{"status_decision": "skip"})
		return o.ciShortageAwait(base, request.Branch, *recovery, ""), true
	}

	// Revalidate the PR, head and latest workflow execution immediately
	// before recording the intent.
	latest := o.assessCIShortage(ctx, request.Branch, *recovery)
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	if latest.leave {
		o.ciRecoveryPR = latest.pr
		return lifecycleVerdict{}, false
	}
	if latest.inconclusive {
		return o.scheduleCIShortageRead(request, recovery, base, "pre-mutation-lookup-inconclusive", latest.lookupError), true
	}
	if latest.source.RunID != assessment.source.RunID || latest.source.Attempt != assessment.source.Attempt {
		return o.scheduleCIShortageRead(request, recovery, base, "source-execution-changed", ""), true
	}
	if !o.runtimeNow().Before(recovery.bound()) {
		return o.ciShortageExhausted(*recovery), true
	}
	source := latest.source
	intent := ciShortageMutationIntent{
		ID:            fmt.Sprintf("%d/%d", source.RunID, source.Attempt),
		WorkflowRunID: source.RunID, WorkflowAttempt: source.Attempt, StartedUnixSeconds: now.Unix(),
	}
	intentState := *recovery
	intentState.MutationIntent = &intent
	intentState.RerunAttempts++
	intentState.LastMutatedRunID, intentState.LastMutatedAttempt = source.RunID, source.Attempt
	intentState.NextWriteUnix = now.Add(ciShortageRecoveryInterval).Unix()
	intentState.LastRerunOutcome = "mutation-intent-recorded"
	if err := o.logCIShortageEvent(request, intentState, ciShortageRecoveryIntentEvent, map[string]any{"mutation_intent": intent}); err != nil {
		return o.scheduleCIShortageRead(request, recovery, base, "mutation-intent-write-failed", err.Error()), true
	}
	*recovery = intentState
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	if !o.runtimeNow().Before(recovery.bound()) {
		recovery.LastRerunOutcome = "deadline-before-mutation"
		recovery.Window.NextAttempt = recovery.bound()
		return o.ciShortageAwait(base, request.Branch, *recovery, "perform final read-only observation"), true
	}
	client := o.deps.githubClient.(github.CIShortageRerunClient)
	postErr := client.RerunFailedWorkflowJobs(ctx, source.RunID)
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true
	}
	kind := github.ClassifyCIRerunError(postErr)
	if kind == github.CIRerunRefused {
		recovery.MutationIntent = nil
		recovery.LastRerunOutcome = "refused"
		_ = o.logCIShortageEvent(request, *recovery, ciShortageRecoveryOutcomeEvent, map[string]any{
			"intent_id": intent.ID, "rerun_outcome": recovery.LastRerunOutcome, "cause": postErr.Error(),
		})
		return o.ciShortageRefused(*recovery, intent, postErr), true
	}
	confirmed := o.readbackCIShortageRerun(ctx, recovery, intent)
	switch {
	case confirmed:
		recovery.MutationIntent = nil
		recovery.LastRerunOutcome = "confirmed"
		if kind == github.CIRerunAlreadyRunning {
			recovery.LastRerunOutcome = "confirmed-already-running"
		} else if postErr != nil {
			recovery.LastRerunOutcome = "confirmed-after-ambiguous-post"
		}
	case kind == github.CIRerunAlreadyRunning:
		recovery.LastRerunOutcome = "already-running-replacement-pending"
	case postErr != nil:
		recovery.LastRerunOutcome = "post-error-unconfirmed"
	default:
		recovery.LastRerunOutcome = "uncertain"
	}
	extras := map[string]any{"intent_id": intent.ID, "rerun_outcome": recovery.LastRerunOutcome}
	if postErr != nil {
		extras["cause"] = postErr.Error()
	}
	if err := o.logCIShortageEvent(request, *recovery, ciShortageRecoveryOutcomeEvent, extras); err != nil {
		recovery.MutationIntent = &intent
		recovery.LastRerunOutcome = "outcome-evidence-write-failed"
	}
	recovery.Window.NextAttempt = minTime(o.runtimeNow().Add(ciShortageReadRetryInterval), recovery.bound())
	return o.ciShortageAwait(base, request.Branch, *recovery, "observe the rerun of the failed jobs"), true
}

// reconcileCIShortageIntent reads GitHub for an unresolved intent. It never
// replays the request. resolved reports that the intent is settled and the
// observation may continue.
func (o *lifecycleObserver) reconcileCIShortageIntent(ctx context.Context, request lifecycleObservationRequest, recovery *ciShortageRecoveryState, base map[string]any) (lifecycleVerdict, bool, bool) {
	intent := *recovery.MutationIntent
	if o.readbackCIShortageRerun(ctx, recovery, intent) {
		recovery.MutationIntent = nil
		recovery.LastRerunOutcome = "confirmed-after-restart"
		if err := o.logCIShortageEvent(request, *recovery, ciShortageRecoveryOutcomeEvent, map[string]any{
			"intent_id": intent.ID, "rerun_outcome": recovery.LastRerunOutcome,
		}); err != nil {
			recovery.MutationIntent = &intent
		}
		return lifecycleVerdict{}, false, true
	}
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}, true, false
	}
	if !o.runtimeNow().Before(recovery.bound()) {
		// The intent stays unresolved: the final observation decides.
		return lifecycleVerdict{}, false, true
	}
	return o.scheduleCIShortageRead(request, recovery, base, "intent-unresolved-no-replay", recovery.Window.LookupError), true, false
}

// readbackCIShortageRerun confirms the rerun only by a strictly higher
// run_attempt on the same workflow run. A changed job ID alone is not
// evidence: GitHub can assign new IDs to carried-forward jobs.
func (o *lifecycleObserver) readbackCIShortageRerun(ctx context.Context, recovery *ciShortageRecoveryState, intent ciShortageMutationIntent) bool {
	refresher, ok := o.deps.githubClient.(github.ManagedCIExecutionRefresher)
	if !ok || recovery.Source == nil && recovery.Replacement == nil {
		return false
	}
	execution := github.ManagedCIExecution{}
	if recovery.Source != nil {
		execution = *recovery.Source
	}
	execution.RunID, execution.Attempt = intent.WorkflowRunID, intent.WorkflowAttempt
	current, err := refresher.RefreshManagedCIExecution(ctx, execution)
	if err != nil {
		recovery.Window.LookupError = err.Error()
		return false
	}
	if current.RunID != intent.WorkflowRunID || current.Attempt <= intent.WorkflowAttempt {
		return false
	}
	replacement := current
	recovery.Replacement = &replacement
	return true
}

func (o *lifecycleObserver) scheduleCIShortageRead(request lifecycleObservationRequest, recovery *ciShortageRecoveryState, base map[string]any, outcome, lookupError string) lifecycleVerdict {
	now := o.runtimeNow()
	recovery.LastRerunOutcome = outcome
	if lookupError != "" {
		recovery.Window.LookupAttempts++
		recovery.Window.LookupError = lookupError
	}
	recovery.Window.NextAttempt = minTime(now.Add(ciShortageReadRetryInterval), recovery.bound())
	return o.ciShortageAwait(base, request.Branch, *recovery, "")
}

func (o *lifecycleObserver) logCIShortageEvent(request lifecycleObservationRequest, recovery ciShortageRecoveryState, eventType string, extras map[string]any) error {
	if o.deps.eventLog == nil {
		return fmt.Errorf("CI shortage recovery event log is unavailable")
	}
	payload := map[string]any{
		"branch": request.Branch, "base_branch": o.baseBranch, "batch_id": o.batchID,
		"gate": ciShortageRecoveryGate, ciShortageRecoveryKey: recovery.payload(),
	}
	for key, value := range extras {
		payload[key] = value
	}
	event := events.Event{
		Type: eventType, Timestamp: o.runtimeNow(), RunID: request.RunID,
		Issue: recovery.Issue, IssueRef: issueRef(recovery.Issue), Payload: payload,
	}
	if eventType == ciShortageRecoveryIntentEvent {
		if durable, ok := o.deps.eventLog.(interface{ LogDurable(events.Event) error }); ok {
			return durable.LogDurable(event)
		}
	}
	return o.deps.eventLog.Log(event)
}

// managedCIShortageEvidence is the entry evidence for a verified shortage on
// the current-head source execution.
func managedCIShortageEvidence(source *github.ManagedCIExecution, failures []github.ManagedCIFailureEvidence) map[string]any {
	if source == nil {
		return nil
	}
	independent, shortage, _ := managedCISourceFailureKinds(failures)
	if independent || !shortage {
		return nil
	}
	jobs := make([]any, 0, len(failures))
	for _, failure := range failures {
		jobs = append(jobs, map[string]any{
			"job_id": failure.JobID, "run_id": failure.RunID, "attempt": failure.Attempt,
			"check_name": strings.TrimSpace(failure.CheckName), "classification": string(failure.Classification),
		})
	}
	return map[string]any{
		"repository": source.Repository, "pull_request": source.PullRequest, "head_sha": source.HeadSHA,
		"workflow_id": source.WorkflowID, "run_id": strconv.FormatInt(source.RunID, 10), "attempt": source.Attempt,
		"failed_jobs": jobs,
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
