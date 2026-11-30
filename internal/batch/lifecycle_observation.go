package batch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
)

// lifecycleObservationRequest describes one runtime observation of an
// implementation pull request.
type lifecycleObservationRequest struct {
	WorkDir            string
	Branch             string
	RunID              string
	HostPathsReady     bool
	AttemptStatus      string
	AfterAgentAttempt  bool
	UsageLimitReached  bool
	CIRerunAction      *ciRerunActionEvidence
	OrdinaryRetry      *ordinaryRetryState
	CIRecoveryRequired bool
}

// lifecycleVerdict is the selected lifecycle action and the evidence used to
// apply it. lifecycleNone means the observation did not select an action.
type lifecycleVerdict struct {
	Action           lifecycleAction
	Evidence         map[string]any
	Kind             lifecycleVerdictKind
	ImplementorWork  bool
	ciRepairRequired bool
	ciExecutionID    string
}

type lifecycleVerdictKind uint8

const (
	lifecycleVerdictOrdinary lifecycleVerdictKind = iota
	lifecycleVerdictCompletion
	lifecycleVerdictClosedPR
	// lifecycleVerdictGitHubUnavailable is a wait for GitHub to recover from
	// a failed pull-request lookup or refresh (issue #2938).
	lifecycleVerdictGitHubUnavailable
	// lifecycleVerdictOrdinaryRetry returns a no-op recovery observation to the
	// ordinary retry loop for the non-success attempt being observed.
	lifecycleVerdictOrdinaryRetry
)

// lifecycleObservation is the single operation callers use to observe an
// implementation pull request. The implementation owns evidence gathering,
// lifecycle selection, and post-decision policy.
type lifecycleObservation interface {
	Observe(context.Context, lifecycleObservationRequest) lifecycleVerdict
}

type lifecycleObserver struct {
	*runSession
	outcomes     continuityTable
	ciRecoveryPR *github.PR
}

func newLifecycleObserver(session *runSession) *lifecycleObserver {
	return &lifecycleObserver{runSession: session}
}

func (o *lifecycleObserver) Observe(ctx context.Context, request lifecycleObservationRequest) lifecycleVerdict {
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	ciRecovery, ciBase, ciRecovering, ciUnknown := o.ciRecoveryWindow(request.RunID)
	if ciUnknown && (request.CIRecoveryRequired || ciBase != nil) {
		return o.ciRecoveryUnavailable(request.Branch)
	}
	if ciRecovering {
		if verdict, handled := o.observeCIRecovery(ctx, request, &ciRecovery, ciBase); handled {
			return verdict
		}
	}
	if request.OrdinaryRetry == nil {
		// Capacity admission observes the still-unconsumed retry handoff before
		// a new executor starts. Restore it here so an admission lookup outage
		// can carry the same failed attempt and bound into its replacement wait.
		if retry, selected := selectedOrdinaryRetry(o.deps.eventLog, request.RunID); selected {
			request.OrdinaryRetry = &retry
		}
	}
	recovery, recoveryBase, recovering, recoveryUnknown := o.githubRecoveryWindow(request.RunID)
	if recovering {
		if retry, ok := ordinaryRetryFromEvidence(recoveryBase); ok {
			request.OrdinaryRetry = &retry
			request.AttemptStatus = retry.PreviousStatus
		}
		if verdict, handled := o.observeGitHubRecovery(ctx, request, &recovery, recoveryBase); handled {
			return verdict
		}
	}
	verdict := o.decideLifecycleForAttempt(
		ctx,
		request.WorkDir,
		request.Branch,
		request.RunID,
		request.HostPathsReady,
		request.AttemptStatus,
		request.UsageLimitReached,
		request.AfterAgentAttempt,
		request.CIRerunAction,
	)
	if recovering && request.OrdinaryRetry != nil && !request.UsageLimitReached && ordinaryRetryNoOp(verdict) {
		return ordinaryRetryAfterGitHubRecovery(*request.OrdinaryRetry, request.Branch)
	}
	if verdict.Kind == lifecycleVerdictGitHubUnavailable && ctx.Err() == nil {
		// The recovery wait keeps the Run's stalled-resume ledger, so recovery
		// on unchanged evidence cannot relaunch the implementor.
		verdict = o.recordGitHubLookupFailure(request, verdict, recovery, recovering, recoveryUnknown)
		return o.applyContinuity(request.Branch, request.RunID, verdict)
	}
	if !verdict.handled() || ctx.Err() != nil {
		return verdict
	}
	if !ciRecovering && !ciUnknown && !request.AfterAgentAttempt && verdict.ciRepairRequired &&
		verdict.Action == lifecycleResume {
		if wait, ok := o.beginCIRerunRecovery(request.Branch, request.RunID, verdict.Evidence, true); ok {
			return wait
		}
	}
	verdict.ImplementorWork = isImplementorOwnedGateFailure(verdict.Evidence)
	return o.applyContinuity(request.Branch, request.RunID, verdict)
}

func ordinaryRetryNoOp(verdict lifecycleVerdict) bool {
	if verdict.Kind == lifecycleVerdictGitHubUnavailable || verdict.Action == lifecycleSuccess || verdict.Action == lifecycleAborted {
		return false
	}
	if _, ok := verdict.Evidence["ci_wait"]; ok {
		return false
	}
	if request, ok := verdict.Evidence["review_request"].(map[string]any); ok {
		resolved, _ := request["operation_resolved"].(bool)
		if !resolved {
			return false
		}
	}
	reason := stringEvidence(verdict.Evidence, "reason")
	if reason == "" {
		reason = stringEvidence(verdict.Evidence, stalledReasonKey)
	}
	if verdict.Action == lifecycleNone {
		return true
	}
	return reason == idleGateReason || reason == "REVIEW_REQUEST_REQUIRED" || reason == blindReviewRequiredReason
}

func ordinaryRetryAfterGitHubRecovery(state ordinaryRetryState, branch string) lifecycleVerdict {
	evidence := map[string]any{
		"branch":          branch,
		"previous_status": state.PreviousStatus,
		ordinaryRetryKey:  state.payload(),
	}
	if !state.hasRemainingRetry() {
		evidence["reason"] = "AGENT_FAILED"
		evidence["next_action"] = "GitHub recovered, but the configured ordinary retry budget is exhausted"
		return lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence, Kind: lifecycleVerdictOrdinaryRetry}
	}
	evidence["gate"] = "agent-failed-retry"
	evidence["reason"] = "agent-failed"
	evidence["next_action"] = "resume the configured ordinary retry after GitHub recovery"
	return lifecycleVerdict{Action: lifecycleResume, Evidence: evidence, Kind: lifecycleVerdictOrdinaryRetry}
}

// waitForTransition keeps a recoverable verdict in the foreground. Deadline
// expiry is a typed resume decision and goes through the same continuity
// override as every other observed action.
func (o *lifecycleObserver) waitForTransition(ctx context.Context, request lifecycleObservationRequest, result AgentRunResult, initial lifecycleVerdict) lifecycleVerdict {
	verdict := initial
	if stringEvidence(initial.Evidence, "gate") == ciRecoveryGate {
		request.CIRecoveryRequired = true
	}
	plan := o.lifecyclePollIntervals(verdict.Evidence)
	freshlyObserved := false
	for index := 0; ; index++ {
		_, githubWait := githubRecoveryNextAttempt(verdict.Evidence)
		_, ciRecoveryWait := ciRecoveryNextAttempt(verdict.Evidence)
		if deadline, gate, ok := lifecycleDeadline(verdict.Evidence); ok && !githubWait && !ciRecoveryWait && !o.runtimeNow().Before(deadline) {
			if (gate == gateReviewTimeout || gate == gateCIWaitTimeout) && o.deps.githubClient != nil {
				// Operation expiry cannot override another live resolver.
				// Reobserve at the foreground boundary, then continue under
				// that resolver's original deadline when it remains active.
				recovering := false
				if !freshlyObserved {
					verdict = o.Observe(ctx, request)
					freshlyObserved = true
					if !verdict.handled() {
						if ctx.Err() != nil {
							return lifecycleVerdict{Action: lifecycleAborted}
						}
						if attemptNeedsRetry(request.AttemptStatus) && !request.UsageLimitReached {
							return lifecycleVerdict{Action: lifecycleFailure, Kind: lifecycleVerdictOrdinaryRetry}
						}
						verdict = failureForUnhandledObservation(verdict)
					}
					if verdict.Action == lifecycleAwait {
						_, recovering = githubRecoveryNextAttempt(verdict.Evidence)
					}
					if recovering {
						// A GitHub recovery wait selected here has not been
						// persisted: record its window before the hourly
						// sleep, so a restart cannot reopen the 24-hour
						// bound. Persist it as observed, with the retained
						// operation and its original deadline. Every other
						// verdict is persisted by the poll below, once.
						o.emitAwait(ctx, request.RunID, result, verdict.Evidence)
					}
				}
				if verdict.Action != lifecycleAwait {
					return verdict
				}
				if !recovering {
					o.dropExpiredOperationBounds(verdict.Evidence, gate)
				}
			} else {
				evidence := cloneLifecycleExtras(verdict.Evidence)
				evidence["gate"] = gate
				evidence["reason"] = lifecycleDeadlineReason(gate)
				evidence["next_action"] = lifecycleDeadlineNextAction(gate)
				deadlineVerdict := lifecycleVerdict{Action: lifecycleResume, Evidence: evidence}
				deadlineVerdict.ImplementorWork = isImplementorOwnedGateFailure(evidence)
				if gate == gateReviewTimeout {
					deadlineVerdict = o.applyExpiredReviewOutcome(request.Branch, request.RunID, deadlineVerdict)
				} else {
					deadlineVerdict = o.applyContinuity(request.Branch, request.RunID, deadlineVerdict)
				}
				if deadlineVerdict.Action != lifecycleAwait {
					return deadlineVerdict
				}
				// A stalled or exhausted remediation keeps observing the gate
				// without the expired deadline.
				verdict = deadlineVerdict
				delete(verdict.Evidence, "review_request")
				delete(verdict.Evidence, "ci_wait")
			}
		}
		interval := plan[len(plan)-1]
		if index < len(plan) {
			interval = plan[index]
		}
		if next, ok := githubRecoveryNextAttempt(verdict.Evidence); ok {
			// Sleep until the next hourly recovery attempt.
			interval = max(next.Sub(o.runtimeNow()), 0)
		} else if next, ok := ciRecoveryNextAttempt(verdict.Evidence); ok {
			interval = max(next.Sub(o.runtimeNow()), 0)
		}
		if err := o.waitForLifecyclePoll(ctx, interval); err != nil {
			if errors.Is(err, errLifecycleObservationTestStop) {
				verdict.Action = lifecycleAwait
				return verdict
			}
			return lifecycleVerdict{Action: lifecycleAborted}
		}
		previousEvidence := verdict.Evidence
		verdict = o.Observe(ctx, request)
		freshlyObserved = true
		if !verdict.handled() {
			if ctx.Err() != nil {
				return lifecycleVerdict{Action: lifecycleAborted}
			}
			if attemptNeedsRetry(request.AttemptStatus) && !request.UsageLimitReached {
				return lifecycleVerdict{Action: lifecycleFailure, Kind: lifecycleVerdictOrdinaryRetry}
			}
			verdict = failureForUnhandledObservation(verdict)
		}
		if verdict.Action == lifecycleAwait {
			request.CIRecoveryRequired = stringEvidence(verdict.Evidence, "gate") == ciRecoveryGate
			if stringEvidence(verdict.Evidence, "reason") != ciRecoveryStateUnavailableReason &&
				(!ciRecoveryWait || awaitOperationChanged(previousEvidence, verdict.Evidence)) {
				o.emitAwait(ctx, request.RunID, result, verdict.Evidence)
			}
			continue
		}
		return verdict
	}
}

// dropExpiredOperationBounds removes the expired operation's bounds from a
// continuity hold's evidence so the hold can keep observing without a busy
// loop. An expired review leaves current-head CI that is still within its own
// deadline untouched. A GitHub recovery wait never passes through here: it
// retains its operation and original deadline until GitHub recovers.
func (o *lifecycleObserver) dropExpiredOperationBounds(evidence map[string]any, gate string) {
	delete(evidence, "review_request")
	if gate == gateReviewTimeout && hasUnexpiredCIWait(evidence, o.runtimeNow()) {
		return
	}
	delete(evidence, "ci_wait")
}

func hasUnexpiredCIWait(evidence map[string]any, now time.Time) bool {
	deadline, ok := lifecycleCIWaitDeadline(evidence)
	return ok && now.Before(deadline)
}

func isImplementorOwnedGateFailure(evidence map[string]any) bool {
	reason, _ := evidence["reason"].(string)
	// Blind rounds use lifecycle relaunch allowances, not the ordinary
	// publication/request-delivery retry path represented by this predicate.
	return reason == idleGateReason || reason == missingPRReason || reason == "REVIEW_REQUEST_REQUIRED"
}

func (o *lifecycleObserver) applyContinuity(branch, runID string, verdict lifecycleVerdict) (decided lifecycleVerdict) {
	// Every wait carries the newest merge-conflict review identity the
	// session knows, whichever writer persists it (#3051).
	firstIdentity := false
	defer func() {
		if decided.Action == lifecycleResume || firstIdentity {
			o.commitMergeConflictRequest()
		}
		o.pendingMergeConflictRequest = ""
		if decided.Action == lifecycleResume {
			o.learnReviewRequest(decided.Evidence)
		}
		if decided.Action == lifecycleAwait && o.latestMergeConflictSignature != "" {
			decided.Evidence = cloneLifecycleExtras(decided.Evidence)
			decided.Evidence[mergeConflictSignatureKey] = o.latestMergeConflictSignature
		}
	}()
	if verdict.Action != lifecycleResume && verdict.Action != lifecycleAwait {
		return verdict
	}
	outcomes := o.continuityTable()
	stalled, knownSignature, readErr := latestContinuityEvidence(o.deps.eventLog, runID)
	if o.latestMergeConflictSignature == "" {
		// A fresh observer (a restart or a batch re-observation) starts from
		// the identity the Run recorded, so the waits it writes record it too.
		o.latestMergeConflictSignature = knownSignature
	}
	if verdict.Action == lifecycleAwait {
		if len(stalled) == 0 {
			return verdict
		}
		held := cloneLifecycleExtras(verdict.Evidence)
		held[stalledResumesKey] = appendStalledResume(stalled[:len(stalled)-1], stalled[len(stalled)-1])
		verdict.Evidence = held
		return verdict
	}

	signatureEvidence := verdict.Evidence
	if verdict.ImplementorWork {
		signatureEvidence = cloneLifecycleExtras(verdict.Evidence)
		signatureEvidence["gate"] = gateOwnedWorkRequired
	} else if verdict.ciRepairRequired && stringEvidence(verdict.Evidence, "reason") == "CI_FAILURE" {
		signatureEvidence = cloneLifecycleExtras(verdict.Evidence)
		signatureEvidence["gate"] = "ci-failure"
		if verdict.ciExecutionID != "" {
			signatureEvidence["ci_execution_id"] = verdict.ciExecutionID
		} else {
			delete(signatureEvidence, "ci_execution_id")
		}
	}
	// Resolve the previous round against what was known before this
	// observation: resolving the incoming request first would let it claim
	// relaunches spent before it appeared (#3051).
	o.lastResumeRound = o.knownRoundRequest(o.lastResumeRound, knownSignature, stalled)
	signature, first := o.resolveMergeConflictSignature(resumeSignature(signatureEvidence, o.decisionPRHead), stalled, knownSignature)
	// The incoming round, like the previous one, stands for the request
	// known for its head when its observation omits it (#3051).
	firstIdentity = first
	allowanceRound := o.knownRoundRequest(resolvedRepairRound(signature, repairRound(verdict.Evidence, o.decisionPRHead)), knownSignature, stalled)
	o.pendingResumeSignature = signature
	o.pendingResumeRound = allowanceRound
	if adopted := adoptedRepairRound(o.lastResumeRound, allowanceRound); adopted != "" {
		o.lastResumeRound = adopted
	}
	if readErr != nil {
		// Unreadable history is not an empty ledger: never adopt or record
		// a request from it, and mark the fail-closed wait's ledger as
		// partial so writers merge it into the retained one (#3051).
		firstIdentity = false
		o.pendingMergeConflictRequest = ""
		defer func() {
			if decided.Action == lifecycleAwait {
				decided.Evidence[partialLedgerKey] = true
			}
		}()
		prior := stalledResumes(verdict.Evidence)
		row := continuityRow{cause: causeUnreadable}
		if verdict.ImplementorWork {
			row.gate = gateOwnedWorkRequired
		}
		if outcomes.outcome(row) == outcomeHold && verdict.ImplementorWork {
			verdict.Action = lifecycleAwait
			verdict.Evidence = o.ownedWorkHold(verdict.Evidence, signature, prior)
		} else if outcomes.outcome(row) == outcomeHold {
			verdict.Action = lifecycleAwait
			verdict.Evidence = stalledAwaitExtras(verdict.Evidence, signature, prior)
		}
		return verdict
	}
	if verdict.ImplementorWork {
		gate := gateOwnedWorkRequired
		if containsSignature(stalled, signature) {
			row := continuityRow{
				gate: gate, reason: continuityOutcomeReason(verdict.Evidence, causeStall), cause: causeStall,
			}
			if outcomes.outcome(row) == outcomeHold {
				verdict.Action = lifecycleAwait
				verdict.Evidence = o.ownedWorkHold(verdict.Evidence, signature, stalled)
			} else if outcomes.outcome(row) == outcomeTerminal {
				verdict.Action = lifecycleFailure
				verdict.Evidence = stalledTerminalEvidence(row, verdict.Evidence, signature)
				verdict.ImplementorWork = false
			}
			return verdict
		}
		if o.finalOwnedWorkAttempt {
			row := finalOwnedWorkContinuityRow(verdict.Evidence, o.renderCfg.ReviewCommand)
			outcome := outcomes.outcome(row)
			if outcome == outcomeHold {
				verdict.Action = lifecycleAwait
				verdict.Evidence = o.ownedWorkHold(verdict.Evidence, signature, stalled)
			} else if outcome == outcomeTerminal {
				verdict.Action = lifecycleFailure
				terminalEvidence := cloneLifecycleExtras(verdict.Evidence)
				delete(terminalEvidence, "gate")
				delete(terminalEvidence, "await")
				delete(terminalEvidence, "continuity_hold")
				verdict.Evidence = terminalEvidence
				verdict.ImplementorWork = false
			}
		}
		return verdict
	}
	if containsSignature(stalled, signature) || (firstIdentity && firstIdentityMatchesHold(stalled, signature)) {
		row := continuityRow{
			gate:   stringEvidence(verdict.Evidence, "gate"),
			reason: continuityOutcomeReason(verdict.Evidence, causeStall),
			cause:  causeStall,
		}
		if recovery, started := o.beginCIRerunRecoveryIfQualified(branch, runID, verdict, row); started {
			return recovery
		}
		switch outcomes.outcome(row) {
		case outcomeHold:
			verdict.Action = lifecycleAwait
			verdict.Evidence = stalledAwaitExtras(verdict.Evidence, signature, stalled)
			if firstIdentity {
				// The first request is the identity of the request-less
				// entry it matched: it replaces that entry in place, so
				// it neither takes another slot nor moves (#3051).
				verdict.Evidence[stalledResumesKey] = replaceRequestlessEntries(stalled, signature)
			}
		case outcomeTerminal:
			verdict.Action = lifecycleFailure
			verdict.Evidence = stalledTerminalEvidence(row, verdict.Evidence, signature)
		}
		return verdict
	}
	gate := stringEvidence(verdict.Evidence, "gate")
	used := o.resumeCount
	if gate == gateActionableFeedback {
		used = o.feedbackAllowance.usedFor(allowanceRound)
	} else if o.lastResumeRound != "" && !sameRepairRound(o.lastResumeRound, allowanceRound) {
		o.resumeCount = 0
		used = 0
	}
	repeated := signature == o.lastResumeSignature && stallsOnRepeat(verdict.Evidence)
	if !repeated && used < o.resumeCapFor() {
		return verdict
	}
	cause := causeExhausted
	reason := stringEvidence(verdict.Evidence, "reason")
	permanentEvidence := formalChangesRequested(verdict.Evidence) || reason == "CI_WAIT_STATE_ERROR"
	if repeated && used < o.resumeCapFor() {
		if permanentEvidence {
			// The blocker itself is terminal; the relaunch allowance has not
			// been used up.
			cause = causeFailure
		} else {
			cause = causeStall
		}
	}
	row := continuityRow{
		gate:   gate,
		reason: continuityOutcomeReason(verdict.Evidence, cause),
		cause:  cause,
	}
	if recovery, started := o.beginCIRerunRecoveryIfQualified(branch, runID, verdict, row); started {
		return recovery
	}
	switch outcomes.outcome(row) {
	case outcomeTerminal:
		verdict.Action = lifecycleFailure
		if row.cause == causeFailure {
			nextAction := stringEvidence(verdict.Evidence, "next_action")
			if nextAction == "" {
				nextAction = "inspect the current pull-request evidence and continue in a fresh session"
			}
			verdict.Evidence = classifiedLifecycleFailureEvidence(gate, verdict.Evidence, row.reason, nextAction)
		} else {
			verdict.Evidence = stalledTerminalEvidence(row, verdict.Evidence, signature)
		}
		verdict.ImplementorWork = false
	case outcomeHold:
		verdict.Action = lifecycleAwait
		verdict.Evidence = stalledAwaitExtras(verdict.Evidence, signature, stalled)
	}
	return verdict
}

func finalOwnedWorkContinuityRow(evidence map[string]any, reviewCommand string) continuityRow {
	reason := continuityOutcomeReason(evidence, causeExhausted)
	if reason == idleGateReason &&
		(strings.TrimSpace(reviewCommand) != "" || !idleGateAwaitsReview(evidence)) {
		reason = implementorActionRequiredReason
	}
	return continuityRow{gate: gateOwnedWorkRequired, reason: reason, cause: causeExhausted}
}

func continuityOutcomeReason(evidence map[string]any, cause continuityCause) string {
	gate := stringEvidence(evidence, "gate")
	reason := stringEvidence(evidence, "reason")
	ownedFormalChanges := gate == gateOwnedWorkRequired && reason == idleGateReason &&
		strings.EqualFold(strings.TrimSpace(stringEvidence(evidence, "review_decision")), "CHANGES_REQUESTED")
	if (cause == causeExhausted || cause == causeFailure) && (formalChangesRequested(evidence) || ownedFormalChanges) {
		return actionableFeedbackReason
	}
	// Genuine requested changes carried as informal feedback (a daemon
	// changes_requested verdict, an approval override) are not stalled
	// feedback: their stall keeps the requested-changes row.
	if cause == causeStall && reason == informalFeedbackReason && formalChangesRequested(evidence) {
		return actionableFeedbackReason
	}
	return reason
}

func (o *lifecycleObserver) continuityTable() continuityTable {
	if o != nil && o.outcomes != nil {
		return o.outcomes
	}
	return continuityOutcomes
}

func (o *lifecycleObserver) applyContinuityDisposition(row continuityRow, wait, terminal lifecycleVerdict) lifecycleVerdict {
	switch o.continuityTable().outcome(row) {
	case outcomeWait:
		return wait
	case outcomeHold:
		wait.Action = lifecycleAwait
		wait.Evidence = continuityHold(wait.Evidence, row.gate)
		return wait
	default:
		if terminal.Action == lifecycleFailure {
			return terminal
		}
		return lifecycleVerdict{
			Action: lifecycleFailure,
			Evidence: remediationBudgetFailureEvidence(row.gate, wait.Evidence,
				"inspect the current pull-request evidence; the external operation is no longer authorized to keep this Run waiting"),
		}
	}
}

// applyExpiredReviewOutcome uses the expiry row to decide whether the
// previously authorized, bounded recovery attempt remains available. A
// terminal row ends it before another implementation attempt can launch.
func (o *lifecycleObserver) applyExpiredReviewOutcome(branch, runID string, verdict lifecycleVerdict) lifecycleVerdict {
	if terminal, ended := o.expiredReviewTerminal(verdict); ended {
		return terminal
	}
	return o.applyContinuity(branch, runID, verdict)
}

// expiredReviewTerminal consults the expiry row for an expired review request.
// A hold leaves continuity to the caller: Observe applies it once to the
// verdict the decision returns, so a decision site that observes through it
// must not apply it first. A second application takes the await branch and
// overwrites the stalled signature the first one recorded.
func (o *lifecycleObserver) expiredReviewTerminal(verdict lifecycleVerdict) (lifecycleVerdict, bool) {
	request, ok := verdict.Evidence["review_request"].(map[string]any)
	if !ok || !confirmedReviewExpiryEvidence(request) {
		return lifecycleVerdict{}, false
	}
	row := continuityRow{
		gate:   gateReviewTimeout,
		reason: stringEvidence(verdict.Evidence, "reason"),
		cause:  causeExpired,
	}
	if row.reason == "" {
		row.reason = reviewTimeoutReason
	}
	if o.continuityTable().outcome(row) == outcomeHold {
		return lifecycleVerdict{}, false
	}
	evidence := cloneLifecycleExtras(verdict.Evidence)
	if evidence == nil {
		evidence = map[string]any{}
	}
	delete(evidence, "gate")
	delete(evidence, "await")
	delete(evidence, "continuity_hold")
	evidence["pull_request"] = request["pull_request"]
	evidence["head_sha"] = request["head_sha"]
	evidence["reason"] = reviewRequestExpiredReason
	evidence["external_gate"] = row.gate
	evidence["next_action"] = reviewRequestExpiredNextAction
	if _, observed := evidence["review_run_observed"]; !observed {
		evidence["review_run_observed"] = false
	}
	return lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence}, true
}

func stringEvidence(evidence map[string]any, key string) string {
	value, _ := evidence[key].(string)
	return value
}

func (o *lifecycleObserver) resumeUnavailable(ctx context.Context, verdict lifecycleVerdict, nextAction string) lifecycleVerdict {
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	if verdict.Action != lifecycleResume {
		return verdict
	}
	return lifecycleVerdict{
		Action: lifecycleFailure,
		Evidence: remediationBudgetFailureEvidence(
			stringEvidence(verdict.Evidence, "gate"),
			verdict.Evidence,
			nextAction,
		),
	}
}

func (o *lifecycleObserver) failUnperformedResume(verdict lifecycleVerdict, reason, nextAction string) lifecycleVerdict {
	if verdict.Action != lifecycleResume {
		return verdict
	}
	return lifecycleVerdict{
		Action:   lifecycleFailure,
		Evidence: lifecycleGateFailureEvidence(reason, nextAction, lifecycleGateNone, nil, ""),
	}
}

func (v lifecycleVerdict) status() string {
	switch v.Action {
	case lifecycleSuccess:
		return "success"
	case lifecycleFailure:
		return "failure"
	case lifecycleAwait:
		return "await"
	case lifecycleResume:
		return "resume"
	case lifecycleAborted:
		return "aborted"
	default:
		return ""
	}
}

func (v lifecycleVerdict) handled() bool { return v.Action != lifecycleNone }

func (v lifecycleVerdict) terminal() bool {
	switch v.Action {
	case lifecycleSuccess, lifecycleFailure, lifecycleAborted:
		return true
	default:
		return false
	}
}

func (v lifecycleVerdict) supersedesQuotaProbe() bool {
	return v.Action == lifecycleSuccess || v.Kind == lifecycleVerdictCompletion || v.Kind == lifecycleVerdictClosedPR
}

func failureForUnhandledObservation(verdict lifecycleVerdict) lifecycleVerdict {
	if verdict.Action != lifecycleNone {
		return verdict
	}
	return lifecycleVerdict{
		Action: lifecycleFailure,
		Evidence: lifecycleGateFailureEvidence(
			idleGateReason,
			idleGateNextAction,
			lifecycleGateNone,
			nil,
			"",
		),
	}
}
