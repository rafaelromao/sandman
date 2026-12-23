package batch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/socketpath"
)

type expiredReviewResolution struct {
	expired            bool
	reviewRunObserved  bool
	reviewResolverLive bool
}

// expiredReviewNeedsFinalRefresh reports whether the earlier snapshot still
// treats an expired request as unanswered while no live resolver or active CI
// keeps the run waiting. Only then can this decision reach the terminal
// expiry, so only then can a final response refresh change its outcome.
// This predicate only gates one extra observation; the continuity outcome
// table still owns the wait-or-terminal decision for the refreshed evidence.
func expiredReviewNeedsFinalRefresh(evidence retainedReviewEvidence, resolution expiredReviewResolution, pr *github.PR, headSHA string) bool {
	if !resolution.expired || resolution.reviewResolverLive || evidence.stateError ||
		evidence.outcome != retainedReviewTimeout {
		return false
	}
	if pr == nil || !strings.EqualFold(strings.TrimSpace(pr.State), "open") ||
		!strings.EqualFold(strings.TrimSpace(pr.HeadRefOid), strings.TrimSpace(headSHA)) {
		return false
	}
	return !ciActive(pr, headSHA)
}

// reviewOwnedPayloadKeys are the payload fields derived from the retained
// review observation. A refreshed observation is authoritative for all of
// them, so they are never carried over from an earlier snapshot; every other
// field (CI waits, replacement diagnostics, publication identity) is
// independent and survives the merge.
var reviewOwnedPayloadKeys = []string{
	"review_request", "gate", "reason", "next_action", "await", "review_run_observed",
}

// mergeRefreshedReviewEvidence replaces the review-owned fields of an earlier
// observation with a newer one while retaining independent CI and publication
// diagnostics gathered for the same decision.
func mergeRefreshedReviewEvidence(current, refreshed retainedReviewEvidence) retainedReviewEvidence {
	if !refreshed.present {
		return current
	}
	// Start from the refreshed observation so every review-owned field,
	// including fields added to retainedReviewEvidence later, comes from the
	// newer snapshot instead of leaving stale values beside the verdict.
	merged := refreshed
	merged.payload = cloneLifecycleExtras(refreshed.payload)
	if merged.payload == nil {
		merged.payload = map[string]any{}
	}
	for key, value := range current.payload {
		if slices.Contains(reviewOwnedPayloadKeys, key) {
			continue
		}
		merged.payload[key] = value
	}
	return merged
}

// markResolvedReviewRequest records that a usable response settles the
// retained request so later capacity latency cannot turn it into a timeout.
func markResolvedReviewRequest(evidence *retainedReviewEvidence) {
	if evidence.outcome != retainedReviewApproval && !evidence.actionable && len(evidence.informalFeedback) == 0 {
		return
	}
	request, ok := evidence.payload["review_request"].(map[string]any)
	if !ok {
		return
	}
	resolved := cloneLifecycleExtras(request)
	resolved["operation_resolved"] = true
	evidence.payload["review_request"] = resolved
}

func (s *runSession) expiredReviewRequestResolution(ctx context.Context, prNumber int, headSHA string, evidence map[string]any, clock managedReviewDeadline) expiredReviewResolution {
	request, ok := evidence["review_request"].(map[string]any)
	now := clock.observedAt
	if now.IsZero() {
		now = s.runtimeNow()
	}
	if !ok || !reviewRequestHasExpired(request, prNumber, headSHA, now) {
		return expiredReviewResolution{}
	}

	resolution := expiredReviewResolution{expired: true}
	daemonLive := s.deps.layout.SandmanDir != "" && reviewDaemonAccepting(s.deps.layout.ReviewSocketPath())
	if s.deps.eventLog != nil {
		triggerKey, triggerErr := s.expiredReviewTriggerKey(ctx, prNumber, request)
		eventsSeen, err := s.deps.eventLog.Read()
		switch {
		case err != nil || triggerErr != nil:
			// A live daemon may still be resolving the request. Failure to
			// read its evidence isn't proof that no matching review exists.
			resolution.reviewResolverLive = daemonLive
		case triggerKey != "":
			reviewBranch := fmt.Sprintf("review-%d-%s", prNumber, triggerKey)
			for _, run := range events.ProjectRunStates(eventsSeen) {
				if !matchingReviewRun(run, prNumber, reviewBranch) {
					continue
				}
				resolution.reviewRunObserved = true
				if !run.IsTerminal() {
					resolution.reviewResolverLive = true
				}
			}
		}
	}

	if !daemonLive {
		resolution.reviewResolverLive = false
		return resolution
	}
	if clock.daemonPaused {
		resolution.reviewResolverLive = true
	}
	return resolution
}

// A request can be confirmed before any response classification is recorded.
// In that case use the live trigger's revision, just as the daemon does.
func (s *runSession) expiredReviewTriggerKey(ctx context.Context, prNumber int, request map[string]any) (string, error) {
	classification, _ := request["classification"].(map[string]any)
	if key := strings.TrimSpace(stringEvidence(classification, "trigger_key")); key != "" {
		return key, nil
	}
	comments, err := s.deps.github.client.ListPRComments(ctx, prNumber)
	if err != nil {
		return "", err
	}
	key, _ := reviewRequestTriggerKey(comments, reviewRequestEnvelope{TriggerID: stringEvidence(request, "trigger_id")})
	return key, nil
}

func confirmedReviewExpiryEvidence(request map[string]any) bool {
	pr, validPR := lifecycleDeadlineSeconds(request["pull_request"])
	_, validDeadline := lifecycleDeadlineSeconds(request["deadline_unix_seconds"])
	return validPR && pr > 0 && validDeadline && stringEvidence(request, "protocol") == "review-wait/v1" &&
		strings.TrimSpace(stringEvidence(request, "repository")) != "" &&
		strings.TrimSpace(stringEvidence(request, "head_sha")) != "" &&
		strings.TrimSpace(stringEvidence(request, "trigger_id")) != "" &&
		strings.TrimSpace(stringEvidence(request, "confirmed_at")) != ""
}

func reviewRequestHasExpired(request map[string]any, prNumber int, headSHA string, now time.Time) bool {
	if !confirmedReviewExpiryEvidence(request) {
		return false
	}
	requestPR, ok := lifecycleDeadlineSeconds(request["pull_request"])
	if !ok || int(requestPR) != prNumber {
		return false
	}
	requestHead := strings.TrimSpace(stringEvidence(request, "head_sha"))
	if requestHead == "" || headSHA == "" || !strings.EqualFold(requestHead, strings.TrimSpace(headSHA)) {
		return false
	}
	deadline, ok := reviewRequestOperationDeadline(request)
	return ok && !now.Before(deadline)
}

func matchingReviewRun(run events.RunState, prNumber int, reviewBranch string) bool {
	if !run.HasStarted() || !run.IsReview() {
		return false
	}
	runPR, ok := lifecycleDeadlineSeconds(run.Started.Payload["pr_number"])
	if !ok || int(runPR) != prNumber {
		return false
	}
	branch, _ := run.Started.Payload["branch"].(string)
	return branch == reviewBranch
}

func reviewDaemonAccepting(socketPath string) bool {
	if strings.TrimSpace(socketPath) == "" {
		return false
	}
	connection, err := socketpath.Dial(context.Background(), socketPath, 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}
