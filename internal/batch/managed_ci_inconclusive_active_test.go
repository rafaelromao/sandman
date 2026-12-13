package batch

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// cancelledSourceCI models the managed CI evidence behind issue #3088: the
// current head's workflow run 101 was cancelled when a newer run of the same
// workflow (102) started. Its jobs are cancelled without a classified failure
// and its quality gate failed only because a job it needs was cancelled. There
// is no runner shortage and no verified replacement.
func cancelledSourceCI(repository string, pullRequest int, headSHA string) (*github.CIFailedWorkflow, github.ManagedCIObservation) {
	gate := github.CIFailedCheck{
		Name: "quality-gate", DetailsURL: "https://github.com/" + repository + "/actions/runs/101/job/14",
	}
	source := github.ManagedCIExecution{
		Repository: repository, PullRequest: pullRequest, BaseRefName: "main", BaseSHA: "base-sha", HeadSHA: headSHA,
		WorkflowID: 273743359, Event: "pull_request", RunID: 101, RunNumber: 5715, Attempt: 1,
		Status: "completed", Conclusion: "cancelled",
	}
	jobs := []github.ManagedCIJobEvidence{
		{JobID: 10, RunID: 101, Attempt: 1, Name: "static-analysis", Status: "completed", Conclusion: "cancelled"},
		{JobID: 11, RunID: 101, Attempt: 1, Name: "opencode-canary", Status: "completed", Conclusion: "success"},
		{JobID: 12, RunID: 101, Attempt: 1, Name: "build (ubuntu-latest)", Status: "completed", Conclusion: "cancelled"},
		{JobID: 13, RunID: 101, Attempt: 1, Name: "security / security", Status: "completed", Conclusion: "cancelled"},
		{JobID: 14, RunID: 101, Attempt: 1, Name: gate.Name, Status: "completed", Conclusion: "failure"},
	}
	failures := []github.ManagedCIFailureEvidence{{
		JobID: 14, RunID: 101, Attempt: 1, CheckName: gate.Name, DetailsURL: gate.DetailsURL,
		Classification: github.ManagedCIDependentFailure,
		CausedByChecks: []string{"security"}, CausedByResults: []string{"cancelled"},
	}}
	workflow := &github.CIFailedWorkflow{RunID: "101", FailedChecks: []github.CIFailedCheck{gate}, CheckNames: []string{gate.Name}}
	return workflow, github.ManagedCIObservation{Source: source, SourceJobs: jobs, Failures: failures}
}

// cancelledSourcePR is the current-head PR while the newer run 102 still
// builds: the cancelled run's quality gate is not superseded yet, so the
// rollup is failure beside active checks.
func cancelledSourcePR(workflow *github.CIFailedWorkflow, active bool) *github.PR {
	pr := &github.PR{
		Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha",
		BaseRefName: "main", BaseRefOid: "base-sha", MergeStateStatus: "BLOCKED",
		StatusCheckRollup: "failure", CIExecutionID: "checks-a", CIFailedWorkflow: workflow,
	}
	if active {
		pr.CIHasActiveChecks = true
		pr.CIActiveWorkflowChecks = []github.CIWorkflowCheck{{
			Name: "build (ubuntu-latest)", DetailsURL: "https://github.com/owner/repo/actions/runs/102/job/21",
			Repository: "owner/repo", RunID: 102,
		}}
	}
	return pr
}

// observeCancelledSource runs one lifecycle observation of pr whose failed
// workflow has the given managed CI evidence.
func observeCancelledSource(t *testing.T, pr *github.PR, observation github.ManagedCIObservation, observeErr error, status *fakeGitHubStatus) lifecycleVerdict {
	t.Helper()
	client := &managedCILifecycleClient{
		fakeGitHubClient: &fakeGitHubClient{
			issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
			prs:    map[string]*github.PR{gateTestBranch: pr},
		},
		observation: observation, err: observeErr,
	}
	session := &runSession{
		issueNumber: 42, deps: runDeps{githubClient: client, errorLog: io.Discard, githubStatus: status},
		renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return time.Unix(7_000, 0).UTC() },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	return newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "run-cancelled-source", HostPathsReady: true, AttemptStatus: "success",
	})
}

// Issue #3088: managed CI evidence that was read but is inconclusive is no
// GitHub outage while current-head CI is still running. The Run waits on that
// CI at the ordinary cadence and judges the evidence again when it finishes.
func TestLifecycleObservation_InconclusiveFailureWaitsOnRunningCurrentHeadCI(t *testing.T) {
	workflow, observation := cancelledSourceCI("owner/repo", 17, "current-sha")
	pr := cancelledSourcePR(workflow, true)
	status := &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}}

	verdict := observeCancelledSource(t, pr, observation, nil, status)

	if verdict.Action != lifecycleAwait || verdict.Kind == lifecycleVerdictGitHubUnavailable ||
		verdict.Evidence["gate"] != string(lifecycleGatePending) {
		t.Fatalf("verdict = %s/%v, want the current-head CI wait", verdict.status(), verdict.Evidence)
	}
	for _, key := range []string{githubRecoveryKey, "lookup_error"} {
		if _, ok := verdict.Evidence[key]; ok {
			t.Fatalf("CI wait carries GitHub recovery evidence %q: %v", key, verdict.Evidence)
		}
	}
	if status.calls != 0 {
		t.Fatalf("githubstatus checks = %d, want none", status.calls)
	}
	if _, ok := verdict.Evidence["ci_wait"].(map[string]any); !ok {
		t.Fatalf("CI wait has no current-head ci_wait registration: %v", verdict.Evidence)
	}
	if _, ok := verdict.Evidence[ciRecoveryPrerequisiteKey]; !ok {
		t.Fatalf("CI wait lost the failed workflow's recovery prerequisite: %v", verdict.Evidence)
	}

	request, eligible := managedCIRequestForPR(pr, "current-sha", "owner/repo")
	if !eligible {
		t.Fatal("the cancelled-source pull request is not eligible for managed CI observation")
	}
	if got := classifyManagedCIFailureObservation("owner/repo", request, observation, nil); !got.Unknown || got.ReadFailed {
		t.Fatalf("classification = %+v, want inconclusive evidence from a successful read", got)
	}
}

// Only inconclusive evidence from a successful read waits on running CI. With
// no running CI, a failed read, or branch-owned work first in line, the
// existing outcomes stand.
func TestLifecycleObservation_InconclusiveFailureGuards(t *testing.T) {
	tests := []struct {
		name       string
		active     bool
		mergeState string
		observeErr error
		check      func(*testing.T, lifecycleVerdict)
	}{
		{
			name: "no running CI keeps the inconclusive GitHub wait",
			check: func(t *testing.T, verdict lifecycleVerdict) {
				if verdict.Kind != lifecycleVerdictGitHubUnavailable || verdict.Evidence["lookup_error"] != managedCIInconclusiveLookupError {
					t.Fatalf("verdict = %s/%v, want a managed-ci-inconclusive GitHub wait", verdict.status(), verdict.Evidence)
				}
			},
		},
		{
			name: "a failed read waits for GitHub even with running CI", active: true,
			observeErr: errors.New("list workflow jobs: HTTP 502"),
			check: func(t *testing.T, verdict lifecycleVerdict) {
				if verdict.Kind != lifecycleVerdictGitHubUnavailable || verdict.Evidence["lookup_error"] != managedCIReadFailedLookupError {
					t.Fatalf("verdict = %s/%v, want a managed-ci-read-failed GitHub wait", verdict.status(), verdict.Evidence)
				}
			},
		},
		{
			name: "a merge conflict is repaired first", active: true, mergeState: "DIRTY",
			check: func(t *testing.T, verdict lifecycleVerdict) {
				if verdict.Action != lifecycleResume || verdict.Evidence["reason"] != "MERGE_CONFLICT" {
					t.Fatalf("verdict = %s/%v, want MERGE_CONFLICT remediation", verdict.status(), verdict.Evidence)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workflow, observation := cancelledSourceCI("owner/repo", 17, "current-sha")
			pr := cancelledSourcePR(workflow, test.active)
			if test.mergeState != "" {
				pr.MergeStateStatus = test.mergeState
			}
			test.check(t, observeCancelledSource(t, pr, observation, test.observeErr, &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}}))
		})
	}
}

// Runner-shortage recovery keeps owning an inconclusive shortage while CI
// runs, whether the shortage is observed now or inherited from a
// predecessor Run whose rerun request may have been committed.
func TestShortageRecovery_InconclusiveShortageWithRunningCIStaysInRecovery(t *testing.T) {
	activate := func(pr *github.PR) {
		pr.CIHasActiveChecks = true
		pr.CIActiveWorkflowChecks = []github.CIWorkflowCheck{{
			Name: "build (macos-latest)", DetailsURL: "https://github.com/owner/repo/actions/runs/102/job/31",
			Repository: "owner/repo", RunID: 102,
		}}
	}
	t.Run("observed shortage with contradictory replacement identity", func(t *testing.T) {
		observation := shortageObservation(1)
		observation.Replacement = shortageReplacement(2, "queued", "")
		observation.Replacement.BaseRefName = "release"
		h := newShortageHarness(t, observation, github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
		activate(h.client.prs[gateTestBranch])

		verdict := h.observe(t, lifecycleObservationRequest{})

		if _, ok := ciShortageRecoveryFromEvidence(verdict.Evidence); !ok {
			t.Fatalf("verdict = %s/%v, want runner-shortage recovery to own the inconclusive shortage", verdict.status(), verdict.Evidence)
		}
	})
	t.Run("predecessor intent with inconclusive current evidence", func(t *testing.T) {
		h := newShortageHarness(t, shortageObservation(1),
			github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"})
		h.persist(t, h.observe(t, lifecycleObservationRequest{}))
		h.now = h.now.Add(10 * time.Minute)
		h.runID = "run-shortage-continued"
		if err := h.log.Log(events.Event{Type: "run.continued", Timestamp: h.now, RunID: h.runID, Issue: 42,
			Payload: map[string]any{"branch": gateTestBranch, "previous_run_id": shortageRunID}}); err != nil {
			t.Fatal(err)
		}
		inconclusive := shortageObservation(1)
		inconclusive.Failures[0].Classification = "unrecognized"
		h.client.observation = inconclusive
		activate(h.client.prs[gateTestBranch])

		verdict := h.observe(t, lifecycleObservationRequest{})

		if _, ok := ciShortageRecoveryFromEvidence(verdict.Evidence); !ok {
			t.Fatalf("verdict = %s/%v, want the predecessor's shortage window, not a plain CI wait", verdict.status(), verdict.Evidence)
		}
	})
}

// A diagnosed rerun of the still-running failed workflow keeps its runtime
// prerequisite wait ahead of the inconclusive-evidence wait.
func TestLifecycleObservation_InconclusiveFailureKeepsCIRerunPrerequisiteWait(t *testing.T) {
	workflow, observation := cancelledSourceCI("owner/repo", 17, "current-sha")
	observation.Source.Status, observation.Source.Conclusion = "in_progress", ""
	observation.SourceJobs[2].Status, observation.SourceJobs[2].Conclusion = "in_progress", ""
	pr := cancelledSourcePR(workflow, true)
	pr.CIActiveFailedWorkflowRunID = "101"
	pr.CIActiveFailedWorkflowRunFailedChecks = workflow.FailedChecks
	pr.CIActiveFailedWorkflowRunFailedCheckNames = []string{"quality-gate"}
	pr.CIActiveFailedWorkflowRunCheckNames = []string{"build (ubuntu-latest)", "quality-gate"}
	client := &managedCILifecycleClient{
		fakeGitHubClient: &fakeGitHubClient{
			issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
			prs:    map[string]*github.PR{gateTestBranch: pr},
		},
		observation: observation,
	}
	session := &runSession{
		issueNumber: 42, deps: runDeps{githubClient: client, eventLog: &spyEventLog{}, errorLog: io.Discard},
		opts: runSessionOptions{
			now:         func() time.Time { return time.Unix(7_100, 0).UTC() },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	request := lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "run-inconclusive-rerun", HostPathsReady: true,
		AttemptStatus: "success", AfterAgentAttempt: true,
		CIRerunAction: captureCIRerunActionFromOpenCodeToolEvent(t,
			`sh "$HOME/.agents/skills/sandman/implement/ci-rerun-v1.sh" --repository owner/repo --pull-request 17 --head-sha current-sha --tested-sha tested-merge-sha --run-id 101 --job-id 987654321 --diagnosis transient-provider-timeout`,
			`{"protocol":"ci-rerun/v1","state":"waiting","reason":"workflow-still-running","repository":"owner/repo","pull_request":17,"source_head_sha":"current-sha","tested_sha":"tested-merge-sha","diagnosis":"transient-provider-timeout","run_id":"101","job_id":"987654321","job_name":"quality-gate","observed_attempt":1}`),
	}
	if request.CIRerunAction == nil {
		t.Fatal("structured helper tool result was not captured")
	}

	verdict := newLifecycleObserver(session).Observe(t.Context(), request)

	prerequisite, ok := verdict.Evidence[ciRerunPrerequisiteKey].(map[string]any)
	if verdict.Action != lifecycleAwait || !ok || prerequisite["workflow_run_id"] != "101" {
		t.Fatalf("verdict = %s/%v, want the runtime ci-rerun prerequisite wait", verdict.status(), verdict.Evidence)
	}
}
