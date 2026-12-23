package batch

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestRunSingle_ExternalGateAwaitPrecedesAgentRetry(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	// The PR remains open with a pending external gate for the whole run.
	// A failed attempt must yield to the active external operation before
	// generic retry handling.
	pr := &github.PR{Number: 17, State: "open", HeadRefName: branch, HeadRefOid: "current-sha", MergeStateStatus: "BLOCKED", StatusCheckRollup: "pending"}
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(resultFactory),
		// Override retryReset so the orchestrator's resetRetryBranch does not
		// try to run `git reset --hard` on the retrySandbox (which would
		// return an error from its execErrors slice and short-circuit the
		// loop with a failure errResult).
		WithRunSessionOpts(runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          2,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("expected run to start, result.Status=%q, created=%d", result.Status, len(resultFactory.created))
	}
	if result.Status != "await" {
		t.Fatalf("status = %q, want await (pending external gate must not become agent failure)", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("RetriesTotal = %d, want 1 (active external gate wins)", result.RetriesTotal)
	}
	if len(resultFactory.created) != 1 {
		t.Fatalf("created runnables = %d, want 1 (active external gate wins)", len(resultFactory.created))
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}

	var retryEvents []events.Event
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryEvents = append(retryEvents, e)
		}
	}
	if len(retryEvents) != 0 {
		t.Fatalf("expected no run.retry events before active external wait, got %d (events: %v)", len(retryEvents), logs)
	}
}

func TestRunSingle_AlreadyResolvedTaskMarkerShortCircuitsToSuccess(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	oldLookup := lookupOpenPRFn
	lookupOpenPRFn = func(string) (bool, int, string, error) {
		return false, 0, "", nil
	}
	t.Cleanup(func() { lookupOpenPRFn = oldLookup })

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	resultFactory := &taskWritingRunnableFactory{
		taskPath:    filepath.Join(workDir, "worktree", ".sandman", "task.md"),
		result:      AgentRunResult{IssueNumber: 42, Status: "failure", Branch: branch},
		taskContent: "## Status: already resolved",
	}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(resultFactory),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1", result.RetriesTotal)
	}
	if got := resultFactory.created; got != 1 {
		t.Fatalf("runnable launches = %d, want 1", got)
	}
}

func TestRunSingle_AlreadyResolvedOpenPREndsFailure(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	oldLookup := lookupOpenPRFn
	lookupOpenPRFn = func(string) (bool, int, string, error) {
		return true, 17, "MERGEABLE", nil
	}
	t.Cleanup(func() { lookupOpenPRFn = oldLookup })

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "open", Merged: false, HeadRefName: branch}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&taskWritingRunnableFactory{
			taskPath:    filepath.Join(workDir, "worktree", ".sandman", "task.md"),
			result:      AgentRunResult{IssueNumber: 42, Status: "failure", Branch: branch},
			taskContent: "## Status: already resolved",
		}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (alreadyResolved + open PR should be failure, not success)", result.Status)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var terminalPayload map[string]any
	for _, e := range logs {
		if e.Type == "run.finished" {
			terminalPayload = e.Payload
		}
	}
	if terminalPayload == nil {
		t.Fatalf("run.finished event not found in logs: %v", logs)
	}
	if blocker, _ := terminalPayload["blocker"].(string); blocker != "open-pr-blocks-already-resolved" {
		t.Fatalf("run.finished payload blocker = %q, want %q (payload=%v)", blocker, "open-pr-blocks-already-resolved", terminalPayload)
	}
	prNumber, ok := terminalPayload["pr_number"].(float64)
	if !ok {
		t.Fatalf("run.finished payload pr_number has wrong type %T, want number", terminalPayload["pr_number"])
	}
	if prNumber != 17 {
		t.Fatalf("run.finished payload pr_number = %v, want 17", prNumber)
	}
}

func TestRunSingle_AlreadyResolvedClosedUnmergedPRFailsThroughLifecycle(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree")}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	runnableFactory := &taskWritingRunnableFactory{
		taskPath:    filepath.Join(workDir, "worktree", ".sandman", "task.md"),
		result:      AgentRunResult{IssueNumber: 42, Status: "failure", Branch: branch},
		taskContent: "## Status: already resolved",
	}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs: map[string]*github.PR{branch: {
				Number: 17, State: "closed", Merged: false, HeadRefName: branch,
			}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(runnableFactory),
	)
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	})
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want closed-unmerged lifecycle failure", result.Status)
	}
	if runnableFactory.created != 1 {
		t.Fatalf("runnable launches = %d, want one terminal lifecycle decision", runnableFactory.created)
	}
	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatal("run.finished event not found")
	}
	if finished.Payload["reason"] != "PULL_REQUEST_CLOSED" {
		t.Fatalf("finished payload = %#v, want PULL_REQUEST_CLOSED", finished.Payload)
	}
}

// TestRunSingle_AlreadyResolvedConflictingPREndsFailure exercises the
// Guard A path when the open PR is in CONFLICTING state. The state
// doesn't change the guard's behaviour: any open PR blocks the
// alreadyResolved short-circuit. The run must end status=failure with
// the same blocker payload as the MERGEABLE case.
func TestRunSingle_AlreadyResolvedConflictingPREndsFailure(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	oldLookup := lookupOpenPRFn
	lookupOpenPRFn = func(string) (bool, int, string, error) {
		return true, 17, "CONFLICTING", nil
	}
	t.Cleanup(func() { lookupOpenPRFn = oldLookup })

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "open", Merged: false, HeadRefName: branch}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&taskWritingRunnableFactory{
			taskPath:    filepath.Join(workDir, "worktree", ".sandman", "task.md"),
			result:      AgentRunResult{IssueNumber: 42, Status: "failure", Branch: branch},
			taskContent: "## Status: already resolved",
		}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (alreadyResolved + CONFLICTING open PR should be failure, not success)", result.Status)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var terminalPayload map[string]any
	for _, e := range logs {
		if e.Type == "run.finished" {
			terminalPayload = e.Payload
		}
	}
	if terminalPayload == nil {
		t.Fatalf("run.finished event not found in logs: %v", logs)
	}
	if blocker, _ := terminalPayload["blocker"].(string); blocker != "open-pr-blocks-already-resolved" {
		t.Fatalf("run.finished payload blocker = %q, want %q (payload=%v)", blocker, "open-pr-blocks-already-resolved", terminalPayload)
	}
}

// TestRunSingle_AlreadyResolvedMergedPRStillSuccess pins the contract
// that a merged PR does not block the alreadyResolved short-circuit. The
// OpenPR helper only enumerates state=open PRs, so a merged PR is
// reported as "no open PR" by LookupOpenPR; the orchestrator relies on
// `checkPRMerged` for the merged signal, which runs before the open-PR
// guard in the mergeRequired arm. End state should be `success`.
func TestRunSingle_AlreadyResolvedMergedPRStillSuccess(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	oldLookup := lookupOpenPRFn
	lookupOpenPRFn = func(string) (bool, int, string, error) {
		return false, 0, "", nil
	}
	t.Cleanup(func() { lookupOpenPRFn = oldLookup })

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "merged", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&taskWritingRunnableFactory{
			taskPath:    filepath.Join(workDir, "worktree", ".sandman", "task.md"),
			result:      AgentRunResult{IssueNumber: 42, Status: "failure", Branch: branch},
			taskContent: "## Status: already resolved",
		}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success (alreadyResolved + merged PR should be success)", result.Status)
	}
}

func TestRunSingle_AlreadyResolvedMergedPRLifecycleWinsOverFailingVerification(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)
	branch := "42-fix-bug"
	wtDir := filepath.Join(workDir, "worktree")
	rtSandbox := &retrySandbox{workDir: wtDir}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}

	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "merged", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&taskWritingRunnableFactory{
			taskPath:    filepath.Join(wtDir, ".sandman", "task.md"),
			result:      AgentRunResult{IssueNumber: 42, Status: "success", Branch: branch},
			taskContent: "## Status: already resolved",
		}),
		WithVerifyPath(VerifyPathFunc(func(VerifyInput) (VerifyOutcome, []OracleCheck) {
			return VerifyFailed, nil
		})),
	)

	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	})
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want lifecycle success when merged verification fails", result.Status)
	}
}

type taskWritingRunnableFactory struct {
	created     int
	taskPath    string
	taskContent string
	result      AgentRunResult
}

func (f *taskWritingRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	f.created++
	return &taskWritingRunnable{taskPath: f.taskPath, taskContent: f.taskContent, result: f.result}
}

type taskWritingRunnable struct {
	taskPath    string
	taskContent string
	result      AgentRunResult
}

func (r *taskWritingRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if err := os.MkdirAll(filepath.Dir(r.taskPath), 0755); err == nil {
		_ = os.WriteFile(r.taskPath, []byte(r.taskContent), 0644)
	}
	return r.result
}

// TestRunSingle_EmitsRunRetryWithAbortedStatusAfterHeartbeatKill asserts that
// when the heartbeat kills the first attempt (flipping its status to
// "aborted"), the run.retry event captures previous_status: "aborted" — the
// value withHeartbeat writes after the status flip. This pins the
// integration with the existing heartbeat.
func TestRunSingle_EmitsRunRetryWithAbortedStatusAfterHeartbeatKill(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	initGitRepo(t, workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, heartbeatTestWorktreeDir, "42-fix-bug")
	proc := &fakeProcess{killed: make(chan struct{})}
	sb := &fakeSandbox{workDir: worktreePath, process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}

	logPath := filepath.Join(workDir, ".sandman", "batches", "260622105532-68cb", "runs", "260622105532-68cb-42", "run.log")
	stall := &heartbeatStallRunnable{logPath: logPath, proc: proc}
	success := &fakeRunnable{result: AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "success", Branch: branch}}
	runFactory := &heartbeatDualRunnableFactory{first: stall, second: success}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			heartbeatTestIssueNum: {Number: heartbeatTestIssueNum, Title: "Fix bug"},
		},
		// PR is NOT merged at start, so the pre-retry guard on attempt 1
		// does not short-circuit the retry.
		PRs: map[string]*github.PR{heartbeatTestBranch: {Number: 17, State: "open", Merged: false, HeadRefName: heartbeatTestBranch}},
	}

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	cfg := &config.Config{
		Agent:          "test-agent",
		Sandbox:        "worktree",
		WorktreeDir:    heartbeatTestWorktreeDir,
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}
	o := NewOrchestrator(
		client,
		&noopRenderer{},
		&fakeConfigStore{config: cfg},
		eventLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(runFactory),
		WithHeartbeatTickInterval(heartbeatTestTick),
		WithErrorLog(io.Discard),
		WithRunSessionOpts(runSessionOptions{killTimeout: 50 * time.Millisecond}),
	)

	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "test-agent",
		AgentCfg:         config.Agent{Command: "true"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          1,
		RunIdleTimeout:   heartbeatTestIdle,
	}
	row := RowSpec{
		IssueNumber: heartbeatTestIssueNum,
		Branches:    map[int]string{heartbeatTestIssueNum: branch},
		BaseBranch:  "main",
		RunTS:       "260622105532",
		RunShortID:  "68cb",
	}
	result, started := o.newRunExecutor(context.Background(), bc, factory, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if !proc.killObserved() {
		t.Error("expected process.Kill to be called by heartbeat on first attempt")
	}
	if result.RetriesTotal != 2 {
		t.Errorf("RetriesTotal = %d, want 2 (one stalled + one success)", result.RetriesTotal)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var retryEvents []events.Event
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryEvents = append(retryEvents, e)
		}
	}
	if len(retryEvents) != 1 {
		t.Fatalf("expected exactly 1 run.retry event, got %d (events: %v)", len(retryEvents), logs)
	}
	got := retryEvents[0]
	if got.Payload["previous_status"] != "aborted" {
		t.Errorf("run.retry previous_status = %v, want \"aborted\" (heartbeat flips the status after killing the process)", got.Payload["previous_status"])
	}
	if attempt, _ := got.Payload["attempt"].(float64); attempt != 2 {
		t.Errorf("run.retry attempt = %v, want 2", got.Payload["attempt"])
	}
	if maxAttempts, _ := got.Payload["max_attempts"].(float64); maxAttempts != 2 {
		t.Errorf("run.retry max_attempts = %v, want 2", got.Payload["max_attempts"])
	}
	// At retry time the log contains the 3 lines the stalled runnable
	// wrote before being killed, followed by --- retry 1/1 --- (from
	// attempt 1's logRetryMarkerFn in prepareAttempt). Retry context
	// excludes the marker and keeps the three preceding agent lines.
	lines, _ := got.Payload["last_log_lines"].([]any)
	wantLines := []string{"agent started", "processing step 1", "processing step 2"}
	if len(lines) != len(wantLines) {
		t.Errorf("run.retry last_log_lines = %v (len=%d), want %v", lines, len(lines), wantLines)
	} else {
		for i, want := range wantLines {
			if got, _ := lines[i].(string); got != want {
				t.Errorf("run.retry last_log_lines[%d] = %q, want %q", i, got, want)
			}
		}
	}
}

// TestRunSingle_EmitsZeroRunRetryEventsOnSingleAttempt asserts that a run
// configured with retries=0 emits zero run.retry events (the terminal
// run.finished covers the single attempt).
func TestRunSingle_EmitsZeroRunRetryEventsOnSingleAttempt(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree")}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch}
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
			{IssueNumber: 42, Status: "failure", Branch: branch},
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var retryCount int
	var foundFinished bool
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryCount++
		}
		if e.Type == "run.finished" {
			foundFinished = true
		}
	}
	if retryCount != 0 {
		t.Errorf("expected 0 run.retry events for a 1-attempt run, got %d (events: %v)", retryCount, logs)
	}
	if !foundFinished {
		t.Errorf("expected run.finished event in event log")
	}
}

// TestRunPromptOnly_RefreshesTaskPromptOnRetry verifies that prompt-only
// retries re-read the worktree's .sandman/task.md (which may have been
// updated by an earlier attempt) and inject the continuation freshness
// guard, instead of replaying the stale pre-run prompt.
func TestRunPromptOnly_RefreshesTaskPromptOnRetry(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "prompt-only-refresh"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	taskPath := filepath.Join(worktreePath, ".sandman", "task.md")
	updatedTask := "# Task\n\n## Blockers\n\n- CI timed out.\n"
	if err := os.WriteFile(taskPath, []byte(updatedTask), 0644); err != nil {
		t.Fatalf("seed task.md: %v", err)
	}

	var seenPrompts []string
	rtSandbox := &retrySandbox{workDir: worktreePath}

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		nil,
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&recordingPromptOnlyFactory{hook: func(renderCfg prompt.RenderConfig) AgentRunResult {
			seenPrompts = append(seenPrompts, renderCfg.TaskPrompt)
			if len(seenPrompts) == 1 {
				if err := os.WriteFile(taskPath, []byte(updatedTask), 0644); err != nil {
					t.Errorf("rewrite task.md for retry: %v", err)
				}
				return AgentRunResult{Status: "failure", Branch: branch}
			}
			return AgentRunResult{Status: "success", Branch: branch}
		}}),
		WithRunSessionOpts(runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          2,
	}
	row := RowSpec{
		Mode:              ModeFresh,
		Branches:          map[int]string{0: branch},
		BaseBranch:        "main",
		RenderCfg:         prompt.RenderConfig{ReviewTimeout: 600},
		BatchID:           batchIDForPromptOnly("", "", "run-prompt-refresh"),
		RunID:             "run-prompt-refresh",
		UserProvidedRunID: "run-prompt-refresh",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected prompt-only run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}

	if len(seenPrompts) < 2 {
		t.Fatalf("expected at least two prompt observations, got %d", len(seenPrompts))
	}
	last := seenPrompts[len(seenPrompts)-1]
	if !strings.Contains(last, "## Blockers\n\n- CI timed out.") {
		t.Fatalf("retry prompt must preserve updated blocker text, got:\n%s", last)
	}
	if !strings.Contains(last, "## Continuation Freshness Guard") {
		t.Fatalf("retry prompt must append the freshness guard, got:\n%s", last)
	}
	if !strings.Contains(last, "Delegated review response timeout: `600` seconds") {
		t.Fatalf("retry prompt must retain effective review timeout, got:\n%s", last)
	}
}

func TestRunPromptOnly_ModeContinueFailsBeforeLaunchWhenTaskCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		createTask func(string) error
		wantError  string
	}{
		{
			name: "missing",
			createTask: func(string) error {
				return nil
			},
			wantError: "is missing",
		},
		{
			name: "unreadable",
			createTask: func(taskPath string) error {
				return os.Mkdir(taskPath, 0755)
			},
			wantError: "read continuation Task",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			oldWD, err := os.Getwd()
			if err != nil {
				t.Fatalf("get wd: %v", err)
			}
			if err := os.Chdir(workDir); err != nil {
				t.Fatalf("chdir: %v", err)
			}
			t.Cleanup(func() { _ = os.Chdir(oldWD) })

			branch := "prompt-only-continue"
			worktreePath := filepath.Join(workDir, "worktree")
			taskPath := filepath.Join(worktreePath, ".sandman", "task.md")
			if err := os.MkdirAll(filepath.Dir(taskPath), 0755); err != nil {
				t.Fatalf("mkdir worktree task dir: %v", err)
			}
			if err := tc.createTask(taskPath); err != nil {
				t.Fatalf("prepare Task: %v", err)
			}

			launches := 0
			rtSandbox := &retrySandbox{workDir: worktreePath}
			eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
			o := NewOrchestrator(
				nil,
				&retryRenderer{result: "rendered prompt"},
				nil,
				eventLog,
				WithErrorLog(io.Discard),
				WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
				WithRunnableFactory(&recordingPromptOnlyFactory{hook: func(prompt.RenderConfig) AgentRunResult {
					launches++
					return AgentRunResult{Status: "success", Branch: branch}
				}}),
			)

			bc := BatchConfig{
				Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
				AgentName:        "opencode",
				AgentCfg:         config.Agent{Command: "echo hi"},
				IdentityResolver: noopIdentityResolver(),
			}
			row := RowSpec{
				Mode:              ModeContinue,
				Branches:          map[int]string{0: branch},
				BaseBranch:        "main",
				RenderCfg:         prompt.RenderConfig{TaskPrompt: "stale batch-start prompt"},
				BatchID:           "prompt-only-continue-batch",
				RunID:             "prompt-only-continue-run",
				UserProvidedRunID: "prompt-only-continue-run",
			}

			result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
			if started {
				t.Fatal("started = true, want continuation Task read failure before launch")
			}
			if result.Status != "failure" {
				t.Fatalf("status = %q, want failure", result.Status)
			}
			if result.OperationalError == nil || !strings.Contains(result.OperationalError.Error(), tc.wantError) {
				t.Fatalf("OperationalError = %v, want error containing %q", result.OperationalError, tc.wantError)
			}
			if launches != 0 {
				t.Fatalf("launches = %d, want no agent launch", launches)
			}
			states, err := events.ReadRunStates(eventLog)
			if err != nil {
				t.Fatalf("read projected run states: %v", err)
			}
			state, ok := states[row.RunID]
			if !ok {
				t.Fatalf("missing projected Run %q", row.RunID)
			}
			if state.Started.Type != "run.continued" {
				t.Fatalf("started event = %q, want run.continued", state.Started.Type)
			}
			if !state.IsTerminal() || state.Status() != "failure" {
				t.Fatalf("projected Run terminal=%t status=%q, want terminal failure", state.IsTerminal(), state.Status())
			}
		})
	}
}

type recordingPromptOnlyFactory struct {
	hook func(prompt.RenderConfig) AgentRunResult
}

func (f *recordingPromptOnlyFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &recordingRunnable{hook: f.hook}
}

type recordingRunnable struct {
	hook func(prompt.RenderConfig) AgentRunResult
}

func (r *recordingRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	return r.hook(renderCfg)
}

// TestRunPromptOnly_EmitsRunRetryBetweenAttemptsOnFailure asserts that the
// prompt-only retry loop emits run.retry with issue: 0 in the JSON payload,
// matching the existing prompt-only convention for run.started/run.finished.
func TestRunPromptOnly_EmitsRunRetryBetweenAttemptsOnFailure(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "prompt-only-123"
	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree"), execErrors: []error{errors.New("exit 1"), nil}}
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		nil,
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunSessionOpts(runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          2,
	}
	row := RowSpec{
		Mode:              ModeFresh,
		Branches:          map[int]string{0: branch},
		BaseBranch:        "main",
		BatchID:           batchIDForPromptOnly("", "", "run-prompt-123"),
		RunID:             "run-prompt-123",
		UserProvidedRunID: "run-prompt-123",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var retryEvents []events.Event
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryEvents = append(retryEvents, e)
		}
	}
	if len(retryEvents) != 1 {
		t.Fatalf("expected exactly 1 run.retry event, got %d (events: %v)", len(retryEvents), logs)
	}
	got := retryEvents[0]
	if got.Issue != 0 {
		t.Errorf("run.retry Issue = %d, want 0 (prompt-only)", got.Issue)
	}
	if got.IssueRef != nil {
		t.Errorf("run.retry IssueRef = %v, want nil (prompt-only)", got.IssueRef)
	}
	if attempt, _ := got.Payload["attempt"].(float64); attempt != 2 {
		t.Errorf("run.retry attempt = %v, want 2", got.Payload["attempt"])
	}
	if maxAttempts, _ := got.Payload["max_attempts"].(float64); maxAttempts != 3 {
		t.Errorf("run.retry max_attempts = %v, want 3", got.Payload["max_attempts"])
	}
	if got.Payload["previous_status"] != "failure" {
		t.Errorf("run.retry previous_status = %v, want \"failure\"", got.Payload["previous_status"])
	}
}

// TestRunPromptOnly_EmitsZeroRunRetryEventsOnSingleAttempt asserts that a
// prompt-only run configured with retries=0 emits zero run.retry events
// (the terminal run.finished covers the single attempt).
func TestRunPromptOnly_EmitsZeroRunRetryEventsOnSingleAttempt(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "prompt-only-456"
	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree")}
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	o := NewOrchestrator(
		nil,
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
			{IssueNumber: 0, Status: "failure", Branch: branch},
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
	}
	row := RowSpec{
		Mode:              ModeFresh,
		Branches:          map[int]string{0: branch},
		BaseBranch:        "main",
		BatchID:           batchIDForPromptOnly("", "", "run-prompt-456"),
		RunID:             "run-prompt-456",
		UserProvidedRunID: "run-prompt-456",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var retryCount int
	var foundFinished bool
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryCount++
		}
		if e.Type == "run.finished" {
			foundFinished = true
		}
	}
	if retryCount != 0 {
		t.Errorf("expected 0 run.retry events for a 1-attempt prompt-only run, got %d (events: %v)", retryCount, logs)
	}
	if !foundFinished {
		t.Errorf("expected run.finished event in event log")
	}
}

func TestRunSingle_ClosedIssueNoPRReturnsSuccess(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: branch},
		{IssueNumber: 42, Status: "failure", Branch: branch},
	}}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", State: "closed"}},
			PRs:    map[string]*github.PR{},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(resultFactory),
		WithRunSessionOpts(runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          1,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("expected run to start, result.Status=%q, created=%d", result.Status, len(resultFactory.created))
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success (closed issue with no PR on branch should be success)", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("RetriesTotal = %d, want 1 (closed issue with no PR should succeed without retry)", result.RetriesTotal)
	}
	if len(resultFactory.created) != 1 {
		t.Fatalf("created runnables = %d, want 1 (closed issue with no PR should succeed without retry)", len(resultFactory.created))
	}
}

// TestRunSingle_RetryBannersUseRetriesBudgetAsDenominator pins the
// issue #1961 contract end-to-end: a run with a 3-retry budget that
// exhausts all 3 retries writes the three retry markers
// "--- retry 1/3 ---", "--- retry 2/3 ---", "--- retry 3/3 ---" to
// the run log, and the initial attempt writes no banner. The
// denominator is the retry budget (3), not the total attempt count
// (4). Acceptance criteria 1–4 from issue #1961.
func TestRunSingle_RetryBannersUseRetriesBudgetAsDenominator(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{
		workDir: filepath.Join(workDir, "worktree"),
	}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	// Closed PR + unmerged: every attempt's status flips to
	// "failure" in the post-attempt check, so the orchestrator
	// actually executes all 4 attempts (1 initial + 3 retries).
	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha", MergeStateStatus: "BLOCKED", StatusCheckRollup: "success"}
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "failure", Branch: branch},
	}}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		eventLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: rtSandbox}),
		WithRunnableFactory(resultFactory),
		WithRunSessionOpts(runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}}),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	// retries=3 → 4 attempts total.
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &retrySandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("expected run to start, result.Status=%q, created=%d", result.Status, len(resultFactory.created))
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (unmerged PR forces failure)", result.Status)
	}
	if result.RetriesTotal != 4 {
		t.Fatalf("RetriesTotal = %d, want 4 (1 initial + 3 retries)", result.RetriesTotal)
	}
	if len(resultFactory.created) != 4 {
		t.Fatalf("created runnables = %d, want 4 (1 initial + 3 retries)", len(resultFactory.created))
	}

	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var retryEvents []events.Event
	for _, e := range logs {
		if e.Type == "run.retry" {
			retryEvents = append(retryEvents, e)
		}
	}
	if len(retryEvents) != 3 {
		t.Fatalf("expected exactly 3 run.retry events (1→2, 2→3, 3→4 for a 4-attempt run), got %d (events: %v)", len(retryEvents), logs)
	}

	logPath := filepath.Join(workDir, ".sandman", "batches", "-", "runs", "--42", "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	content := string(data)
	if strings.Contains(content, "--- run ") {
		t.Errorf("log must not contain a '--- run ' banner for the initial attempt, got:\n%s", content)
	}
	for _, want := range []string{"--- retry 1/3 ---", "--- retry 2/3 ---", "--- retry 3/3 ---"} {
		if !strings.Contains(content, want) {
			t.Errorf("log missing %q, got:\n%s", want, content)
		}
	}
	for _, unwanted := range []string{"--- retry 1/4 ---", "--- retry 2/4 ---", "--- retry 3/4 ---", "--- retry 4/4 ---"} {
		if strings.Contains(content, unwanted) {
			t.Errorf("log must not use total-attempt denominator %q, got:\n%s", unwanted, content)
		}
	}
}

// TestRunSingle_InitialAttemptOnlyHasNoBanner pins AC1 (initial
// attempt does not show a retry label) and AC5 (initial-attempt
// coverage) directly: a run with retries=0 produces a run log file
// that contains no `--- run ---` and no `--- retry ---` banner at
// all — the agent's own output is the only content.
func TestRunSingle_InitialAttemptOnlyHasNoBanner(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	// Use a real fakeSandbox (not retrySandbox) so the agent
	// writes the run log via execStdout; retrySandbox returns
	// execErrors and does not write to the log file.
	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree"), execStdout: "agent output\n"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	// Running CI is the actively resolving operation the await below is
	// pinned to (issue #2743).
	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha", StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		nil,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: rtSandbox}),
		WithRunSessionOpts(gateTestRunOptions()),
	)

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "opencode run {{.PromptFile}}"},
		IdentityResolver: noopIdentityResolver(),
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: branch},
		BaseBranch:  "main",
		RunTS:       "260622105532",
		RunShortID:  "68cb",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &fakeSandboxFactory{sandbox: rtSandbox}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "await" {
		t.Fatalf("status = %q, want await (pending external gate must not be reported as agent failure)", result.Status)
	}

	logPath := filepath.Join(workDir, ".sandman", "batches", "260622105532-68cb", "runs", "260622105532-68cb-42", "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	content := string(data)
	if strings.Contains(content, "--- run ") {
		t.Errorf("log must not contain a '--- run ' banner for the initial attempt, got:\n%s", content)
	}
	if strings.Contains(content, "--- retry ") {
		t.Errorf("log must not contain a '--- retry ' banner when no retries are budgeted, got:\n%s", content)
	}
}
