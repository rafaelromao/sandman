package batch

// The names of the gates and reasons that decide, and explain, what happens to
// a Run. Run events, evidence, the Portal and resumed Tasks carry their exact
// text, so a value never changes.
//
// The types stay inside the package. A payload or evidence map holds a plain
// string: convert with string(...) where a value enters one, and read it back
// with evidenceGate or evidenceReason. A typed value in a map[string]any
// encodes to the same JSON, but .(string), the events.Payload accessors and a
// comparison with a string no longer see it. The TestVocabulary guards fail on
// such a value, and on a name spelled as a literal in non-test code.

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
	continuityGateCIRecovery         = ciRecoveryGate
	continuityGateShortage           = ciShortageRecoveryGate
	gateGitHubUnavailable       gate = "github-unavailable"
	gateCIWaitTimeout           gate = "ci-wait-timeout"
	gateReviewTimeout           gate = "review-timeout"
	gateReviewTimeoutError      gate = "review-timeout-state-error"
)
