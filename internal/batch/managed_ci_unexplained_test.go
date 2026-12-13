package batch

import (
	"io"
	"testing"
	"time"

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

// Issue #3086: a complete managed CI read whose failures are unexplained, or
// dependent on an unexplained failure, is an ordinary CI failure the
// implementor repairs. GitHub answered every read, so the Run must not wait
// for GitHub to recover: the finished workflow would give the same verdict on
// every retry until the 24-hour bound.
func TestLifecycleObservation_UnexplainedFailureWithDependentGateRepairsInsteadOfWaiting(t *testing.T) {
	now := time.Unix(6_000, 0).UTC()
	workflow, observation := issue3083CI("owner/repo", 17, "current-sha")
	pr := issue3083PR(workflow)
	client := &managedCILifecycleClient{
		fakeGitHubClient: &fakeGitHubClient{
			issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
			prs:    map[string]*github.PR{gateTestBranch: pr},
		},
		observation: observation,
	}
	status := &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}}
	session := &runSession{
		issueNumber: 42, deps: runDeps{githubClient: client, errorLog: io.Discard, githubStatus: status},
		renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "run-issue-3083", HostPathsReady: true, AttemptStatus: "success",
	})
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

	request, eligible := managedCIRequestForPR(pr, "current-sha", "owner/repo")
	if !eligible {
		t.Fatal("the #3083 pull request is not eligible for managed CI observation")
	}
	if got := classifyManagedCIFailureObservation("owner/repo", request, observation, nil); got.Unknown || got.IndependentFailure {
		t.Fatalf("classification = %+v, want a conclusive observation without an independent failure", got)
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
			pr := issue3083PR(workflow)
			client := &managedCILifecycleClient{
				fakeGitHubClient: &fakeGitHubClient{
					issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
					prs:    map[string]*github.PR{gateTestBranch: pr},
				},
				observation: observation,
			}
			session := &runSession{
				issueNumber: 42, deps: runDeps{githubClient: client, errorLog: io.Discard},
				renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
				opts: runSessionOptions{
					now:         func() time.Time { return time.Unix(6_100, 0).UTC() },
					currentHead: func(string) (string, error) { return "current-sha", nil },
				},
			}
			verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
				WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "run-incomplete-3083", HostPathsReady: true, AttemptStatus: "success",
			})
			if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != gateGitHubUnavailable {
				t.Fatalf("verdict = %s/%v, want a github-unavailable wait", verdict.status(), verdict.Evidence)
			}
			request, _ := managedCIRequestForPR(pr, "current-sha", "owner/repo")
			if got := classifyManagedCIFailureObservation("owner/repo", request, observation, nil); !got.Unknown {
				t.Fatalf("classification = %+v, want an inconclusive observation", got)
			}
		})
	}
}
