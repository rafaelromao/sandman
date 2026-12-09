package batch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type probeFirstRecovery struct {
	launchesAtFirstWait int
	firstWait           time.Duration
	launches            int
	history             []events.Event
	layout              paths.Layout
	newBatchID          string
}

// recoverQuotaWait seeds a Run waiting on a provider reset three hours away
// after one hour of completed polling, recovers it in a `sandman run` whose
// batch is minted from newRunTS and newShortID, and stops at the first
// scheduled wait. The Run's latest await belongs to that same batch when
// sameBatch is set, else to an earlier batch.
func recoverQuotaWait(t *testing.T, sameBatch bool, newRunTS, newShortID string, staleClaim ...bool) probeFirstRecovery {
	t.Helper()
	newBatchID := BatchIDForIssue(42, 1, newRunTS, newShortID)
	awaitBatch := "261109120000-old-42"
	if sameBatch {
		awaitBatch = newBatchID
	}
	root := testenv.MkdirShort(t, "sm-probe-first-")
	t.Chdir(root)
	initGitRepo(t, root)
	const runID = "261109120000-old-42"
	cfg := &config.Config{
		Agent: "opencode", Sandbox: "worktree", WorktreeDir: filepath.Join(root, "worktrees"),
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"opencode": config.BuiltInAgentPresets["opencode"].Agent("opencode")},
	}
	layout := paths.NewLayout(cfg, root)
	taskPath := filepath.Join(layout.WorktreeDir, continuityBranch, ".sandman", "task.md")
	if err := os.MkdirAll(filepath.Dir(taskPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskPath, []byte("# Task\n\nContinue.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(3 * time.Hour)
	awaitedAt := now.Add(-time.Minute)
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", Timestamp: now.Add(-2 * time.Hour), RunID: runID, Issue: 42, Payload: map[string]any{
			"branch": continuityBranch, "base_branch": "main", "batch_id": awaitBatch,
		}},
		{Type: "run.await", Timestamp: awaitedAt, RunID: runID, Issue: 42, Payload: map[string]any{
			"await": true, "await_reason": "usage-limit", "gate": "usage-limit", "branch": continuityBranch, "base_branch": "main",
			"batch_id": awaitBatch, "usage_limit_poll_seconds": int(usageLimitPollInterval / time.Second),
			"usage_limit_retry_window_seconds": int(usageLimitRetryWindow / time.Second), "usage_limit_waited_seconds": 3600,
			"usage_limit_provider_reset_unix_seconds": reset.Unix(),
		}},
	}}
	if len(staleClaim) > 0 && staleClaim[0] {
		// An earlier continuation claimed the probe and stopped before it.
		payload := cloneLifecycleExtras(log.events[1].Payload)
		payload["recovered"], payload["usage_limit_ownership_recovery"], payload["usage_limit_probe_first"] = true, true, true
		payload["usage_limit_wait_started_at"] = awaitedAt.Format(time.RFC3339Nano)
		log.events[1].Payload = payload
	}
	wait := daemon.RunWait{
		Protocol: "run-wait/v1", RunID: runID, BatchID: awaitBatch, Issue: 42,
		Branch: continuityBranch, BaseBranch: "main", AdmissionMode: int(ModeContinue), ReuseSession: true, UsageLimitProbe: true,
		OperationID: "quota:" + runID, LeaseExpiresAt: now.Add(daemon.RunRecoveryGrace), NextPollAt: reset,
	}
	if err := daemon.RenewRunWait(layout, layout.LocateBatch(awaitBatch, ""), wait, now); err != nil {
		t.Fatalf("seed quota wait: %v", err)
	}
	ready := FindReadyContinuations(log.snapshot(), layout)
	if len(ready) != 1 {
		t.Fatalf("ready continuations = %#v, want the quota wait", ready)
	}
	request := Request{Retries: 2, Parallel: 1, RunTS: newRunTS, RunShortID: newShortID}
	if err := ApplyReadyContinuations(&request, ready, layout, 1800); err != nil {
		t.Fatalf("ApplyReadyContinuations: %v", err)
	}
	g := newContinuityGitHub(github.PR{StatusCheckRollup: "success", ReviewDecision: "REVIEW_REQUIRED", MergeStateStatus: "BLOCKED"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	recovery := probeFirstRecovery{launchesAtFirstWait: -1, layout: layout}
	factory := &promptOnlyRunnableFactory{hook: func(issueRef *github.Issue, branch string) AgentRunResult {
		mu.Lock()
		defer mu.Unlock()
		recovery.launches++
		return AgentRunResult{IssueNumber: issueRef.Number, Status: "failure", Branch: branch, UsageLimitReached: true, UsageLimitResetAt: time.Now().UTC().Add(40 * time.Minute)}
	}}
	o := NewOrchestrator(g, &noopRenderer{}, &fakeConfigStore{config: cfg}, log,
		WithErrorLog(io.Discard), WithRunnableFactory(factory),
		WithSandboxFactory(&retrySandboxFactory{sandbox: &retrySandbox{workDir: filepath.Join(layout.WorktreeDir, continuityBranch)}}),
		WithGitHubStatus(&fakeGitHubStatus{report: github.StatusReport{Indicator: "none"}}),
		WithRunSessionOpts(runSessionOptions{
			releaseAwaitCapacity: true,
			lifecyclePollPlan:    []time.Duration{5 * time.Millisecond},
			baseBranchSync:       func(string, string) error { return nil },
			currentHead:          func(string) (string, error) { return g.head(), nil },
			awaitWait: func(ctx context.Context, interval time.Duration) error {
				mu.Lock()
				if recovery.launchesAtFirstWait == -1 {
					recovery.launchesAtFirstWait, recovery.firstWait = recovery.launches, interval
				}
				mu.Unlock()
				cancel()
				return context.Canceled
			},
		}),
	)
	_, _ = o.RunBatch(ctx, request)
	recovery.history = log.snapshot()
	recovery.newBatchID = newBatchID
	return recovery
}

// wait.json records the probe-first claim only until the probe is launched.
func TestQuotaWaitCheckpointDropsTheProbeFirstClaimOnceSpent(t *testing.T) {
	root := t.TempDir()
	layout := paths.NewLayout(nil, root)
	now := time.Now().UTC()
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "row", Issue: 42, Timestamp: now.Add(-time.Minute), Payload: map[string]any{"branch": gateTestBranch, "batch_id": "batch"}},
		{Type: "run.await", RunID: "row", Issue: 42, Timestamp: now, Payload: map[string]any{"await_reason": "usage-limit", "usage_limit_waited_seconds": 600}},
	}}
	claim, err := daemon.ClaimRun(layout.SandmanDir, "row")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()
	owner, err := newWaitOwner(layout, layout.LocateBatch("batch", ""), daemon.RunWait{
		Protocol: "run-wait/v1", RunID: "row", BatchID: "batch", Issue: 42, Branch: gateTestBranch, BaseBranch: "main",
		UsageLimitProbe: true, UsageLimitProbeFirst: true, OperationID: "quota:row",
	}, func() time.Time { return now }, log, make(chan time.Time))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.close()
	read := func() daemon.RunWait {
		t.Helper()
		saved, err := daemon.ReadRunWaitAt(layout, layout.LocateBatch("batch", ""), "row")
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	row := RowSpec{IssueNumber: 42, RunID: "row", Mode: ModeContinue, quotaAllowance: usageLimitAllowance{probe: true}.withProbeFirst(), Branches: map[int]string{42: gateTestBranch}, BaseBranch: "main"}
	if err := owner.checkpoint(row, false, usageLimitPollInterval); err != nil {
		t.Fatal(err)
	}
	if !read().UsageLimitProbeFirst {
		t.Fatal("pending probe-first claim missing from wait.json")
	}
	row.quotaAllowance = row.quotaAllowance.consumeProbeFirst()
	if err := owner.checkpoint(row, false, usageLimitPollInterval); err != nil {
		t.Fatal(err)
	}
	if read().UsageLimitProbeFirst {
		t.Fatal("wait.json still records the probe-first claim after the probe")
	}
}

func TestQuotaContinuationInANewBatchProbesBeforeTheRecordedReset(t *testing.T) {
	recovery := recoverQuotaWait(t, false, "261109130000", "probefirst")

	if recovery.launchesAtFirstWait != 1 {
		t.Fatalf("launches before the first wait = %d, want one immediate probe", recovery.launchesAtFirstWait)
	}
	if recovery.firstWait < 39*time.Minute || recovery.firstWait > 40*time.Minute {
		t.Fatalf("first wait = %v, want the probe's new 40-minute reset", recovery.firstWait)
	}
	var claim, rearmed *events.Event
	for index := range recovery.history {
		event := &recovery.history[index]
		if event.Type == "run.retry" {
			t.Fatalf("the probe spent an ordinary retry: %+v", event)
		}
		if event.Type != "run.await" {
			continue
		}
		if event.Payload["usage_limit_probe_first"] == true && event.Payload["batch_id"] == recovery.newBatchID {
			claim = event
		} else if claim != nil && event.Payload["await_reason"] == "usage-limit" {
			rearmed = event
		}
	}
	if claim == nil {
		t.Fatalf("no durable probe-first claim by the new batch: %s", continuityEventSummary(recovery.history))
	}
	if rearmed == nil {
		t.Fatalf("the failed probe did not re-arm the quota wait: %s", continuityEventSummary(recovery.history))
	}
	if got := rearmed.Payload["usage_limit_waited_seconds"]; got != 3600 {
		t.Fatalf("waited seconds = %v, want 3600 (the skipped wait is not charged)", got)
	}
	if rearmed.Payload["usage_limit_probe_first"] != nil {
		t.Fatalf("the re-armed wait still claims probe-first: %v", rearmed.Payload)
	}
	if got, _ := lifecycleDeadlineSeconds(rearmed.Payload["usage_limit_provider_reset_unix_seconds"]); got <= time.Now().Add(30*time.Minute).Unix() {
		t.Fatalf("re-armed reset = %v, want the probe's new 40-minute reset", rearmed.Payload["usage_limit_provider_reset_unix_seconds"])
	}
}

func TestQuotaContinuationProbesAgainOverAnEarlierContinuationsStaleClaim(t *testing.T) {
	recovery := recoverQuotaWait(t, false, "261109140000", "later", true)

	if recovery.launchesAtFirstWait != 1 {
		t.Fatalf("launches before the first wait = %d, want a later continuation to probe again", recovery.launchesAtFirstWait)
	}
}

func TestQuotaReentryInTheClaimingBatchHonorsTheRecordedReset(t *testing.T) {
	recovery := recoverQuotaWait(t, true, "261109130000", "samebatch")

	if recovery.launchesAtFirstWait != 0 {
		t.Fatalf("launches before the first wait = %d, want none: the batch that owns the wait already probed", recovery.launchesAtFirstWait)
	}
	if recovery.firstWait < 2*time.Hour+59*time.Minute {
		t.Fatalf("first wait = %v, want the recorded three-hour reset honored", recovery.firstWait)
	}
	for _, event := range recovery.history {
		if event.Type == "run.await" && event.Payload["usage_limit_probe_first"] == true {
			t.Fatalf("same-batch re-entry claimed a probe-first: %+v", event)
		}
	}
}
