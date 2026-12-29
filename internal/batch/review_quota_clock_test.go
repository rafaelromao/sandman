package batch

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/reviewquota"
	"github.com/rafaelromao/sandman/internal/socketpath"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestManagedReviewQuotaRecoveryKeepsRemainingBudget(t *testing.T) {
	started := time.Date(2026, 11, 25, 11, 5, 0, 0, time.UTC)
	pausedAt := started.Add(12 * time.Minute)
	recoveredAt := pausedAt.Add(3 * time.Hour)
	pr := continuityProbePR()
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{continuityBranch: pr}},
		comments: []github.PRComment{{
			ID: "trigger-1001", Body: "/sandman review", CreatedAt: started.Add(-time.Minute),
		}},
	}
	workDir := t.TempDir()
	layout := paths.NewLayout(nil, workDir)
	newSession := func(now time.Time) *runSession {
		return &runSession{
			issueNumber: 42,
			deps:        runDeps{github: resolveGitHubRoles(client), layout: layout},
			renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
			opts: runSessionOptions{
				now:         func() time.Time { return now },
				currentHead: func(string) (string, error) { return pr.HeadRefOid, nil },
			},
			reviewRegistrationNow:  func() time.Time { return now },
			reviewAttemptStartedAt: started.Add(-2 * time.Minute),
		}
	}
	if err := newSession(started).registerReviewRequest(t.Context(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeQuota := func(state reviewquota.State) {
		t.Helper()
		if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), state, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(at time.Time) lifecycleVerdict {
		observer := &lifecycleObserver{runSession: newSession(at), outcomes: continuityOutcomes}
		return observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: workDir, Branch: continuityBranch, RunID: "quota-recovery-run", HostPathsReady: true, AttemptStatus: "success", AfterAgentAttempt: true})
	}

	// A parent restarted during a recorded pause can still observe the same
	// request after its original deadline, even if the daemon is restarting.
	writeQuota(reviewquota.State{Paused: true, StartedAt: pausedAt})
	if verdict := observe(recoveredAt.Add(-time.Second)); verdict.Action != lifecycleAwait {
		t.Fatalf("during recorded pause after restart: got %s (%s), want to keep waiting", verdict.status(), verdict.Evidence["reason"])
	} else if _, _, bounded := lifecycleDeadline(verdict.Evidence); bounded {
		t.Fatalf("paused request still has a wall-clock deadline: %v", verdict.Evidence)
	}

	// The successful probe has just cleared the pause, and the reviewer has
	// not relaunched. A fresh observer must not depend on in-memory pause state.
	writeQuota(reviewquota.State{CompletedPauses: []reviewquota.Pause{{
		StartedAt: pausedAt, RecoveredAt: recoveredAt,
	}}})
	deadline := recoveredAt.Add(18 * time.Minute)
	for _, now := range []time.Time{recoveredAt.Add(4 * time.Second), deadline.Add(-time.Second)} {
		verdict := observe(now)
		if verdict.Action != lifecycleAwait {
			t.Fatalf("at %v after quota recovery: got %s (%s), want the same request to keep waiting", now, verdict.status(), verdict.Evidence["reason"])
		}
		if got, gate, ok := lifecycleDeadline(verdict.Evidence); !ok || gate != gateReviewTimeout || !got.Equal(deadline) {
			t.Fatalf("review deadline = (%v, %s, %t), want %v", got, gate, ok, deadline)
		}
		request, _ := verdict.Evidence["review_request"].(map[string]any)
		if request["trigger_id"] != "trigger-1001" {
			t.Fatalf("retained request trigger = %v, want trigger-1001", request["trigger_id"])
		}
	}
	if verdict := observe(deadline); verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(reviewRequestExpiredReason) {
		t.Fatalf("at adjusted deadline: got %s (%s), want REVIEW_REQUEST_EXPIRED", verdict.status(), verdict.Evidence["reason"])
	}
}

func TestManagedReviewObservationUsesOneQuotaSnapshot(t *testing.T) {
	start := time.Date(2026, 11, 25, 11, 5, 0, 0, time.UTC)
	now := start
	deadline := start.Add(30 * time.Minute)
	pr := continuityProbePR()
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{continuityBranch: pr}},
		comments: []github.PRComment{{
			ID: "trigger-1001", Body: "/sandman review", CreatedAt: start.Add(-time.Minute),
		}},
	}
	root := t.TempDir()
	layout := paths.NewLayout(nil, root)
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	pauseCommitted := false
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{github: resolveGitHubRoles(client), layout: layout},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
		opts: runSessionOptions{
			currentHead: func(string) (string, error) { return pr.HeadRefOid, nil },
			now: func() time.Time {
				// Finish recording a pause that started just before expiry
				// as the managed observer samples its clock. The request
				// registration's separate evidence clock doesn't trigger it.
				if now.After(deadline) && !pauseCommitted {
					pause := reviewquota.State{Paused: true, StartedAt: deadline.Add(-time.Millisecond)}
					if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), pause, 0o600); err != nil {
						t.Fatal(err)
					}
					pauseCommitted = true
				}
				return now
			},
		},
		reviewRegistrationNow:  func() time.Time { return now },
		reviewAttemptStartedAt: start.Add(-2 * time.Minute),
	}
	if err := session.registerReviewRequest(t.Context(), root, pr, pr.HeadRefOid); err != nil {
		t.Fatal(err)
	}
	now = deadline.Add(time.Millisecond)
	observer := newLifecycleObserver(session)
	verdict := observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: root, Branch: continuityBranch, RunID: "run", HostPathsReady: true, AttemptStatus: "success"})
	request, _ := verdict.Evidence["review_request"].(map[string]any)
	if !pauseCommitted || !events.PayloadFlag(request, reviewQuotaPausedKey) {
		t.Fatalf("observation did not see the committed pause: %+v", verdict)
	}
	if verdict.Action != lifecycleAwait || request["trigger_id"] != "trigger-1001" {
		t.Fatalf("paused request did not keep waiting on its original trigger: %s (%s)", verdict.status(), verdict.Evidence["reason"])
	}
}

func TestDaemonReviewWaitRemainsRecoverableAcrossQuotaBoundary(t *testing.T) {
	start := time.Unix(1000, 0)
	deadline := start.Add(time.Minute)
	evidence := map[string]any{
		"branch": "issue-42", "base_branch": "main", "batch_id": "batch",
		"review_request": confirmedExpiryProbeRequest(),
	}
	request := evidence["review_request"].(map[string]any)
	request["trigger_prefix"] = "/sandman review"
	request["deadline_unix_seconds"] = deadline.Unix()
	layout := paths.NewLayout(nil, t.TempDir())
	location := layout.LocateBatch("batch", "")
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "run", Issue: 42, Timestamp: start, Payload: evidence},
		{Type: "run.await", RunID: "run", Issue: 42, Timestamp: start, Payload: evidence},
	}}
	owner, err := newWaitOwner(layout, location, daemon.RunWait{
		Protocol: "run-wait/v1", RunID: "run", BatchID: "batch", Issue: 42,
		Branch: "issue-42", BaseBranch: "main", OperationID: "admission",
	}, func() time.Time { return start }, log)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.close()
	if err := owner.checkpoint(RowSpec{RunID: "run"}, false, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	wait, err := daemon.ReadRunWaitAt(layout, location, "run")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate owner loss before it could observe a quota transition. Only
	// normal recovery grace, not the old review deadline, limits re-entry.
	state := events.ProjectRunStates(log.snapshot())[0]
	reconciled, _, valid := reconcileRecoveryWait(wait, state)
	if !valid || !reconciled.RecoverableAt(deadline.Add(time.Second)) ||
		reconciled.RecoverableAt(start.Add(daemon.RunRecoveryGrace)) {
		t.Fatalf("review wait did not retain exactly the normal ownerless grace: %+v, valid=%t", reconciled, valid)
	}
	ciDeadline := deadline.Add(time.Second)
	evidence["ci_wait"] = map[string]any{"deadline_unix_seconds": ciDeadline.Unix()}
	if _, got, ok := lifecycleOwnershipOperation(evidence, "run"); !ok || !got.Equal(ciDeadline) {
		t.Fatalf("review wait changed CI's independent cutoff: %v, bounded=%t", got, ok)
	}
}

func TestManagedReviewQuotaWaitRecoversAfterCICompletes(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "remaining review budget"
		if expired {
			name = "expired review with live resolver"
		}
		t.Run(name, func(t *testing.T) { testReviewQuotaWaitRecoversAfterCICompletes(t, expired) })
	}
}

func testReviewQuotaWaitRecoversAfterCICompletes(t *testing.T, expired bool) {
	t.Helper()
	for _, checkpoint := range []bool{true, false} {
		name := "after new checkpoint"
		if !checkpoint {
			name = "crash before new checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			start := time.Date(2026, 11, 25, 11, 5, 0, 0, time.UTC)
			now := start
			root := testenv.MkdirShort(t, "sm-review-ci-")
			layout := paths.NewLayout(nil, root)
			location := layout.LocateBatch("batch", "")
			if err := (&batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{{
				ID: location.ID, Path: location.Dir, Status: batchindex.StatusActive, Kind: batchindex.KindIssue,
			}}}).Save(layout.BatchesIndexPath); err != nil {
				t.Fatal(err)
			}
			pr := continuityProbePR()
			pr.StatusCheckRollup, pr.CIHasActiveChecks, pr.CIExecutionID = "pending", true, "check-execution"
			client := &registrationGitHubClient{
				fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{continuityBranch: pr}},
				comments: []github.PRComment{{
					ID: "trigger-1001", Body: "/sandman review", CreatedAt: start.Add(-time.Minute),
				}},
			}
			row := RowSpec{RunID: "run", BatchID: location.ID, IssueNumber: 42, BaseBranch: "main",
				Branches:  map[int]string{42: continuityBranch},
				RenderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
			}
			if expired {
				row.RenderCfg.ReviewTimeout = 240
			}
			log := &spyEventLog{events: []events.Event{{
				Type: "run.started", RunID: row.RunID, Issue: row.IssueNumber, Timestamp: start,
				Payload: map[string]any{"branch": continuityBranch, "batch_id": row.BatchID},
			}}}
			executor := &runExecutor{deps: runDeps{github: resolveGitHubRoles(client), layout: layout, eventLog: log, runSessionOpts: runSessionOptions{
				now: func() time.Time { return now }, currentHead: func(string) (string, error) { return pr.HeadRefOid, nil },
			}}}
			session := newRunSession(executor, row)
			session.reviewAttemptStartedAt = start.Add(-2 * time.Minute)
			if err := session.registerReviewRequest(t.Context(), root, pr, pr.HeadRefOid); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), reviewquota.State{Paused: true, StartedAt: now}, 0o600); err != nil {
				t.Fatal(err)
			}
			observe := func() {
				t.Helper()
				observer := newLifecycleObserver(newRunSession(executor, row))
				verdict := observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: root, Branch: continuityBranch, RunID: row.RunID, HostPathsReady: true, AttemptStatus: "success", AfterAgentAttempt: true})
				if verdict.Action != lifecycleAwait {
					t.Fatalf("at %v: got %s, want await: %v", now, verdict.status(), verdict.Evidence)
				}
				if err := executor.persistObservedAwait(t.Context(), row, verdict.Evidence); err != nil {
					t.Fatal(err)
				}
			}
			owner, err := newWaitOwner(layout, location, daemon.RunWait{
				Protocol: "run-wait/v1", RunID: row.RunID, BatchID: row.BatchID, Issue: row.IssueNumber,
				Branch: continuityBranch, BaseBranch: row.BaseBranch, OperationID: "admission",
			}, func() time.Time { return now }, log, make(chan time.Time))
			if err != nil {
				t.Fatal(err)
			}
			defer owner.close()
			observe()
			ciDeadline := start.Add(ciWaitTimeout)
			now = ciDeadline.Add(-time.Minute)
			if err := owner.checkpoint(row, false, 30*time.Second); err != nil {
				t.Fatal(err)
			}
			active, err := daemon.ReadRunWaitAt(layout, location, row.RunID)
			if err != nil || !active.OperationDeadline.Equal(ciDeadline) || active.RecoverableAt(ciDeadline) {
				t.Fatalf("active CI still needs its independent cutoff: %+v, %v", active, err)
			}
			var listener net.Listener
			if expired {
				// The first pause adds two minutes; the later pause starts
				// after the adjusted deadline and grants no more time.
				quota := reviewquota.State{
					Paused: true, StartedAt: start.Add(10 * time.Minute),
					CompletedPauses: []reviewquota.Pause{{StartedAt: start.Add(time.Minute), RecoveredAt: start.Add(3 * time.Minute)}},
				}
				if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), quota, 0o600); err != nil {
					t.Fatal(err)
				}
				listener, err = socketpath.Listen(layout.ReviewSocketPath())
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				observe() // Expired review with CI and a live daemon still resolving.
			}
			pr.StatusCheckRollup, pr.CIHasActiveChecks = "success", false
			observe()
			if expired {
				history := log.snapshot()
				evidence := history[len(history)-1].Payload
				if _, _, bounded := lifecycleDeadline(evidence); bounded {
					t.Fatalf("completed CI or expired review still caps the wait: %v", evidence)
				}
				diagnostic, _ := evidence["expired_operation_diagnostic"].(map[string]any)
				request, _ := diagnostic["evidence"].(map[string]any)
				if deadline, ok := reviewRequestOperationDeadline(request); !ok || !deadline.Equal(start.Add(6*time.Minute)) ||
					request["trigger_id"] != "trigger-1001" {
					t.Fatalf("expired review lost its trigger or was given fresh time: %v", diagnostic)
				}
			}
			if checkpoint {
				if err := owner.checkpoint(row, false, 30*time.Second); err != nil {
					t.Fatal(err)
				}
			}
			owner.close()
			ready := FindReadyContinuationsAt(log.snapshot(), layout, ciDeadline.Add(time.Second))
			if len(ready) != 1 || ready[0].RunID != row.RunID || ready[0].Wait == nil || !ready[0].Wait.OperationDeadline.IsZero() {
				t.Fatalf("completed CI stranded the same paused review after restart: %+v", ready)
			}
			if ready := FindReadyContinuationsAt(log.snapshot(), layout, now.Add(daemon.RunRecoveryGrace)); len(ready) != 0 {
				t.Fatalf("discovery renewed expired ownerless grace: %+v", ready)
			}
			if expired {
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
				observer := newLifecycleObserver(newRunSession(executor, row))
				verdict := observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: root, Branch: continuityBranch, RunID: row.RunID, HostPathsReady: true, AttemptStatus: "success", AfterAgentAttempt: true})
				if verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(reviewRequestExpiredReason) {
					t.Fatalf("request did not expire after the live resolver stopped: %s (%s)", verdict.status(), verdict.Evidence["reason"])
				}
			}
		})
	}
}

func TestManagedReviewClockIgnoresUnrelatedDaemonQuota(t *testing.T) {
	started := time.Unix(1000, 0)
	deadline := started.Add(30 * time.Minute)
	now := deadline.Add(time.Minute)
	layout := paths.NewLayout(nil, t.TempDir())
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), reviewquota.State{
		Paused: true, StartedAt: started.Add(time.Minute),
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	session := &runSession{deps: runDeps{layout: layout}}
	for _, prefix := range []string{"/external review", "/sandmanreview"} {
		request := reviewRequestEnvelope{
			TriggerPrefix: prefix, StartedUnixSeconds: int(started.Unix()), DeadlineUnixSeconds: int(deadline.Unix()),
		}
		if clock := session.managedReviewClock(request, now); clock.daemonPaused || clock.paused || !clock.deadline.Equal(deadline) {
			t.Fatalf("unrelated review command %q used the daemon quota clock: %+v", prefix, clock)
		}
	}
}

// A successful quota probe closes the pause before the daemon launches the
// matching retry. A parent poll in that handoff must keep the same request
// resolving: first on the remaining budget, then on the confirmed matching
// live retry, and only expire once that retry is no longer resolving.
func TestManagedReviewQuotaRecoveryHandoffKeepsMatchingRetryResolving(t *testing.T) {
	started := time.Date(2026, 11, 25, 11, 5, 0, 0, time.UTC)
	pausedAt := started.Add(12 * time.Minute)
	recoveredAt := pausedAt.Add(3 * time.Hour)
	adjustedDeadline := started.Add(30 * time.Minute).Add(recoveredAt.Sub(pausedAt))
	pr := continuityProbePR()
	trigger := github.PRComment{ID: "trigger-1001", Body: "/sandman review", CreatedAt: started.Add(-time.Minute)}
	client := &registrationGitHubClient{
		fakeGitHubClient: fakeGitHubClient{PRs: map[string]*github.PR{continuityBranch: pr}},
		comments:         []github.PRComment{trigger},
	}
	workDir := testenv.MkdirShort(t, "sm-review-")
	layout := paths.NewLayout(nil, workDir)
	if err := os.MkdirAll(layout.ReviewsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := socketpath.Listen(layout.ReviewSocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	log := &spyEventLog{}
	now := started
	newSession := func() *runSession {
		return &runSession{
			issueNumber: 42,
			deps:        runDeps{github: resolveGitHubRoles(client), layout: layout, eventLog: log},
			renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewTimeout: 1800},
			opts: runSessionOptions{
				now:         func() time.Time { return now },
				currentHead: func(string) (string, error) { return pr.HeadRefOid, nil },
			},
			reviewRegistrationNow:  func() time.Time { return now },
			reviewAttemptStartedAt: started.Add(-2 * time.Minute),
		}
	}
	if err := newSession().registerReviewRequest(t.Context(), workDir, pr, pr.HeadRefOid); err != nil {
		t.Fatal(err)
	}
	if err := atomicfs.WriteAtomicJSON(reviewquota.Path(layout.ReviewsDir()), reviewquota.State{
		CompletedPauses: []reviewquota.Pause{{StartedAt: pausedAt, RecoveredAt: recoveredAt}},
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	now = recoveredAt.Add(4 * time.Second)
	observe := func() lifecycleVerdict {
		t.Helper()
		observer := &lifecycleObserver{runSession: newSession(), outcomes: continuityOutcomes}
		return observer.observeLifecycleForAttempt(t.Context(), lifecycleObservationRequest{WorkDir: workDir, Branch: continuityBranch, RunID: "quota-handoff-run", HostPathsReady: true, AttemptStatus: "success", AfterAgentAttempt: true})
	}

	// The probe cleared the pause and the reviewer has not relaunched yet.
	verdict := observe()
	if verdict.Action != lifecycleAwait {
		t.Fatalf("between recovery and retry: got %s (%s), want the same request to keep waiting",
			verdict.status(), verdict.Evidence["reason"])
	}
	if deadline, gate, ok := lifecycleDeadline(verdict.Evidence); !ok || gate != gateReviewTimeout || !deadline.Equal(adjustedDeadline) {
		t.Fatalf("handoff review deadline = (%v, %s, %t), want %v", deadline, gate, ok, adjustedDeadline)
	}

	// A cleared pause with a live daemon is not a resolver by itself: once the
	// adjusted deadline passes with no matching retry, the request expires.
	now = adjustedDeadline.Add(time.Second)
	verdict = observe()
	if verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(reviewRequestExpiredReason) {
		t.Fatalf("cleared pause past the adjusted deadline with no retry: got %s (%s), want REVIEW_REQUEST_EXPIRED",
			verdict.status(), verdict.Evidence["reason"])
	}

	// The daemon launches the matching retry past the adjusted deadline. The
	// live Run is a resolver; it does not grant a fresh response budget.
	reviewBranch := fmt.Sprintf("review-%d-%s", pr.Number, reviewpub.TriggerKey(trigger.ID, trigger.UpdatedAt))
	if err := log.Log(events.Event{
		Type: "run.started", RunID: "review-run", Timestamp: now,
		Payload: map[string]any{"review": true, "pr_number": pr.Number, "branch": reviewBranch},
	}); err != nil {
		t.Fatal(err)
	}
	verdict = observe()
	diagnostic, _ := verdict.Evidence[expiredOperationKey].(map[string]any)
	if verdict.Action != lifecycleAwait || !events.PayloadFlag(diagnostic, liveReviewResolverKey) {
		t.Fatalf("matching live retry past the adjusted deadline: got %s (%s), diagnostic %v", verdict.status(), verdict.Evidence["reason"], diagnostic)
	}
	request, _ := diagnostic["evidence"].(map[string]any)
	if request["trigger_id"] != "trigger-1001" {
		t.Fatalf("handoff lost its request identity: %v", diagnostic)
	}

	// A closed retry no longer resolves the request; the retained deadline
	// and request identity are still the bound.
	if err := log.Log(events.Event{Type: "run.finished", RunID: "review-run", Timestamp: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	verdict = observe()
	if verdict.Action != lifecycleFailure || verdict.Evidence["reason"] != string(reviewRequestExpiredReason) {
		t.Fatalf("finished retry: got %s (%s), want REVIEW_REQUEST_EXPIRED", verdict.status(), verdict.Evidence["reason"])
	}
}
