package batch

import (
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
)

// The observed sequence: the current head is approved, its checks are green
// and GitHub reports it BEHIND. A failed or successful attempt both lead to a
// back-merge, never to a new review request or a terminal failure.
func TestBackMergeObservation_ApprovedBehindPRNeverAsksForReview(t *testing.T) {
	for _, attempt := range []string{"success", "failure"} {
		t.Run(attempt+" attempt", func(t *testing.T) {
			s, _, pr, workDir, _ := informalApprovalLifecycleFixture(t, approvingMetricsReview)
			pr.StatusCheckRollup = "success"
			pr.MergeStateStatus = "BEHIND"

			verdict := s.observeLifecycleAttemptForTest(t.Context(), workDir, gateTestBranch, "", "same-run", true, attempt)

			status, extras := verdict.status(), verdict.Evidence
			if status != "resume" || extras["gate"] != "merge-conflict" || extras["reason"] != "MERGE_CONFLICT" {
				t.Fatalf("verdict = (%s, %v), want a back-merge resume", status, extras)
			}
		})
	}
}

// An expired, unanswered request says nothing about a head that has to be
// replaced anyway.
func TestBackMergeObservation_ExpiredRequestDoesNotOutrankBackMerge(t *testing.T) {
	s, client, pr, workDir, now := informalApprovalLifecycleFixture(t, "")
	markInformalApprovalRequestTimedOut(t, workDir)
	client.comments = client.comments[:1]
	*now = now.Add(32 * time.Minute)
	pr.StatusCheckRollup = "success"
	pr.MergeStateStatus = "BEHIND"

	verdict := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")

	if status, extras := verdict.status(), verdict.Evidence; status != "resume" || extras["gate"] != "merge-conflict" {
		t.Fatalf("verdict = (%s, %v), want a back-merge resume", status, extras)
	}
}

// GitHub reports BLOCKED or UNKNOWN for a while after the base moves. An
// approved head waiting there must not be told to request another review, and
// running out of relaunches must not fail the Run.
func TestBackMergeObservation_ApprovedIdleGateNeverRequiresReviewRequest(t *testing.T) {
	for _, mergeState := range []string{"BLOCKED", "UNKNOWN"} {
		t.Run(mergeState, func(t *testing.T) {
			s, _, pr, workDir, _ := informalApprovalLifecycleFixture(t, approvingMetricsReview)
			pr.StatusCheckRollup = "success"
			pr.MergeStateStatus = mergeState

			for i := 0; i < defaultAwaitResumeMax+2; i++ {
				verdict := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
				status, extras := verdict.status(), verdict.Evidence
				if extras["reason"] == "REVIEW_REQUEST_REQUIRED" || status == "failure" {
					t.Fatalf("observation %d = (%s, %v), want no review request and no failure", i, status, extras)
				}
				if next, _ := extras["next_action"].(string); status == "resume" && !strings.Contains(next, "only if GitHub reports") {
					t.Fatalf("next_action = %q, want a back-merge only when GitHub requires it", next)
				}
				if status == "resume" {
					s.recordResume(extras, false)
				}
			}
		})
	}
}

func TestBackMergeObservation_ExpiredRequestDoesNotOutrankCIRepairOfBehindPR(t *testing.T) {
	s, client, pr, workDir, now := informalApprovalLifecycleFixture(t, "")
	markInformalApprovalRequestTimedOut(t, workDir)
	client.comments = client.comments[:1]
	*now = now.Add(32 * time.Minute)
	pr.StatusCheckRollup = "failure"
	pr.MergeStateStatus = "BEHIND"

	verdict := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")

	next, _ := verdict.Evidence["next_action"].(string)
	if status := verdict.status(); status != "resume" || !strings.HasPrefix(next, "the pull request is behind") {
		t.Fatalf("verdict = (%s, %v), want a repair that starts with the back-merge", status, verdict.Evidence)
	}
}

// A runner-shortage rerun would only repeat CI for a head that has to be
// replaced by the back-merge.
func TestBackMergeObservation_BehindPRIsNotRerunForRunnerShortage(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.client.prs[gateTestBranch].MergeStateStatus = "BEHIND"

	verdict := h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true})

	next, _ := verdict.Evidence["next_action"].(string)
	if len(h.client.reruns) != 0 || verdict.Action != lifecycleResume || !strings.HasPrefix(next, "the pull request is behind") {
		t.Fatalf("verdict = %+v with %d reruns, want the back-merge and no rerun", verdict, len(h.client.reruns))
	}
}
