package batch

import (
	"go/constant"
	"maps"
	"slices"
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
}

func TestCentralizedVocabulary_TextsArePinned(t *testing.T) {
	t.Parallel()
	got := map[string]string{}
	for _, declared := range vocabularyConstants(batchSource(t)) {
		got[declared.Name()] = constant.StringVal(declared.Val())
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if want, ok := vocabularyTexts[name]; !ok || got[name] != want {
			t.Errorf("%s = %q, pinned %q", name, got[name], want)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(vocabularyTexts)) {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is pinned but not declared", name)
		}
	}
}
