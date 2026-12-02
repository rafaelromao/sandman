package batch

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// shortageRerunClient is a managed-CI client with the runner-shortage rerun
// capability. Each rerun call returns the next scripted result.
type shortageRerunClient struct {
	*managedCILifecycleClient
	results []github.ManagedCIRerunResult
	reruns  []github.ManagedCIExecution
}

func (c *shortageRerunClient) RerunFailedManagedCIJobs(
	_ context.Context, source github.ManagedCIExecution,
) github.ManagedCIRerunResult {
	c.reruns = append(c.reruns, source)
	if len(c.results) == 0 {
		return github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "unscripted"}
	}
	result := c.results[0]
	c.results = c.results[1:]
	return result
}

const shortageRunID = "run-shortage"

func shortageSource(attempt int) github.ManagedCIExecution {
	return github.ManagedCIExecution{
		Repository: "owner/repo", PullRequest: 17, BaseRefName: "main", BaseSHA: "base-sha", HeadSHA: "current-sha",
		WorkflowID: 273743359, Event: "pull_request", RunID: 101, RunNumber: 5288, Attempt: attempt,
		Status: "completed", Conclusion: "failure",
	}
}

func shortageFailedChecks() []github.CIFailedCheck {
	return []github.CIFailedCheck{
		{Name: "build (macos-latest)", DetailsURL: "https://github.com/owner/repo/actions/runs/101/job/11"},
		{Name: "CI / quality-gate", DetailsURL: "https://github.com/owner/repo/actions/runs/101/job/12"},
	}
}

// shortageObservation is the incident: a never-started macOS job and the
// quality gate that depended on it, with no replacement execution.
func shortageObservation(attempt int) github.ManagedCIObservation {
	checks := shortageFailedChecks()
	return github.ManagedCIObservation{
		Source: shortageSource(attempt),
		SourceJobs: []github.ManagedCIJobEvidence{
			{JobID: 11, RunID: 101, Attempt: attempt, Name: "build (macos-latest)", Status: "completed", Conclusion: "cancelled"},
			{JobID: 12, RunID: 101, Attempt: attempt, Name: "CI / quality-gate", Status: "completed", Conclusion: "failure"},
		},
		Failures: []github.ManagedCIFailureEvidence{
			{
				JobID: 11, RunID: 101, Attempt: attempt, CheckName: "build (macos-latest)",
				DetailsURL: checks[0].DetailsURL, Classification: github.ManagedCIRunnerShortage,
			},
			{
				JobID: 12, RunID: 101, Attempt: attempt, CheckName: "CI / quality-gate",
				DetailsURL: checks[1].DetailsURL, Classification: github.ManagedCIDependentFailure,
				CausedByChecks: []string{"build (macos-latest)"}, CausedByResults: []string{"cancelled"},
			},
		},
	}
}

func shortagePR() *github.PR {
	return &github.PR{
		Number: 17, State: "open", Body: "Closes #42", HeadRefOid: "current-sha", BaseRefName: "main",
		BaseRefOid: "base-sha", StatusCheckRollup: "failure", CIExecutionID: "failed-checks",
		MergeStateStatus: "BLOCKED",
		CIFailedWorkflow: &github.CIFailedWorkflow{
			RunID: "101", FailedChecks: shortageFailedChecks(),
			CheckNames: []string{"build (macos-latest)", "CI / quality-gate"},
		},
	}
}

type shortageHarness struct {
	now    time.Time
	client *shortageRerunClient
	log    *spyEventLog
}

func newShortageHarness(t *testing.T, observation github.ManagedCIObservation, results ...github.ManagedCIRerunResult) *shortageHarness {
	t.Helper()
	h := &shortageHarness{
		now: time.Unix(10_000, 0).UTC(),
		client: &shortageRerunClient{
			managedCILifecycleClient: &managedCILifecycleClient{
				fakeGitHubClient: &fakeGitHubClient{
					issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
					prs:    map[string]*github.PR{gateTestBranch: shortagePR()},
				},
				observation: observation,
			},
			results: results,
		},
		log: &spyEventLog{},
	}
	if err := h.log.Log(events.Event{
		Type: "run.started", Timestamp: h.now.Add(-time.Hour), RunID: shortageRunID, Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch},
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *shortageHarness) observe(t *testing.T, request lifecycleObservationRequest) lifecycleVerdict {
	t.Helper()
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{githubClient: h.client, eventLog: h.log, errorLog: io.Discard},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return h.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	if request.WorkDir == "" {
		request.WorkDir = t.TempDir()
	}
	request.Branch, request.RunID, request.HostPathsReady = gateTestBranch, shortageRunID, true
	if request.AttemptStatus == "" {
		request.AttemptStatus = "success"
	}
	return newLifecycleObserver(session).Observe(t.Context(), request)
}

func (h *shortageHarness) eventTypes() []string {
	var types []string
	for _, event := range h.log.events {
		types = append(types, event.Type)
	}
	return types
}

func TestShortageRecovery_IncidentReRunsFailedJobsInsteadOfRepair(t *testing.T) {
	replacement := shortageSource(2)
	replacement.Status, replacement.Conclusion = "queued", ""
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
		Outcome: github.ManagedCIRerunConfirmed, Replacement: &replacement,
	})

	verdict := h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true})

	if verdict.Action != lifecycleAwait || stringEvidence(verdict.Evidence, "gate") != ciShortageRecoveryGate {
		t.Fatalf("verdict = %+v, want a runtime-owned ci-shortage-recovery wait", verdict)
	}
	if verdict.ciRepairRequired || verdict.ImplementorWork {
		t.Fatalf("shortage recovery spent implementor work: %+v", verdict)
	}
	if len(h.client.reruns) != 1 || h.client.reruns[0] != shortageSource(1) {
		t.Fatalf("reruns = %+v, want exactly one request for the source attempt", h.client.reruns)
	}
	types := h.eventTypes()
	want := []string{"run.started", ciShortageWindowEvent, ciShortageStatusEvent, ciShortageIntentEvent, ciShortageOutcomeEvent}
	if len(types) != len(want) {
		t.Fatalf("events = %v, want %v", types, want)
	}
	for index := range want {
		if types[index] != want[index] {
			t.Fatalf("events = %v, want %v", types, want)
		}
	}
	state, ok := verdict.Evidence[ciShortageRecoveryKey].(map[string]any)
	if !ok || state["last_rerun_outcome"] != string(github.ManagedCIRerunConfirmed) {
		t.Fatalf("recovery evidence = %#v, want the confirmed rerun outcome", verdict.Evidence[ciShortageRecoveryKey])
	}
	next, ok := ciRecoveryNextAttempt(verdict.Evidence)
	if !ok || next.Sub(h.now) != managedObservationInterval {
		t.Fatalf("next observation = %v (%t), want the 30-second replacement cadence", next, ok)
	}
	if _, deadline, ok := ciRecoveryOperation(verdict.Evidence); !ok || !deadline.Equal(h.now.Add(24*time.Hour)) {
		t.Fatalf("operation deadline = %v (%t), want the 24-hour window bound", deadline, ok)
	}
}
