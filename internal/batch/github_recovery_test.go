package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// An unreadable event log hides the window. The Run fails closed into a wait
// and does not open a new window that would restart the 24-hour bound.
func TestGitHubRecovery_UnreadableEventLogWaitsWithoutNewWindow(t *testing.T) {
	session := &runSession{
		issueNumber: 42, issueState: "open", runID: "row",
		deps: runDeps{github: resolveGitHubRoles(&fakeGitHubClient{FindPRErr: errors.New("gh pr list: exit status 1")}), eventLog: unreadableEventLog{}, errorLog: io.Discard},
		opts: runSessionOptions{currentHead: func(string) (string, error) { return "current-sha", nil }},
	}
	verdict := newLifecycleObserver(session).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: "row", HostPathsReady: true, AttemptStatus: "success",
	})
	if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != string(gateGitHubUnavailable) {
		t.Fatalf("verdict = %s/%v, want a GitHub recovery wait", verdict.status(), verdict.Evidence)
	}
	if _, ok := verdict.Evidence[githubRecoveryKey]; ok {
		t.Fatalf("unreadable log opened a recovery window: %v", verdict.Evidence)
	}
}

// A typed nil status client reports unknown health instead of panicking.
func TestGitHubRecovery_NilStatusPageClientIsUnreachable(t *testing.T) {
	var client *github.StatusPageClient
	if _, err := client.GitHubStatus(t.Context()); err == nil {
		t.Fatal("nil status client reported health")
	}
}

// fakeGitHubStatus is the injected githubstatus.com health check.
type fakeGitHubStatus struct {
	mu      sync.Mutex
	onCheck func()
	report  github.StatusReport
	err     error
	calls   int
}

func (f *fakeGitHubStatus) GitHubStatus(context.Context) (github.StatusReport, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.onCheck != nil {
		f.onCheck()
	}
	return f.report, f.err
}

type githubRecoveryFixture struct {
	t       *testing.T
	now     time.Time
	log     *spyEventLog
	client  *fakeGitHubClient
	status  *fakeGitHubStatus
	lookups int
	runID   string
}

func newGitHubRecoveryFixture(t *testing.T) *githubRecoveryFixture {
	f := &githubRecoveryFixture{
		t: t, now: time.Unix(1_800_000_000, 0).UTC(), log: &spyEventLog{},
		status: &fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}},
		runID:  "261030010000-gh-42",
	}
	f.client = &fakeGitHubClient{
		FindPRErr:        errors.New("gh pr list: exit status 1"),
		OnFindPRByBranch: func() { f.lookups++ },
		PRs: map[string]*github.PR{gateTestBranch: {
			Number: 33, State: "merged", Merged: true, HeadRefName: gateTestBranch, HeadRefOid: "current-sha", Body: "Closes #42",
			BaseRefName: "main",
		}},
	}
	_ = f.log.Log(events.Event{Type: "run.started", RunID: f.runID, Issue: 42, Timestamp: f.now.Add(-time.Hour), Payload: map[string]any{"branch": gateTestBranch}})
	return f
}

func (f *githubRecoveryFixture) checker() github.StatusChecker {
	if f.status == nil {
		return nil
	}
	return f.status
}

func (f *githubRecoveryFixture) session() *runSession {
	return &runSession{
		issueNumber: 42, issueState: "open", runID: f.runID, baseBranch: "main",
		deps: runDeps{github: resolveGitHubRoles(f.client), eventLog: f.log, errorLog: io.Discard, githubStatus: f.checker()},
		opts: runSessionOptions{
			now:         func() time.Time { return f.now },
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}
}

// observe runs one runtime observation and persists a resulting wait, as
// both the row driver and the foreground observer do.
func (f *githubRecoveryFixture) observe(ctx context.Context) lifecycleVerdict {
	f.t.Helper()
	s := f.session()
	verdict := newLifecycleObserver(s).Observe(ctx, lifecycleObservationRequest{
		WorkDir: f.t.TempDir(), Branch: gateTestBranch, RunID: f.runID, HostPathsReady: true, AttemptStatus: "success",
	})
	if verdict.Action == lifecycleAwait {
		s.emitAwait(ctx, f.runID, AgentRunResult{Branch: gateTestBranch}, verdict.Evidence)
	}
	return verdict
}

func githubRecoveryOf(t *testing.T, verdict lifecycleVerdict) githubRecovery {
	t.Helper()
	if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != string(gateGitHubUnavailable) || verdict.Evidence["reason"] != string(githubUnavailableReason) {
		t.Fatalf("verdict = %s/%v, want a github-unavailable wait", verdict.status(), verdict.Evidence)
	}
	recovery, ok := githubRecoveryFromEvidence(verdict.Evidence)
	if !ok {
		t.Fatalf("wait carries no recovery window: %v", verdict.Evidence)
	}
	return recovery
}

// Issue #2938: a lookup failure waits for GitHub instead of failing the Run,
// with or without a prior bounded operation.
func TestGitHubRecovery_LookupFailureWaits(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	recovery := githubRecoveryOf(t, f.observe(t.Context()))
	if !recovery.WindowStarted.Equal(f.now) || !recovery.NextAttempt.Equal(f.now.Add(10*time.Minute)) {
		t.Fatalf("recovery = %+v, want next attempt in ten minutes", recovery)
	}
	if f.lookups != 2 || f.status.calls != 1 || recovery.LookupAttempts != 2 || recovery.StatusChecks != 1 {
		t.Fatalf("lookups=%d status checks=%d recovery=%+v, want one verified retry", f.lookups, f.status.calls, recovery)
	}
}

func TestGitHubRecovery_CancelDuringVerification(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.status.onCheck = cancel
	if v := f.observe(ctx); v.Action != lifecycleAborted || f.lookups != 1 {
		t.Fatalf("cancelled verification = %+v, lookups=%d; want abort without retry", v, f.lookups)
	}
}

func TestGitHubRecovery_UsageLimitKeepsQuotaRecoveryPath(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	verdict := newLifecycleObserver(f.session()).Observe(t.Context(), lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: f.runID,
		HostPathsReady: true, AttemptStatus: "failure", UsageLimitReached: true,
	})
	if verdict.handled() {
		t.Fatalf("usage-limit lookup failure selected %s/%v, want quota handling", verdict.status(), verdict.Evidence)
	}
	if f.lookups != 1 || f.status.calls != 0 {
		t.Fatalf("lookups=%d status checks=%d, want one failed lookup and no GitHub recovery wait", f.lookups, f.status.calls)
	}
}

func TestSelectedOrdinaryRetryRequiresLatestUnconsumedCapacityHandoff(t *testing.T) {
	const runID = "row"
	want := ordinaryRetryState{PreviousStatus: "failure", AttemptsCompleted: 1, MaxAttempts: 2}
	capacity := events.Event{Type: "run.capacity_queued", RunID: runID, Payload: map[string]any{
		ordinaryRetryKey: want.payload(),
	}}

	for _, tc := range []struct {
		name      string
		following []string
		selected  bool
	}{
		{name: "selected capacity handoff", selected: true},
		{name: "continuation preserves handoff", following: []string{"run.continued"}, selected: true},
		{name: "await consumes handoff", following: []string{"run.await"}},
		{name: "retry consumes handoff", following: []string{"run.retry"}},
		{name: "terminal event consumes handoff", following: []string{"run.finished"}},
		{name: "abort consumes handoff", following: []string{"run.aborted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &spyEventLog{}
			if err := log.Log(capacity); err != nil {
				t.Fatal(err)
			}
			for _, eventType := range tc.following {
				if err := log.Log(events.Event{Type: eventType, RunID: runID}); err != nil {
					t.Fatal(err)
				}
			}
			got, selected := selectedOrdinaryRetry(log, runID)
			if selected != tc.selected || selected && got != want {
				t.Fatalf("selected retry = %+v, %t; want %+v, %t", got, selected, want, tc.selected)
			}
		})
	}
}

func TestBatchRowDriverGates_RecordReadyPreservesOnlySelectedRetryHandoff(t *testing.T) {
	const runID = "retry-ready-row"
	want := ordinaryRetryState{PreviousStatus: "failure", AttemptsCompleted: 1, MaxAttempts: 2}
	newer := ordinaryRetryState{PreviousStatus: "failure", AttemptsCompleted: 2, MaxAttempts: 2}
	for _, tc := range []struct {
		name          string
		consumeBefore bool
		explicit      *ordinaryRetryState
		selectNew     bool
		want          ordinaryRetryState
		wantSelected  bool
	}{
		{name: "pending handoff", want: want, wantSelected: true},
		{name: "await consumed handoff", consumeBefore: true},
		{name: "stale explicit handoff after await", consumeBefore: true, explicit: &want},
		{name: "explicit newer evidence", explicit: &newer, selectNew: true, want: newer, wantSelected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &spyEventLog{events: []events.Event{{
				Type: "run.capacity_queued", RunID: runID,
				Payload: map[string]any{ordinaryRetryKey: want.payload()},
			}}}
			if tc.consumeBefore {
				if err := log.Log(events.Event{Type: "run.await", RunID: runID}); err != nil {
					t.Fatal(err)
				}
			}
			gates := &batchRowDriverGates{log: log, batchID: "batch"}
			extras := map[string]any{"reason": "ready"}
			if tc.explicit != nil {
				extras[ordinaryRetryKey] = tc.explicit.payload()
			}
			var selectedRetry *ordinaryRetryState
			if tc.selectNew {
				selectedRetry = tc.explicit
			}
			err := gates.RecordReady(RunSpec{RunID: runID, IssueNumber: 42, Branch: "42-fix", BaseBranch: "main"}, ContinuationCursor{}, extras, selectedRetry, time.Now())
			if err != nil {
				t.Fatalf("RecordReady: %v", err)
			}
			history := log.snapshot()
			got, selected := ordinaryRetryFromEvidence(history[len(history)-1].Payload)
			if selected != tc.wantSelected || selected && got != tc.want {
				t.Fatalf("ready event retry = %+v, %t; want %+v, %t; payload=%v", got, selected, tc.want, tc.wantSelected, history[len(history)-1].Payload)
			}
		})
	}
}

func TestGitHubRecovery_ForegroundNoopReturnsRetryableNonSuccess(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	f.client.PRs[gateTestBranch] = &github.PR{
		Number: 33, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha",
		StatusCheckRollup: "success", ReviewDecision: "REVIEW_REQUIRED", MergeStateStatus: "BLOCKED",
	}
	session := f.session()
	session.opts.lifecycleWait = func(context.Context, time.Duration) error {
		f.client.FindPRErr = nil
		f.now = f.now.Add(githubRecoveryInterval)
		return nil
	}
	observer := newLifecycleObserver(session)
	request := lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: f.runID,
		HostPathsReady: true, AttemptStatus: "agent-error",
	}
	initial := observer.Observe(t.Context(), request)
	if initial.Action != lifecycleAwait || initial.Evidence["gate"] != string(gateGitHubUnavailable) {
		t.Fatalf("initial observation = %s/%v, want GitHub recovery wait", initial.status(), initial.Evidence)
	}
	session.emitAwait(t.Context(), f.runID, AgentRunResult{Branch: gateTestBranch}, initial.Evidence)

	verdict := observer.waitForTransition(t.Context(), request, AgentRunResult{Branch: gateTestBranch}, initial)
	if verdict.Action != lifecycleFailure || verdict.Kind != lifecycleVerdictOrdinaryRetry {
		t.Fatalf("recovered observation = %s/%v, want ordinary retry for retryable non-success", verdict.status(), verdict)
	}
}

func TestGitHubRecovery_ForegroundDeadlineReobservationPersistsRecoveryWindow(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	session := f.session()
	reviewDeadline := f.now.Add(-time.Second)
	request := lifecycleObservationRequest{
		WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: f.runID,
		HostPathsReady: true, AttemptStatus: "success",
	}
	var recoveryAtSleep githubRecovery
	var windowOpenAtSleep bool
	session.opts.lifecycleWait = func(context.Context, time.Duration) error {
		recoveryAtSleep, _, windowOpenAtSleep, _ = newLifecycleObserver(session).githubRecoveryWindow(f.runID)
		return errLifecycleObservationTestStop
	}
	initial := lifecycleVerdict{
		Action: lifecycleAwait,
		Evidence: map[string]any{
			"gate":   string(gateReviewTimeout),
			"reason": string(reviewTimeoutReason),
			"review_request": map[string]any{
				"deadline_unix_seconds": reviewDeadline.Unix(),
			},
		},
	}

	verdict := newLifecycleObserver(session).waitForTransition(t.Context(), request, AgentRunResult{Branch: gateTestBranch}, initial)
	if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != string(gateGitHubUnavailable) {
		t.Fatalf("foreground observation = %s/%v, want a GitHub recovery wait", verdict.status(), verdict.Evidence)
	}
	if !windowOpenAtSleep {
		t.Fatal("GitHub recovery window was not persisted before the first sleep")
	}
	if !recoveryAtSleep.WindowStarted.Equal(f.now) || !recoveryAtSleep.NextAttempt.Equal(f.now.Add(githubRecoveryInterval)) {
		t.Fatalf("recovery at first sleep = %+v, want window start %v and next attempt %v",
			recoveryAtSleep, f.now, f.now.Add(githubRecoveryInterval))
	}

	restarted, _, open, unknown := newLifecycleObserver(f.session()).githubRecoveryWindow(f.runID)
	if unknown || !open || restarted != recoveryAtSleep {
		t.Fatalf("restarted recovery = %+v, open=%t unknown=%t; want persisted window %+v",
			restarted, open, unknown, recoveryAtSleep)
	}
}

// A foreground deadline re-observation that selects a GitHub recovery wait
// persists it with the retained review or CI operation intact: the wait keeps
// the prior identity-valid operation and its original deadline, which are
// judged only after GitHub recovers.
func TestGitHubRecovery_ForegroundDeadlineReobservationRetainsOperation(t *testing.T) {
	const head = "current-sha"
	for _, tc := range []struct {
		name, key string
		operation func(now time.Time) map[string]any
	}{
		{"expired review request", "review_request", func(now time.Time) map[string]any {
			deadline := now.Add(-time.Second)
			return map[string]any{"review_request": map[string]any{
				"protocol": "review-wait/v1", "repository": "owner/repo", "pull_request": 33,
				"head_sha": head, "trigger_id": "1001", "trigger_prefix": "/sandman review",
				"trigger_created_at":    deadline.Add(-10 * time.Minute).Format(time.RFC3339Nano),
				"confirmed_at":          deadline.Add(-10 * time.Minute).Format(time.RFC3339Nano),
				"started_unix_seconds":  int(deadline.Unix()) - 600,
				"deadline_unix_seconds": int(deadline.Unix()), "effective_timeout_seconds": 600,
				"poll_plan": []int{30},
			}}
		}},
		{"expired CI wait", "ci_wait", func(now time.Time) map[string]any {
			timeout := int64(ciWaitTimeout / time.Second)
			evidence, err := ciWaitEvidenceFromRegistration(ciWaitRegistration{
				Protocol: ciWaitProtocol, PullRequest: 33, HeadSHA: head,
				StartedUnixSeconds:   now.Unix() - 2*timeout,
				DeadlineUnixSeconds:  now.Unix() - timeout,
				EffectiveTimeoutSecs: timeout,
			}, 33)
			if err != nil {
				t.Fatalf("build CI operation: %v", err)
			}
			return evidence
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGitHubRecoveryFixture(t)
			session := f.session()
			operation := tc.operation(f.now)
			session.emitAwait(t.Context(), f.runID, AgentRunResult{Branch: gateTestBranch}, cloneLifecycleExtras(operation))
			if _, established := newLifecycleObserver(session).priorOperationEvidence(f.runID, gateTestBranch, head); !established {
				t.Fatal("fixture operation is not identity-valid, so it could never be retained")
			}
			persisted := len(f.log.snapshot())
			sleeps := 0
			session.opts.lifecycleWait = func(context.Context, time.Duration) error {
				sleeps++
				return errLifecycleObservationTestStop
			}
			request := lifecycleObservationRequest{
				WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: f.runID,
				HostPathsReady: true, AttemptStatus: "success",
			}

			verdict := newLifecycleObserver(session).waitForTransition(t.Context(), request, AgentRunResult{Branch: gateTestBranch},
				lifecycleVerdict{Action: lifecycleAwait, Evidence: cloneLifecycleExtras(operation)})
			if verdict.Action != lifecycleAwait || verdict.Evidence["gate"] != string(gateGitHubUnavailable) {
				t.Fatalf("foreground observation = %s/%v, want a GitHub recovery wait", verdict.status(), verdict.Evidence)
			}
			if _, ok := verdict.Evidence[tc.key]; !ok {
				t.Fatalf("GitHub recovery wait dropped the retained %s: %v", tc.key, verdict.Evidence)
			}
			if sleeps != 1 {
				t.Fatalf("lifecycle sleeps = %d, want the single hourly sleep", sleeps)
			}

			var awaits []events.Event
			for _, event := range f.log.snapshot()[persisted:] {
				if event.Type == "run.await" {
					awaits = append(awaits, event)
				}
			}
			if len(awaits) != 1 {
				t.Fatalf("persisted %d run.await events before the hourly sleep, want exactly the recovery wait", len(awaits))
			}
			payload := awaits[0].Payload
			if payload["gate"] != string(gateGitHubUnavailable) {
				t.Fatalf("persisted wait gate = %v, want %s", payload["gate"], gateGitHubUnavailable)
			}
			if _, ok := payload[tc.key]; !ok {
				t.Fatalf("persisted recovery wait lost the retained %s: %v", tc.key, payload)
			}
			if _, ok := githubRecoveryFromEvidence(payload); !ok {
				t.Fatalf("persisted recovery wait carries no recovery window: %v", payload)
			}
			if retained, established := newLifecycleObserver(f.session()).priorOperationEvidence(f.runID, gateTestBranch, head); !established || retained[tc.key] == nil {
				t.Fatalf("after restart the established %s is gone: %v established=%t", tc.key, retained, established)
			}
		})
	}
}

// Before the next hourly attempt, observation neither looks up the pull
// request nor checks GitHub's status, and the wait evidence is unchanged.
func TestGitHubRecovery_NoAttemptBeforeTenMinutes(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	first := githubRecoveryOf(t, f.observe(t.Context()))
	f.now = f.now.Add(10*time.Minute - time.Second)
	second := githubRecoveryOf(t, f.observe(t.Context()))
	if f.lookups != 2 || f.status.calls != 1 || second != first {
		t.Fatalf("lookups=%d status=%d recovery=%+v, want no attempt and the same window %+v", f.lookups, f.status.calls, second, first)
	}
}

// A status page reporting an outage skips the lookup and keeps waiting.
func TestGitHubRecovery_OutageSkipsLookup(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	f.status.report = github.StatusReport{Indicator: "major", Outage: true, Description: "Partial System Outage"}
	first := githubRecoveryOf(t, f.observe(t.Context()))
	if first.LookupAttempts != 1 || first.StatusChecks != 1 || first.LastStatus != "outage" {
		t.Fatalf("initial outage should suppress immediate retry: %+v", first)
	}
	f.now = f.now.Add(10 * time.Minute)
	recovery := githubRecoveryOf(t, f.observe(t.Context()))
	if f.lookups != 1 || f.status.calls != 2 {
		t.Fatalf("lookups=%d status=%d, want two checks and only original lookup", f.lookups, f.status.calls)
	}
	if !recovery.WindowStarted.Equal(first.WindowStarted) || !recovery.NextAttempt.Equal(f.now.Add(githubRecoveryInterval)) || recovery.LastStatus != "outage" {
		t.Fatalf("recovery = %+v, want the same window, an outage record and the next attempt in ten minutes", recovery)
	}
}

// A healthy status page lets the lookup run; its success resumes the normal
// lifecycle decision.
func TestGitHubRecovery_HealthyStatusAttemptsAndRecovers(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	githubRecoveryOf(t, f.observe(t.Context()))
	f.client.FindPRErr = nil
	f.now = f.now.Add(10 * time.Minute)
	verdict := f.observe(t.Context())
	if f.status.calls != 2 || f.lookups != 3 {
		t.Fatalf("lookups=%d status=%d, want a status check then a lookup", f.lookups, f.status.calls)
	}
	if verdict.Action != lifecycleSuccess {
		t.Fatalf("recovered observation = %s/%v, want the merged pull request's success", verdict.status(), verdict.Evidence)
	}
}

// An unreachable status page is unknown health: the lookup is attempted.
func TestGitHubRecovery_UnreachableStatusAttempts(t *testing.T) {
	for name, status := range map[string]*fakeGitHubStatus{
		"status error": {err: errors.New("dial tcp: i/o timeout")},
		"no checker":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGitHubRecoveryFixture(t)
			if status == nil {
				f.status = nil
			} else {
				f.status = status
			}
			githubRecoveryOf(t, f.observe(t.Context()))
			f.now = f.now.Add(10 * time.Minute)
			recovery := githubRecoveryOf(t, f.observe(t.Context()))
			if f.lookups != 3 || recovery.LookupAttempts != 3 || recovery.LastStatus != "unreachable" {
				t.Fatalf("lookups=%d recovery=%+v, want the lookup attempted on unknown health", f.lookups, recovery)
			}
		})
	}
}

func TestGitHubRecovery_LastWaitStopsAtOriginalBound(t *testing.T) {
	for _, outage := range []bool{false, true} {
		t.Run(fmt.Sprintf("outage=%t", outage), func(t *testing.T) {
			f := newGitHubRecoveryFixture(t)
			bound := f.now.Add(24 * time.Hour)
			githubRecoveryOf(t, f.observe(t.Context()))
			f.status.report.Outage = outage
			f.now = bound.Add(-5 * time.Minute)
			wait := f.observe(t.Context())
			if next, ok := githubRecoveryNextAttempt(wait.Evidence); !ok || !next.Equal(bound) {
				t.Errorf("last poll = %v, want %v", next, bound)
			}
			// Restart from an older scheduler that persisted an overshooting wait.
			wait.Evidence[githubRecoveryKey].(map[string]any)["next_attempt_unix_seconds"] = bound.Add(5 * time.Minute).Unix()
			f.session().emitAwait(t.Context(), f.runID, AgentRunResult{Branch: gateTestBranch}, wait.Evidence)
			checks := f.status.calls
			f.now = bound
			if v := f.observe(t.Context()); v.Action != lifecycleFailure || v.Evidence["reason"] != string(lookupGateReason) || f.status.calls != checks+1 {
				t.Fatalf("at bound: %s/%v, want final gated failure", v.status(), v.Evidence)
			}
		})
	}
}

// Only 24 hours of continuous failed recovery ends the Run, and outage hours
// count towards it.
func TestGitHubRecovery_TwentyFourHoursFail(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	githubRecoveryOf(t, f.observe(t.Context()))
	for hour := 1; hour < 24; hour++ {
		f.now = f.now.Add(time.Hour)
		f.status.report.Outage = hour%2 == 0
		githubRecoveryOf(t, f.observe(t.Context()))
	}
	f.now = f.now.Add(time.Hour)
	f.status.report.Outage = false
	verdict := f.observe(t.Context())
	if verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(lookupGateReason) || verdict.Evidence["lookup_error"] != "lookup-failed" {
		t.Fatalf("after 24 hours = %s/%v, want GATE_LOOKUP_FAILED", verdict.status(), verdict.Evidence)
	}
	if _, ok := verdict.Evidence["gate"]; ok {
		t.Fatalf("terminal failure carries a wait gate: %v", verdict.Evidence)
	}
	if lifecycleFailureRecoverable(githubUnavailableReason) != true {
		t.Fatal("GITHUB_UNAVAILABLE must be classified as a recoverable wait")
	}
}

// `sandman run --continue` after GATE_LOOKUP_FAILED is a new RunID: it
// attempts observation immediately and opens a fresh 24-hour window.
func TestGitHubRecovery_ContinueStartsFreshWindow(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	githubRecoveryOf(t, f.observe(t.Context()))
	f.now = f.now.Add(25 * time.Hour)
	if verdict := f.observe(t.Context()); verdict.Action != lifecycleFailure {
		t.Fatalf("expired window = %s, want failure", verdict.status())
	}
	_ = f.log.Log(events.Event{Type: "run.finished", RunID: f.runID, Issue: 42, Timestamp: f.now, Payload: map[string]any{"status": "failure", "reason": string(lookupGateReason)}})
	previous := f.runID
	f.runID = "261031020000-gh-42"
	_ = f.log.Log(events.Event{Type: "run.continued", RunID: f.runID, Issue: 42, Timestamp: f.now, Payload: map[string]any{"branch": gateTestBranch, "previous_run_id": previous}})
	lookups, checks := f.lookups, f.status.calls
	recovery := githubRecoveryOf(t, f.observe(t.Context()))
	if f.lookups != lookups+2 || f.status.calls != checks+1 {
		t.Fatalf("continuation did not attempt immediately: lookups %d->%d status %d->%d", lookups, f.lookups, checks, f.status.calls)
	}
	if !recovery.WindowStarted.Equal(f.now) {
		t.Fatalf("continuation window = %+v, want a fresh window", recovery)
	}
}

// A wait that recovered and failed again opens a new window instead of
// reusing a superseded one.
func TestGitHubRecovery_RecoveredWindowIsNotReused(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	f.client.PRs[gateTestBranch] = &github.PR{Number: 33, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}
	githubRecoveryOf(t, f.observe(t.Context()))
	f.client.FindPRErr = nil
	f.now = f.now.Add(20 * time.Hour)
	if verdict := f.observe(t.Context()); verdict.Evidence["gate"] == string(gateGitHubUnavailable) || verdict.Action == lifecycleFailure {
		t.Fatalf("recovered observation = %s/%v", verdict.status(), verdict.Evidence)
	}
	f.client.FindPRErr = errors.New("gh pr list: exit status 1")
	f.now = f.now.Add(10 * time.Minute)
	recovery := githubRecoveryOf(t, f.observe(t.Context()))
	if !recovery.WindowStarted.Equal(f.now) {
		t.Fatalf("new outage window = %+v, want it to start now", recovery)
	}
}

// The wait takes precedence over an established review or CI deadline: an
// expired deadline is not a relaunch while GitHub cannot be observed. The
// deadline is retained unchanged for the decision after recovery.
func TestGitHubRecovery_EstablishedDeadlineIsRetainedNotEnforced(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	deadline := f.now.Add(-time.Minute).Unix()
	_ = f.log.Log(events.Event{Type: "run.await", RunID: f.runID, Issue: 42, Timestamp: f.now.Add(-30 * time.Minute), Payload: map[string]any{
		"await_reason": "pending", "gate": "pending", "branch": gateTestBranch, "ci_wait": map[string]any{
			"protocol": ciWaitProtocol, "pull_request": 33, "head_sha": "current-sha",
			"deadline_unix_seconds": deadline, "started_unix_seconds": deadline - 1800, "effective_timeout_seconds": 1800,
		},
	}})
	verdict := f.observe(t.Context())
	githubRecoveryOf(t, verdict)
	ci, ok := verdict.Evidence["ci_wait"].(map[string]any)
	if !ok || ci["deadline_unix_seconds"] != deadline {
		t.Fatalf("established CI operation not retained unchanged: %v", verdict.Evidence)
	}
}

// A restarted scheduler recovers the wait as the window's bounded operation,
// at its next scheduled attempt, even when a retained CI deadline has expired.
func TestGitHubRecovery_RestartRecoversWaitSchedule(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	recovery := githubRecovery{WindowStarted: now.Add(-2 * time.Hour), NextAttempt: now.Add(40 * time.Minute)}
	wait := githubRecoveryAwait(map[string]any{"ci_wait": map[string]any{
		"protocol": ciWaitProtocol, "pull_request": 33, "head_sha": "current-sha",
		"deadline_unix_seconds": now.Add(-time.Hour).Unix(), "started_unix_seconds": now.Add(-90 * time.Minute).Unix(), "effective_timeout_seconds": 1800,
	}}, gateTestBranch, recovery)
	states := events.ProjectRunStates([]events.Event{
		{Type: "run.started", RunID: "row", Issue: 42, Timestamp: now.Add(-3 * time.Hour), Payload: map[string]any{"branch": gateTestBranch, "batch_id": "batch"}},
		{Type: "run.await", RunID: "row", Issue: 42, Timestamp: now.Add(-20 * time.Minute), Payload: wait.Evidence},
	})
	if len(states) != 1 {
		t.Fatalf("states = %+v", states)
	}
	record, _, valid := reconcileRecoveryWait(daemon.RunWait{Protocol: "run-wait/v1", RunID: "row", BatchID: "batch", LeaseExpiresAt: now.Add(5 * time.Minute)}, states[0])
	if !valid || record.OperationID != fmt.Sprintf("github:%d", recovery.WindowStarted.Unix()) ||
		!record.OperationDeadline.Equal(recovery.bound()) || !record.NextPollAt.Equal(recovery.NextAttempt) || !record.RecoverableAt(now) {
		t.Fatalf("recovered wait = %+v valid=%v, want the GitHub window bound and next attempt", record, valid)
	}
}

// Explicit abort ends the wait at once.
func TestGitHubRecovery_AbortEndsWait(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	githubRecoveryOf(t, f.observe(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.now = f.now.Add(time.Hour)
	if verdict := f.observe(ctx); verdict.Action != lifecycleAborted {
		t.Fatalf("aborted wait = %s, want aborted", verdict.status())
	}
}

// Restart rehydrates the window from the event fold, and persistence records
// a new wait only when the recovery state changes.
func TestGitHubRecovery_PersistenceAndRestart(t *testing.T) {
	f := newGitHubRecoveryFixture(t)
	e := &runExecutor{deps: runDeps{github: resolveGitHubRoles(f.client), eventLog: f.log, errorLog: io.Discard, githubStatus: f.status,
		runSessionOpts: runSessionOptions{now: func() time.Time { return f.now }, currentHead: func(string) (string, error) { return "current-sha", nil }}}}
	row := RowSpec{RunID: f.runID, IssueNumber: 42, BaseBranch: "main", Branches: map[int]string{42: gateTestBranch}}
	observe := func() lifecycleVerdict {
		verdict := newLifecycleObserver(newRunSession(e, row)).Observe(t.Context(), lifecycleObservationRequest{
			WorkDir: t.TempDir(), Branch: gateTestBranch, RunID: f.runID, HostPathsReady: true, AttemptStatus: "success",
		})
		if verdict.Action == lifecycleAwait {
			if err := e.persistObservedAwait(t.Context(), row, verdict.Evidence); err != nil {
				t.Fatal(err)
			}
		}
		return verdict
	}
	awaits := func() int { return countEventsByType(f.log.snapshot(), "run.await") }
	first := githubRecoveryOf(t, observe())
	if awaits() != 1 {
		t.Fatalf("awaits = %d, want the opened window recorded", awaits())
	}
	f.now = f.now.Add(5 * time.Minute)
	githubRecoveryOf(t, observe())
	if awaits() != 1 {
		t.Fatalf("awaits = %d, want an unchanged skip not recorded", awaits())
	}
	// A restarted process reads the same window from the event log.
	f.now = f.now.Add(5 * time.Minute)
	f.status.report.Outage = true
	restarted := githubRecoveryOf(t, observe())
	if !restarted.WindowStarted.Equal(first.WindowStarted) || awaits() != 2 {
		t.Fatalf("restart recovery = %+v (awaits %d), want the preserved window and a recorded check", restarted, awaits())
	}
	if next, ok := githubRecoveryNextAttempt(map[string]any{"gate": string(gateGitHubUnavailable), githubRecoveryKey: restarted.payload()}); !ok || !next.Equal(restarted.NextAttempt) {
		t.Fatalf("next attempt = %v, want %v for the row driver's poll", next, restarted.NextAttempt)
	}
}
