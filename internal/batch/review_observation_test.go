package batch

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

func TestObserveCurrentReviewEvidence_IgnoresMismatchedDaemonPublication(t *testing.T) {
	triggeredAt := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "https://github.com/owner/repo/pull/17#issuecomment-1001",
		Body:      "/sandman review",
		CreatedAt: triggeredAt,
		UpdatedAt: triggeredAt,
	}
	triggerKey := reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt)
	stale := github.PRComment{
		ID:          "stale-report",
		AuthorLogin: "sandman-bot",
		Body:        reviewpub.Body("## Summary\nStale approval.\n\n## Decision\n**APPROVED**", triggerKey, "older-head"),
		CreatedAt:   triggeredAt.Add(time.Minute),
	}
	current := github.PRComment{
		ID:          "current-report",
		AuthorLogin: "sandman-bot",
		Body: reviewpub.Body("## Summary\nThe change needs a correction.\n\n## Findings\n- `worker.go:12`: fix the retry condition.\n\n## Decision\n**CHANGES_REQUESTED**",
			triggerKey, "head-1"),
		CreatedAt: triggeredAt.Add(2 * time.Minute),
	}
	client := &registrationGitHubClient{comments: []github.PRComment{trigger, stale, current}}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client)},
		opts: runSessionOptions{reviewRegistrationNow: func() time.Time { return triggeredAt.Add(3 * time.Minute) }},
	}
	request := reviewRequestEnvelope{
		Protocol:            "review-wait/v1",
		Repository:          "owner/repo",
		PullRequest:         17,
		HeadSHA:             "head-1",
		TriggerID:           trigger.ID,
		TriggerPrefix:       "/sandman review",
		TriggerCreatedAt:    triggeredAt.Format(time.RFC3339Nano),
		ConfirmedAt:         triggeredAt.Format(time.RFC3339Nano),
		StartedAt:           triggeredAt.Format(time.RFC3339Nano),
		DeadlineAt:          fmt.Sprintf("unix:%d", triggeredAt.Add(30*time.Minute).Unix()),
		StartedUnixSeconds:  int(triggeredAt.Unix()),
		DeadlineUnixSeconds: int(triggeredAt.Add(30 * time.Minute).Unix()),
		EffectiveTimeout:    1800,
		PollPlan:            []int{120, 60, 60, 30},
	}

	handoff, err := session.observeCurrentReviewEvidence(context.Background(), request, &github.PR{Number: 17, HeadRefOid: "head-1"}, attributedComments(client.comments))
	if err != nil {
		t.Fatalf("observe review evidence: %v", err)
	}
	if handoff == nil || handoff.Classification == nil {
		t.Fatal("review handoff = nil, want current-head report evidence")
	}
	evidence := handoff.Classification.informalFeedbackEvidenceFor(request, handoff.Classification.WindowEnd)
	if len(evidence) != 1 || evidence[0].ID != current.ID {
		t.Fatalf("informal feedback = %+v, want only the current-head report %q", evidence, current.ID)
	}
}

func TestObserveCurrentReviewEvidence_RetainsLateActionableFeedback(t *testing.T) {
	triggeredAt := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	deadline := triggeredAt.Add(time.Minute)
	trigger := github.PRComment{ID: "1001", Body: "/sandman review", CreatedAt: triggeredAt, UpdatedAt: triggeredAt}
	feedback := github.PRComment{
		ID: "1002", Body: "Please fix `worker.go:12` before merging.",
		CreatedAt: deadline.Add(time.Minute), UpdatedAt: deadline.Add(time.Minute),
	}
	acknowledgement := github.PRComment{ID: "1003", Body: "Thanks.", CreatedAt: feedback.CreatedAt}
	client := &registrationGitHubClient{comments: []github.PRComment{trigger, feedback, acknowledgement}}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(client)},
		opts: runSessionOptions{reviewRegistrationNow: func() time.Time { return deadline.Add(2 * time.Minute) }},
	}
	request := reviewRequestEnvelope{
		Protocol: "review-wait/v1", Repository: "owner/repo", PullRequest: 17, HeadSHA: "head-1",
		TriggerID: trigger.ID, TriggerPrefix: "/sandman review",
		TriggerCreatedAt:    triggeredAt.Format(time.RFC3339Nano),
		DeadlineUnixSeconds: int(deadline.Unix()),
	}

	handoff, err := session.observeCurrentReviewEvidence(context.Background(), request, &github.PR{Number: 17, HeadRefOid: "head-1"}, attributedComments(client.comments))
	if err != nil {
		t.Fatalf("observe late feedback: %v", err)
	}
	if handoff == nil || handoff.Classification == nil {
		t.Fatalf("late handoff = %+v, want retained feedback classification", handoff)
	}
	feedbackEvidence := handoff.Classification.informalFeedbackEvidenceFor(request, handoff.Classification.WindowEnd)
	if len(feedbackEvidence) != 1 || feedbackEvidence[0].ID != feedback.ID {
		t.Fatalf("late informal feedback = %+v, want current response %q", feedbackEvidence, feedback.ID)
	}
}

func TestReviewRequestTriggerKeyMatchesRetainedCommentURL(t *testing.T) {
	triggeredAt := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	trigger := github.PRComment{
		ID:        "1001",
		Body:      "/sandman review",
		CreatedAt: triggeredAt,
		UpdatedAt: triggeredAt.Add(time.Second),
	}
	request := reviewRequestEnvelope{
		TriggerID:           "https://github.com/owner/repo/pull/17#issuecomment-1001",
		TriggerPrefix:       "/sandman review",
		HeadSHA:             "head-1",
		DeadlineUnixSeconds: int(triggeredAt.Add(30 * time.Minute).Unix()),
	}

	triggerKey, ok := reviewRequestTriggerKey([]github.PRComment{trigger}, request)
	if !ok {
		t.Fatal("review request trigger key was not resolved from URL-identified trigger")
	}
	if !reviewTriggerKeyMatchesRequest(triggerKey, request) {
		t.Fatalf("trigger key %q does not match retained URL identity %q", triggerKey, request.TriggerID)
	}
	body := reviewpub.Body("## Summary\nReviewed the current diff.\n\n## Decision\n**APPROVED**", triggerKey, request.HeadSHA)
	evidence := map[string]any{
		"body":                  body,
		"head_status":           "current",
		"response_timestamp":    triggeredAt.Add(31 * time.Minute).Format(time.RFC3339Nano),
		"late_request_evidence": true,
	}
	if !validateLateRequestEvidence(evidence, "top_level", request, "", triggerKey) {
		t.Fatalf("valid late publication for URL-identified trigger was rejected: key=%q published=%t answers=%t approved=%t evidence=%v", triggerKey, reviewpub.Published(body), reviewpub.Answers(body, triggerKey, request.HeadSHA), reviewDecisionApprovedBody(body), evidence)
	}
}
