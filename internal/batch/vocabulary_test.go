package batch

import (
	"go/constant"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"
)

// vocabularyTexts pins the text of every name in the vocabulary. Events and
// evidence of earlier versions hold these texts too, so an entry never changes.
var vocabularyTexts = map[string]string{
	"lifecycleGateNone":        "none",
	"lifecycleGatePending":     "pending",
	"lifecycleGateResolved":    "resolved",
	"lifecycleGateFailed":      "failed",
	"lifecycleGateUnavailable": "unavailable",

	"gateReadyToMerge":          "ready-to-merge",
	"gateActionableFeedback":    "actionable-feedback",
	"gateCIFailure":             "ci-failure",
	"gateMergeConflict":         "merge-conflict",
	"gatePRHeadChanged":         "pull-request-head-changed",
	"gateReviewRequestRequired": "review-request-required",
	"gateBlindReviewRequired":   "blind-review-required",
	"gateOwnedWorkRequired":     "implementor-work-required",
	"gateAgentFailedRetry":      "agent-failed-retry",

	"continuityGateCurrentHeadCI": "current-head-ci",
	"continuityGateReviewRequest": "review-request",
	"continuityGateQuota":         "usage-limit",
	"continuityGateCapacity":      "capacity",
	"continuityGateCIRecovery":    "ci-recovery",
	"continuityGateShortage":      "ci-shortage-recovery",
	"ciRecoveryGate":              "ci-recovery",
	"ciShortageRecoveryGate":      "ci-shortage-recovery",
	"gateGitHubUnavailable":       "github-unavailable",
	"gateCIWaitTimeout":           "ci-wait-timeout",
	"gateReviewTimeout":           "review-timeout",
	"gateReviewTimeoutError":      "review-timeout-state-error",

	"ciFailureReason":                     "CI_FAILURE",
	"ciWaitTimeoutReason":                 "CI_WAIT_TIMEOUT",
	"ciWaitStateErrorReason":              "CI_WAIT_STATE_ERROR",
	"ciRecoveryExhaustedReason":           "CI_RECOVERY_EXHAUSTED",
	"ciRecoveryStateUnavailableReason":    "CI_RECOVERY_STATE_UNAVAILABLE",
	"ciShortageRecoveryReason":            "CI_RUNNER_SHORTAGE",
	"ciRerunRefusedReason":                "CI_RERUN_REFUSED",
	"mergeConflictReason":                 "MERGE_CONFLICT",
	"prHeadReconcileRequiredReason":       "PR_HEAD_RECONCILE_REQUIRED",
	"pullRequestReadyReason":              "PULL_REQUEST_READY",
	"pullRequestClosedReason":             "PULL_REQUEST_CLOSED",
	"missingPRReason":                     "PULL_REQUEST_MISSING",
	"reviewApprovedReason":                "REVIEW_APPROVED",
	"reviewRequestRequiredReason":         "REVIEW_REQUEST_REQUIRED",
	"reviewRequestExpiredReason":          "REVIEW_REQUEST_EXPIRED",
	"reviewTimeoutReason":                 "REVIEW_TIMEOUT",
	"stateErrorReason":                    "REVIEW_STATE_ERROR",
	"blindReviewRequiredReason":           "BLIND_REVIEW_REQUIRED",
	"actionableFeedbackReason":            "REVIEW_CHANGES_REQUESTED",
	"informalFeedbackReason":              "REVIEW_INFORMAL_FEEDBACK",
	"reviewFeedbackStalledReason":         "REVIEW_FEEDBACK_STALLED",
	"resumeStalledReason":                 "RESUME_STALLED",
	"remediationBudgetExhaustedReason":    "REMEDIATION_BUDGET_EXHAUSTED",
	"implementorActionRequiredReason":     "IMPLEMENTOR_ACTION_REQUIRED",
	"idleGateReason":                      "EXTERNAL_GATE_IDLE",
	"lookupGateReason":                    "GATE_LOOKUP_FAILED",
	"githubUnavailableReason":             "GITHUB_UNAVAILABLE",
	"mergedWithoutClosingReferenceReason": "merged-pr-missing-closing-reference",
	"mergedPRBaseMismatchReason":          "merged-pr-base-mismatch",

	"agentUsageLimitReason":     "AGENT_USAGE_LIMIT",
	"agentAuthenticationReason": "AGENT_AUTHENTICATION",
	"agentPermissionModeReason": "AGENT_PERMISSION_MODE",
	"agentQuotaPhrasesReason":   "AGENT_QUOTA_PHRASES",
	"quotaProbeReadyReason":     "quota-probe-ready",
	"usageLimitPausedReason":    "usage-limit-paused",
	"runIdleTimeoutReason":      "run_idle_timeout",
	"capacityWaitReason":        "capacity-wait",
	"capacityWaitFailureReason": "CAPACITY_WAIT",

	"agentFailedRetryReason":      "agent-failed",
	"agentStalledRetryReason":     "agent-stalled",
	"killTimeoutRetryReason":      "kill-timeout",
	"contextExhaustedRetryReason": "context-exhausted",
	"ownedWorkRetryReason":        "lifecycle-owned-work",
	"agentFailedReason":           "AGENT_FAILED",

	"approvalResumeReason": "approval",
	"feedbackResumeReason": "feedback",

	"githubChangesRequested": "CHANGES_REQUESTED",
}

func TestCentralizedVocabulary_TextsArePinned(t *testing.T) {
	t.Parallel()
	constants := vocabularyConstants(batchSource(t))
	got := map[string]string{}
	for _, declared := range constants {
		got[declared.Name()] = constant.StringVal(declared.Val())
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if want, ok := vocabularyTexts[name]; !ok || got[name] != want {
			t.Errorf("%s = %q, pinned %q", name, got[name], want)
		}
	}
	// The continuity contract finds a reason by the name of its constant.
	for _, declared := range constants {
		if named, ok := declared.Type().(*types.Named); ok && named.Obj().Name() == "reason" && !strings.HasSuffix(declared.Name(), "Reason") {
			t.Errorf("the name of the reason %s does not end in Reason", declared.Name())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(vocabularyTexts)) {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is pinned but not declared", name)
		}
	}
}
