package batch

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// delayedReviewRunLog exposes a matching review Run only once injectWhen
// reports true, so a test can make the resolver appear during the terminal
// refresh rather than at a brittle read count. The Run is appended once.
type delayedReviewRunLog struct {
	*spyEventLog
	injectWhen func() bool
	inject     events.Event
	injected   bool
}

func (l *delayedReviewRunLog) Read() ([]events.Event, error) {
	out, err := l.spyEventLog.Read()
	if err != nil || l.injected || !l.injectWhen() {
		return out, err
	}
	l.injected = true
	if logErr := l.spyEventLog.Log(l.inject); logErr != nil {
		return out, err
	}
	return append(out, l.inject), nil
}

// sequencedReviewCommentsClient scripts the review response surfaces per
// ListPRComments call so a test can expose a response only on a later
// observation of the same request.
type sequencedReviewCommentsClient struct {
	fakeGitHubClient
	commentsFor func(call int) []github.PRComment
	calls       int
}

func (c *sequencedReviewCommentsClient) ListPRComments(context.Context, int) ([]github.PRComment, error) {
	c.calls++
	if c.commentsFor == nil {
		return nil, nil
	}
	return c.commentsFor(c.calls), nil
}

func (c *sequencedReviewCommentsClient) ListPRReviews(context.Context, int) ([]github.PRReview, error) {
	return nil, nil
}

func (c *sequencedReviewCommentsClient) ListPRReviewComments(context.Context, int) ([]github.PRReviewComment, error) {
	return nil, nil
}

// The reads before the final refresh are the fixture's timeout observation,
// registration's trigger lookup, registration's evidence import and the main
// lifecycle evidence load.
const lateHandoffInitialReads = 4

type lateReviewHandoffFixture struct {
	session          *runSession
	workDir          string
	registrationPath string
	client           *sequencedReviewCommentsClient
}

// newLateReviewHandoffFixture builds an expired confirmed request whose earlier
// observation saw no response. The matching publication becomes visible on the
// final refresh (read lateHandoffInitialReads+1).
func newLateReviewHandoffFixture(t *testing.T, publication *github.PRComment) *lateReviewHandoffFixture {
	t.Helper()
	return newLateReviewHandoffFixtureForPR(t, publication, nil)
}

func newLateReviewHandoffFixtureForPR(t *testing.T, publication *github.PRComment, mutatePR func(*github.PR)) *lateReviewHandoffFixture {
	t.Helper()
	now := time.Date(2026, time.November, 25, 12, 50, 0, 0, time.UTC)
	triggeredAt := now.Add(-30 * time.Minute)
	registeredAt := triggeredAt.Add(time.Minute)
	pr := continuityProbePR()
	if mutatePR != nil {
		mutatePR(pr)
	}
	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review", CreatedAt: triggeredAt}

	workDir := t.TempDir()
	client := &sequencedReviewCommentsClient{
		fakeGitHubClient: fakeGitHubClient{prs: map[string]*github.PR{continuityBranch: pr}},
		commentsFor: func(call int) []github.PRComment {
			// Initial decision reads only see the delivered trigger. The
			// matching response becomes visible on the final diagnostics
			// refresh of the same decision.
			if publication == nil || call <= lateHandoffInitialReads {
				return []github.PRComment{trigger}
			}
			return []github.PRComment{trigger, *publication}
		},
	}
	session := &runSession{
		issueNumber: 42,
		deps: runDeps{
			githubClient: client,
			layout:       paths.NewLayout(nil, workDir),
		},
		renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 600},
		opts: runSessionOptions{
			now:         func() time.Time { return now },
			currentHead: func(string) (string, error) { return pr.HeadRefOid, nil },
		},
		reviewRegistrationNow:  func() time.Time { return registeredAt },
		reviewAttemptStartedAt: triggeredAt.Add(-time.Minute),
	}
	if err := session.registerReviewRequest(t.Context(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatalf("register canonical request: %v", err)
	}
	// Each observation after registration is newer so the canonical store
	// accepts the advanced response evidence instead of preserving the earlier
	// unanswered snapshot.
	reviewClock := now
	session.reviewRegistrationNow = func() time.Time {
		reviewClock = reviewClock.Add(time.Second)
		return reviewClock
	}
	registrationPath := session.deps.layout.PRReviewRegistrationPath(pr.Number)
	registration, err := readFileReviewRegistration(registrationPath)
	if err != nil {
		t.Fatalf("read canonical request: %v", err)
	}
	handoff, err := session.observeCurrentReviewEvidence(t.Context(), registration.Request, pr, []github.PRComment{trigger})
	if err != nil || handoff == nil || handoff.Outcome != retainedReviewTimeout {
		t.Fatalf("observe expired canonical request = (%+v, %v), want retained timeout", handoff, err)
	}
	canonical, err := canonicalReviewRegistration(registration, handoff, pr.HeadRefOid)
	if err != nil {
		t.Fatalf("build canonical timeout evidence: %v", err)
	}
	canonical.LegacyImported = false
	if err := (fileReviewRegistrationStore{}).Write(registrationPath, *canonical); err != nil {
		t.Fatalf("persist canonical timeout evidence: %v", err)
	}
	return &lateReviewHandoffFixture{
		session: session, workDir: workDir, registrationPath: registrationPath, client: client,
	}
}

func (f *lateReviewHandoffFixture) decide(t *testing.T) lifecycleVerdict {
	t.Helper()
	observer := &lifecycleObserver{runSession: f.session, outcomes: continuityOutcomes}
	return observer.decideLifecycleForAttempt(
		t.Context(), f.workDir, continuityBranch, "run-late-handoff",
		true, "success", false, true, nil,
	)
}

func (f *lateReviewHandoffFixture) persistedClassification(t *testing.T) string {
	t.Helper()
	registration, err := readFileReviewRegistration(f.registrationPath)
	if err != nil {
		t.Fatalf("read persisted registration: %v", err)
	}
	if registration.State.Evidence == nil {
		return ""
	}
	return string(registration.State.Evidence.Classification)
}

func lateTopLevelPublication(trigger github.PRComment, body, head string) *github.PRComment {
	return &github.PRComment{
		ID:        "publication-1",
		Body:      reviewpub.Body(body, reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt), head),
		CreatedAt: time.Date(2026, time.November, 25, 12, 32, 0, 0, time.UTC),
	}
}

const (
	lateChangesRequestedBody = "## Decision\nCHANGES_REQUESTED\n\n### Blocking\n- `internal/batch/handoff.go:42` expires before the daemon retry starts"
	lateApprovedBody         = "## Decision\nAPPROVED\n\n## Summary\n- the handoff retains the request until the retry starts"
)

func TestDecideLifecycleForAttempt_UsesEligibleResponseOnFinalRefresh(t *testing.T) {
	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review"}
	head := continuityProbeHead
	cases := []struct {
		name        string
		publication *github.PRComment
		mutatePR    func(*github.PR)
		wantAction  lifecycleAction
		wantReason  string
		wantSavedID string
	}{
		{
			name:        "late changes requested resumes implementation",
			publication: lateTopLevelPublication(trigger, lateChangesRequestedBody, head),
			wantAction:  lifecycleResume,
			wantReason:  informalFeedbackReason,
			wantSavedID: "publication-1",
		},
		{
			name:        "late approval follows the merge gate",
			publication: lateTopLevelPublication(trigger, lateApprovedBody, head),
			wantAction:  lifecycleResume,
			wantReason:  "REVIEW_APPROVED",
			wantSavedID: "publication-1",
		},
		{
			name:        "late approval still waits on active CI",
			publication: lateTopLevelPublication(trigger, lateApprovedBody, head),
			mutatePR: func(pr *github.PR) {
				pr.StatusCheckRollup, pr.CIHasActiveChecks = "PENDING", true
			},
			wantAction: lifecycleAwait,
			wantReason: "REVIEW_TIMEOUT",
		},
		{
			name:        "non-actionable acknowledgement still expires",
			publication: lateTopLevelPublication(trigger, "Thanks for the update, I will take a look shortly.", head),
			wantAction:  lifecycleFailure,
			wantReason:  reviewRequestExpiredReason,
		},
		{
			name:       "no response still expires",
			wantAction: lifecycleFailure,
			wantReason: reviewRequestExpiredReason,
		},
		{
			name:        "stale-head response does not resolve",
			publication: lateTopLevelPublication(trigger, lateChangesRequestedBody, "stale-head"),
			wantAction:  lifecycleFailure,
			wantReason:  reviewRequestExpiredReason,
		},
		{
			name: "different-trigger response does not resolve",
			publication: func() *github.PRComment {
				comment := lateTopLevelPublication(trigger, lateChangesRequestedBody, head)
				comment.Body = reviewpub.Body(lateChangesRequestedBody,
					reviewpub.TriggerKey("trigger-9999", trigger.UpdatedAt), head)
				return comment
			}(),
			wantAction: lifecycleFailure,
			wantReason: reviewRequestExpiredReason,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newLateReviewHandoffFixtureForPR(t, tc.publication, tc.mutatePR)

			verdict := fixture.decide(t)

			if verdict.Action != tc.wantAction || (tc.wantReason != "" && verdict.Evidence["reason"] != tc.wantReason) {
				t.Fatalf("verdict = %s (%v), want %v/%s (calls=%d)",
					verdict.status(), verdict.Evidence["reason"], tc.wantAction, tc.wantReason, fixture.client.calls)
			}
			if tc.wantSavedID != "" {
				if fixture.client.calls <= lateHandoffInitialReads {
					t.Fatalf("final refresh did not run (calls=%d), so the late response was never observed", fixture.client.calls)
				}
				if !strings.Contains(fixture.persistedClassification(t), tc.wantSavedID) {
					t.Fatalf("eligible response was not saved before the terminal decision: %s", fixture.persistedClassification(t))
				}
			}
		})
	}
}

// A matching review Run can start while the terminal decision is refreshing
// its retained evidence. The refreshed observation must revalidate the
// resolver instead of expiring against the pre-refresh snapshot.
func TestDecideLifecycleForAttempt_RevalidatesResolverDuringFinalRefresh(t *testing.T) {
	fixture := newLateReviewHandoffFixture(t, nil)
	layout := fixture.session.deps.layout
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", layout.ReviewSocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review"}
	pr := fixture.client.prs[continuityBranch]
	reviewBranch := fmt.Sprintf("review-%d-%s", pr.Number, reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt))
	fixture.session.deps.eventLog = &delayedReviewRunLog{
		spyEventLog: &spyEventLog{},
		// The final refresh is the first observation after the initial reads.
		injectWhen: func() bool { return fixture.client.calls > lateHandoffInitialReads },
		inject: events.Event{
			Type: "run.started", RunID: "review-run", Timestamp: time.Date(2026, time.November, 25, 12, 50, 5, 0, time.UTC),
			Payload: map[string]any{"review": true, "pr_number": pr.Number, "branch": reviewBranch},
		},
	}

	verdict := fixture.decide(t)
	if verdict.Action != lifecycleAwait {
		t.Fatalf("resolver that appeared during the final refresh expired the request: %s (%s)",
			verdict.status(), verdict.Evidence["reason"])
	}
	diagnostic, _ := verdict.Evidence[expiredOperationKey].(map[string]any)
	if !payloadBoolValue(diagnostic, liveReviewResolverKey) {
		t.Fatalf("refreshed resolver was not revalidated: %v", diagnostic)
	}
}
