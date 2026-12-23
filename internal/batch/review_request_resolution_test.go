package batch

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/socketpath"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestExpiredReviewRequestResolutionUsesConfirmedTriggerWithoutClassification(t *testing.T) {
	layout := paths.NewLayout(nil, t.TempDir())
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := socketpath.Listen(layout.ReviewSocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	trigger := github.PRComment{ID: "trigger-1001", UpdatedAt: time.Unix(1000, 0)}
	log := &spyEventLog{}
	if err := log.Log(events.Event{
		Type: "run.started", RunID: "review-run", Timestamp: time.Unix(1200, 0),
		Payload: map[string]any{
			"review": true, "pr_number": 17, "branch": "review-17-" + reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt),
		},
	}); err != nil {
		t.Fatal(err)
	}
	session := &runSession{
		deps: runDeps{
			eventLog: log, layout: layout,
			github: resolveGitHubRoles(&registrationGitHubClient{comments: []github.PRComment{trigger}}),
		},
		opts: runSessionOptions{now: func() time.Time { return time.Unix(3000, 0) }},
	}
	evidence := map[string]any{"review_request": confirmedExpiryProbeRequest()}
	active := session.expiredReviewRequestResolution(t.Context(), 17, "current-sha", evidence, managedReviewDeadline{})
	if !active.expired || !active.reviewRunObserved || !active.reviewResolverLive {
		t.Fatalf("active review resolution = %+v, want matching live review without a response classification", active)
	}

	session.deps.eventLog = unreadableEventLog{}
	uncertain := session.expiredReviewRequestResolution(t.Context(), 17, "current-sha", evidence, managedReviewDeadline{})
	if !uncertain.expired || uncertain.reviewRunObserved || !uncertain.reviewResolverLive {
		t.Fatalf("unreadable review resolution = %+v, want to preserve the wait without claiming to have seen a review Run", uncertain)
	}
}

func TestExpiredReviewRequestResolutionIgnoresAnotherTriggersReview(t *testing.T) {
	layout := paths.NewLayout(nil, testenv.MkdirShort(t, "sm-review-"))
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := socketpath.Listen(layout.ReviewSocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	trigger := github.PRComment{ID: "trigger-1001", UpdatedAt: time.Unix(1000, 0)}
	otherTrigger := github.PRComment{ID: "trigger-2002", UpdatedAt: time.Unix(1000, 0)}
	log := &spyEventLog{}
	if err := log.Log(events.Event{
		Type: "run.started", RunID: "review-run", Timestamp: time.Unix(1200, 0),
		Payload: map[string]any{
			"review": true, "pr_number": 17, "branch": "review-17-" + reviewpub.TriggerKey(otherTrigger.ID, otherTrigger.UpdatedAt),
		},
	}); err != nil {
		t.Fatal(err)
	}
	session := &runSession{
		deps: runDeps{
			eventLog: log, layout: layout,
			github: resolveGitHubRoles(&registrationGitHubClient{comments: []github.PRComment{trigger}}),
		},
		opts: runSessionOptions{now: func() time.Time { return time.Unix(3000, 0) }},
	}
	evidence := map[string]any{"review_request": confirmedExpiryProbeRequest()}
	resolution := session.expiredReviewRequestResolution(t.Context(), 17, "current-sha", evidence, managedReviewDeadline{})
	if !resolution.expired || resolution.reviewRunObserved || resolution.reviewResolverLive {
		t.Fatalf("another trigger's review kept the expired request resolving: %+v", resolution)
	}
}

// The resolver is scoped to the request's own PR, head and trigger revision.
// The control row proves the fixture resolves; every other row changes exactly
// one dimension, so a live daemon and a running review Run elsewhere never keep
// this request waiting.
func TestExpiredReviewRequestResolutionScopesResolverToRequest(t *testing.T) {
	trigger := github.PRComment{ID: "trigger-1001", UpdatedAt: time.Unix(1000, 0)}
	triggerKey := reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt)
	cases := []struct {
		name         string
		runPR        int
		currentHead  string
		wantExpired  bool
		wantObserved bool
		wantLive     bool
	}{
		{name: "matching PR, head and trigger", runPR: 17, currentHead: "current-sha", wantExpired: true, wantObserved: true, wantLive: true},
		{name: "review Run for another PR", runPR: 18, currentHead: "current-sha", wantExpired: true},
		// A request bound to an older head is not expired for this head; head
		// movement is handled by the request's own scope, not by this resolver.
		{name: "request for a stale head", runPR: 17, currentHead: "newer-sha"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layout := paths.NewLayout(nil, testenv.MkdirShort(t, "sm-review-"))
			if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			listener, err := socketpath.Listen(layout.ReviewSocketPath())
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			log := &spyEventLog{}
			if err := log.Log(events.Event{
				Type: "run.started", RunID: "review-run", Timestamp: time.Unix(1200, 0),
				Payload: map[string]any{
					"review": true, "pr_number": tc.runPR, "branch": fmt.Sprintf("review-%d-%s", tc.runPR, triggerKey),
				},
			}); err != nil {
				t.Fatal(err)
			}
			session := &runSession{
				deps: runDeps{
					eventLog: log, layout: layout,
					github: resolveGitHubRoles(&registrationGitHubClient{comments: []github.PRComment{trigger}}),
				},
				opts: runSessionOptions{now: func() time.Time { return time.Unix(3000, 0) }},
			}
			evidence := map[string]any{"review_request": confirmedExpiryProbeRequest()}

			got := session.expiredReviewRequestResolution(t.Context(), 17, tc.currentHead, evidence, managedReviewDeadline{})

			if got.expired != tc.wantExpired || got.reviewRunObserved != tc.wantObserved || got.reviewResolverLive != tc.wantLive {
				t.Fatalf("resolution = %+v, want expired=%t observed=%t live=%t",
					got, tc.wantExpired, tc.wantObserved, tc.wantLive)
			}
		})
	}
}

func TestReviewDaemonAccepting_RefusesSocketOfAnotherUser(t *testing.T) {
	if reviewDaemonAccepting(testenv.ForeignSocket(t, "review.sock", "")) {
		t.Fatal("reviewDaemonAccepting() = true for a daemon of another user")
	}
}
