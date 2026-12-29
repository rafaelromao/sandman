package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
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
	// revalidation, when set, answers every managed-CI read after the first
	// of an observation, modelling a change just before the request.
	revalidation      *github.ManagedCIObservation
	retainedFinished  bool
	replacementLookup *github.ManagedCIExecution
	replacementErr    error
	prIdentity        *github.ManagedCIPullRequestIdentity
	refreshErr        error
	onRerun           func()
}

func (c *shortageRerunClient) FetchManagedCIPullRequestIdentity(context.Context, int) (github.ManagedCIPullRequestIdentity, error) {
	if c.prIdentity == nil {
		return github.ManagedCIPullRequestIdentity{}, errors.New("PR identity unavailable")
	}
	return *c.prIdentity, nil
}

func (c *shortageRerunClient) FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error) {
	return c.replacementLookup, c.replacementErr
}

func TestShortageRecovery_ReentryBeforeAwait(t *testing.T) {
	for _, mode := range []string{"lookup-failed", "continuation", "refused"} {
		t.Run(mode, func(t *testing.T) {
			outcome := github.ManagedCIRerunAmbiguous
			if mode == "refused" {
				outcome = github.ManagedCIRerunRefused
			}
			h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: outcome, Cause: "recorded cause"})
			start := h.now
			h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true})
			h.now = start.Add(time.Minute)
			switch mode {
			case "lookup-failed":
				delete(h.client.PRs, gateTestBranch)
			case "continuation":
				h.runID = "continued"
				if err := h.log.Log(events.Event{Type: "run.continued", RunID: h.runID, Issue: 42,
					Payload: map[string]any{"previous_run_id": shortageRunID}}); err != nil {
					t.Fatal(err)
				}
				pr := h.client.PRs[gateTestBranch]
				pr.CIFailedWorkflow, pr.StatusCheckRollup = nil, ""
				h.client.replacementErr = errors.New("lookup unavailable")
				start = h.now
			}
			verdict := h.observe(t, lifecycleObservationRequest{})
			if len(h.client.reruns) != 1 {
				t.Fatalf("re-entry replayed request: %v", h.client.reruns)
			}
			if mode == "refused" {
				if verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(ciRerunRefusedReason) ||
					verdict.Evidence["refusal_cause"] != "recorded cause" {
					t.Fatalf("want recorded refusal, got %+v", verdict)
				}
				return
			}
			_, deadline, ok := ciRecoveryOperation(verdict.Evidence)
			if verdict.Action != lifecycleAwait || !ok || !deadline.Equal(start.Add(24*time.Hour)) {
				t.Fatalf("want bounded shortage wait, got %+v (deadline %v)", verdict, deadline)
			}
		})
	}
}

func (c *shortageRerunClient) ObserveManagedCI(ctx context.Context, request github.ManagedCIRequest) (github.ManagedCIObservation, error) {
	observation, err := c.managedCILifecycleClient.ObserveManagedCI(ctx, request)
	if c.revalidation != nil && len(c.requests) > 1 {
		return *c.revalidation, nil
	}
	return observation, err
}

// RefreshManagedCIExecution reports a retained execution as completed once
// the test marks it finished; DiagnoseManagedCIExecutionFailure then finds the
// same hosted-runner shortage on it.
func (c *shortageRerunClient) RefreshManagedCIExecution(
	_ context.Context, execution github.ManagedCIExecution,
) (github.ManagedCIExecution, error) {
	if c.refreshErr != nil {
		return github.ManagedCIExecution{}, c.refreshErr
	}
	if c.retainedFinished {
		execution.Status, execution.Conclusion = "completed", "failure"
	}
	return execution, nil
}

func (c *shortageRerunClient) DiagnoseManagedCIExecutionFailure(
	_ context.Context, execution github.ManagedCIExecution,
) ([]github.ManagedCIFailureEvidence, error) {
	return []github.ManagedCIFailureEvidence{{
		JobID: 21, RunID: execution.RunID, Attempt: execution.Attempt, CheckName: "build (macos-latest)",
		DetailsURL:     "https://github.com/owner/repo/actions/runs/101/job/21",
		Classification: github.ManagedCIRunnerShortage,
	}}, nil
}

// unreachableStatus models githubstatus.com being unreachable.
type unreachableStatus struct{ checks int }

func (s *unreachableStatus) GitHubStatus(context.Context) (github.StatusReport, error) {
	s.checks++
	return github.StatusReport{}, errors.New("dial tcp: connection refused")
}

// outageStatus reports a GitHub Actions outage on githubstatus.com.
type outageStatus struct{ checks int }

func (s *outageStatus) GitHubStatus(context.Context) (github.StatusReport, error) {
	s.checks++
	return github.StatusReport{Outage: true, Description: "Actions degraded", Components: []string{"Actions"}}, nil
}

func (c *shortageRerunClient) RerunFailedManagedCIJobs(
	_ context.Context, source github.ManagedCIExecution,
) github.ManagedCIRerunResult {
	c.reruns = append(c.reruns, source)
	if c.onRerun != nil {
		c.onRerun()
	}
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
	status github.StatusChecker
	runID  string
}

func newShortageHarness(t *testing.T, observation github.ManagedCIObservation, results ...github.ManagedCIRerunResult) *shortageHarness {
	t.Helper()
	h := &shortageHarness{
		now: time.Unix(10_000, 0).UTC(),
		client: &shortageRerunClient{
			managedCILifecycleClient: &managedCILifecycleClient{
				fakeGitHubClient: &fakeGitHubClient{
					Issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
					PRs:    map[string]*github.PR{gateTestBranch: shortagePR()},
				},
				observation: observation,
			},
			results: results,
		},
		log:   &spyEventLog{},
		runID: shortageRunID,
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
		deps:        runDeps{github: resolveGitHubRoles(h.client), eventLog: h.log, errorLog: io.Discard, githubStatus: h.status},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return h.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	if request.WorkDir == "" {
		request.WorkDir = t.TempDir()
	}
	request.Branch, request.RunID, request.HostPathsReady = gateTestBranch, h.runID, true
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

	if verdict.Action != lifecycleAwait || stringEvidence(verdict.Evidence, "gate") != string(ciShortageRecoveryGate) {
		t.Fatalf("verdict = %+v, want a runtime-owned ci-shortage-recovery wait", verdict)
	}
	if verdict.ciRepairRequired || verdict.ImplementorWork {
		t.Fatalf("shortage recovery spent implementor work: %+v", verdict)
	}
	if len(h.client.reruns) != 1 || h.client.reruns[0] != shortageSource(1) {
		t.Fatalf("reruns = %+v, want exactly one request for the source attempt", h.client.reruns)
	}
	types := h.eventTypes()
	want := []string{
		"run.started", "ci.shortage_recovery.window_opened", "ci.shortage_recovery.status_check",
		"ci.shortage_recovery.rerun_intent", "ci.shortage_recovery.rerun_outcome",
	}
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

func (h *shortageHarness) persist(t *testing.T, verdict lifecycleVerdict) {
	t.Helper()
	if verdict.Action != lifecycleAwait {
		return
	}
	payload := cloneLifecycleExtras(verdict.Evidence)
	payload["await"], payload["branch"] = true, gateTestBranch
	if err := h.log.Log(events.Event{Type: "run.await", Timestamp: h.now, RunID: h.runID, Issue: 42, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func shortageFailure(jobID int64, attempt int, name string, classification github.ManagedCIFailureClassification, conclusion string) (github.ManagedCIFailureEvidence, github.ManagedCIJobEvidence) {
	return github.ManagedCIFailureEvidence{
			JobID: jobID, RunID: 101, Attempt: attempt, CheckName: name,
			DetailsURL:     "https://github.com/owner/repo/actions/runs/101/job/" + strconv.FormatInt(jobID, 10),
			Classification: classification,
		}, github.ManagedCIJobEvidence{
			JobID: jobID, RunID: 101, Attempt: attempt, Name: name, Status: "completed", Conclusion: conclusion,
		}
}

func TestShortageRecovery_RequestScope(t *testing.T) {
	tests := []struct {
		name       string
		second     github.ManagedCIFailureClassification
		conclusion string
		wantReruns int
		wantRepair bool
	}{
		{name: "two shortage jobs retry in one request", second: github.ManagedCIRunnerShortage, conclusion: "cancelled", wantReruns: 1},
		{name: "an unexplained failure does not veto the request", second: github.ManagedCIUnexplainedFailure, conclusion: "failure", wantReruns: 1},
		{name: "a confirmed test failure routes to repair", second: github.ManagedCIConfirmedCodeTestFailure, conclusion: "failure", wantRepair: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first, firstJob := shortageFailure(11, 1, "build (macos-latest)", github.ManagedCIRunnerShortage, "cancelled")
			second, secondJob := shortageFailure(13, 1, "build (windows-latest)", test.second, test.conclusion)
			observation := github.ManagedCIObservation{
				Source:     shortageSource(1),
				SourceJobs: []github.ManagedCIJobEvidence{firstJob, secondJob},
				Failures:   []github.ManagedCIFailureEvidence{first, second},
			}
			h := newShortageHarness(t, observation, github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
			pr := h.client.PRs[gateTestBranch]
			pr.CIFailedWorkflow.FailedChecks = []github.CIFailedCheck{
				{Name: first.CheckName, DetailsURL: first.DetailsURL}, {Name: second.CheckName, DetailsURL: second.DetailsURL},
			}

			verdict := h.observe(t, lifecycleObservationRequest{})

			if len(h.client.reruns) != test.wantReruns {
				t.Fatalf("reruns = %d, want %d", len(h.client.reruns), test.wantReruns)
			}
			if test.wantRepair {
				if verdict.Action != lifecycleResume || !verdict.ciRepairRequired {
					t.Fatalf("verdict = %+v, want ordinary CI repair", verdict)
				}
				return
			}
			if stringEvidence(verdict.Evidence, "gate") != string(ciShortageRecoveryGate) {
				t.Fatalf("verdict = %+v, want the shortage recovery wait", verdict)
			}
		})
	}
}

func TestShortageRecovery_NoRequestWithoutVerifiedShortage(t *testing.T) {
	observation := shortageObservation(1)
	observation.Failures[0].Classification = github.ManagedCIUnexplainedFailure
	h := newShortageHarness(t, observation, github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})

	verdict := h.observe(t, lifecycleObservationRequest{})

	if len(h.client.reruns) != 0 || stringEvidence(verdict.Evidence, "gate") == string(ciShortageRecoveryGate) {
		t.Fatalf("verdict = %+v with %d reruns, want no runtime rerun without a verified shortage", verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_RevalidatesBeforeTheRequest(t *testing.T) {
	replacement := shortageSource(2)
	replacement.Status, replacement.Conclusion = "queued", ""
	withReplacement := shortageObservation(1)
	withReplacement.Replacement = &replacement
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.client.revalidation = &withReplacement

	verdict := h.observe(t, lifecycleObservationRequest{})

	if len(h.client.reruns) != 0 {
		t.Fatalf("reruns = %d, want none once a verified replacement appears before the request", len(h.client.reruns))
	}
	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !ok || state.LastOutcome != "pre-mutation-shortage-changed" {
		t.Fatalf("recovery evidence = %#v, want the pre-mutation change recorded", verdict.Evidence)
	}
	for _, event := range h.log.events {
		if event.Type == "ci.shortage_recovery.rerun_intent" {
			t.Fatal("an intent was recorded although no request was sent")
		}
	}
}

func TestShortageRecovery_InconclusiveReplacementLookupOnlyRereads(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.client.err = errors.New("list workflow runs: HTTP 502")

	verdict := h.observe(t, lifecycleObservationRequest{})

	if len(h.client.reruns) != 0 || verdict.ciRepairRequired {
		t.Fatalf("verdict = %+v with %d reruns, want neither a request nor repair", verdict, len(h.client.reruns))
	}
	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !ok || state.LastOutcome != "replacement-lookup-inconclusive" {
		t.Fatalf("recovery evidence = %#v, want an inconclusive lookup inside the window", verdict.Evidence)
	}
	if next, _ := ciRecoveryNextAttempt(verdict.Evidence); next.Sub(h.now) != managedObservationInterval {
		t.Fatalf("next read = %v, want the ordinary 30-second cadence", next)
	}
}

func shortageReplacement(attempt int, status, conclusion string) *github.ManagedCIExecution {
	replacement := shortageSource(attempt)
	replacement.Status, replacement.Conclusion = status, conclusion
	return &replacement
}

func TestShortageRecovery_WindowSurvivesTheReplacementWait(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1),
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(2, "queued", "")},
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(3, "queued", "")},
	)
	started := h.now
	h.persist(t, h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true}))

	// The replacement is followed under the ordinary CI wait.
	h.now = started.Add(managedObservationInterval)
	following := shortageObservation(1)
	following.Replacement = shortageReplacement(2, "queued", "")
	h.client.observation = following
	wait := h.observe(t, lifecycleObservationRequest{})
	if wait.Action != lifecycleAwait || stringEvidence(wait.Evidence, "gate") != string(lifecycleGatePending) {
		t.Fatalf("replacement verdict = %+v, want the ordinary pending CI wait", wait)
	}
	ciWait, _ := wait.Evidence["ci_wait"].(map[string]any)
	if ciWait["execution_id"] != "actions:273743359:101:2" {
		t.Fatalf("CI wait = %#v, want the replacement attempt", wait.Evidence["ci_wait"])
	}
	h.persist(t, wait)

	// The replacement also misses a hosted runner: the same window holds the
	// next request until ten minutes after the first.
	h.now = started.Add(10*time.Minute - time.Second)
	h.client.observation = shortageObservation(2)
	h.client.retainedFinished = true
	held := h.observe(t, lifecycleObservationRequest{})
	state, ok := ciShortageRecoveryFromEvidence(held.Evidence)
	if !ok || held.Action != lifecycleAwait || len(h.client.reruns) != 1 {
		t.Fatalf("second shortage = %+v with %d reruns, want a quiet wait in the same window", held, len(h.client.reruns))
	}
	if !state.Window.WindowStarted.Equal(started) || !state.Window.NextAttempt.Equal(started.Add(10*time.Minute)) {
		t.Fatalf("window = %+v, want the original start and the next request ten minutes after the first", state.Window)
	}
	h.persist(t, held)

	h.now = started.Add(10 * time.Minute)
	rerun := h.observe(t, lifecycleObservationRequest{})
	if len(h.client.reruns) != 2 || h.client.reruns[1].Attempt != 2 {
		t.Fatalf("reruns = %+v (verdict %+v), want a request for the newer attempt at ten minutes", h.client.reruns, rerun)
	}
}

func TestShortageRecovery_QuietBeforeTheNextAttempt(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1),
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"})
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))
	reads := len(h.client.requests)

	h.now = h.now.Add(10 * time.Second)
	verdict := h.observe(t, lifecycleObservationRequest{})

	if verdict.Action != lifecycleAwait || len(h.client.requests) != reads {
		t.Fatalf("verdict = %+v after %d extra reads, want the unchanged wait without GitHub calls",
			verdict, len(h.client.requests)-reads)
	}
}

func TestShortageRecovery_NeverReplaysAPossiblyCommittedRequest(t *testing.T) {
	for _, outcome := range []github.ManagedCIRerunOutcome{
		github.ManagedCIRerunAmbiguous, github.ManagedCIRerunAcceptedUnconfirmed, github.ManagedCIRerunAlreadyRunning, github.ManagedCIRerunRejected,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: outcome})
			h.persist(t, h.observe(t, lifecycleObservationRequest{}))

			h.now = h.now.Add(2 * time.Hour)
			verdict := h.observe(t, lifecycleObservationRequest{})

			if len(h.client.reruns) != 1 || verdict.Action != lifecycleAwait {
				t.Fatalf("verdict = %+v with %d reruns, want only reads for the same source", verdict, len(h.client.reruns))
			}
		})
	}
}

func TestShortageRecovery_RetainedReplacementOutlivesShortageDeadline(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous})
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))
	h.now = h.now.Add(24*time.Hour - time.Minute)
	h.client.observation.Replacement = shortageReplacement(2, "queued", "")
	wait := h.observe(t, lifecycleObservationRequest{})
	h.persist(t, wait)
	want, ok := lifecycleCIWaitDeadline(wait.Evidence)
	if !ok {
		t.Fatalf("missing original replacement deadline: %+v", wait)
	}
	h.now = h.now.Add(2 * time.Minute)
	h.client.FindPRErr = errors.New("temporary PR lookup failure")
	got := h.observe(t, lifecycleObservationRequest{})
	deadline, ok := lifecycleCIWaitDeadline(got.Evidence)
	if got.Action != lifecycleAwait || !ok || !deadline.Equal(want) {
		t.Fatalf("replacement wait lost after shortage deadline: %+v", got)
	}
}

func TestShortageRecovery_ReturnToRetiredBaseKeepsFreshWindow(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous})
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))
	h.now = h.now.Add(time.Hour)
	pr := h.client.PRs[gateTestBranch]
	pr.BaseRefOid, pr.CIFailedWorkflow, pr.StatusCheckRollup = "other-base", nil, "pending"
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))

	h.now = h.now.Add(time.Minute)
	start := h.now
	h.client.PRs[gateTestBranch] = shortagePR()
	h.client.observation = shortageObservation(2)
	h.client.err = errors.New("replacement lookup unavailable")
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))
	h.now = start.Add(time.Minute)
	wait := h.observe(t, lifecycleObservationRequest{})
	if _, deadline, ok := ciRecoveryOperation(wait.Evidence); !ok || !deadline.Equal(start.Add(24*time.Hour)) {
		t.Fatalf("fresh recovery deadline was lost: %+v", wait)
	}
	h.persist(t, wait)
	h.now = start.Add(24 * time.Hour)
	got := h.observe(t, lifecycleObservationRequest{})
	if got.Action != lifecycleFailure || got.Evidence["reason"] != string(ciRecoveryExhaustedReason) || len(h.client.reruns) != 1 {
		t.Fatalf("fresh window did not exhaust without replay: %+v", got)
	}
}

func TestShortageRecovery_RetiresRegisteredWaitOnBaseChange(t *testing.T) {
	for _, hydrate := range []bool{true, false} {
		t.Run(fmt.Sprintf("hydrate=%t", hydrate), func(t *testing.T) {
			h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
				Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(2, "queued", ""),
			})
			h.observe(t, lifecycleObservationRequest{})
			h.now = h.now.Add(managedObservationInterval)
			h.client.observation.Replacement = shortageReplacement(2, "queued", "")
			request := lifecycleObservationRequest{WorkDir: t.TempDir()}
			initial := h.observe(t, request)
			if _, ok := managedCIReplacementWait(initial.Evidence); !ok {
				t.Fatalf("missing registered replacement: %+v", initial)
			}
			h.persist(t, initial)
			h.now = h.now.Add(ciWaitTimeout + time.Second)
			pr := h.client.PRs[gateTestBranch]
			pr.BaseRefOid, pr.StatusCheckRollup, pr.CIFailedWorkflow = "", "pending", nil
			identity := github.ManagedCIPullRequestIdentity{
				Repository: "owner/repo", PullRequest: pr.Number, BaseRefName: pr.BaseRefName,
				BaseSHA: "advanced-base", HeadSHA: pr.HeadRefOid,
			}
			if hydrate {
				h.client.prIdentity = &identity
			} else {
				h.client.refreshErr = &github.ManagedCIPullRequestMismatch{Identity: identity}
			}
			got := h.observe(t, request)
			if _, old := managedCIReplacementWait(got.Evidence); old || got.Evidence["reason"] == "CI_WAIT_TIMEOUT" || len(h.client.reruns) != 1 {
				t.Fatalf("superseded replacement retained: %+v", got)
			}
			if types := h.eventTypes(); !slices.Contains(types, "ci.shortage_recovery.binding_retired") {
				t.Fatalf("events = %v, want the retirement recorded", types)
			}
			// Restart before the new await is persisted; the retirement is
			// durable even though the old replacement await is still latest.
			h.client.FindPRErr = errors.New("PR lookup unavailable after base change")
			got = h.observe(t, request)
			if _, old := managedCIReplacementWait(got.Evidence); old || got.Evidence["reason"] == "CI_WAIT_TIMEOUT" || len(h.client.reruns) != 1 {
				t.Fatalf("superseded replacement restored after lookup error: %+v", got)
			}
		})
	}
}

func TestShortageRecovery_VerifiedOutcomeEstablishesReplacementWaitWithoutPRRead(t *testing.T) {
	for _, mode := range []string{"healthy", "unavailable", "retargeted", "base-advanced", "base-advanced-during-refresh"} {
		t.Run(mode, func(t *testing.T) {
			h := newShortageHarness(t, shortageObservation(1))
			h.client.err = errors.New("replacement lookup unavailable")
			h.persist(t, h.observe(t, lifecycleObservationRequest{}))
			h.now = h.now.Add(24*time.Hour - time.Minute)
			h.client.err = nil
			h.client.results = []github.ManagedCIRerunResult{{
				Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(2, "in_progress", ""),
			}}
			h.observe(t, lifecycleObservationRequest{}) // Crash before persisting the await.
			want := h.now.Add(ciWaitTimeout)
			h.now = h.now.Add(2 * time.Minute)
			switch mode {
			case "unavailable":
				h.client.FindPRErr = errors.New("PR lookup unavailable")
			case "retargeted", "base-advanced", "base-advanced-during-refresh":
				pr := h.client.PRs[gateTestBranch]
				if mode == "retargeted" {
					pr.BaseRefName = "other"
				} else {
					pr.BaseRefOid, pr.StatusCheckRollup, pr.CIFailedWorkflow = "", "", nil
					h.client.prIdentity = &github.ManagedCIPullRequestIdentity{
						Repository: "owner/repo", PullRequest: pr.Number,
						BaseRefName: pr.BaseRefName, BaseSHA: "advanced-base", HeadSHA: pr.HeadRefOid,
					}
					if mode == "base-advanced-during-refresh" {
						h.client.prIdentity = nil
						h.client.refreshErr = github.ErrManagedCIPullRequestChanged
					}
				}
				verdict := h.observe(t, lifecycleObservationRequest{})
				if verdict.Evidence["ci_wait"] != nil || verdict.Evidence[ciShortageRecoveryKey] != nil || len(h.client.reruns) != 1 {
					t.Fatalf("old base resumed recovery: %+v", verdict)
				}
				return
			}
			got := h.observe(t, lifecycleObservationRequest{})
			deadline, ok := lifecycleCIWaitDeadline(got.Evidence)
			if got.Action != lifecycleAwait || !ok || !deadline.Equal(want) || len(h.client.reruns) != 1 {
				t.Fatalf("want replacement wait bound to verified outcome, got %+v", got)
			}
		})
	}
}

func TestShortageRecovery_RestartBetweenIntentAndOutcomeDoesNotReplay(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1))
	state := ciShortageRecoveryState{
		Window: recoveryWindow{WindowStarted: h.now, NextAttempt: h.now},
		ciShortageRecord: ciShortageRecord{
			Issue: 42, Branch: gateTestBranch, Repository: "owner/repo", PullRequest: 17, HeadSHA: "current-sha",
			Source: ciShortageExecutionFrom(shortageSource(1)),
		},
	}
	intent := ciShortageIntent{ID: state.Source.id(), Source: state.Source, StartedUnixSeconds: h.now.Unix()}
	state.Intent = &intent
	for _, eventType := range []string{"ci.shortage_recovery.window_opened", "ci.shortage_recovery.rerun_intent"} {
		if err := h.log.Log(events.Event{Type: eventType, Timestamp: h.now, RunID: shortageRunID, Issue: 42,
			Payload: map[string]any{ciShortageRecoveryKey: state.payload()}}); err != nil {
			t.Fatal(err)
		}
	}

	h.now = h.now.Add(2 * time.Hour)
	verdict := h.observe(t, lifecycleObservationRequest{})

	recovered, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if len(h.client.reruns) != 0 || !ok || recovered.LastOutcome != "intent-unresolved-no-replay" {
		t.Fatalf("verdict = %+v with %d reruns, want the unresolved intent reconciled by reading only", verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_RequestThatWasNotSentMayBeRetried(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1),
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunNotSent, Cause: "read source run: HTTP 502"},
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))

	h.now = h.now.Add(managedObservationInterval)
	h.observe(t, lifecycleObservationRequest{})

	if len(h.client.reruns) != 2 {
		t.Fatalf("reruns = %d, want a retry after a request that never reached GitHub", len(h.client.reruns))
	}
}

func TestShortageRecovery_PermanentRefusalEndsTheRun(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
		Outcome: github.ManagedCIRerunRefused, Cause: "HTTP 403: Resource not accessible by integration",
	})

	verdict := h.observe(t, lifecycleObservationRequest{})

	if verdict.Action != lifecycleFailure || stringEvidence(verdict.Evidence, "reason") != string(ciRerunRefusedReason) {
		t.Fatalf("verdict = %+v, want a prompt CI_RERUN_REFUSED failure", verdict)
	}
	if verdict.Evidence["workflow_id"] != int64(273743359) || verdict.Evidence["workflow_run"] != int64(101) ||
		verdict.Evidence["run_attempt"] != 1 || stringEvidence(verdict.Evidence, "refusal_cause") == "" ||
		stringEvidence(verdict.Evidence, "next_action") == "" {
		t.Fatalf("refusal evidence = %#v, want workflow, run, attempt, cause and next action", verdict.Evidence)
	}
}

func TestShortageRecovery_ActionsOutageSkipsTenMinutes(t *testing.T) {
	status := &outageStatus{}
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.status = status

	verdict := h.observe(t, lifecycleObservationRequest{})

	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if len(h.client.reruns) != 0 || status.checks != 1 || !ok || state.LastOutcome != "skipped-github-actions-outage" ||
		!state.Window.NextAttempt.Equal(h.now.Add(10*time.Minute)) {
		t.Fatalf("verdict = %+v with %d reruns, want ten minutes skipped during an Actions outage", verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_FinalReadAtTheBound(t *testing.T) {
	t.Run("unresolved shortage exhausts the window", func(t *testing.T) {
		status := &outageStatus{}
		h := newShortageHarness(t, shortageObservation(1),
			github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"})
		h.persist(t, h.observe(t, lifecycleObservationRequest{}))
		h.status = status

		h.now = h.now.Add(24 * time.Hour)
		verdict := h.observe(t, lifecycleObservationRequest{})

		state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
		if verdict.Action != lifecycleFailure || stringEvidence(verdict.Evidence, "reason") != string(ciRecoveryExhaustedReason) ||
			!ok || len(state.ShortageChecks) == 0 || state.LastOutcome == "" {
			t.Fatalf("verdict = %+v, want CI_RECOVERY_EXHAUSTED with shortage evidence and the last outcome", verdict)
		}
		if len(h.client.reruns) != 1 || status.checks != 0 {
			t.Fatalf("reruns = %d, status checks = %d, want no write or status check at the bound", len(h.client.reruns), status.checks)
		}
	})
	t.Run("a replacement at the bound is still followed", func(t *testing.T) {
		h := newShortageHarness(t, shortageObservation(1),
			github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"})
		h.persist(t, h.observe(t, lifecycleObservationRequest{}))

		h.now = h.now.Add(24 * time.Hour)
		following := shortageObservation(1)
		following.Replacement = shortageReplacement(2, "in_progress", "")
		h.client.observation = following
		verdict := h.observe(t, lifecycleObservationRequest{})

		if verdict.Action != lifecycleAwait || verdict.Evidence["ci_wait"] == nil {
			t.Fatalf("verdict = %+v, want the replacement followed under its CI wait", verdict)
		}
	})
	t.Run("green CI at the bound returns to the ordinary flow", func(t *testing.T) {
		h := newShortageHarness(t, shortageObservation(1),
			github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"})
		h.persist(t, h.observe(t, lifecycleObservationRequest{}))

		h.now = h.now.Add(24 * time.Hour)
		pr := h.client.PRs[gateTestBranch]
		pr.StatusCheckRollup, pr.CIFailedWorkflow = "success", nil
		verdict := h.observe(t, lifecycleObservationRequest{})

		if verdict.Action == lifecycleFailure || stringEvidence(verdict.Evidence, "gate") == string(ciShortageRecoveryGate) {
			t.Fatalf("verdict = %+v, want ordinary review flow after green CI", verdict)
		}
	})
}

func TestShortageRecovery_ContinuationStartsAFreshWindowWithoutReplay(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1),
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"},
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	start := h.now
	h.client.onRerun = func() { h.now = h.now.Add(30*time.Second + 200*time.Millisecond) }
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))

	h.now = start.Add(10 * time.Minute)
	h.runID = "run-shortage-continued"
	if err := h.log.Log(events.Event{Type: "run.continued", Timestamp: h.now, RunID: h.runID, Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch, "previous_run_id": shortageRunID}}); err != nil {
		t.Fatal(err)
	}
	same := h.observe(t, lifecycleObservationRequest{})
	if len(h.client.reruns) != 1 {
		t.Fatalf("continuation replayed the ambiguous request: %+v", same)
	}
	state, ok := ciShortageRecoveryFromEvidence(same.Evidence)
	if !ok || !state.Window.WindowStarted.Equal(h.now) {
		t.Fatalf("continuation window = %+v, want a fresh window", same.Evidence)
	}

	h.client.observation = shortageObservation(2)
	held := h.observe(t, lifecycleObservationRequest{})
	next, ok := ciRecoveryNextAttempt(held.Evidence)
	if len(h.client.reruns) != 1 || !ok || !next.Equal(start.Add(10*time.Minute+31*time.Second)) {
		t.Fatalf("continued request must wait out predecessor's interval: %+v", held)
	}
	h.persist(t, held)
	h.now = next
	h.observe(t, lifecycleObservationRequest{})
	if len(h.client.reruns) != 2 || h.client.reruns[1].Attempt != 2 {
		t.Fatalf("reruns = %+v, want a request for a newer attempt after ten minutes", h.client.reruns)
	}
}

func TestShortageRecovery_AbortStopsProbesAndRequests(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{github: resolveGitHubRoles(h.client), eventLog: h.log, errorLog: io.Discard},
		opts: runSessionOptions{
			now:         func() time.Time { return h.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	verdict := newLifecycleObserver(session).Observe(ctx, lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: shortageRunID, HostPathsReady: true, AttemptStatus: "success",
	})
	if verdict.Action != lifecycleAborted || len(h.client.reruns) != 0 || len(h.client.requests) != 0 {
		t.Fatalf("verdict = %+v with %d reruns, want an abort without probes or requests", verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_UnreachableStatusPageStillRequests(t *testing.T) {
	status := &unreachableStatus{}
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.status = status

	h.observe(t, lifecycleObservationRequest{})

	if status.checks != 1 || len(h.client.reruns) != 1 {
		t.Fatalf("status checks = %d, reruns = %d, want an unreachable status page to allow the request", status.checks, len(h.client.reruns))
	}
}

func TestShortageRecovery_SourceChangedBeforeTheRequest(t *testing.T) {
	newer := shortageObservation(2)
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.client.revalidation = &newer

	verdict := h.observe(t, lifecycleObservationRequest{})

	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if len(h.client.reruns) != 0 || !ok || state.LastOutcome != "pre-mutation-source-changed" {
		t.Fatalf("verdict = %+v with %d reruns, want no request for a stale source attempt", verdict, len(h.client.reruns))
	}
	if next, _ := ciRecoveryNextAttempt(verdict.Evidence); next.Sub(h.now) != managedObservationInterval {
		t.Fatalf("next read = %v, want the ordinary cadence after a failed revalidation", next)
	}
}

func TestShortageRecovery_NewHeadStartsItsOwnWindow(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1),
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunAmbiguous, Cause: "HTTP 502"},
		github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunConfirmed})
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))

	h.now = h.now.Add(30 * time.Hour)
	pr := h.client.PRs[gateTestBranch]
	pr.HeadRefOid = "new-sha"
	observation := shortageObservation(1)
	observation.Source.HeadSHA = "new-sha"
	observation.Source.RunID, observation.Source.RunNumber = 205, 5300
	for index := range observation.Failures {
		observation.Failures[index].RunID = 205
		observation.SourceJobs[index].RunID = 205
	}
	pr.CIFailedWorkflow.RunID = "205"
	pr.CIFailedWorkflow.FailedChecks = []github.CIFailedCheck{
		{Name: "build (macos-latest)", DetailsURL: "https://github.com/owner/repo/actions/runs/205/job/11"},
		{Name: "CI / quality-gate", DetailsURL: "https://github.com/owner/repo/actions/runs/205/job/12"},
	}
	for index := range observation.Failures {
		observation.Failures[index].DetailsURL = pr.CIFailedWorkflow.FailedChecks[index].DetailsURL
	}
	h.client.observation = observation
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{github: resolveGitHubRoles(h.client), eventLog: h.log, errorLog: io.Discard},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return h.now },
			currentHead: func(string) (string, error) { return "new-sha", nil },
		},
	}
	verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: shortageRunID, HostPathsReady: true, AttemptStatus: "success",
	})

	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !ok || !state.Window.WindowStarted.Equal(h.now) || len(h.client.reruns) != 2 {
		t.Fatalf("verdict = %+v with %d reruns, want a fresh window and an immediate request on the new head",
			verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_RestartRestoresTheWindow(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
		Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(2, "queued", ""),
	})
	started := h.now
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))

	fold, err := shortageRecoveryFold(h.log, shortageRunID, 17, "current-sha")
	if err != nil || !fold.open {
		t.Fatalf("fold = %+v, %v, want the open window rebuilt from events", fold, err)
	}
	state := fold.state
	if !state.Window.WindowStarted.Equal(started) || !state.bound().Equal(started.Add(24*time.Hour)) ||
		!state.Window.NextAttempt.Equal(started.Add(managedObservationInterval)) ||
		state.Replacement == nil || state.Replacement.Attempt != 2 ||
		!state.nextWrite().Equal(started.Add(10*time.Minute)) {
		t.Fatalf("restored state = %+v, want deadline, next attempt, replacement and next request", state)
	}
	if _, blocked := fold.blocked(ciShortageExecutionFrom(shortageSource(1))); !blocked {
		t.Fatal("the confirmed request's source is not protected against replay after restart")
	}
}

func TestShortageRecovery_FollowsRetainedReplacementAfterRollupLosesJobLinks(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
		Outcome: github.ManagedCIRerunConfirmed, Replacement: shortageReplacement(2, "queued", ""),
	})
	h.persist(t, h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true}))
	h.now = h.now.Add(managedObservationInterval)
	pr := h.client.PRs[gateTestBranch]
	pr.CIFailedWorkflow = nil
	pr.StatusCheckRollup = ""

	verdict := h.observe(t, lifecycleObservationRequest{})

	wait, _ := verdict.Evidence["ci_wait"].(map[string]any)
	if verdict.Action != lifecycleAwait || wait["execution_id"] != "actions:273743359:101:2" || len(h.client.reruns) != 1 {
		t.Fatalf("verdict = %+v, reruns = %d; want ordinary CI wait for retained attempt 2", verdict, len(h.client.reruns))
	}
}

func TestShortageRecovery_RestoresAnchorBeforeAwaitWasWritten(t *testing.T) {
	for _, mode := range []string{"intent-only", "outcome", "continuation"} {
		t.Run(mode, func(t *testing.T) {
			replacement := shortageReplacement(2, "queued", "")
			h := newShortageHarness(t, shortageObservation(1), github.ManagedCIRerunResult{
				Outcome: github.ManagedCIRerunAmbiguous,
			})
			h.observe(t, lifecycleObservationRequest{AfterAgentAttempt: true})
			if mode == "intent-only" {
				h.log.events = h.log.events[:len(h.log.events)-1]
			}
			if mode == "continuation" {
				h.runID = "continued"
				if err := h.log.Log(events.Event{Type: "run.continued", RunID: h.runID, Issue: 42,
					Payload: map[string]any{"previous_run_id": shortageRunID}}); err != nil {
					t.Fatal(err)
				}
			}
			pr := h.client.PRs[gateTestBranch]
			pr.CIFailedWorkflow, pr.StatusCheckRollup = nil, ""
			h.client.replacementLookup = replacement

			verdict := h.observe(t, lifecycleObservationRequest{})

			wait, _ := verdict.Evidence["ci_wait"].(map[string]any)
			if verdict.Action != lifecycleAwait || wait["execution_id"] != "actions:273743359:101:2" || len(h.client.reruns) != 1 {
				t.Fatalf("verdict = %+v, reruns = %d; want replacement wait without replay", verdict, len(h.client.reruns))
			}
		})
	}
}

func TestShortageRecovery_ConfirmedFailureAtRevalidationVetoesWrite(t *testing.T) {
	failure := shortageObservation(1)
	failure.Failures[1].Classification = github.ManagedCIConfirmedCodeTestFailure
	h := newShortageHarness(t, shortageObservation(1))
	h.client.revalidation = &failure

	verdict := h.observe(t, lifecycleObservationRequest{})
	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !ok || state.LastOutcome != "pre-mutation-confirmed-code-or-test-failure" || len(h.client.reruns) != 0 {
		t.Fatalf("verdict = %+v, reruns = %d; want no write after a confirmed test failure", verdict, len(h.client.reruns))
	}
	h.persist(t, verdict)
	h.now = h.now.Add(managedObservationInterval)
	verdict = h.observe(t, lifecycleObservationRequest{})
	if verdict.Action != lifecycleResume || !verdict.ciRepairRequired {
		t.Fatalf("verdict = %+v; want ordinary CI repair", verdict)
	}
}

func TestShortageRecovery_RevalidationCrossingDeadlinePreventsWrite(t *testing.T) {
	h := newShortageHarness(t, shortageObservation(1))
	h.client.err = errors.New("replacement lookup inconclusive")
	h.persist(t, h.observe(t, lifecycleObservationRequest{}))
	h.client.err = nil
	bound := h.now.Add(24 * time.Hour)
	h.now = bound.Add(-time.Second)
	calls := 0
	h.client.OnFindPRByBranch = func() {
		calls++
		if calls == 2 {
			h.now = bound
		}
	}

	verdict := h.observe(t, lifecycleObservationRequest{})

	if next, ok := ciRecoveryNextAttempt(verdict.Evidence); !ok || !next.Equal(bound) || len(h.client.reruns) != 0 {
		t.Fatalf("verdict = %+v, reruns = %d; want a final read without a write at the deadline", verdict, len(h.client.reruns))
	}
}

// Before #3036 the incident selected implementor CI repair; with the repair
// allowance already spent, it ended the Run. The runtime now recovers it.
func TestShortageRecovery_WinsOverAStalledRepairLedger(t *testing.T) {
	plain := newShortageHarness(t, shortageObservation(1))
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{github: resolveGitHubRoles(plain.client.managedCILifecycleClient), eventLog: plain.log, errorLog: io.Discard},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return plain.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
	request := lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: shortageRunID, HostPathsReady: true, AttemptStatus: "success",
	}
	repair := newLifecycleObserver(session).Observe(t.Context(), request)
	if repair.Action != lifecycleResume || !repair.ciRepairRequired {
		t.Fatalf("without the rerun capability = %+v, want ordinary CI repair", repair)
	}
	signatureEvidence := cloneLifecycleExtras(repair.Evidence)
	signatureEvidence["gate"] = "ci-failure"
	signatureEvidence["ci_execution_id"] = repair.ciExecutionID
	signature := resumeSignature(signatureEvidence, "current-sha")
	if err := plain.log.Log(events.Event{Type: "run.await", Timestamp: plain.now, RunID: shortageRunID, Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch, "gate": "ci-failure", stalledResumesKey: []any{signature}}}); err != nil {
		t.Fatal(err)
	}
	stalled := newLifecycleObserver(session).Observe(t.Context(), request)
	if stalled.Action == lifecycleResume {
		t.Fatalf("stalled ledger = %+v, want the stalled repair not relaunched", stalled)
	}

	plain.client.results = []github.ManagedCIRerunResult{{Outcome: github.ManagedCIRerunConfirmed}}
	verdict := plain.observe(t, lifecycleObservationRequest{})
	if verdict.Action != lifecycleAwait || stringEvidence(verdict.Evidence, "gate") != string(ciShortageRecoveryGate) ||
		len(plain.client.reruns) != 1 {
		t.Fatalf("verdict = %+v with %d reruns, want runtime recovery despite the stalled repair", verdict, len(plain.client.reruns))
	}
}
