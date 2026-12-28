package batch

import (
	"io"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// issue3083CI models the managed CI evidence behind issue #3086 (PR #3083): a
// complete, finished current-head workflow whose build failed without an
// explained cause and whose quality gate failed because of it, with no
// runner shortage and no replacement. The dependent cause names the workflow
// job key, which does not match the job's display name.
func issue3083CI(repository string, pullRequest int, headSHA string) (*github.CIFailedWorkflow, github.ManagedCIObservation) {
	failed := failedCIChecks("101", "build (ubuntu-latest)", "quality-gate")
	source := github.ManagedCIExecution{
		Repository: repository, PullRequest: pullRequest, BaseRefName: "main", BaseSHA: "base-sha", HeadSHA: headSHA,
		WorkflowID: 273743359, Event: "pull_request", RunID: 101, RunNumber: 5705, Attempt: 1,
		Status: "completed", Conclusion: "failure",
	}
	jobs := []github.ManagedCIJobEvidence{
		{JobID: 10, RunID: 101, Attempt: 1, Name: "static-analysis", Status: "completed", Conclusion: "success"},
		{JobID: 11, RunID: 101, Attempt: 1, Name: failed[0].Name, Status: "completed", Conclusion: "failure"},
		{JobID: 12, RunID: 101, Attempt: 1, Name: failed[1].Name, Status: "completed", Conclusion: "failure"},
	}
	failures := []github.ManagedCIFailureEvidence{
		{
			JobID: 11, RunID: 101, Attempt: 1, CheckName: failed[0].Name, DetailsURL: failed[0].DetailsURL,
			Classification: github.ManagedCIUnexplainedFailure,
		},
		{
			JobID: 12, RunID: 101, Attempt: 1, CheckName: failed[1].Name, DetailsURL: failed[1].DetailsURL,
			Classification: github.ManagedCIDependentFailure,
			CausedByChecks: []string{"build-linux"}, CausedByResults: []string{"failure"},
		},
	}
	workflow := &github.CIFailedWorkflow{
		RunID: "101", FailedChecks: failed, CheckNames: []string{failed[0].Name, failed[1].Name},
	}
	return workflow, github.ManagedCIObservation{Source: source, SourceJobs: jobs, Failures: failures}
}

func issue3083PR(workflow *github.CIFailedWorkflow) *github.PR {
	return &github.PR{
		Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha",
		BaseRefName: "main", BaseRefOid: "base-sha",
		StatusCheckRollup: "failure", CIExecutionID: "failed-checks", CIFailedWorkflow: workflow,
	}
}

// observeManagedCIEvidence runs one lifecycle observation of an open PR whose
// current-head workflow failed with the given managed CI evidence.
func observeManagedCIEvidence(t *testing.T, workflow *github.CIFailedWorkflow, observation github.ManagedCIObservation, status *fakeGitHubStatus) lifecycleVerdict {
	t.Helper()
	client := &managedCILifecycleClient{
		fakeGitHubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
			PRs:    map[string]*github.PR{gateTestBranch: issue3083PR(workflow)},
		},
		observation: observation,
	}
	session := &runSession{
		issueNumber: 42, deps: runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard, githubStatus: status},
		renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return time.Unix(6_000, 0).UTC() },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	return newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "run-issue-3083", HostPathsReady: true, AttemptStatus: "success",
	})
}

// Issue #3086: a complete managed CI read whose failures are unexplained, or
// dependent on an unexplained failure, is an ordinary CI failure the
// implementor repairs. GitHub answered every read, so the Run must not wait
// for GitHub to recover: the finished workflow would give the same verdict on
// every retry until the 24-hour bound.
func TestLifecycleObservation_UnexplainedFailureRepairsInsteadOfWaiting(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*github.CIFailedWorkflow, *github.ManagedCIObservation)
	}{
		{name: "unexplained build failure with a dependent quality gate"},
		{
			name: "sole unexplained failure",
			mutate: func(workflow *github.CIFailedWorkflow, observation *github.ManagedCIObservation) {
				workflow.FailedChecks, workflow.CheckNames = workflow.FailedChecks[:1], workflow.CheckNames[:1]
				observation.SourceJobs = observation.SourceJobs[:2]
				observation.Failures = observation.Failures[:1]
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workflow, observation := issue3083CI("owner/repo", 17, "current-sha")
			if test.mutate != nil {
				test.mutate(workflow, &observation)
			}
			status := &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}}
			verdict := observeManagedCIEvidence(t, workflow, observation, status)
			if verdict.Action != lifecycleResume || verdict.Kind == lifecycleVerdictGitHubUnavailable ||
				verdict.Evidence["gate"] != "ci-failure" || verdict.Evidence["reason"] != "CI_FAILURE" {
				t.Fatalf("verdict = %s/%v, want an ordinary CI_FAILURE repair", verdict.status(), verdict.Evidence)
			}
			if _, ok := verdict.Evidence[githubRecoveryKey]; ok {
				t.Fatalf("repair opened a GitHub recovery window: %v", verdict.Evidence)
			}
			if status.calls != 0 {
				t.Fatalf("githubstatus checks = %d, want none: every GitHub read succeeded", status.calls)
			}
			request, eligible := managedCIRequestForPR(issue3083PR(workflow), "current-sha", "owner/repo")
			if !eligible {
				t.Fatal("the pull request is not eligible for managed CI observation")
			}
			if got := classifyManagedCIFailureObservation("owner/repo", request, observation, nil); got.Unknown || got.IndependentFailure {
				t.Fatalf("classification = %+v, want a conclusive observation without an independent failure", got)
			}
		})
	}
}

// A Run that an earlier binary parked on github-unavailable for the #3083
// evidence leaves the wait at its next scheduled attempt: before it nothing is
// read; at it one githubstatus check runs and the live decision resumes
// ordinary CI repair for the same Run without recording another GitHub wait.
func TestGitHubRecovery_LegacyUnexplainedCIWaitResumesRepairAtNextAttempt(t *testing.T) {
	started := time.Unix(1_800_000_000, 0).UTC()
	runID := "run-legacy-3083"
	workflow, observation := issue3083CI("owner/repo", 17, "current-sha")
	lookups := 0
	client := &managedCILifecycleClient{
		fakeGitHubClient: &fakeGitHubClient{
			Issues:           map[int]*github.Issue{42: {Number: 42, State: "open"}},
			PRs:              map[string]*github.PR{gateTestBranch: issue3083PR(workflow)},
			OnFindPRByBranch: func() { lookups++ },
		},
		observation: observation,
	}
	status := &fakeGitHubStatus{report: github.StatusReport{Indicator: "none", Description: "All Systems Operational"}}
	window := map[string]any{
		"protocol":                    githubRecoveryProtocol,
		"window_started_unix_seconds": started.Unix(),
		"next_attempt_unix_seconds":   started.Add(10 * time.Minute).Unix(),
		"bound_unix_seconds":          started.Add(24 * time.Hour).Unix(),
		"lookup_attempts":             1,
		"lookup_error":                "lookup-failed",
		"status_checks":               0,
	}
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: runID, Issue: 42, Timestamp: started.Add(-time.Hour), Payload: map[string]any{"branch": gateTestBranch}},
		{Type: "run.await", RunID: runID, Issue: 42, Timestamp: started, Payload: map[string]any{
			"await": true, "await_reason": string(gateGitHubUnavailable), "gate": string(gateGitHubUnavailable),
			"reason": string(githubUnavailableReason), "lookup_error": "lookup-failed", "branch": gateTestBranch,
			githubRecoveryKey: window,
		}},
	}}
	observe := func(now time.Time) lifecycleVerdict {
		session := &runSession{
			issueNumber: 42, issueState: "open", runID: runID, baseBranch: "main",
			deps:      runDeps{github: resolveGitHubRoles(client), eventLog: log, errorLog: io.Discard, githubStatus: status},
			renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
			opts: runSessionOptions{
				now:         func() time.Time { return now },
				currentHead: func(string) (string, error) { return "current-sha", nil },
			},
		}
		return newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
			WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: runID, HostPathsReady: true, AttemptStatus: "success",
		})
	}

	early := observe(started.Add(10*time.Minute - time.Second))
	if early.Action != lifecycleAwait || early.Evidence["gate"] != string(gateGitHubUnavailable) {
		t.Fatalf("early verdict = %s/%v, want the github-unavailable wait kept", early.status(), early.Evidence)
	}
	if lookups != 0 || len(client.requests) != 0 || status.calls != 0 {
		t.Fatalf("before the next attempt: PR lookups=%d managed CI reads=%d status checks=%d, want none",
			lookups, len(client.requests), status.calls)
	}

	due := observe(started.Add(10 * time.Minute))
	if due.Action != lifecycleResume || due.Kind == lifecycleVerdictGitHubUnavailable ||
		due.Evidence["gate"] != "ci-failure" || due.Evidence["reason"] != "CI_FAILURE" {
		t.Fatalf("due verdict = %s/%v, want ordinary CI_FAILURE repair", due.status(), due.Evidence)
	}
	if status.calls != 1 {
		t.Fatalf("status checks = %d, want exactly one gating the scheduled attempt", status.calls)
	}
	waits := 0
	for _, event := range log.events {
		if event.Type == "run.await" {
			waits++
		}
		if event.RunID != runID {
			t.Fatalf("observation recorded an event for another Run: %+v", event)
		}
	}
	if waits != 1 {
		t.Fatalf("run.await events = %d, want only the legacy wait", waits)
	}
}

// The #3086 rule only covers complete evidence with an unexplained failure.
// An incomplete inventory, or a dependent failure with no unexplained failure
// beside it, stays inconclusive and keeps waiting for GitHub.
func TestLifecycleObservation_IncompleteOrUnattributedDependentEvidenceKeepsWaiting(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*github.CIFailedWorkflow, *github.ManagedCIObservation)
	}{
		{
			name: "a source job is still running",
			mutate: func(_ *github.CIFailedWorkflow, observation *github.ManagedCIObservation) {
				observation.SourceJobs[0].Status, observation.SourceJobs[0].Conclusion = "in_progress", ""
			},
		},
		{
			name: "a failed source job has no classified failure",
			mutate: func(_ *github.CIFailedWorkflow, observation *github.ManagedCIObservation) {
				observation.SourceJobs[0].Conclusion = "failure"
			},
		},
		{
			name: "dependent-only failure whose cause resolves to a passing job",
			mutate: func(workflow *github.CIFailedWorkflow, observation *github.ManagedCIObservation) {
				workflow.FailedChecks = workflow.FailedChecks[1:]
				workflow.CheckNames = workflow.CheckNames[1:]
				observation.SourceJobs[1].Conclusion = "success"
				observation.Failures = observation.Failures[1:]
				observation.Failures[0].CausedByChecks = []string{"build (ubuntu-latest)"}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workflow, observation := issue3083CI("owner/repo", 17, "current-sha")
			test.mutate(workflow, &observation)
			verdict := observeManagedCIEvidence(t, workflow, observation, &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}})
			if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != string(gateGitHubUnavailable) {
				t.Fatalf("verdict = %s/%v, want a github-unavailable wait", verdict.status(), verdict.Evidence)
			}
			request, _ := managedCIRequestForPR(issue3083PR(workflow), "current-sha", "owner/repo")
			if got := classifyManagedCIFailureObservation("owner/repo", request, observation, nil); !got.Unknown {
				t.Fatalf("classification = %+v, want an inconclusive observation", got)
			}
		})
	}
}
