package batch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// Every response surface follows the same rule: from an author with write
// access a response counts as it always did; from any other author it is
// listed as ignored and changes nothing. It is not counted, does not approve,
// request changes or relay feedback, and its text never reaches the evidence
// handed to the implementor.
func TestObserveCurrentReviewEvidence_CountsEachSurfaceOnlyFromWriters(t *testing.T) {
	triggeredAt := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	respondedAt := triggeredAt.Add(time.Minute)
	trigger := github.PRComment{
		ID: "https://github.com/owner/repo/pull/17#issuecomment-1001", Body: "/sandman review",
		AuthorLogin: "maintainer", CreatedAt: triggeredAt, UpdatedAt: triggeredAt,
	}
	triggerKey := reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt)
	const secret = "UNIQUE-REVIEW-TEXT"
	type effect int
	const (
		feedback effect = iota
		approval
		changesRequested
		inlineResponse
	)
	for _, tc := range []struct {
		name     string
		effect   effect
		comment  *github.PRComment
		review   *github.PRReview
		inline   *github.PRReviewComment
		counted  func(reviewResponseCounts) int
		ignoreAs string
		// text is the response text that must not reach the evidence when
		// it is ignored; empty means secret.
		text string
	}{
		{
			name: "conversation feedback", effect: feedback, ignoreAs: "top_level",
			comment: &github.PRComment{ID: "https://github.com/owner/repo/pull/17#issuecomment-1002", Body: "Please fix `worker.go:12` before merging. " + secret, CreatedAt: respondedAt},
			counted: func(c reviewResponseCounts) int { return c.TopLevel },
		},
		{
			name: "conversation approval", effect: approval, ignoreAs: "top_level",
			comment: &github.PRComment{ID: "https://github.com/owner/repo/pull/17#issuecomment-1002", Body: "LGTM, approved.", CreatedAt: respondedAt},
			text:    "LGTM, approved.",
			counted: func(c reviewResponseCounts) int { return c.TopLevel },
		},
		{
			name: "review daemon requested changes", effect: feedback, ignoreAs: "top_level",
			comment: &github.PRComment{ID: "https://github.com/owner/repo/pull/17#issuecomment-1002", CreatedAt: respondedAt,
				Body: reviewpub.Body("## Summary\n"+secret+"\n\n## Findings\n- `worker.go:12`: fix the retry condition.\n\n## Decision\n**CHANGES_REQUESTED**", triggerKey, "head-1")},
			counted: func(c reviewResponseCounts) int { return c.TopLevel },
		},
		{
			name: "review daemon approval", effect: approval, ignoreAs: "top_level",
			comment: &github.PRComment{ID: "https://github.com/owner/repo/pull/17#issuecomment-1002", CreatedAt: respondedAt,
				Body: reviewpub.Body("## Summary\n"+secret+"\n\n## Findings\nNone.\n\n## Suggested next steps\nNo changes required.\n\n## Decision\n**APPROVED**", triggerKey, "head-1")},
			counted: func(c reviewResponseCounts) int { return c.TopLevel },
		},
		{
			name: "formal requested changes", effect: changesRequested, ignoreAs: "formal_review",
			review:  &github.PRReview{ID: "2001", State: "CHANGES_REQUESTED", CommitID: "head-1", Body: "Rewrite the retry loop. " + secret, CreatedAt: respondedAt},
			counted: func(c reviewResponseCounts) int { return c.FormalReviews },
		},
		{
			name: "formal approval", effect: approval, ignoreAs: "formal_review",
			review:  &github.PRReview{ID: "2001", State: "APPROVED", CommitID: "head-1", Body: secret, CreatedAt: respondedAt},
			counted: func(c reviewResponseCounts) int { return c.FormalReviews },
		},
		{
			name: "inline comment", effect: inlineResponse, ignoreAs: "inline_comment",
			inline:  &github.PRReviewComment{ID: "3001", Path: "worker.go", Line: 12, CommitID: "head-1", Body: "This drops the error. " + secret, CreatedAt: respondedAt},
			counted: func(c reviewResponseCounts) int { return c.Inline },
		},
	} {
		for _, permission := range []string{"read", "write"} {
			t.Run(tc.name+"/"+permission, func(t *testing.T) {
				client := &registrationGitHubClient{fakeGitHubClient: fakeGitHubClient{Permissions: map[string]string{"author": permission}}}
				comments := []github.PRComment{trigger}
				if tc.comment != nil {
					comment := *tc.comment
					comment.AuthorLogin = "author"
					comments = append(comments, comment)
				}
				if tc.review != nil {
					review := *tc.review
					review.AuthorLogin = "author"
					client.reviews = []github.PRReview{review}
				}
				if tc.inline != nil {
					inline := *tc.inline
					inline.AuthorLogin = "author"
					client.inline = []github.PRReviewComment{inline}
				}
				session := &runSession{
					deps: runDeps{github: resolveGitHubRoles(client)},
					opts: runSessionOptions{reviewRegistrationNow: func() time.Time { return respondedAt.Add(time.Minute) }},
				}
				request := reviewRequestEnvelope{
					Protocol: "review-wait/v1", Repository: "owner/repo", PullRequest: 17, HeadSHA: "head-1",
					TriggerID: trigger.ID, TriggerPrefix: "/sandman review",
					TriggerCreatedAt:    triggeredAt.Format(time.RFC3339Nano),
					DeadlineAt:          fmt.Sprintf("unix:%d", triggeredAt.Add(30*time.Minute).Unix()),
					DeadlineUnixSeconds: int(triggeredAt.Add(30 * time.Minute).Unix()),
				}
				handoff, err := session.observeCurrentReviewEvidence(context.Background(), request, &github.PR{Number: 17, HeadRefOid: "head-1"}, comments)
				if err != nil || handoff == nil || handoff.Classification == nil {
					t.Fatalf("observe = %+v, %v", handoff, err)
				}
				classification := handoff.Classification
				approved := retainedReviewClassificationOutcome(classification, request) == retainedReviewApproval
				relayed := len(classification.informalFeedbackEvidenceFor(request, classification.WindowEnd)) > 0
				blocking := handoff.hasActionableFeedback()
				ignored, _ := mapArray(classification.Raw["ignored_responses"])

				if permission == "read" {
					if counted := tc.counted(handoff.ResponseCounts); counted != 0 || approved || relayed || blocking {
						t.Fatalf("reader's response counted=%d approved=%t relayed=%t blocking=%t, want it ignored", counted, approved, relayed, blocking)
					}
					if len(ignored) != 1 || ignored[0]["source"] != tc.ignoreAs || ignored[0]["author"] != "author" || ignored[0]["permission"] != "read" {
						t.Fatalf("ignored responses = %v, want the reader's %s", ignored, tc.ignoreAs)
					}
					data, err := json.Marshal(handoff.payload())
					if err != nil {
						t.Fatal(err)
					}
					text := tc.text
					if text == "" {
						text = secret
					}
					if strings.Contains(string(data), text) {
						t.Fatalf("the reader's text reached the review evidence: %s", data)
					}
					return
				}
				if counted := tc.counted(handoff.ResponseCounts); counted != 1 || len(ignored) != 0 {
					t.Fatalf("writer's response counted=%d ignored=%v, want it counted", counted, ignored)
				}
				switch tc.effect {
				case feedback:
					if !relayed || approved {
						t.Fatalf("writer's feedback relayed=%t approved=%t, want relayed", relayed, approved)
					}
				case approval:
					if !approved {
						t.Fatal("writer's approval did not approve")
					}
				case changesRequested:
					if !blocking || approved {
						t.Fatalf("writer's requested changes blocking=%t approved=%t, want blocking", blocking, approved)
					}
				}
			})
		}
	}
}

// reviewClientWithoutPermissions lists responses but cannot report
// repository permissions.
type reviewClientWithoutPermissions struct {
	github.Client
	responses *registrationGitHubClient
}

func (c reviewClientWithoutPermissions) ListPRReviews(ctx context.Context, number int) ([]github.PRReview, error) {
	return c.responses.ListPRReviews(ctx, number)
}

func (c reviewClientWithoutPermissions) ListPRReviewComments(ctx context.Context, number int) ([]github.PRReviewComment, error) {
	return c.responses.ListPRReviewComments(ctx, number)
}

// A client that cannot report repository permissions grants none: every
// response is ignored rather than trusted.
func TestObserveCurrentReviewEvidence_ClientWithoutPermissionsTrustsNoAuthor(t *testing.T) {
	triggeredAt := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	trigger := github.PRComment{ID: "1001", Body: "/sandman review", AuthorLogin: "maintainer", CreatedAt: triggeredAt, UpdatedAt: triggeredAt}
	approval := github.PRComment{ID: "1002", Body: "LGTM, approved.", AuthorLogin: "maintainer", CreatedAt: triggeredAt.Add(time.Minute)}
	session := &runSession{
		deps: runDeps{github: resolveGitHubRoles(reviewClientWithoutPermissions{Client: &fakeGitHubClient{}, responses: &registrationGitHubClient{}})},
		opts: runSessionOptions{reviewRegistrationNow: func() time.Time { return triggeredAt.Add(2 * time.Minute) }},
	}
	request := reviewRequestEnvelope{
		Protocol: "review-wait/v1", Repository: "owner/repo", PullRequest: 17, HeadSHA: "head-1",
		TriggerID: trigger.ID, TriggerPrefix: "/sandman review",
		TriggerCreatedAt:    triggeredAt.Format(time.RFC3339Nano),
		DeadlineUnixSeconds: int(triggeredAt.Add(30 * time.Minute).Unix()),
	}
	handoff, err := session.observeCurrentReviewEvidence(context.Background(), request, &github.PR{Number: 17, HeadRefOid: "head-1"}, []github.PRComment{trigger, approval})
	if err != nil || handoff == nil || handoff.Classification == nil {
		t.Fatalf("observe = %+v, %v", handoff, err)
	}
	ignored, _ := mapArray(handoff.Classification.Raw["ignored_responses"])
	if handoff.ResponseCounts.TopLevel != 0 || len(ignored) != 1 || ignored[0]["permission"] != "unsupported" ||
		retainedReviewClassificationOutcome(handoff.Classification, request) == retainedReviewApproval {
		t.Fatalf("counts=%+v ignored=%v, want the approval ignored as unsupported", handoff.ResponseCounts, ignored)
	}
}
