package batch

// The names of the gates and reasons that decide, and explain, what happens to
// a Run. Run events, evidence, the Portal and resumed Tasks carry their exact
// text, so a value never changes.
//
// The types stay inside the package. A payload or evidence map holds a plain
// string: convert with string(...) where a value enters one, and read it back
// with evidenceGate or evidenceReason, or with gate(...) or reason(...) from
// another key such as external_gate. A typed value in a map[string]any
// encodes to the same JSON, but .(string), the events.Payload accessors and a
// comparison with a string no longer see it. The TestCentralizedVocabulary
// tests fail on such a value, and on a name spelled as a literal in non-test
// code.

// gate names what a Run waits for or what its next launch works on.
type gate string

// reason names why a Run waits, resumes, retries or ends.
type reason string

// evidenceGate returns the gate recorded in the evidence, or "".
func evidenceGate(evidence map[string]any) gate {
	return gate(stringEvidence(evidence, "gate"))
}

// evidenceReason returns the reason recorded in the evidence, or "".
func evidenceReason(evidence map[string]any) reason {
	return reason(stringEvidence(evidence, "reason"))
}

// States of the live pull request, as checkPRExternalGateForPR reports them.
// gateReadyToMerge is one of them too.
const (
	lifecycleGateNone        gate = "none"
	lifecycleGatePending     gate = "pending"
	lifecycleGateResolved    gate = "resolved"
	lifecycleGateFailed      gate = "failed"
	lifecycleGateUnavailable gate = "unavailable"
)

// Work that the implementor owns.
const (
	gateReadyToMerge          gate = "ready-to-merge"
	gateActionableFeedback    gate = "actionable-feedback"
	gateCIFailure             gate = "ci-failure"
	gateMergeConflict         gate = "merge-conflict"
	gatePRHeadChanged         gate = "pull-request-head-changed"
	gateReviewRequestRequired gate = "review-request-required"
	// gateBlindReviewRequired selects implementor-owned blind review work: with
	// no delegated review command configured, the implementor runs one blind
	// review round for the current head and acts on its published verdict.
	gateBlindReviewRequired gate = "blind-review-required"
	gateOwnedWorkRequired   gate = "implementor-work-required"
	gateAgentFailedRetry    gate = "agent-failed-retry"
)

// Operations outside the implementor that a Run waits for, and their expiry.
const (
	continuityGateCurrentHeadCI gate = "current-head-ci"
	continuityGateReviewRequest gate = "review-request"
	continuityGateQuota         gate = "usage-limit"
	continuityGateCapacity      gate = "capacity"
	ciRecoveryGate              gate = "ci-recovery"
	ciShortageRecoveryGate      gate = "ci-shortage-recovery"
	gateGitHubUnavailable       gate = "github-unavailable"
	gateCIWaitTimeout           gate = "ci-wait-timeout"
	gateReviewTimeout           gate = "review-timeout"
	// gateReviewTimeoutError says that the retained review state cannot be read.
	// The review diagnostic records the same name as its reason.
	gateReviewTimeoutError gate = "review-timeout-state-error"
)

// Lifecycle reasons: why a Run waits, relaunches or ends on the state of its
// pull request. The continuity contract requires each one that can end a Run
// to have a row in continuityOutcomes.
const (
	ciFailureReason                  reason = "CI_FAILURE"
	ciWaitTimeoutReason              reason = "CI_WAIT_TIMEOUT"
	ciWaitStateErrorReason           reason = "CI_WAIT_STATE_ERROR"
	ciRecoveryExhaustedReason        reason = "CI_RECOVERY_EXHAUSTED"
	ciRecoveryStateUnavailableReason reason = "CI_RECOVERY_STATE_UNAVAILABLE"
	ciShortageRecoveryReason         reason = "CI_RUNNER_SHORTAGE"
	ciRerunRefusedReason             reason = "CI_RERUN_REFUSED"
	mergeConflictReason              reason = "MERGE_CONFLICT"
	prHeadReconcileRequiredReason    reason = "PR_HEAD_RECONCILE_REQUIRED"
	pullRequestReadyReason           reason = "PULL_REQUEST_READY"
	pullRequestClosedReason          reason = "PULL_REQUEST_CLOSED"
	missingPRReason                  reason = "PULL_REQUEST_MISSING"
	reviewApprovedReason             reason = "REVIEW_APPROVED"
	reviewRequestRequiredReason      reason = "REVIEW_REQUEST_REQUIRED"
	reviewRequestExpiredReason       reason = "REVIEW_REQUEST_EXPIRED"
	reviewTimeoutReason              reason = "REVIEW_TIMEOUT"
	stateErrorReason                 reason = "REVIEW_STATE_ERROR"
	blindReviewRequiredReason        reason = "BLIND_REVIEW_REQUIRED"
	actionableFeedbackReason         reason = "REVIEW_CHANGES_REQUESTED"
	informalFeedbackReason           reason = "REVIEW_INFORMAL_FEEDBACK"
	// reviewFeedbackStalledReason ends a Run whose informal review feedback
	// relaunch left the head, the review request and its responses unchanged
	// (#2999): the implementor found nothing it could do, and no operation is
	// resolving the feedback. The evidence names the feedback in the retained
	// review request and the stalled resume signature under stalledResumeKey.
	reviewFeedbackStalledReason         reason = "REVIEW_FEEDBACK_STALLED"
	resumeStalledReason                 reason = "RESUME_STALLED"
	remediationBudgetExhaustedReason    reason = "REMEDIATION_BUDGET_EXHAUSTED"
	implementorActionRequiredReason     reason = "IMPLEMENTOR_ACTION_REQUIRED"
	idleGateReason                      reason = "EXTERNAL_GATE_IDLE"
	lookupGateReason                    reason = "GATE_LOOKUP_FAILED"
	githubUnavailableReason             reason = "GITHUB_UNAVAILABLE"
	mergedWithoutClosingReferenceReason reason = "merged-pr-missing-closing-reference"
	mergedPRBaseMismatchReason          reason = "merged-pr-base-mismatch"
)

// Reasons of the agent, the provider quota and batch capacity.
const (
	agentUsageLimitReason     reason = "AGENT_USAGE_LIMIT"
	agentAuthenticationReason reason = "AGENT_AUTHENTICATION"
	agentPermissionModeReason reason = "AGENT_PERMISSION_MODE"
	agentQuotaPhrasesReason   reason = "AGENT_QUOTA_PHRASES"
	quotaProbeReadyReason     reason = "quota-probe-ready"
	usageLimitPausedReason    reason = "usage-limit-paused"
	runIdleTimeoutReason      reason = "run_idle_timeout"
	// A wait for batch capacity, and a Run that ends because of one.
	capacityWaitReason        reason = "capacity-wait"
	capacityWaitFailureReason reason = "CAPACITY_WAIT"
)

// Reasons of run.retry and of an exhausted retry. mapRetryReason explains the
// closed vocabulary.
const (
	agentFailedRetryReason      reason = "agent-failed"
	agentStalledRetryReason     reason = "agent-stalled"
	killTimeoutRetryReason      reason = "kill-timeout"
	contextExhaustedRetryReason reason = "context-exhausted"
	// ownedWorkRetryReason is the run.retry reason for an attempt that exited
	// cleanly while the lifecycle selected work the implementor still owns
	// (publish the pull request, deliver the review request). It is not an
	// agent failure.
	ownedWorkRetryReason reason = "lifecycle-owned-work"
	// agentFailedReason ends a Run whose ordinary retries are already used up
	// when GitHub recovers.
	agentFailedReason reason = "AGENT_FAILED"
)

// Reasons that run.resumed records on a gate without a reason of its own.
const (
	approvalResumeReason reason = "approval"
	feedbackResumeReason reason = "feedback"
)

// githubChangesRequested is GitHub's own word for requested changes, as a
// review decision and as a review state. It is neither a gate nor a reason:
// actionableFeedbackReason is what Sandman records for it. It is untyped
// because it is only compared with text from GitHub.
const githubChangesRequested = "CHANGES_REQUESTED"
