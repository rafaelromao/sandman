package batch

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/reviewquota"
	"github.com/rafaelromao/sandman/internal/socketpath"
	"github.com/rafaelromao/sandman/internal/testenv"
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
		return out, logErr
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
	return attributedComments(c.commentsFor(c.calls)), nil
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

	// Some cases bind the review daemon socket under this layout.
	workDir := testenv.MkdirShort(t, "sm-review-")
	client := &sequencedReviewCommentsClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{continuityBranch: pr}},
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
			github: resolveGitHubRoles(client),
			layout: paths.NewLayout(nil, workDir),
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
	handoff, err := session.observeCurrentReviewEvidence(t.Context(), registration.Request, pr, attributedComments([]github.PRComment{trigger}))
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
	return observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: f.workDir, Branch: continuityBranch, RunID: "run-late-handoff", HostPathsReady: true, AttemptStatus: "success", AfterAgentAttempt: true})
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
		// wantRefresh is whether the terminal decision observes the request
		// once more. Expiry cases must run it so their rejection of an ineligible
		// response is not a vacuous pass.
		wantRefresh bool
	}{
		{
			name:        "late changes requested resumes implementation",
			publication: lateTopLevelPublication(trigger, lateChangesRequestedBody, head),
			wantAction:  lifecycleResume,
			wantReason:  string(informalFeedbackReason),
			wantSavedID: "publication-1",
			wantRefresh: true,
		},
		{
			name:        "late approval follows the merge gate",
			publication: lateTopLevelPublication(trigger, lateApprovedBody, head),
			wantAction:  lifecycleResume,
			wantReason:  "REVIEW_APPROVED",
			wantSavedID: "publication-1",
			wantRefresh: true,
		},
		{
			// Active CI already authorizes waiting, so the terminal expiry is
			// unreachable and the refresh is skipped on purpose.
			name:        "active CI keeps waiting without a final refresh",
			publication: lateTopLevelPublication(trigger, lateApprovedBody, head),
			mutatePR: func(pr *github.PR) {
				pr.StatusCheckRollup, pr.CIHasActiveChecks = "PENDING", true
			},
			wantAction: lifecycleAwait,
			wantReason: "REVIEW_TIMEOUT",
		},
		{
			// The refresh runs and saves the approval, but a failed current-head
			// check stays implementor-owned CI repair: approval does not bypass
			// the CI gate, and the request does not expire under it.
			name:        "late approval on failed CI does not bypass the CI gate",
			publication: lateTopLevelPublication(trigger, lateApprovedBody, head),
			mutatePR: func(pr *github.PR) {
				pr.StatusCheckRollup, pr.CIHasActiveChecks = "FAILURE", false
			},
			wantAction:  lifecycleResume,
			wantReason:  "CI_FAILURE",
			wantSavedID: "publication-1",
			wantRefresh: true,
		},
		{
			name:        "non-actionable acknowledgement still expires",
			publication: lateTopLevelPublication(trigger, "Thanks for the update, I will take a look shortly.", head),
			wantAction:  lifecycleFailure,
			wantReason:  string(reviewRequestExpiredReason),
			wantRefresh: true,
		},
		{
			name:        "no response still expires",
			wantAction:  lifecycleFailure,
			wantReason:  string(reviewRequestExpiredReason),
			wantRefresh: true,
		},
		{
			name:        "stale-head response does not resolve",
			publication: lateTopLevelPublication(trigger, lateChangesRequestedBody, "stale-head"),
			wantAction:  lifecycleFailure,
			wantReason:  string(reviewRequestExpiredReason),
			wantRefresh: true,
		},
		{
			name: "different-trigger response does not resolve",
			publication: func() *github.PRComment {
				comment := lateTopLevelPublication(trigger, lateChangesRequestedBody, head)
				comment.Body = reviewpub.Body(lateChangesRequestedBody,
					reviewpub.TriggerKey("trigger-9999", trigger.UpdatedAt), head)
				return comment
			}(),
			wantAction:  lifecycleFailure,
			wantReason:  string(reviewRequestExpiredReason),
			wantRefresh: true,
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
			if refreshed := fixture.client.calls > lateHandoffInitialReads; refreshed != tc.wantRefresh {
				t.Fatalf("final refresh ran = %t, want %t (calls=%d, initial reads=%d)",
					refreshed, tc.wantRefresh, fixture.client.calls, lateHandoffInitialReads)
			}
			if tc.wantSavedID != "" && !strings.Contains(fixture.persistedClassification(t), tc.wantSavedID) {
				t.Fatalf("eligible response was not saved before the terminal decision: %s", fixture.persistedClassification(t))
			}
		})
	}
}

// A response first visible on the final refresh must drive the decision exactly
// as the same response does when it is visible from the first read. The refresh
// may neither drop review-owned evidence nor leave the earlier unanswered
// snapshot's fields beside the resolved verdict.
func TestDecideLifecycleForAttempt_FinalRefreshMatchesEarlyObservation(t *testing.T) {
	// The fixture's delivered trigger, timestamp included, so registration
	// observes the request the same way in both scenarios.
	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review", CreatedAt: time.Date(2026, time.November, 25, 12, 20, 0, 0, time.UTC)}
	cases := []struct {
		name     string
		body     string
		mutatePR func(*github.PR)
	}{
		{name: "changes requested", body: lateChangesRequestedBody},
		{name: "approved on a ready head", body: lateApprovedBody},
		{name: "approved on failed CI", body: lateApprovedBody, mutatePR: func(pr *github.PR) {
			pr.StatusCheckRollup, pr.CIHasActiveChecks = "FAILURE", false
		}},
		// A refreshed non-resolving observation must not leave the earlier
		// unanswered snapshot's review-owned payload beside the verdict.
		{name: "non-actionable acknowledgement", body: "Thanks for the update, I will take a look shortly."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			publication := lateTopLevelPublication(trigger, tc.body, continuityProbeHead)

			early := newLateReviewHandoffFixtureForPR(t, publication, tc.mutatePR)
			early.client.commentsFor = func(int) []github.PRComment {
				return []github.PRComment{trigger, *publication}
			}
			want := early.decide(t)

			late := newLateReviewHandoffFixtureForPR(t, publication, tc.mutatePR)
			got := late.decide(t)

			// The early client returns the response on every read; the late
			// one only from the final refresh, which this decision must reach.
			// A non-resolving response takes the final refresh in both.
			if late.client.calls <= lateHandoffInitialReads {
				t.Fatalf("the late response was never visible: late calls=%d, initial reads=%d",
					late.client.calls, lateHandoffInitialReads)
			}
			if got.Action != want.Action {
				t.Fatalf("final-refresh verdict = %s (%v), want the early-observation verdict %s (%v)",
					got.status(), got.Evidence["reason"], want.status(), want.Evidence["reason"])
			}
			if !reflect.DeepEqual(got.Evidence, want.Evidence) {
				t.Fatalf("final-refresh evidence differs from early observation in: %s", differingEvidenceKeys(got.Evidence, want.Evidence))
			}
		})
	}
}

func differingEvidenceKeys(got, want map[string]any) string {
	keys := map[string]bool{}
	for key := range got {
		keys[key] = true
	}
	for key := range want {
		keys[key] = true
	}
	var differing []string
	for key := range keys {
		g, gotOK := got[key]
		w, wantOK := want[key]
		if gotOK != wantOK || !reflect.DeepEqual(g, w) {
			differing = append(differing, fmt.Sprintf("%s (got %v, want %v)", key, g, w))
		}
	}
	sort.Strings(differing)
	return strings.Join(differing, "; ")
}

// A resolver can appear while the terminal decision is refreshing its
// retained evidence: a matching review Run starts, or the daemon's quota pause
// completes and extends the request's budget. The refreshed observation must
// revalidate the resolver instead of expiring against the pre-refresh snapshot.
func TestDecideLifecycleForAttempt_RevalidatesResolverDuringFinalRefresh(t *testing.T) {
	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review"}

	// serveSocket makes the review daemon look live, as the real daemon does.
	serveSocket := func(t *testing.T, fixture *lateReviewHandoffFixture) {
		t.Helper()
		layout := fixture.session.deps.layout
		if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		listener, err := socketpath.Listen(layout.ReviewSocketPath())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
	}

	t.Run("matching review run starts", func(t *testing.T) {
		fixture := newLateReviewHandoffFixture(t, nil)
		serveSocket(t, fixture)
		pr := fixture.client.PRs[continuityBranch]
		reviewBranch := fmt.Sprintf("review-%d-%s", pr.Number, reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt))
		log := &delayedReviewRunLog{
			spyEventLog: &spyEventLog{},
			// The final refresh is the first observation after the initial reads.
			injectWhen: func() bool { return fixture.client.calls > lateHandoffInitialReads },
			inject: events.Event{
				Type: "run.started", RunID: "review-run", Timestamp: time.Date(2026, time.November, 25, 12, 50, 5, 0, time.UTC),
				Payload: map[string]any{"review": true, "pr_number": pr.Number, "branch": reviewBranch},
			},
		}
		fixture.session.deps.eventLog = log

		verdict := fixture.decide(t)

		if !log.injected {
			t.Fatalf("the review Run never became visible, so the refresh was not exercised (calls=%d)", fixture.client.calls)
		}
		if verdict.Action != lifecycleAwait {
			t.Fatalf("resolver that appeared during the final refresh expired the request: %s (%s)",
				verdict.status(), verdict.Evidence["reason"])
		}
		diagnostic, _ := verdict.Evidence[expiredOperationKey].(map[string]any)
		if !events.PayloadFlag(diagnostic, liveReviewResolverKey) {
			t.Fatalf("refreshed resolver was not revalidated: %v", diagnostic)
		}
	})

	t.Run("quota pause completes", func(t *testing.T) {
		fixture := newLateReviewHandoffFixture(t, nil)
		serveSocket(t, fixture)
		registration, err := readFileReviewRegistration(fixture.registrationPath)
		if err != nil {
			t.Fatal(err)
		}
		baseDeadline := time.Unix(int64(registration.Request.DeadlineUnixSeconds), 0).UTC()
		// The pause lies inside the request window and ends before this poll, so
		// it extends the budget past the poll time by the pause's own length.
		pausedAt := baseDeadline.Add(-5 * time.Minute)
		recoveredAt := pausedAt.Add(24 * time.Minute)
		extended := baseDeadline.Add(recoveredAt.Sub(pausedAt))
		recorded := false
		scripted := fixture.client.commentsFor
		fixture.client.commentsFor = func(call int) []github.PRComment {
			// The pause is recorded just before the refresh reads its clock.
			if call == lateHandoffInitialReads+1 && !recorded {
				recorded = true
				state := reviewquota.State{CompletedPauses: []reviewquota.Pause{{StartedAt: pausedAt, RecoveredAt: recoveredAt}}}
				if err := atomicfs.WriteAtomicJSON(reviewquota.Path(fixture.session.deps.layout.ReviewsDir()), state, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return scripted(call)
		}

		verdict := fixture.decide(t)

		if !recorded {
			t.Fatalf("the quota pause was never recorded, so the refresh was not exercised (calls=%d)", fixture.client.calls)
		}
		if verdict.Action != lifecycleAwait {
			t.Fatalf("quota pause that completed during the final refresh expired the request: %s (%s)",
				verdict.status(), verdict.Evidence["reason"])
		}
		if deadline, gate, ok := lifecycleDeadline(verdict.Evidence); !ok || gate != gateReviewTimeout || !deadline.Equal(extended) {
			t.Fatalf("handoff review deadline = (%v, %s, %t), want %v", deadline, gate, ok, extended)
		}
		if _, stale := verdict.Evidence["review_run_observed"]; stale {
			t.Fatalf("expired-request observation leaked into a live wait: %v", verdict.Evidence)
		}
	})
}
