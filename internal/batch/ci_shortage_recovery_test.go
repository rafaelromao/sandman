package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// shortageClient fakes the read-only managed CI observation, the exact
// execution refresh used for readback, and the single rerun-failed-jobs
// mutation. No real credentials or Actions calls are involved.
type shortageClient struct {
	*managedCILifecycleClient
	log           *spyEventLog
	rerunCalls    []int64
	rerunErr      error
	intentVisible bool
	// afterRerun is the execution GitHub reports for the source run once the
	// rerun request has been made.
	afterRerun   *github.ManagedCIExecution
	rerunApplied bool
	refreshErr   error
	refreshReads int
	observeCalls int
	// onObserve runs after each managed CI observation is answered, so a
	// test can change GitHub state between the reads of one observation.
	onObserve func(call int)
	// observeErrOn fails the given observation call as an inconclusive read.
	observeErrOn int
}

func (c *shortageClient) ObserveManagedCI(ctx context.Context, request github.ManagedCIRequest) (github.ManagedCIObservation, error) {
	c.observeCalls++
	call := c.observeCalls
	observation, err := c.managedCILifecycleClient.ObserveManagedCI(ctx, request)
	if call == c.observeErrOn {
		err = errors.New("replacement lookup failed")
	}
	if c.onObserve != nil {
		c.onObserve(call)
	}
	return observation, err
}

func (c *shortageClient) RerunFailedWorkflowJobs(_ context.Context, runID int64) error {
	c.rerunCalls = append(c.rerunCalls, runID)
	for _, event := range c.log.snapshot() {
		if event.Type == ciShortageRecoveryIntentEvent {
			c.intentVisible = true
		}
	}
	if github.ClassifyCIRerunError(c.rerunErr) != github.CIRerunRefused {
		c.rerunApplied = true
	}
	return c.rerunErr
}

func (c *shortageClient) RefreshManagedCIExecution(_ context.Context, execution github.ManagedCIExecution) (github.ManagedCIExecution, error) {
	c.refreshReads++
	if c.refreshErr != nil {
		return github.ManagedCIExecution{}, c.refreshErr
	}
	if c.rerunApplied && c.afterRerun != nil {
		return *c.afterRerun, nil
	}
	return execution, nil
}

type fakeStatus struct {
	outage bool
	calls  int
}

func (s *fakeStatus) GitHubStatus(context.Context) (github.StatusReport, error) {
	s.calls++
	return github.StatusReport{Outage: s.outage, Description: "fake"}, nil
}

const shortageURL = "https://github.com/owner/repo/actions/runs/101/job/"

func shortageSource(attempt int) github.ManagedCIExecution {
	return github.ManagedCIExecution{
		Repository: "owner/repo", PullRequest: 17, BaseRefName: "main", BaseSHA: "base-sha", HeadSHA: "current-sha",
		WorkflowID: 273743359, Event: "pull_request", RunID: 101, RunNumber: 5288, Attempt: attempt,
		Status: "completed", Conclusion: "failure",
	}
}

func shortageFailure(jobID int64, name string, classification github.ManagedCIFailureClassification, attempt int) github.ManagedCIFailureEvidence {
	failure := github.ManagedCIFailureEvidence{
		JobID: jobID, RunID: 101, Attempt: attempt, CheckName: name,
		DetailsURL: shortageURL + name, Classification: classification,
	}
	if classification == github.ManagedCIDependentFailure {
		failure.CausedByChecks, failure.CausedByResults = []string{"build-macos"}, []string{"abandoned"}
	}
	return failure
}

type shortageFixture struct {
	client  *shortageClient
	log     *spyEventLog
	session *runSession
	status  *fakeStatus
	now     *time.Time
	workDir string
}

func newShortageFixture(t *testing.T, failures ...github.ManagedCIFailureEvidence) *shortageFixture {
	t.Helper()
	if len(failures) == 0 {
		failures = []github.ManagedCIFailureEvidence{
			shortageFailure(138, "build (macos-latest)", github.ManagedCIRunnerShortage, 1),
			shortageFailure(140, "CI / quality-gate", github.ManagedCIDependentFailure, 1),
		}
	}
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	fixture := &shortageFixture{log: &spyEventLog{}, status: &fakeStatus{}, now: &now, workDir: t.TempDir()}
	fixture.client = &shortageClient{
		managedCILifecycleClient: &managedCILifecycleClient{
			fakeGitHubClient: &fakeGitHubClient{
				issues: map[int]*github.Issue{42: {Number: 42, State: "open"}},
				prs:    map[string]*github.PR{},
			},
		},
		log: fixture.log,
	}
	fixture.setFailures(1, failures...)
	after := shortageSource(2)
	after.Status, after.Conclusion = "queued", ""
	fixture.client.afterRerun = &after
	if err := fixture.log.Log(events.Event{
		Type: "run.started", Timestamp: now.Add(-time.Hour), RunID: "run-shortage", Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch},
	}); err != nil {
		t.Fatal(err)
	}
	fixture.session = fixture.newSession("run-shortage")
	return fixture
}

func (f *shortageFixture) newSession(string) *runSession {
	return &runSession{
		issueNumber: 42,
		deps: runDeps{
			githubClient: f.client, eventLog: f.log, errorLog: io.Discard, githubStatus: f.status,
		},
		renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
		opts: runSessionOptions{
			now:         func() time.Time { return *f.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
}

// setFailures publishes a failed rollup for the given source attempt and the
// matching managed CI observation.
func (f *shortageFixture) setFailures(attempt int, failures ...github.ManagedCIFailureEvidence) {
	checks := make([]github.CIFailedCheck, 0, len(failures))
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		checks = append(checks, github.CIFailedCheck{Name: failure.CheckName, DetailsURL: failure.DetailsURL})
		names = append(names, failure.CheckName)
	}
	f.client.prs[gateTestBranch] = &github.PR{
		Number: 17, State: "open", HeadRefOid: "current-sha", BaseRefName: "main", BaseRefOid: "base-sha",
		StatusCheckRollup: "failure", MergeStateStatus: "BLOCKED",
		CIFailedWorkflow: &github.CIFailedWorkflow{RunID: "101", FailedChecks: checks, CheckNames: names},
	}
	f.client.observation = github.ManagedCIObservation{Source: shortageSource(attempt), Failures: failures}
	f.client.rerunApplied = false
}

func (f *shortageFixture) observe(t *testing.T) lifecycleVerdict {
	t.Helper()
	return f.observeIn(t.Context(), "run-shortage")
}

func (f *shortageFixture) observeIn(ctx context.Context, runID string) lifecycleVerdict {
	return newLifecycleObserver(f.newSession(runID)).Observe(ctx, lifecycleObservationRequest{
		WorkDir: f.workDir, Branch: gateTestBranch, RunID: runID, HostPathsReady: true, AttemptStatus: "success",
	})
}

// persist records an await the way the row driver does, so the next
// observation rehydrates it.
func (f *shortageFixture) persist(t *testing.T, runID string, verdict lifecycleVerdict) {
	t.Helper()
	if verdict.Action != lifecycleAwait {
		t.Fatalf("persist verdict = %s/%v, want an await", verdict.status(), verdict.Evidence)
	}
	payload := cloneLifecycleExtras(verdict.Evidence)
	payload["await"], payload["branch"] = true, gateTestBranch
	if err := f.log.Log(events.Event{Type: "run.await", Timestamp: *f.now, RunID: runID, Issue: 42, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func (f *shortageFixture) eventCount(eventType string) int {
	count := 0
	for _, event := range f.log.snapshot() {
		if event.Type == eventType {
			count++
		}
	}
	return count
}

func shortageGate(verdict lifecycleVerdict) bool {
	return verdict.Action == lifecycleAwait && stringEvidence(verdict.Evidence, "gate") == ciShortageRecoveryGate
}

func TestCIShortageRecoveryRerunsFailedJobsOnceForVerifiedShortage(t *testing.T) {
	f := newShortageFixture(t)

	verdict := f.observe(t)

	if !shortageGate(verdict) {
		t.Fatalf("verified shortage verdict = %s/%v, want a managed shortage-recovery wait", verdict.status(), verdict.Evidence)
	}
	if len(f.client.rerunCalls) != 1 || f.client.rerunCalls[0] != 101 {
		t.Fatalf("rerun-failed-jobs calls = %v, want exactly one for run 101", f.client.rerunCalls)
	}
	if !f.client.intentVisible {
		t.Fatal("rerun was issued before its durable intent was recorded")
	}
	state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !ok {
		t.Fatalf("shortage recovery evidence did not decode: %#v", verdict.Evidence[ciShortageRecoveryKey])
	}
	if state.LastRerunOutcome != "confirmed" || state.Replacement == nil || state.Replacement.Attempt != 2 ||
		state.MutationIntent != nil {
		t.Fatalf("recovery state = %+v, want a confirmed higher-attempt replacement", state)
	}
	if !state.Window.WindowStarted.Equal(*f.now) || !state.bound().Equal(f.now.Add(24*time.Hour)) {
		t.Fatalf("window = %+v, want a 24-hour window opened at first verification", state.Window)
	}
	if verdict.ImplementorWork || verdict.ciRepairRequired {
		t.Fatalf("shortage recovery spent implementor work: %+v", verdict)
	}
}

func TestCIShortageRecoveryInitialReplacementLookupFailureWaits(t *testing.T) {
	f := newShortageFixture(t)
	f.client.observeErrOn = 1
	verdict := f.observe(t)
	if !shortageGate(verdict) || len(f.client.rerunCalls) != 0 {
		t.Fatalf("initial inconclusive lookup = %s/%v, reruns %v; want shortage wait without mutation",
			verdict.status(), verdict.Evidence, f.client.rerunCalls)
	}
}

type shortageDeadlineLog struct {
	*spyEventLog
	now *time.Time
}

func (l *shortageDeadlineLog) Log(event events.Event) error {
	err := l.spyEventLog.Log(event)
	if event.Type == ciShortageRecoveryIntentEvent {
		*l.now = l.now.Add(24 * time.Hour)
	}
	return err
}

func TestCIShortageRecoveryDeadlineCrossedAfterIntentDoesNotMutate(t *testing.T) {
	f := newShortageFixture(t)
	session := f.newSession("run-shortage")
	session.deps.eventLog = &shortageDeadlineLog{spyEventLog: f.log, now: f.now}
	verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: f.workDir, Branch: gateTestBranch, RunID: "run-shortage", HostPathsReady: true, AttemptStatus: "success",
	})
	if len(f.client.rerunCalls) != 0 {
		t.Fatalf("rerun after deadline: %v, verdict %v", f.client.rerunCalls, verdict.Evidence)
	}
}

func TestCIShortageRecoveryRerunsTwoShortageJobsInOneRequest(t *testing.T) {
	f := newShortageFixture(t,
		shortageFailure(138, "build (macos-latest)", github.ManagedCIRunnerShortage, 1),
		shortageFailure(139, "build (windows-latest)", github.ManagedCIRunnerShortage, 1),
	)

	verdict := f.observe(t)

	if !shortageGate(verdict) || len(f.client.rerunCalls) != 1 || f.client.rerunCalls[0] != 101 {
		t.Fatalf("two shortage jobs = %s with rerun calls %v, want one workflow-attempt request", verdict.status(), f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryUnexplainedFailureDoesNotVetoRerun(t *testing.T) {
	f := newShortageFixture(t,
		shortageFailure(138, "build (macos-latest)", github.ManagedCIRunnerShortage, 1),
		shortageFailure(141, "lint", github.ManagedCIUnexplainedFailure, 1),
	)

	verdict := f.observe(t)

	if !shortageGate(verdict) || len(f.client.rerunCalls) != 1 {
		t.Fatalf("shortage plus unexplained failure = %s with rerun calls %v, want one rerun", verdict.status(), f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryConfirmedCodeFailureRoutesToImplementorRepair(t *testing.T) {
	f := newShortageFixture(t,
		shortageFailure(138, "build (macos-latest)", github.ManagedCIRunnerShortage, 1),
		shortageFailure(141, "unit-tests", github.ManagedCIConfirmedCodeTestFailure, 1),
	)

	verdict := f.observe(t)

	if len(f.client.rerunCalls) != 0 {
		t.Fatalf("confirmed code/test failure issued rerun calls %v", f.client.rerunCalls)
	}
	if verdict.Action != lifecycleResume || stringEvidence(verdict.Evidence, "reason") != "CI_FAILURE" {
		t.Fatalf("confirmed code/test failure = %s/%v, want ordinary CI repair", verdict.status(), verdict.Evidence)
	}
}

func TestCIShortageRecoveryWithoutShortageKeepsOrdinaryRepair(t *testing.T) {
	f := newShortageFixture(t, shortageFailure(141, "lint", github.ManagedCIUnexplainedFailure, 1))

	verdict := f.observe(t)

	if len(f.client.rerunCalls) != 0 || shortageGate(verdict) {
		t.Fatalf("no shortage = %s/%v with rerun calls %v, want no shortage recovery", verdict.status(), verdict.Evidence, f.client.rerunCalls)
	}
	if f.eventCount(ciShortageRecoveryIntentEvent) != 0 {
		t.Fatal("no shortage recorded a shortage intent")
	}
}

func TestCIShortageRecoveryRevalidatesImmediatelyBeforeMutation(t *testing.T) {
	cases := map[string]func(f *shortageFixture){
		"head changed": func(f *shortageFixture) { f.client.prs[gateTestBranch].HeadRefOid = "new-sha" },
		"pull request changed": func(f *shortageFixture) {
			f.client.prs[gateTestBranch].Number = 18
		},
		"authoritatively green": func(f *shortageFixture) {
			f.client.prs[gateTestBranch].StatusCheckRollup = "success"
			f.client.prs[gateTestBranch].CIFailedWorkflow = nil
		},
		"verified replacement": func(f *shortageFixture) {
			replacement := shortageSource(2)
			replacement.Status, replacement.Conclusion = "queued", ""
			f.client.observation.Replacement = &replacement
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := newShortageFixture(t)
			// Calls: lifecycle diagnosis, recovery assessment, then the
			// pre-mutation revalidation, which must observe the change.
			f.client.onObserve = func(call int) {
				if call == 2 {
					change(f)
				}
			}

			verdict := f.observe(t)

			if f.client.observeCalls < 2 {
				t.Fatalf("recovery made %d observations, want the pre-mutation revalidation", f.client.observeCalls)
			}
			if len(f.client.rerunCalls) != 0 || f.eventCount(ciShortageRecoveryIntentEvent) != 0 {
				t.Fatalf("stale identity issued rerun calls %v", f.client.rerunCalls)
			}
			if shortageGate(verdict) {
				t.Fatalf("stale identity kept the shortage wait: %v", verdict.Evidence)
			}
		})
	}
}

func TestCIShortageRecoveryRetriesInconclusiveReplacementLookupWithoutWriting(t *testing.T) {
	f := newShortageFixture(t)
	f.client.observeErrOn = 2

	verdict := f.observe(t)

	if !shortageGate(verdict) || len(f.client.rerunCalls) != 0 {
		t.Fatalf("inconclusive lookup = %s/%v with rerun calls %v, want a read retry inside the window", verdict.status(), verdict.Evidence, f.client.rerunCalls)
	}
	state, _ := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if state.LastRerunOutcome != "lookup-inconclusive" ||
		!state.Window.NextAttempt.Equal(f.now.Add(ciShortageReadRetryInterval)) {
		t.Fatalf("inconclusive state = %+v, want a 30-second read retry", state)
	}
	if verdict.ImplementorWork || verdict.ciRepairRequired {
		t.Fatal("inconclusive lookup spent ordinary repair")
	}
}

func TestCIShortageRecoverySkipsWriteDuringActionsOutage(t *testing.T) {
	f := newShortageFixture(t)
	f.status.outage = true

	verdict := f.observe(t)

	if !shortageGate(verdict) || len(f.client.rerunCalls) != 0 {
		t.Fatalf("Actions outage = %s with rerun calls %v, want a skipped write", verdict.status(), f.client.rerunCalls)
	}
	state, _ := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if state.LastRerunOutcome != "skipped-github-actions-outage" || state.Window.LastStatus != "outage" ||
		!state.Window.NextAttempt.Equal(f.now.Add(ciShortageRecoveryInterval)) {
		t.Fatalf("outage state = %+v, want the next attempt an hour later", state)
	}

	f.persist(t, "run-shortage", verdict)
	f.status.outage = false
	*f.now = f.now.Add(ciShortageRecoveryInterval)
	retried := f.observe(t)
	if !shortageGate(retried) || len(f.client.rerunCalls) != 1 {
		t.Fatalf("after the outage = %s with rerun calls %v, want the deferred rerun", retried.status(), f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryUnavailableStatusPageIsNotAnOutage(t *testing.T) {
	f := newShortageFixture(t)
	f.status = nil
	session := f.session
	session.deps.githubStatus = nil

	verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: f.workDir, Branch: gateTestBranch, RunID: "run-shortage", HostPathsReady: true, AttemptStatus: "success",
	})

	if !shortageGate(verdict) || len(f.client.rerunCalls) != 1 {
		t.Fatalf("unreachable status page = %s with rerun calls %v, want an immediate rerun", verdict.status(), f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryReportsPermanentRefusalPromptly(t *testing.T) {
	for _, status := range []string{"403", "404", "422"} {
		t.Run(status, func(t *testing.T) {
			f := newShortageFixture(t)
			f.client.rerunErr = errors.New("gh api rerun failed workflow jobs: exit status 1\n{\"message\":\"Resource not accessible by integration\"} (HTTP " + status + ")")

			verdict := f.observe(t)

			if verdict.Action != lifecycleFailure || stringEvidence(verdict.Evidence, "reason") != ciRerunRefusedReason {
				t.Fatalf("permanent refusal = %s/%v, want %s", verdict.status(), verdict.Evidence, ciRerunRefusedReason)
			}
			if verdict.Evidence["workflow_run"] != int64(101) || verdict.Evidence["attempt"] != 1 ||
				stringEvidence(verdict.Evidence, "cause") == "" || stringEvidence(verdict.Evidence, "next_action") == "" {
				t.Fatalf("refusal evidence = %v, want workflow, attempt, cause and next action", verdict.Evidence)
			}
		})
	}
}

func TestCIShortageRecoveryReconcilesAmbiguousResultWithoutReplay(t *testing.T) {
	f := newShortageFixture(t)
	f.client.rerunErr = errors.New("gh api rerun failed workflow jobs: exit status 1\n{\"message\":\"Server Error\"} (HTTP 502)")
	f.client.afterRerun = nil

	verdict := f.observe(t)

	state, _ := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !shortageGate(verdict) || state.MutationIntent == nil || state.LastRerunOutcome != "post-error-unconfirmed" {
		t.Fatalf("ambiguous result = %s/%+v, want an unresolved intent, not a refusal", verdict.status(), state)
	}

	f.persist(t, "run-shortage", verdict)
	*f.now = f.now.Add(2 * ciShortageRecoveryInterval)
	again := f.observe(t)

	if len(f.client.rerunCalls) != 1 {
		t.Fatalf("rerun calls = %v, want no replay of the possibly committed request", f.client.rerunCalls)
	}
	state, _ = ciShortageRecoveryFromEvidence(again.Evidence)
	if !shortageGate(again) || state.LastRerunOutcome != "intent-unresolved-no-replay" || state.MutationIntent == nil {
		t.Fatalf("reconciliation = %s/%+v, want an unresolved intent read again", again.status(), state)
	}

	// GitHub now reports the rerun: the intent is reconciled by reading.
	after := shortageSource(2)
	after.Status, after.Conclusion = "in_progress", ""
	f.client.afterRerun, f.client.rerunApplied = &after, true
	f.persist(t, "run-shortage", again)
	*f.now = f.now.Add(time.Minute)
	f.observe(t)
	if len(f.client.rerunCalls) != 1 || f.eventCount(ciShortageRecoveryOutcomeEvent) != 2 {
		t.Fatalf("reconciled rerun calls = %v, outcomes = %d, want a read-only confirmation", f.client.rerunCalls, f.eventCount(ciShortageRecoveryOutcomeEvent))
	}
}

func TestCIShortageRecoveryLooksForReplacementWhenAlreadyRunning(t *testing.T) {
	f := newShortageFixture(t)
	f.client.rerunErr = errors.New("gh api rerun failed workflow jobs: exit status 1\n{\"message\":\"This workflow is already running\"} (HTTP 403)")

	verdict := f.observe(t)

	state, _ := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !shortageGate(verdict) || state.LastRerunOutcome != "confirmed-already-running" || state.Replacement == nil ||
		len(f.client.rerunCalls) != 1 {
		t.Fatalf("already running = %s/%+v with calls %v, want the replacement observed without another write", verdict.status(), state, f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryRestartPreservesWindowAndReplacementIdentity(t *testing.T) {
	f := newShortageFixture(t)
	first := f.observe(t)
	f.persist(t, "run-shortage", first)
	started := *f.now
	recorded, _ := ciShortageRecoveryFromEvidence(first.Evidence)

	*f.now = f.now.Add(10 * time.Second)
	restarted := f.observe(t)

	state, ok := ciShortageRecoveryFromEvidence(restarted.Evidence)
	if !ok || !shortageGate(restarted) || !state.Window.WindowStarted.Equal(started) ||
		!state.Window.NextAttempt.Equal(recorded.Window.NextAttempt) ||
		state.Replacement == nil || state.Replacement.RunID != 101 || state.Replacement.Attempt != 2 {
		t.Fatalf("restart = %s/%+v, want the same window, next attempt and replacement identity", restarted.status(), state)
	}

	// The replacement is now visible in the rollup: the window gives way to
	// the ordinary CI wait.
	f.client.prs[gateTestBranch].StatusCheckRollup = "pending"
	*f.now = f.now.Add(ciShortageReadRetryInterval)
	observed := f.observe(t)
	if shortageGate(observed) || len(f.client.rerunCalls) != 1 {
		t.Fatalf("running replacement = %s/%v, want the ordinary CI wait without another write", observed.status(), observed.Evidence)
	}
}

func TestCIShortageRecoveryFurtherWriteNeedsNewerAttemptAndHourlyCadence(t *testing.T) {
	f := newShortageFixture(t)
	first := f.observe(t)
	f.persist(t, "run-shortage", first)
	started := *f.now

	// The same attempt still shows the shortage: never written twice.
	*f.now = f.now.Add(time.Minute)
	f.client.afterRerun = nil
	same := f.observe(t)
	if len(f.client.rerunCalls) != 1 {
		t.Fatalf("repeat shortage on the rerun attempt wrote again: %v", f.client.rerunCalls)
	}
	f.persist(t, "run-shortage", same)

	// The replacement attempt fails with fresh shortage evidence before the
	// hour has passed: the write waits for the hourly cadence.
	*f.now = f.now.Add(time.Minute)
	f.setFailures(2,
		shortageFailure(238, "build (macos-latest)", github.ManagedCIRunnerShortage, 2),
		shortageFailure(240, "CI / quality-gate", github.ManagedCIDependentFailure, 2),
	)
	early := f.observe(t)
	state, _ := ciShortageRecoveryFromEvidence(early.Evidence)
	if len(f.client.rerunCalls) != 1 || state.LastRerunOutcome != "awaiting-hourly-write" ||
		!state.Window.NextAttempt.Equal(started.Add(ciShortageRecoveryInterval)) {
		t.Fatalf("early newer-attempt shortage = %+v with calls %v, want the write deferred to the hour", state, f.client.rerunCalls)
	}
	f.persist(t, "run-shortage", early)

	*f.now = started.Add(ciShortageRecoveryInterval)
	after := shortageSource(3)
	after.Status, after.Conclusion = "queued", ""
	f.client.afterRerun = &after
	f.observe(t)
	if len(f.client.rerunCalls) != 2 {
		t.Fatalf("hourly newer-attempt shortage calls = %v, want a second single request", f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryReentryKeepsWindowAfterReplacementWait(t *testing.T) {
	f := newShortageFixture(t)
	f.observe(t)
	started := *f.now

	// The Run left the window for the replacement's ordinary CI wait and
	// the replacement then failed on another shortage.
	*f.now = f.now.Add(10 * time.Minute)
	f.setFailures(2,
		shortageFailure(238, "build (macos-latest)", github.ManagedCIRunnerShortage, 2),
		shortageFailure(240, "CI / quality-gate", github.ManagedCIDependentFailure, 2),
	)
	verdict := f.observe(t)

	state, _ := ciShortageRecoveryFromEvidence(verdict.Evidence)
	if !shortageGate(verdict) || len(f.client.rerunCalls) != 1 || !state.Window.WindowStarted.Equal(started) ||
		state.LastRerunOutcome != "awaiting-hourly-write" {
		t.Fatalf("re-entry = %s/%+v with calls %v, want the original window and hourly cadence", verdict.status(), state, f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryContinuationCannotReplayPredecessorIntent(t *testing.T) {
	f := newShortageFixture(t)
	f.client.rerunErr = errors.New("gh api rerun failed workflow jobs: context deadline exceeded")
	f.client.afterRerun = nil
	first := f.observe(t)
	f.persist(t, "run-shortage", first)

	*f.now = f.now.Add(2 * time.Hour)
	if err := f.log.Log(events.Event{
		Type: "run.continued", Timestamp: *f.now, RunID: "run-next", Issue: 42,
		Payload: map[string]any{"branch": gateTestBranch, "previous_run_id": "run-shortage"},
	}); err != nil {
		t.Fatal(err)
	}
	f.client.rerunErr = nil
	continued := f.observeIn(t.Context(), "run-next")

	state, _ := ciShortageRecoveryFromEvidence(continued.Evidence)
	if !shortageGate(continued) || len(f.client.rerunCalls) != 1 || !state.Window.WindowStarted.Equal(*f.now) ||
		state.LastRerunOutcome != "attempt-already-rerun" {
		t.Fatalf("continuation = %s/%+v with calls %v, want a fresh window that cannot replay attempt 1", continued.status(), state, f.client.rerunCalls)
	}

	f.setFailures(2,
		shortageFailure(238, "build (macos-latest)", github.ManagedCIRunnerShortage, 2),
		shortageFailure(240, "CI / quality-gate", github.ManagedCIDependentFailure, 2),
	)
	f.persist(t, "run-next", continued)
	*f.now = f.now.Add(time.Minute)
	f.observeIn(t.Context(), "run-next")
	if len(f.client.rerunCalls) != 2 {
		t.Fatalf("fresh shortage on a newer attempt calls = %v, want one further write", f.client.rerunCalls)
	}
}

func TestCIShortageRecoveryFinalReadOnlyObservationAtTheBound(t *testing.T) {
	setup := func(t *testing.T) *shortageFixture {
		f := newShortageFixture(t)
		f.client.rerunErr = errors.New("gh api rerun failed workflow jobs: connection reset")
		f.client.afterRerun = nil
		first := f.observe(t)
		f.persist(t, "run-shortage", first)
		*f.now = f.now.Add(ciShortageRecoveryBound)
		f.client.rerunErr = nil
		return f
	}

	t.Run("unresolved exhausts", func(t *testing.T) {
		f := setup(t)
		statusCalls := f.status.calls

		verdict := f.observe(t)

		if verdict.Action != lifecycleFailure || stringEvidence(verdict.Evidence, "reason") != ciRecoveryExhaustedReason ||
			stringEvidence(verdict.Evidence, "external_gate") != ciShortageRecoveryGate {
			t.Fatalf("bound = %s/%v, want %s", verdict.status(), verdict.Evidence, ciRecoveryExhaustedReason)
		}
		state, ok := ciShortageRecoveryFromEvidence(verdict.Evidence)
		if _, entry := verdict.Evidence[ciShortageEvidenceKey].(map[string]any); !entry {
			t.Fatalf("exhaustion evidence = %v, want the verified shortage that opened the window", verdict.Evidence)
		}
		if !ok || len(state.ShortageEvidence) == 0 || stringEvidence(verdict.Evidence, "last_rerun_outcome") == "" {
			t.Fatalf("exhaustion evidence = %v, want shortage evidence and the last outcome", verdict.Evidence)
		}
		if len(f.client.rerunCalls) != 1 || f.status.calls != statusCalls {
			t.Fatalf("bound made rerun calls %v and %d status probes, want a read-only observation", f.client.rerunCalls, f.status.calls-statusCalls)
		}
	})

	t.Run("verified replacement keeps its ordinary CI wait", func(t *testing.T) {
		f := setup(t)
		replacement := shortageSource(1)
		replacement.RunID, replacement.RunNumber = 102, 5289
		replacement.Status, replacement.Conclusion = "queued", ""
		f.client.observation.Replacement = &replacement

		verdict := f.observe(t)

		wait, _ := verdict.Evidence["ci_wait"].(map[string]any)
		if wait == nil || wait["execution_id"] != "actions:273743359:102:1" {
			t.Fatalf("replacement CI wait = %v, want one bound to the verified replacement", verdict.Evidence["ci_wait"])
		}
		if verdict.Action != lifecycleAwait || shortageGate(verdict) || len(f.client.rerunCalls) != 1 {
			t.Fatalf("replacement at the bound = %s/%v, want the ordinary CI wait", verdict.status(), verdict.Evidence)
		}
	})

	t.Run("authoritative green leaves the window", func(t *testing.T) {
		f := setup(t)
		f.client.prs[gateTestBranch].StatusCheckRollup = "success"
		f.client.prs[gateTestBranch].CIFailedWorkflow = nil

		verdict := f.observe(t)

		if shortageGate(verdict) || stringEvidence(verdict.Evidence, "reason") == ciRecoveryExhaustedReason {
			t.Fatalf("green at the bound = %s/%v, want the ordinary lifecycle", verdict.status(), verdict.Evidence)
		}
	})
}

func TestCIShortageRecoveryAbortStopsProbesAndReruns(t *testing.T) {
	f := newShortageFixture(t)
	first := f.observe(t)
	f.persist(t, "run-shortage", first)
	*f.now = f.now.Add(2 * ciShortageRecoveryInterval)
	statusCalls := f.status.calls
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	verdict := f.observeIn(ctx, "run-shortage")

	if verdict.Action != lifecycleAborted || len(f.client.rerunCalls) != 1 || f.status.calls != statusCalls {
		t.Fatalf("abort = %s with rerun calls %v and %d status probes, want nothing further", verdict.status(), f.client.rerunCalls, f.status.calls-statusCalls)
	}
}

func TestCIShortageRecoveryWaitIsABoundedSchedulerOperation(t *testing.T) {
	layout := paths.NewLayout(nil, t.TempDir())
	batchDir := filepath.Join(layout.SandmanDir, "batches", "batch-shortage")
	if err := (&batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{{
		ID: "batch-shortage", Path: batchDir, Status: batchindex.StatusActive, Kind: batchindex.KindIssue,
	}}}).Save(layout.BatchesIndexPath); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	startedAt := now.Add(-2 * time.Hour)
	awaitedAt := now.Add(-time.Minute)
	nextAttempt := now.Add(40 * time.Minute)
	recovery := ciShortageRecoveryState{
		Window: recoveryWindow{WindowStarted: startedAt, NextAttempt: nextAttempt},
		ciShortageDetail: ciShortageDetail{
			Repository: "owner/repo", Issue: 42, Branch: "42-ci", PullRequest: 17, HeadSHA: "head",
		},
	}
	await := (&lifecycleObserver{runSession: &runSession{}}).ciShortageAwait(nil, "42-ci", recovery, "").Evidence
	await["await"], await["base_branch"], await["batch_id"] = true, "main", "batch-shortage"
	eventLog := []events.Event{
		{Type: "run.started", Timestamp: startedAt.Add(-time.Hour), RunID: "run-ci", Issue: 42,
			Payload: map[string]any{"branch": "42-ci", "base_branch": "main", "batch_id": "batch-shortage"}},
		{Type: "run.await", Timestamp: awaitedAt, RunID: "run-ci", Issue: 42, Payload: await},
	}

	ready := FindReadyContinuationsAt(eventLog, layout, now)
	if len(ready) != 1 || ready[0].Wait == nil {
		t.Fatalf("shortage recovery continuation = %#v, want one recovered wait", ready)
	}
	wait := ready[0].Wait
	wantOperationID := fmt.Sprintf("ci-shortage-recovery:%d", startedAt.Unix())
	if wait.Ready || wait.OperationID != wantOperationID ||
		!wait.OperationDeadline.Equal(startedAt.Add(ciShortageRecoveryBound)) ||
		!wait.NextPollAt.Equal(nextAttempt) ||
		!wait.LeaseExpiresAt.Equal(awaitedAt.Add(daemon.RunRecoveryGrace)) {
		t.Fatalf("scheduler wait = %+v, want operation %q bounded at 24 hours and sleeping until the next attempt", wait, wantOperationID)
	}

	states := events.ProjectRunStates(eventLog)
	stale := daemon.RunWait{
		Protocol: "run-wait/v1", RunID: "run-ci", BatchID: "batch-shortage",
		LeaseExpiresAt: now.Add(daemon.RunRecoveryGrace), OperationID: "old-operation",
		NextPollAt: now.Add(5 * time.Minute),
	}
	reconciled, changed, valid := reconcileRecoveryWait(stale, states[0])
	if !valid || !changed || reconciled.OperationID != wantOperationID || !reconciled.NextPollAt.Equal(nextAttempt) {
		t.Fatalf("checkpoint reconciliation = %+v changed=%v valid=%v", reconciled, changed, valid)
	}
}
