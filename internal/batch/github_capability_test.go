package batch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// These tests pin what each part of a batch does when the GitHub client lacks
// an optional capability. Two callers of one capability may degrade
// differently, and each result is on purpose. Most tests also run with the
// capability, to show that they reach the decision they pin; the others pin
// what happens before the capability is asked for, or without any client.

var capabilityNow = time.Unix(10_000, 0).UTC()

// capabilitySession builds an issue-driven session over client the way
// RunBatch does.
func capabilitySession(t *testing.T, client github.Client, log events.EventLog, row RowSpec) *runSession {
	t.Helper()
	t.Chdir(t.TempDir())
	statusLabels := true
	orchestrator := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{}, log,
		WithErrorLog(io.Discard),
		WithRunSessionOpts(runSessionOptions{
			now:                   func() time.Time { return capabilityNow },
			reviewRegistrationNow: func() time.Time { return capabilityNow },
			currentHead:           func(string) (string, error) { return "current-sha", nil },
		}))
	executor := orchestrator.newRunExecutor(context.Background(), BatchConfig{Cfg: &config.Config{StatusLabels: &statusLabels}}, nil, nil)
	row.RunID, row.IssueNumber, row.BaseBranch = shortageRunID, 42, "main"
	row.Branches = map[int]string{42: gateTestBranch}
	return newRunSession(executor, row)
}

func capabilityObserver(t *testing.T, client github.Client, log events.EventLog) *lifecycleObserver {
	t.Helper()
	return newLifecycleObserver(capabilitySession(t, client, log, RowSpec{}))
}

func TestMissingCapability_IssueContentFallsBackToTheFullIssue(t *testing.T) {
	core := &githubtest.Client{Issues: map[int]*github.Issue{42: {Number: 42, Title: "full"}}}
	narrow := func(context.Context, int) (*github.Issue, error) {
		return &github.Issue{Number: 42, Title: "content"}, nil
	}
	for want, client := range map[string]github.Client{
		"full": core,
		"content": struct {
			*githubtest.Client
			githubtest.IssueContentFetcher
		}{core, narrow},
	} {
		issue, _, _, ok := capabilitySession(t, client, &spyEventLog{}, RowSpec{}).prepareInputs(t.Context())
		if !ok || issue == nil || issue.Title != want {
			t.Errorf("prepared Issue = %+v (%t), want the %s read", issue, ok, want)
		}
	}
}

func TestMissingCapability_BlockerStateFallsBackToTheFullIssue(t *testing.T) {
	state := func(state string) githubtest.IssueStateFetcher {
		return func(context.Context, int) (string, error) { return state, nil }
	}
	open := &githubtest.Client{Issues: map[int]*github.Issue{7: {Number: 7, State: "open"}}}
	closed := &githubtest.Client{Issues: map[int]*github.Issue{7: {Number: 7, State: "closed"}}}
	failing := &githubtest.Client{IssueErr: errors.New("GitHub unavailable")}
	type withState struct {
		*githubtest.Client
		githubtest.IssueStateFetcher
	}
	for _, test := range []struct {
		name   string
		client github.Client
		want   string
	}{
		{"without: closed", closed, ""},
		{"without: open", open, "blocked"},
		{"without: unknown Issue", &githubtest.Client{}, "blocked"},
		{"without: failed read", failing, "failure"},
		{"with: closed wins over the full Issue", withState{open, state("closed")}, ""},
		{"with: open wins over the full Issue", withState{closed, state("open")}, "blocked"},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := capabilitySession(t, test.client, &spyEventLog{}, RowSpec{ExternalBlockers: []int{7}})
			result, started := session.startExtras(t.Context(), gateTestBranch, capabilityNow)
			if result.Status != test.want || started != (test.want == "") {
				t.Fatalf("start = %q (%t), want %q", result.Status, started, test.want)
			}
		})
	}
}

func TestMissingCapability_SpecificationDiscovery(t *testing.T) {
	const parent = 58
	lister := githubtest.OpenIssueLister(func(context.Context) ([]github.Issue, error) {
		return []github.Issue{{Number: 101, State: "open", Body: "## Parent\n\n#58\n"}}, nil
	})
	var posted []int
	poster := githubtest.IssueCommentPoster(func(_ context.Context, issue int, _ string) error {
		posted = append(posted, issue)
		return nil
	})
	for _, test := range []struct {
		name         string
		client       func(*githubtest.Client) github.Client
		candidates   []int
		posted       []int
		commentReads int
	}{
		{"no scan without the lister", func(core *githubtest.Client) github.Client {
			return struct {
				*githubtest.Client
				githubtest.IssueCommentPoster
			}{core, poster}
		}, nil, nil, 1},
		// The second comment read looks for the marker of an earlier post.
		// Without a poster nothing needs it.
		{"no marker read without the poster", func(core *githubtest.Client) github.Client {
			return struct {
				*githubtest.Client
				githubtest.OpenIssueLister
			}{core, lister}
		}, []int{101}, nil, 1},
		{"scan and post with both", func(core *githubtest.Client) github.Client {
			return struct {
				*githubtest.Client
				githubtest.OpenIssueLister
				githubtest.IssueCommentPoster
			}{core, lister, poster}
		}, []int{101}, []int{parent}, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			posted = nil
			core, warnings := &githubtest.Client{}, &bytes.Buffer{}
			got := NewSpecificationResolver(test.client(core), warnings).collectCandidates(t.Context(), parent, "Umbrella.", nil)
			if !slices.Equal(got, test.candidates) || !slices.Equal(posted, test.posted) || warnings.Len() != 0 {
				t.Errorf("candidates = %v, posted on %v, warnings %q, want %v and %v without a warning",
					got, posted, warnings, test.candidates, test.posted)
			}
			if len(core.ListIssueCommentsCalls) != test.commentReads {
				t.Errorf("comment reads = %v, want %d", core.ListIssueCommentsCalls, test.commentReads)
			}
		})
	}
}

func TestMissingCapability_ImplementedLookupKeepsTheClosedOnlyAnswer(t *testing.T) {
	core := &githubtest.Client{Issues: map[int]*github.Issue{7: {Number: 7, State: "open"}}}
	finder := githubtest.ImplementedPRFinder(func(_ context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
		found := map[int]github.ImplementingPR{}
		for _, issue := range issues {
			found[issue] = github.ImplementingPR{Number: 70, BaseRefName: base}
		}
		return found, nil
	})
	with := struct {
		*githubtest.Client
		githubtest.ImplementedPRFinder
	}{core, finder}
	unreadable := errors.New("the Base branch must not be read")

	t.Run("satisfied", func(t *testing.T) {
		states := map[int]string{1: "closed", 2: "open"}
		failingBase := func(context.Context) (string, error) { return "", unreadable }
		got, err := NewSatisfactionEvidence(core, failingBase).Satisfied(t.Context(), "", states)
		if err != nil || !reflect.DeepEqual(got, map[int]bool{1: true}) {
			t.Errorf("without = %v, %v, want only the closed work item and no Base read", got, err)
		}
		if _, err := NewSatisfactionEvidence(with, failingBase).Satisfied(t.Context(), "", states); !errors.Is(err, unreadable) {
			t.Errorf("with: error = %v, want the failed Base read", err)
		}
	})
	t.Run("selection", func(t *testing.T) {
		failingBase := func(context.Context) (string, error) { return "", unreadable }
		var warnings bytes.Buffer
		kept, skipped, err := NewSatisfactionEvidence(core, failingBase).SkipImplemented(t.Context(), "", []int{3, 1}, &warnings)
		if err != nil || !slices.Equal(kept, []int{3, 1}) || skipped != 0 || warnings.Len() != 0 {
			t.Errorf("without = %v, %d, %v, warnings %q, want every candidate kept silently", kept, skipped, err, &warnings)
		}
		if _, _, err := NewSatisfactionEvidence(with, failingBase).SkipImplemented(t.Context(), "", []int{3, 1}, io.Discard); !errors.Is(err, unreadable) {
			t.Errorf("with: error = %v, want the failed Base read", err)
		}
	})
	t.Run("blocker recheck", func(t *testing.T) {
		for want, client := range map[string]github.Client{"blocked": core, "": with} {
			session := capabilitySession(t, client, &spyEventLog{}, RowSpec{ExternalBlockers: []int{7}})
			if result, _ := session.startExtras(t.Context(), gateTestBranch, capabilityNow); result.Status != want {
				t.Errorf("open blocker start = %q, want %q", result.Status, want)
			}
		}
	})
}

// Without the closing pull request lookup, closure alone settles a closed
// work item: the Implemented lookup and the Base branch must stay unread.
func TestMissingCapability_ClosingPRLookupKeepsClosedSatisfied(t *testing.T) {
	core := &githubtest.Client{Issues: map[int]*github.Issue{7: {Number: 7, State: "closed"}}}
	finder := githubtest.ImplementedPRFinder(func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
		t.Error("the Implemented lookup must not run when closure settles the work item")
		return nil, nil
	})
	resolve := func(context.Context) (string, error) {
		t.Error("the Base branch must not be read when closure settles the work item")
		return "", errors.New("the Base branch must not be read")
	}
	client := struct {
		*githubtest.Client
		githubtest.ImplementedPRFinder
	}{core, finder}

	got, err := NewSatisfactionEvidence(client, resolve).Satisfied(t.Context(), "", map[int]string{7: "closed"})
	if err != nil || !reflect.DeepEqual(got, map[int]bool{7: true}) {
		t.Errorf("Satisfied = %v, %v, want only the closed work item satisfied", got, err)
	}
}

func TestMissingCapability_DefaultBranchIsUnknown(t *testing.T) {
	const reason = "the GitHub client cannot report it"
	core := &githubtest.Client{}
	if base, err := RepositoryDefaultBranch(t.Context(), core); base != "" || err == nil || err.Error() != reason {
		t.Errorf("without = %q, %v, want %q", base, err, reason)
	}
	if base, err := RepositoryDefaultBranch(t.Context(), nil); base != "" || err == nil || err.Error() != reason {
		t.Errorf("no client = %q, %v, want %q", base, err, reason)
	}
	want := UnknownDefaultBranchError(errors.New(reason)).Error()
	if base, err := NewSatisfactionEvidence(core, nil).RequestBase(t.Context()); base != "" || err == nil || err.Error() != want {
		t.Errorf("request Base without = %q, %v, want %q", base, err, want)
	}
	with := struct {
		*githubtest.Client
		githubtest.DefaultBranchFetcher
	}{core, func(context.Context) (string, error) { return "trunk", nil }}
	if base, err := NewSatisfactionEvidence(with, nil).RequestBase(t.Context()); base != "trunk" || err != nil {
		t.Errorf("request Base with = %q, %v, want trunk", base, err)
	}
}

func TestMissingCapability_StatusLabelsAreDisabled(t *testing.T) {
	core := &githubtest.Client{}
	if session := capabilitySession(t, core, &spyEventLog{}, RowSpec{}); session.statusLabels() != nil || session.issueStatusLabels() != nil {
		t.Error("a client that cannot write labels got a label writer")
	}
	with := struct {
		*githubtest.Client
		githubtest.IssueLabeler
	}{Client: core}
	if capabilitySession(t, with, &spyEventLog{}, RowSpec{}).issueStatusLabels() == nil {
		t.Error("a client that can write labels got no label writer")
	}
}

func TestMissingCapability_PermissionsTrustNoAuthor(t *testing.T) {
	for _, client := range []github.Client{githubtest.Core(&githubtest.Client{}), nil} {
		session := capabilitySession(t, client, &spyEventLog{}, RowSpec{})
		// Twice, so a remembered answer reads the same as the first one.
		for range 2 {
			if allowed, permission, err := session.reviewAuthorCanWrite(t.Context(), "maintainer"); allowed || permission != "unsupported" || err != nil {
				t.Errorf("without = %t, %q, %v, want a denied unsupported permission", allowed, permission, err)
			}
		}
		if allowed, permission, err := session.reviewAuthorCanWrite(t.Context(), " "); allowed || permission != "unknown" || err != nil {
			t.Errorf("unnamed author = %t, %q, %v, want unknown", allowed, permission, err)
		}
	}
	session := capabilitySession(t, &githubtest.Client{}, &spyEventLog{}, RowSpec{})
	if allowed, permission, err := session.reviewAuthorCanWrite(t.Context(), "maintainer"); !allowed || permission != "write" || err != nil {
		t.Errorf("with = %t, %q, %v, want write access", allowed, permission, err)
	}
}

func TestMissingCapability_ReviewSurfacesAreNotObserved(t *testing.T) {
	triggeredAt := capabilityNow.Add(-10 * time.Minute)
	trigger := github.PRComment{ID: "1001", Body: "/sandman review", AuthorLogin: "maintainer", CreatedAt: triggeredAt, UpdatedAt: triggeredAt}
	response := github.PRComment{ID: "1002", Body: "Please rename it.", AuthorLogin: "maintainer", CreatedAt: triggeredAt.Add(time.Minute)}
	request := reviewRequestEnvelope{
		Protocol: "review-wait/v1", Repository: "owner/repo", PullRequest: 17, HeadSHA: "current-sha",
		TriggerID: trigger.ID, TriggerPrefix: "/sandman review", TriggerCreatedAt: triggeredAt.Format(time.RFC3339Nano),
		DeadlineUnixSeconds: int(triggeredAt.Add(30 * time.Minute).Unix()),
	}
	formal := func(reviews ...github.PRReview) githubtest.PRReviewLister {
		return func(context.Context, int) ([]github.PRReview, error) { return reviews, nil }
	}
	inline := func(comments ...github.PRReviewComment) githubtest.PRReviewCommentLister {
		return func(context.Context, int) ([]github.PRReviewComment, error) { return comments, nil }
	}
	review := github.PRReview{ID: "2001", State: "APPROVED", CommitID: "current-sha", AuthorLogin: "maintainer", CreatedAt: triggeredAt.Add(time.Minute)}
	remark := github.PRReviewComment{ID: "3001", Body: "nit", CommitID: "current-sha", AuthorLogin: "maintainer", CreatedAt: triggeredAt.Add(time.Minute)}
	core := &githubtest.Client{}
	type noFormal struct {
		*githubtest.Client
		githubtest.PRReviewCommentLister
	}
	type noInline struct {
		*githubtest.Client
		githubtest.PRReviewLister
	}
	type both struct {
		*githubtest.Client
		githubtest.PRReviewLister
		githubtest.PRReviewCommentLister
	}
	for _, test := range []struct {
		name     string
		client   github.Client
		comments []github.PRComment
		want     *reviewResponseCounts
	}{
		{"no response, both observed", both{core, formal(), inline()}, nil, &reviewResponseCounts{}},
		{"no response, formal reviews missing", noFormal{core, inline()}, nil, nil},
		{"no response, inline comments missing", noInline{core, formal()}, nil, nil},
		{"no response, both missing", core, nil, nil},
		{"comment, both missing", core, []github.PRComment{response}, &reviewResponseCounts{TopLevel: 1}},
		{"inline comment, formal reviews missing", noFormal{core, inline(remark)}, nil, &reviewResponseCounts{Inline: 1}},
		{"formal review, inline comments missing", noInline{core, formal(review)}, nil, &reviewResponseCounts{FormalReviews: 1}},
		{"both answered", both{core, formal(review), inline(remark)}, nil, &reviewResponseCounts{FormalReviews: 1, Inline: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := capabilitySession(t, test.client, &spyEventLog{}, RowSpec{})
			handoff, err := session.observeCurrentReviewEvidence(t.Context(), request,
				&github.PR{Number: 17, HeadRefOid: "current-sha"}, append([]github.PRComment{trigger}, test.comments...))
			if err != nil {
				t.Fatal(err)
			}
			if test.want == nil {
				if handoff != nil {
					t.Fatalf("handoff = %+v, want none: an unobserved surface cannot prove that nobody answered", handoff.ResponseCounts)
				}
				return
			}
			if handoff == nil || handoff.ResponseCounts != *test.want {
				t.Fatalf("handoff = %+v, want counts %+v", handoff, *test.want)
			}
		})
	}
}

// capabilityAnchor is the shortage window of an earlier observation, which
// binds the pull request to its source execution.
func capabilityAnchor() *ciShortageRecoveryState {
	source := ciShortageExecutionFrom(shortageSource(1))
	return &ciShortageRecoveryState{ciShortageRecord: ciShortageRecord{
		Issue: 42, Branch: gateTestBranch, Repository: source.Repository,
		PullRequest: source.PullRequest, HeadSHA: source.HeadSHA, Source: source,
	}}
}

// capabilityReplacement is a newer attempt of shortageSource(1).
func capabilityReplacement(status, conclusion string) github.ManagedCIExecution {
	replacement := shortageSource(2)
	replacement.Status, replacement.Conclusion = status, conclusion
	return replacement
}

// unlinkedShortagePR no longer shows its failed workflow, so nothing but the
// retained evidence names an execution.
func unlinkedShortagePR() *github.PR {
	pr := shortagePR()
	pr.CIFailedWorkflow = nil
	return pr
}

func observeForAttempt(t *testing.T, observer *lifecycleObserver, pr *github.PR) managedCILifecycleObservation {
	t.Helper()
	return observer.observeManagedCIFailureForAttempt(t.Context(), pr, "current-sha", "owner/repo", shortageRunID, gateTestBranch, "current-sha")
}

func TestMissingCapability_PullRequestIdentityIsUnknownNotFailed(t *testing.T) {
	core := &githubtest.Client{}
	type withIdentity struct {
		*githubtest.Client
		githubtest.ManagedCIPullRequestIdentityProvider
	}
	identity := func(identity github.ManagedCIPullRequestIdentity, err error) github.Client {
		return withIdentity{core, func(context.Context, int) (github.ManagedCIPullRequestIdentity, error) { return identity, err }}
	}
	for _, test := range []struct {
		name                string
		client              github.Client
		unknown, readFailed bool
		base                string
	}{
		{"without", core, true, false, ""},
		{"with: failed read", identity(github.ManagedCIPullRequestIdentity{}, errors.New("GitHub unavailable")), true, true, ""},
		{"with: matching identity", identity(github.ManagedCIPullRequestIdentity{
			Repository: "owner/repo", PullRequest: 17, BaseRefName: "main", BaseSHA: "base-sha", HeadSHA: "current-sha",
		}, nil), false, false, "base-sha"},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := capabilityObserver(t, test.client, &spyEventLog{})
			observer.shortageAnchor = capabilityAnchor()
			pr := unlinkedShortagePR()
			pr.BaseRefOid = ""
			got := observeForAttempt(t, observer, pr)
			if got.Failure.Unknown != test.unknown || got.Failure.ReadFailed != test.readFailed ||
				got.PR.BaseRefOid != test.base || (got.Error != nil) != test.unknown {
				t.Fatalf("observation = %+v (base %q, error %v)", got.Failure, got.PR.BaseRefOid, got.Error)
			}
		})
	}
}

func TestMissingCapability_ReplacementLookupIsSkipped(t *testing.T) {
	core, replacement := &githubtest.Client{}, capabilityReplacement("queued", "")
	with := struct {
		*githubtest.Client
		githubtest.ManagedCIReplacementFinder
	}{core, func(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error) {
		return &replacement, nil
	}}

	observer := capabilityObserver(t, core, &spyEventLog{})
	observer.shortageAnchor = capabilityAnchor()
	got := observeForAttempt(t, observer, unlinkedShortagePR())
	if want := (managedCIFailureObservation{Repository: "owner/repo"}); !reflect.DeepEqual(got.Failure, want) || got.Error != nil {
		t.Errorf("without = %+v, %v, want an unchanged observation", got.Failure, got.Error)
	}

	observer = capabilityObserver(t, with, &spyEventLog{})
	observer.shortageAnchor = capabilityAnchor()
	if got := observeForAttempt(t, observer, unlinkedShortagePR()); got.Failure.Replacement == nil || *got.Failure.Replacement != replacement {
		t.Errorf("with = %+v, want the replacement", got.Failure)
	}
}

func TestMissingCapability_ExecutionJobsLeaveTheSourceFailure(t *testing.T) {
	replacement := capabilityReplacement("in_progress", "")
	observation := shortageObservation(1)
	observation.SourceJobs[0].Conclusion = "failure"
	observation.Failures[0].Classification = github.ManagedCIConfirmedCodeTestFailure
	observation.Failures[1].CausedByResults = []string{"failure"}
	type without struct {
		*githubtest.Client
		githubtest.ManagedCIObserver
		githubtest.ManagedCIExecutionRefresher
	}
	base := without{
		&githubtest.Client{},
		func(context.Context, github.ManagedCIRequest) (github.ManagedCIObservation, error) {
			return observation, nil
		},
		func(context.Context, github.ManagedCIExecution) (github.ManagedCIExecution, error) {
			return replacement, nil
		},
	}
	with := func(jobs []github.ManagedCIJobEvidence, err error) github.Client {
		return struct {
			without
			githubtest.ManagedCIExecutionJobsReader
		}{base, func(context.Context, github.ManagedCIExecution) ([]github.ManagedCIJobEvidence, error) {
			return jobs, err
		}}
	}
	started := []github.ManagedCIJobEvidence{
		{JobID: 21, RunID: 101, Attempt: 2, Name: "build (macos-latest)", Status: "in_progress"},
		{JobID: 22, RunID: 101, Attempt: 2, Name: "CI / quality-gate", Status: "in_progress"},
	}
	for _, test := range []struct {
		name        string
		client      github.Client
		independent bool
		failed      bool
	}{
		{"without", base, true, false},
		{"with: superseding jobs", with(started, nil), false, false},
		{"with: failed read", with(nil, errors.New("GitHub unavailable")), false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := capabilityObserver(t, test.client, &spyEventLog{})
			observer.shortageAnchor = capabilityAnchor()
			retained := ciShortageExecutionFrom(replacement)
			observer.shortageAnchor.Replacement = &retained
			got := observeForAttempt(t, observer, shortagePR())
			if got.Failure.IndependentFailure != test.independent || got.Failure.ReadFailed != test.failed || (got.Error != nil) != test.failed {
				t.Fatalf("observation = %+v (error %v), want independent %t, failed %t", got.Failure, got.Error, test.independent, test.failed)
			}
		})
	}
}

func TestMissingCapability_RetainedExecutionIsNotRefreshed(t *testing.T) {
	core := &githubtest.Client{}
	diagnose := githubtest.ManagedCIExecutionFailureObserver(func(_ context.Context, execution github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error) {
		failure, _ := shortageFailure(21, execution.Attempt, "build (macos-latest)", github.ManagedCIRunnerShortage, "cancelled")
		return []github.ManagedCIFailureEvidence{failure}, nil
	})
	without := struct {
		*githubtest.Client
		githubtest.ManagedCIExecutionFailureObserver
	}{core, diagnose}
	with := struct {
		*githubtest.Client
		githubtest.ManagedCIExecutionFailureObserver
		githubtest.ManagedCIExecutionRefresher
	}{core, diagnose, func(_ context.Context, execution github.ManagedCIExecution) (github.ManagedCIExecution, error) {
		return execution, nil
	}}
	active := unlinkedShortagePR()
	active.CIHasActiveChecks = true
	active.CIActiveWorkflowChecks = []github.CIWorkflowCheck{{Name: "build (macos-latest)", Repository: "owner/repo", RunID: 101}}

	for _, test := range []struct {
		name                          string
		client                        github.Client
		pr                            *github.PR
		retained                      github.ManagedCIExecution
		refreshed, diagnosed, unknown bool
	}{
		{"without: a completed failure is diagnosed from the checkpoint", without, unlinkedShortagePR(), capabilityReplacement("completed", "failure"), false, true, false},
		{"without: an active execution is unknown", without, unlinkedShortagePR(), capabilityReplacement("queued", ""), false, false, true},
		{"without: a success is unknown", without, unlinkedShortagePR(), capabilityReplacement("completed", "success"), false, false, true},
		{"without: active checks may be a newer attempt", without, active, capabilityReplacement("completed", "failure"), false, false, true},
		{"with: a completed failure is current", with, unlinkedShortagePR(), capabilityReplacement("completed", "failure"), true, true, false},
		{"with: an active execution is current", with, unlinkedShortagePR(), capabilityReplacement("queued", ""), true, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := capabilityObserver(t, test.client, &spyEventLog{})
			result := &managedCILifecycleObservation{PR: test.pr, Failure: managedCIFailureObservation{Repository: "owner/repo"}}
			refreshed, readFailed := observer.reconcileRetainedManagedCIExecution(t.Context(), result, test.retained)
			if refreshed != test.refreshed || readFailed || (result.Failure.Replacement != nil) != test.diagnosed ||
				result.Failure.Unknown != test.unknown || result.Failure.ReadFailed {
				t.Fatalf("refreshed %t, read failed %t, observation %+v", refreshed, readFailed, result.Failure)
			}
		})
	}
}

// Only the refresh itself is missing. The repository read and the active
// execution read come before it and keep their own results.
func TestMissingCapability_RefreshIsAskedAfterTheOtherReads(t *testing.T) {
	retained := capabilityReplacement("completed", "failure")
	unnamed := &githubtest.Client{RepoNameFunc: func(context.Context) (string, error) { return "", errors.New("GitHub unavailable") }}
	result := &managedCILifecycleObservation{PR: unlinkedShortagePR()}
	refreshed, readFailed := capabilityObserver(t, unnamed, &spyEventLog{}).reconcileRetainedManagedCIExecution(t.Context(), result, retained)
	if refreshed || !readFailed || !result.Failure.Unknown || !result.Failure.ReadFailed {
		t.Errorf("failed repository read = refreshed %t, read failed %t, %+v, want a failed read", refreshed, readFailed, result.Failure)
	}

	running := capabilityReplacement("in_progress", "")
	observing := struct {
		*githubtest.Client
		githubtest.ManagedCIActiveExecutionObserver
	}{&githubtest.Client{}, func(context.Context, github.ManagedCIActiveExecutionRequest) (github.ManagedCIExecution, error) {
		return running, nil
	}}
	pr := unlinkedShortagePR()
	pr.CIHasActiveChecks = true
	pr.CIActiveWorkflowChecks = []github.CIWorkflowCheck{{Name: "build (macos-latest)", Repository: "owner/repo", RunID: 101}}
	result = &managedCILifecycleObservation{PR: pr}
	refreshed, readFailed = capabilityObserver(t, observing, &spyEventLog{}).reconcileRetainedManagedCIExecution(t.Context(), result, capabilityReplacement("queued", ""))
	if !refreshed || readFailed || result.Failure.Replacement == nil || *result.Failure.Replacement != running {
		t.Errorf("active execution = refreshed %t, read failed %t, %+v, want the running attempt", refreshed, readFailed, result.Failure)
	}
}

func TestMissingCapability_ActiveExecutionFallsThroughToTheRefresh(t *testing.T) {
	retained := capabilityReplacement("queued", "")
	refreshes := 0
	type without struct {
		*githubtest.Client
		githubtest.ManagedCIExecutionRefresher
	}
	base := without{&githubtest.Client{}, func(_ context.Context, execution github.ManagedCIExecution) (github.ManagedCIExecution, error) {
		refreshes++
		return execution, nil
	}}
	running := capabilityReplacement("in_progress", "")
	with := struct {
		without
		githubtest.ManagedCIActiveExecutionObserver
	}{base, func(context.Context, github.ManagedCIActiveExecutionRequest) (github.ManagedCIExecution, error) {
		return running, nil
	}}
	pr := unlinkedShortagePR()
	pr.CIHasActiveChecks = true
	pr.CIActiveWorkflowChecks = []github.CIWorkflowCheck{{Name: "build (macos-latest)", Repository: "owner/repo", RunID: 101}}

	if execution, err := capabilityObserver(t, base, &spyEventLog{}).observeManagedCIActiveExecution(t.Context(), retained, pr.CIActiveWorkflowChecks); execution != nil || err == nil ||
		err.Error() != "managed CI active execution observer is unavailable" {
		t.Errorf("without = %+v, %v, want the unavailable observer", execution, err)
	}
	for _, test := range []struct {
		name      string
		client    github.Client
		status    string
		refreshes int
	}{{"without", base, "queued", 1}, {"with", with, "in_progress", 0}} {
		refreshes = 0
		result := &managedCILifecycleObservation{PR: pr, Failure: managedCIFailureObservation{Repository: "owner/repo"}}
		refreshed, readFailed := capabilityObserver(t, test.client, &spyEventLog{}).reconcileRetainedManagedCIExecution(t.Context(), result, retained)
		if !refreshed || readFailed || result.Failure.Replacement == nil || result.Failure.Replacement.Status != test.status || refreshes != test.refreshes {
			t.Errorf("%s = refreshed %t, %+v after %d refreshes, want %s after %d", test.name, refreshed, result.Failure, refreshes, test.status, test.refreshes)
		}
	}
}

func TestMissingCapability_ManagedCIObserverIsUnknownWithoutReads(t *testing.T) {
	repoReads := 0
	core := &githubtest.Client{RepoNameFunc: func(context.Context) (string, error) {
		repoReads++
		return "owner/repo", nil
	}}
	with := struct {
		*githubtest.Client
		githubtest.ManagedCIObserver
	}{core, func(context.Context, github.ManagedCIRequest) (github.ManagedCIObservation, error) {
		return shortageObservation(1), nil
	}}
	for _, repository := range []string{"", " owner/repo "} {
		repoReads = 0
		got := capabilityObserver(t, core, &spyEventLog{}).observeManagedCIFailure(t.Context(), shortagePR(), "current-sha", repository)
		if want := (managedCIFailureObservation{Repository: repository, Unknown: true}); !reflect.DeepEqual(got, want) || repoReads != 0 {
			t.Errorf("without = %+v after %d repository reads, want %+v after none", got, repoReads, want)
		}
	}
	if got := capabilityObserver(t, with, &spyEventLog{}).observeManagedCIFailure(t.Context(), shortagePR(), "current-sha", ""); got.Source == nil || !got.VerifiedShortage || repoReads != 1 {
		t.Errorf("with = %+v after %d repository reads, want the verified shortage after one", got, repoReads)
	}
}

// Without any client there is nothing to observe, which is not the same as a
// client that cannot answer: the result is not Unknown.
func TestNoGitHubClientObservesNoManagedCI(t *testing.T) {
	observer := capabilityObserver(t, nil, &spyEventLog{})
	want := managedCIFailureObservation{Repository: "owner/repo"}
	if got := observer.observeManagedCIFailure(t.Context(), shortagePR(), "current-sha", "owner/repo"); !reflect.DeepEqual(got, want) {
		t.Errorf("failure = %+v, want %+v", got, want)
	}
	if got := observer.observeRetainedManagedCIExecutionFailure(t.Context(), capabilityReplacement("completed", "failure")); !reflect.DeepEqual(got, want) {
		t.Errorf("retained failure = %+v, want %+v", got, want)
	}
}

func TestMissingCapability_FailureDiagnosis(t *testing.T) {
	execution := capabilityReplacement("completed", "failure")
	shortage, _ := shortageFailure(21, 2, "build (macos-latest)", github.ManagedCIRunnerShortage, "cancelled")
	dependent, _ := shortageFailure(22, 2, "CI / quality-gate", github.ManagedCIDependentFailure, "failure")
	unknown := managedCIFailureObservation{Repository: "owner/repo", Unknown: true}
	verified := managedCIFailureObservation{
		Repository: "owner/repo", Replacement: &execution, ReplacementShortages: []github.ManagedCIFailureEvidence{shortage},
	}
	core := &githubtest.Client{}
	type diagnosing struct {
		*githubtest.Client
		githubtest.ManagedCIExecutionFailureObserver
	}
	diagnose := func(failures ...github.ManagedCIFailureEvidence) diagnosing {
		return diagnosing{core, func(context.Context, github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error) {
			return failures, nil
		}}
	}
	for _, test := range []struct {
		name   string
		client github.Client
		want   managedCIFailureObservation
	}{
		{"without the diagnosis", core, unknown},
		{"without the rerun: only shortages are verified", diagnose(shortage), verified},
		// The gate is not attributed to the shortage unless a rerun can prove it.
		{"without the rerun: a dependent failure is inconclusive", diagnose(shortage, dependent), unknown},
		{"with the rerun: a dependent failure keeps the shortage", struct {
			diagnosing
			githubtest.ManagedCIRerunner
		}{diagnose(shortage, dependent), nil}, verified},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := capabilityObserver(t, test.client, &spyEventLog{}).observeRetainedManagedCIExecutionFailure(t.Context(), execution)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("diagnosis = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestMissingCapability_ShortageRerunLeavesTheOrdinaryVerdict(t *testing.T) {
	type observing struct {
		*githubtest.Client
		githubtest.ManagedCIObserver
	}
	without := observing{
		&githubtest.Client{
			Issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
			PRs:    map[string]*github.PR{gateTestBranch: shortagePR()},
		},
		func(context.Context, github.ManagedCIRequest) (github.ManagedCIObservation, error) {
			return shortageObservation(1), nil
		},
	}
	reruns := 0
	with := struct {
		observing
		githubtest.ManagedCIRerunner
	}{without, func(context.Context, github.ManagedCIExecution) github.ManagedCIRerunResult {
		reruns++
		return github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunRefused, Cause: "no permission"}
	}}
	observe := func(client github.Client, log *spyEventLog) lifecycleVerdict {
		return capabilityObserver(t, client, log).Observe(t.Context(), lifecycleObservationRequest{
			WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: shortageRunID, HostPathsReady: true, AttemptStatus: "success",
		})
	}
	newLog := func(history ...events.Event) *spyEventLog {
		return &spyEventLog{events: append([]events.Event{{
			Type: "run.started", Timestamp: capabilityNow.Add(-time.Hour), RunID: shortageRunID, Issue: 42,
			Payload: map[string]any{"branch": gateTestBranch},
		}}, history...)}
	}

	log := newLog()
	ordinary := observe(without, log)
	if ordinary.Action != lifecycleResume || !ordinary.ciRepairRequired || ordinary.Evidence["reason"] != "CI_FAILURE" {
		t.Fatalf("without = %+v, want the ordinary CI repair", ordinary)
	}
	if len(log.snapshot()) != 1 {
		t.Fatalf("without the rerun a recovery window was recorded: %+v", log.snapshot())
	}

	log = newLog()
	if refused := observe(with, log); refused.Action != lifecycleFailure || refused.Evidence["reason"] != string(ciRerunRefusedReason) || reruns != 1 {
		t.Fatalf("with = %+v after %d reruns, want the refused rerun", refused, reruns)
	}
	// The refusal is on record. A client that cannot rerun does not read the
	// recovery history, so the ordinary verdict stands again.
	recorded := len(log.snapshot())
	if again := observe(without, log); !reflect.DeepEqual(again, ordinary) || len(log.snapshot()) != recorded {
		t.Fatalf("without, after a recorded refusal = %+v, want %+v", again, ordinary)
	}

	// The same holds when that history cannot be read back: only a client that
	// can rerun needs it, so only that client reports it.
	broken := events.Event{
		Type: "ci.shortage_recovery.window_opened", Timestamp: capabilityNow.Add(-time.Minute), RunID: shortageRunID, Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch, ciShortageRecoveryKey: "damaged"},
	}
	if got := observe(without, newLog(broken)); !reflect.DeepEqual(got, ordinary) {
		t.Errorf("without, damaged history = %+v, want %+v", got, ordinary)
	}
	if got := observe(with, newLog(broken)); got.Evidence["reason"] != string(ciRecoveryStateUnavailableReason) {
		t.Errorf("with, damaged history = %+v, want it reported", got)
	}

	// An open wait is kept until its next attempt, whether or not the client
	// can rerun.
	waiting := *capabilityAnchor()
	waiting.Window = recoveryWindow{WindowStarted: capabilityNow.Add(-time.Hour), NextAttempt: capabilityNow.Add(time.Minute)}
	wait := capabilityObserver(t, with, newLog()).ciShortageAwait(lifecycleVerdict{}, waiting, waiting.Window.NextAttempt)
	for name, client := range map[string]github.Client{"without": without, "with": with} {
		log := newLog(events.Event{Type: "run.await", Timestamp: capabilityNow.Add(-time.Minute), RunID: shortageRunID, Issue: 42, Payload: wait.Evidence})
		if got := observe(client, log); got.Action != lifecycleAwait || !reflect.DeepEqual(got.Evidence, wait.Evidence) {
			t.Errorf("%s, open wait = %+v, want %+v", name, got, wait)
		}
	}

	// The pull request observation reads the history once more for the head it
	// found. Without the rerun it takes no anchor from it and reports no damage.
	opened := events.Event{
		Type: "ci.shortage_recovery.window_opened", Timestamp: capabilityNow.Add(-time.Minute), RunID: shortageRunID, Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch, ciShortageRecoveryKey: waiting.payload()},
	}
	for _, test := range []struct {
		name             string
		client           github.Client
		history          events.Event
		anchored, broken bool
	}{
		{"without, open window", without, opened, false, false},
		{"with, open window", with, opened, true, false},
		{"without, damaged history", without, broken, false, false},
		{"with, damaged history", with, broken, false, true},
	} {
		observer := capabilityObserver(t, test.client, newLog(test.history))
		verdict := observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{
			WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: shortageRunID, HostPathsReady: true, AttemptStatus: "success",
		})
		if (observer.shortageAnchor != nil) != test.anchored || (verdict.Evidence["reason"] == "CI_FAILURE") == test.broken {
			t.Errorf("%s = %+v with anchor %+v", test.name, verdict, observer.shortageAnchor)
		}
	}
}

func TestMissingCapability_RevalidationSkipsLookupAndDiagnosis(t *testing.T) {
	candidate := managedCIShortageCandidate{Source: shortageSource(1), ShortageJobs: shortageObservation(1).Failures[:1]}
	shortage, _ := shortageFailure(11, 1, "build (macos-latest)", github.ManagedCIRunnerShortage, "cancelled")
	type revalidating struct {
		*githubtest.Client
		githubtest.ManagedCIObserver
		githubtest.ManagedCIExecutionFailureObserver
	}
	client := func(pr *github.PR) revalidating {
		return revalidating{
			&githubtest.Client{PRs: map[string]*github.PR{gateTestBranch: pr}},
			func(context.Context, github.ManagedCIRequest) (github.ManagedCIObservation, error) {
				return shortageObservation(1), nil
			},
			func(context.Context, github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error) {
				return []github.ManagedCIFailureEvidence{shortage}, nil
			},
		}
	}
	with := func(base revalidating, replacement *github.ManagedCIExecution, err error) github.Client {
		return struct {
			revalidating
			githubtest.ManagedCIReplacementFinder
		}{base, func(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error) {
			return replacement, err
		}}
	}
	replacement := capabilityReplacement("queued", "")
	for _, test := range []struct {
		name   string
		client github.Client
		want   string
	}{
		{"without: the observed shortage is enough", client(shortagePR()), ""},
		{"with: a replacement exists", with(client(shortagePR()), &replacement, nil), "pre-mutation-shortage-changed"},
		{"with: failed lookup", with(client(shortagePR()), nil, errors.New("GitHub unavailable")), "pre-mutation-replacement-lookup-inconclusive"},
		// Without the lookup nothing rules a replacement out, so the source
		// is not diagnosed again even though the client could do it.
		{"without: an unlinked source is not diagnosed", client(unlinkedShortagePR()), "pre-mutation-shortage-changed"},
		{"with: an unlinked source is diagnosed", with(client(unlinkedShortagePR()), nil, nil), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := capabilityObserver(t, test.client, &spyEventLog{})
			if got := observer.revalidateShortageSource(t.Context(), lifecycleObservationRequest{Branch: gateTestBranch}, candidate); got != test.want {
				t.Fatalf("revalidation = %q, want %q", got, test.want)
			}
		})
	}
}

// capabilityCIRecovery is an open CI recovery window over one failed job.
func capabilityCIRecovery() (ciRecoveryState, map[string]any, *github.PR) {
	action := ciRerunEvidenceForDiagnosis("confirmed", "transient-provider-timeout")
	action.SourceHeadSHA, action.TestedSHA, action.RunID, action.JobName, action.JobID = "current-sha", "tested", "101", "opencode-canary", "111"
	checks, names := failedCIChecks("101", "opencode-canary", "quality-gate"), []string{"opencode-canary", "quality-gate"}
	prerequisite := map[string]any{
		"protocol": "ci-rerun-prerequisite/v1", "repository": "owner/repo", "pull_request": 17, "head_sha": "current-sha",
		"workflow_run_id": "101", "failed_checks": checks, "workflow_check_names": names,
	}
	state := ciRecoveryState{
		Window:     recoveryWindow{WindowStarted: capabilityNow.Add(-time.Hour), NextAttempt: capabilityNow},
		Repository: "owner/repo", Issue: 42, Branch: gateTestBranch, PullRequest: 17, HeadSHA: "current-sha",
		WorkflowRunID: "101", JobName: action.JobName, Diagnosis: action.Diagnosis, Receipt: action,
		FailedChecks: checks, WorkflowCheckNames: names, LastRerunOutcome: "earlier-outcome",
	}
	pr := &github.PR{
		Number: 17, State: "open", HeadRefOid: "current-sha", StatusCheckRollup: "failure",
		CIFailedWorkflow: &github.CIFailedWorkflow{RunID: "101", FailedChecks: checks, CheckNames: names},
	}
	return state, map[string]any{
		"gate": "ci-failure", "reason": "CI_FAILURE", "pull_request": 17, "head_sha": "current-sha",
		ciRerunActionKey: action.payload(), ciRecoveryPrerequisiteKey: prerequisite,
	}, pr
}

// The three callers of the CI rerun capability degrade differently: one never
// opens a window, one hands the pull request back to ordinary handling, and
// one keeps the schedule.
func TestMissingCapability_CIRerun(t *testing.T) {
	recovery, evidence, pr := capabilityCIRecovery()
	repoReads := 0
	core := &githubtest.Client{
		PRs: map[string]*github.PR{gateTestBranch: pr},
		RepoNameFunc: func(context.Context) (string, error) {
			repoReads++
			return "owner/repo", nil
		},
	}
	with := struct {
		*githubtest.Client
		githubtest.CIRerunClient
	}{core, githubtest.CIRerunClient{ListWorkflowJobsFunc: func(context.Context, string) ([]github.CIWorkflowJob, error) {
		return nil, errors.New("GitHub unavailable")
	}}}
	request := lifecycleObservationRequest{Branch: gateTestBranch, RunID: shortageRunID}

	t.Run("no window begins", func(t *testing.T) {
		log := func() *spyEventLog {
			return &spyEventLog{events: []events.Event{
				{Type: "run.started", RunID: shortageRunID, Issue: 42, Timestamp: capabilityNow.Add(-time.Hour), Payload: map[string]any{"branch": gateTestBranch}},
				{Type: "run.resumed", RunID: shortageRunID, Issue: 42, Timestamp: capabilityNow.Add(-time.Minute), Payload: map[string]any{
					"branch": gateTestBranch, ciRerunActionKey: recovery.Receipt.payload(),
				}},
			}}
		}
		if verdict, begun := capabilityObserver(t, core, log()).beginCIRerunRecovery(gateTestBranch, shortageRunID, evidence, false); begun || !reflect.DeepEqual(verdict, lifecycleVerdict{}) {
			t.Errorf("without = %+v (%t), want no recovery", verdict, begun)
		}
		if verdict, begun := capabilityObserver(t, with, log()).beginCIRerunRecovery(gateTestBranch, shortageRunID, evidence, false); !begun || verdict.Action != lifecycleAwait {
			t.Errorf("with = %+v (%t), want a recovery wait", verdict, begun)
		}
	})
	t.Run("an open window is left", func(t *testing.T) {
		repoReads = 0
		log := &spyEventLog{}
		observer, state := capabilityObserver(t, core, log), recovery
		verdict, handled := observer.observeCIRecovery(t.Context(), request, &state, evidence)
		if recorded := log.snapshot(); len(recorded) != 1 || recorded[0].Type != "ci.recovery.status_check" {
			t.Errorf("without: recorded %+v, want the status check that precedes the question", recorded)
		}
		if handled || !reflect.DeepEqual(verdict, lifecycleVerdict{}) || observer.ciRecoveryPR == nil || observer.ciRecoveryPR.Number != 17 || repoReads != 0 {
			t.Errorf("without = %+v (%t) with %+v after %d repository reads, want the pull request handed back", verdict, handled, observer.ciRecoveryPR, repoReads)
		}
		observer, state = capabilityObserver(t, with, &spyEventLog{}), recovery
		if verdict, handled := observer.observeCIRecovery(t.Context(), request, &state, evidence); !handled || verdict.Action != lifecycleAwait || state.LastRerunOutcome != "job-lookup-failed" || observer.ciRecoveryPR != nil {
			t.Errorf("with = %+v (%t), outcome %q, want the failed job lookup rescheduled", verdict, handled, state.LastRerunOutcome)
		}
	})
	t.Run("an unresolved intent stays scheduled", func(t *testing.T) {
		pending := *pr
		pending.StatusCheckRollup = "pending"
		core.PRs[gateTestBranch] = &pending
		for want, client := range map[string]github.Client{
			"earlier-outcome":                   core,
			"intent-reconciliation-unavailable": with,
		} {
			log, state := &spyEventLog{}, recovery
			state.MutationIntent = &ciRecoveryMutationIntent{
				ID: "intent", WorkflowRunID: "101", JobID: 111, JobName: "opencode-canary",
				WorkflowAttempt: 1, StartedUnixSeconds: capabilityNow.Add(-time.Minute).Unix(),
			}
			verdict, handled := capabilityObserver(t, client, log).observeCIRecovery(t.Context(), request, &state, evidence)
			if !handled || verdict.Action != lifecycleAwait {
				t.Fatalf("%s: verdict = %+v (%t), want a wait", want, verdict, handled)
			}
			next, ok := ciRecoveryFromEvidence(verdict.Evidence)
			if !ok || next.LastRerunOutcome != want || next.MutationIntent == nil || !next.Window.NextAttempt.Equal(capabilityNow.Add(ciRecoveryInterval)) {
				t.Errorf("recovery = %+v (%t), want outcome %s one interval later", next, ok, want)
			}
			if recorded := log.snapshot(); len(recorded) != 1 || recorded[0].Type != "ci.recovery.status_check" {
				t.Errorf("%s: recorded %+v, want the status check that precedes the question", want, recorded)
			}
		}
	})
}
