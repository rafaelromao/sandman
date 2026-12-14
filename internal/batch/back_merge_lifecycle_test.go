package batch

import (
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// behindFacts is an open current-head pull request that GitHub reports BEHIND:
// its base requires up-to-date branches and has advanced.
func behindFacts() implementationPRFacts {
	return implementationPRFacts{
		pr: &github.PR{
			Number: 42, State: "open", HeadRefOid: "current-sha", BaseRefName: "main",
			MergeStateStatus: "BEHIND", StatusCheckRollup: "success",
		},
		headSHA:       "current-sha",
		baseBranch:    "main",
		requireReview: true,
	}
}

func assertBackMergeDecision(t *testing.T, d lifecycleDecision) {
	t.Helper()
	if d.action != lifecycleResume || !d.handled || d.gate != "merge-conflict" {
		t.Fatalf("decision = %+v, want a handled back-merge resume", d)
	}
	next, _ := d.extras["next_action"].(string)
	for _, want := range []string{"behind `main`", "no rebase", "push", "CI", "before any review request"} {
		if !strings.Contains(next, want) {
			t.Fatalf("next_action = %q, want it to mention %q", next, want)
		}
	}
}

func TestBackMergeLifecycle_ApprovedBehindPRBackMerges(t *testing.T) {
	in := behindFacts()
	in.retainedEvidence = retainedReviewEvidence{present: true, outcome: retainedReviewApproval}

	assertBackMergeDecision(t, decideImplementationPRLifecycle(in))
}

// Nothing that previously led to a review request, a blind round or a terminal
// failure may outrank the back-merge of a BEHIND pull request.
func TestBackMergeLifecycle_BehindPRBackMergesBeforeAnyReview(t *testing.T) {
	approved := retainedReviewEvidence{present: true, outcome: retainedReviewApproval}
	for _, tc := range []struct {
		name   string
		mutate func(*implementationPRFacts)
	}{
		{"no approval", func(*implementationPRFacts) {}},
		{"changes requested without retained feedback", func(in *implementationPRFacts) { in.pr.ReviewDecision = "CHANGES_REQUESTED" }},
		{"corrupt review state", func(in *implementationPRFacts) {
			in.retainedEvidence = retainedReviewEvidence{present: true, stateError: true}
		}},
		{"failed previous attempt", func(in *implementationPRFacts) { in.attemptStatus = "failure"; in.afterAgentAttempt = true }},
		{"answered request still inside its deadline", func(in *implementationPRFacts) {
			in.retainedEvidence = approved
			in.reviewRequested = true
		}},
		{"blind review without a verdict", func(in *implementationPRFacts) { in.blindReview = true; in.requireReview = false }},
		{"blind review approved", func(in *implementationPRFacts) {
			in.blindReview = true
			in.requireReview = false
			in.retainedEvidence = approved
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := behindFacts()
			tc.mutate(&in)

			assertBackMergeDecision(t, decideImplementationPRLifecycle(in))
		})
	}
}

// Live external operations and already-owned remediation keep their place, and
// a branch behind a base without the up-to-date requirement is left alone.
func TestBackMergeLifecycle_OtherWorkKeepsPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*implementationPRFacts)
		gate   lifecycleGate
	}{
		{"running CI", func(in *implementationPRFacts) { in.pr.StatusCheckRollup = "pending" }, lifecycleGatePending},
		{"unanswered review request", func(in *implementationPRFacts) { in.reviewRequested = true }, lifecycleGatePending},
		{"live reviewer", func(in *implementationPRFacts) { in.reviewResolverLive = true }, lifecycleGatePending},
		{"failing CI", func(in *implementationPRFacts) { in.pr.StatusCheckRollup = "failure" }, "ci-failure"},
		{"actionable feedback", func(in *implementationPRFacts) {
			in.retainedEvidence = retainedReviewEvidence{present: true, actionable: true}
		}, gateActionableFeedback},
		{"up-to-date not required", func(in *implementationPRFacts) {
			in.pr.MergeStateStatus = "CLEAN"
			in.retainedEvidence = retainedReviewEvidence{present: true, outcome: retainedReviewApproval}
		}, gateReadyToMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := behindFacts()
			tc.mutate(&in)

			d := decideImplementationPRLifecycle(in)

			if string(d.gate) == "merge-conflict" {
				t.Fatalf("decision = %+v, want gate %q, not a back-merge", d, tc.gate)
			}
			if got := stringEvidence(d.extras, "gate"); got != string(tc.gate) && d.gate != tc.gate {
				t.Fatalf("decision = %+v, want gate %q", d, tc.gate)
			}
		})
	}
}

// Failing CI is repaired first, but the repair of a BEHIND pull request starts
// with the back-merge so the Run cannot end without having attempted it.
func TestBackMergeLifecycle_CIRepairOfBehindPRStartsWithBackMerge(t *testing.T) {
	in := behindFacts()
	in.pr.StatusCheckRollup = "failure"

	d := decideImplementationPRLifecycle(in)

	next, _ := d.extras["next_action"].(string)
	if d.gate != "ci-failure" || !strings.Contains(next, "behind `main`") || !strings.Contains(next, "gh pr checks") {
		t.Fatalf("decision = %+v, want CI repair that starts with the back-merge", d)
	}
}

// An implementor with nothing to change for the feedback never reaches the
// request helper, so the feedback relaunch itself has to carry the back-merge.
func TestBackMergeLifecycle_FeedbackOnBehindPRStartsWithBackMerge(t *testing.T) {
	for name, evidence := range map[string]retainedReviewEvidence{
		"actionable": {present: true, actionable: true},
		"informal":   {present: true, informalFeedback: []informalFeedbackEvidence{{Body: "Fix `worker`."}}},
	} {
		t.Run(name, func(t *testing.T) {
			in := behindFacts()
			in.retainedEvidence = evidence

			d := decideImplementationPRLifecycle(in)

			next, _ := d.extras["next_action"].(string)
			if d.action != lifecycleResume || d.gate != gateActionableFeedback || !strings.HasPrefix(next, "the pull request is behind `main`") {
				t.Fatalf("decision = %+v, want the feedback resume to start with the back-merge", d)
			}
		})
	}
}
