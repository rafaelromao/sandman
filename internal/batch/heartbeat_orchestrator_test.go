package batch

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type sandboxSandbox = sandbox.Sandbox

const (
	heartbeatTestWorktreeDir = ".sandman/worktrees"
	heartbeatTestBranch      = "42-fix-bug"
	heartbeatTestIssueNum    = 42
	heartbeatTestTick        = 10 * time.Millisecond
	heartbeatTestIdle        = 1
)

// heartbeatStallRunnable bumps the worktree log's mtime once (so the heartbeat
// sees an initial advance) and then blocks until the fake process is killed.
type heartbeatStallRunnable struct {
	logPath string
	proc    *fakeProcess
	once    sync.Once
	mu      sync.Mutex
	ran     int
}

func (r *heartbeatStallRunnable) Run(ctx context.Context, _ prompt.IssueRenderer, _ string, _ prompt.RenderConfig) AgentRunResult {
	r.once.Do(func() {
		if err := os.MkdirAll(filepath.Dir(r.logPath), 0755); err == nil {
			if f, err := os.OpenFile(r.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
				_, _ = f.WriteString("agent started\n")
				_, _ = f.WriteString("processing step 1\n")
				_, _ = f.WriteString("processing step 2\n")
				_ = f.Close()
			}
		}
	})
	r.mu.Lock()
	r.ran++
	r.mu.Unlock()
	if r.proc == nil || r.proc.killed == nil {
		return AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "success", Branch: heartbeatTestBranch}
	}
	select {
	case <-r.proc.killed:
		return AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "failure", Branch: heartbeatTestBranch}
	case <-ctx.Done():
		return AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "failure", Branch: heartbeatTestBranch}
	}
}

type heartbeatSingleRunnableFactory struct {
	runnable Runnable
}

func (f *heartbeatSingleRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandboxSandbox) Runnable {
	return f.runnable
}

type heartbeatDualRunnableFactory struct {
	first  Runnable
	second Runnable
	mu     sync.Mutex
	calls  int
}

func (f *heartbeatDualRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandboxSandbox) Runnable {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls == 1 {
		return f.first
	}
	return f.second
}

func heartbeatTestSetup(t *testing.T) (client *fakeGitHubClient, proc *fakeProcess, sb *fakeSandbox, factory *fakeSandboxFactory, workDir string) {
	t.Helper()
	var err error
	workDir, err = os.MkdirTemp("/tmp", "hb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })
	t.Chdir(workDir)
	initGitRepo(t, workDir)
	client = &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			heartbeatTestIssueNum: {Number: heartbeatTestIssueNum, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{heartbeatTestBranch: mergedPR(heartbeatTestBranch, "")},
	}
	proc = &fakeProcess{killed: make(chan struct{})}
	worktreePath := filepath.Join(workDir, heartbeatTestWorktreeDir, "42-fix-bug")
	sb = &fakeSandbox{workDir: worktreePath, process: proc}
	factory = &fakeSandboxFactory{sandbox: sb}
	return
}

func newHeartbeatOrchestrator(client *fakeGitHubClient, sbFactory *fakeSandboxFactory, runFactory RunnableFactory, cfgRunIdleTimeout int, eventLog events.EventLog, opts ...OrchestratorOpt) *Orchestrator {
	cfg := &config.Config{
		Agent:          "test-agent",
		Sandbox:        "worktree",
		WorktreeDir:    heartbeatTestWorktreeDir,
		Git:            config.GitConfig{BaseBranch: "main"},
		RunIdleTimeout: cfgRunIdleTimeout,
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}
	return newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, eventLog,
		append([]OrchestratorOpt{
			WithSandboxFactory(sbFactory),
			WithRunnableFactory(runFactory),
			WithHeartbeatTickInterval(heartbeatTestTick),
		}, opts...)...,
	)
}

func countEventsByType(snapshot []events.Event, t string) int {
	n := 0
	for _, e := range snapshot {
		if e.Type == t {
			n++
		}
	}
	return n
}

func findEvent(snapshot []events.Event, t string) *events.Event {
	for i, e := range snapshot {
		if e.Type == t {
			return &snapshot[i]
		}
	}
	return nil
}

func TestRunBatch_VerifiedMergeWinsAfterIdleTimeout(t *testing.T) {
	if os.Getenv("CI") != "" && !testenv.FullRegression() {
		t.Skip("flaky in CI: socket path sensitivity and timing issues with fake process")
	}
	client, proc, sb, factory, workDir := heartbeatTestSetup(t)
	_ = sb
	batchID := BatchIDForIssue(heartbeatTestIssueNum, 1, "260622105532", "68cb")
	runID := buildRunID(heartbeatTestIssueNum, "260622105532", "68cb")
	logPath := filepath.Join(workDir, ".sandman", "batches", batchID, "runs", runID, "run.log")
	runnable := &heartbeatStallRunnable{logPath: logPath, proc: proc}
	runFactory := &heartbeatSingleRunnableFactory{runnable: runnable}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, runFactory, 0, spyLog)

	start := time.Now()
	result, _ := o.RunBatch(context.Background(), Request{
		Issues:            []int{heartbeatTestIssueNum},
		RunIdleTimeoutSet: true,
		RunIdleTimeout:    heartbeatTestIdle,
		RunTS:             "260622105532",
		RunShortID:        "68cb",
	})
	elapsed := time.Since(start)

	if result == nil || len(result.Runs) != 1 {
		t.Fatalf("expected one run, got %#v", result)
	}
	if result.Runs[0].Status != "success" {
		t.Errorf("status = %q, want success from verified merge", result.Runs[0].Status)
	}
	if !proc.killObserved() {
		t.Error("expected process.Kill to be called by heartbeat")
	}
	if elapsed > 2*time.Second {
		t.Errorf("heartbeat took %v to fire, want < 2s", elapsed)
	}
	if got := findEvent(spyLog.events, "run.idle_timeout"); got == nil {
		t.Fatalf("expected run.idle_timeout event, got %v", spyLog.events)
	} else {
		if got.Payload["issue"] != heartbeatTestIssueNum {
			t.Errorf("idle_timeout payload issue = %v, want %d", got.Payload["issue"], heartbeatTestIssueNum)
		}
		if got.Payload["attempt"] != 1 {
			t.Errorf("idle_timeout payload attempt = %v, want 1", got.Payload["attempt"])
		}
		if got.Payload["idle_timeout_seconds"] != heartbeatTestIdle {
			t.Errorf("idle_timeout payload idle_timeout_seconds = %v, want %d", got.Payload["idle_timeout_seconds"], heartbeatTestIdle)
		}
		if _, ok := got.Payload["idle_seconds"]; !ok {
			t.Error("expected idle_seconds in payload")
		}
		if reason, _ := got.Payload["reason"].(string); reason != "run_idle_timeout" {
			t.Errorf("reason = %q, want \"run_idle_timeout\"", reason)
		}
		lastLines, _ := got.Payload["last_log_lines"].([]string)
		if len(lastLines) != 3 {
			t.Errorf("last_log_lines = %v (len=%d), want 3 lines", lastLines, len(lastLines))
		}
	}
}

func TestRunBatch_PromptOnlyKillsStuckRunAfterIdleTimeout(t *testing.T) {
	if os.Getenv("CI") != "" && !testenv.FullRegression() {
		t.Skip("flaky in CI: socket path sensitivity and timing issues with fake process")
	}
	client, proc, _, factory, workDir := heartbeatTestSetup(t)
	runnable := &heartbeatStallRunnable{
		logPath: filepath.Join(workDir, ".sandman", "logs", "prompt-only.log"),
		proc:    proc,
	}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, &heartbeatSingleRunnableFactory{runnable: runnable}, 0, spyLog)

	result, err := o.RunBatch(context.Background(), Request{
		PromptConfig:      prompt.RenderConfig{PromptFlag: "Review the PR."},
		RunIdleTimeoutSet: true,
		RunIdleTimeout:    heartbeatTestIdle,
	})
	if err == nil {
		t.Fatal("expected prompt-only run to abort after the idle timeout")
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "aborted" {
		t.Fatalf("result = %#v, want one aborted prompt-only run", result)
	}
	if !proc.killObserved() {
		t.Fatal("expected heartbeat to kill the prompt-only process")
	}
	if got := findEvent(spyLog.events, "run.idle_timeout"); got == nil {
		t.Fatalf("expected run.idle_timeout event, got %v", spyLog.events)
	} else if got.Payload["idle_timeout_seconds"] != heartbeatTestIdle {
		t.Errorf("idle_timeout_seconds = %v, want %d", got.Payload["idle_timeout_seconds"], heartbeatTestIdle)
	}
}

func TestRunBatch_IdleTimeoutRetriesAndSucceeds(t *testing.T) {
	client, proc, _, factory, workDir := heartbeatTestSetup(t)
	logPath := filepath.Join(workDir, ".sandman", "logs", "42.log")
	stall := &heartbeatStallRunnable{logPath: logPath, proc: proc}
	success := &fakeRunnable{result: AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "success", Branch: heartbeatTestBranch}}
	runFactory := &heartbeatDualRunnableFactory{first: stall, second: success}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, runFactory, 0, spyLog, WithRunSessionOpts(runSessionOptions{killTimeout: 50 * time.Millisecond}))

	result, _ := o.RunBatch(context.Background(), Request{
		Issues:            []int{heartbeatTestIssueNum},
		RunIdleTimeoutSet: true,
		RunIdleTimeout:    heartbeatTestIdle,
		Retries:           1,
	})

	if result == nil || len(result.Runs) != 1 {
		t.Fatalf("expected one run, got %#v", result)
	}
	// The PR is already merged at the start of the run (heartbeatTestSetup
	// fixture), so the pre-retry guard short-circuits the retry after the
	// first attempt is aborted. The run is reported as success without
	// running the second attempt.
	if result.Runs[0].Status != "success" {
		t.Errorf("status = %q, want success", result.Runs[0].Status)
	}
	if result.Runs[0].RetriesTotal != 1 {
		t.Errorf("RetriesTotal = %d, want 1 (pre-retry guard short-circuits the retry when PR is already merged)", result.Runs[0].RetriesTotal)
	}
	if countEventsByType(spyLog.events, "run.idle_timeout") != 1 {
		t.Errorf("expected exactly 1 run.idle_timeout event, got %d (events: %v)", countEventsByType(spyLog.events, "run.idle_timeout"), spyLog.events)
	}
	if got := countEventsByType(spyLog.events, "run.started"); got != 1 {
		t.Errorf("expected 1 run.started event (per issue, not per attempt), got %d", got)
	}
	if got := findEvent(spyLog.events, "run.finished"); got == nil {
		t.Errorf("expected run.finished event, got %v", spyLog.events)
	} else if got.Payload["status"] != "success" {
		t.Errorf("run.finished status = %v, want success", got.Payload["status"])
	}
	if countEventsByType(spyLog.events, "run.aborted") != 0 {
		t.Errorf("expected no run.aborted event (terminal event is emitted once after the loop with the final result), got %d", countEventsByType(spyLog.events, "run.aborted"))
	}
	if !proc.killObserved() {
		t.Error("expected process.Kill to have been called by heartbeat on first attempt")
	}
}

func TestRunBatch_IdleTimeoutZeroDisables(t *testing.T) {
	client, proc, _, factory, _ := heartbeatTestSetup(t)
	_ = proc
	success := &fakeRunnable{result: AgentRunResult{IssueNumber: heartbeatTestIssueNum, Status: "success", Branch: heartbeatTestBranch}}
	runFactory := &heartbeatSingleRunnableFactory{runnable: success}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, runFactory, 0, spyLog)

	result, _ := o.RunBatch(context.Background(), Request{
		Issues:            []int{heartbeatTestIssueNum},
		RunIdleTimeoutSet: true,
		RunIdleTimeout:    0,
	})

	if result == nil || len(result.Runs) != 1 {
		t.Fatalf("expected one run, got %#v", result)
	}
	if result.Runs[0].Status != "success" {
		t.Errorf("status = %q, want success (idle timeout disabled)", result.Runs[0].Status)
	}
	if proc.killObserved() {
		t.Error("expected process to NOT be killed when idle timeout is 0")
	}
	if countEventsByType(spyLog.events, "run.idle_timeout") != 0 {
		t.Errorf("expected no run.idle_timeout event, got events: %v", spyLog.events)
	}
}

func TestRunBatch_IdleTimeoutRequestOverridesConfig(t *testing.T) {
	client, proc, _, factory, workDir := heartbeatTestSetup(t)
	logPath := filepath.Join(workDir, ".sandman", "logs", "42.log")
	stall := &heartbeatStallRunnable{logPath: logPath, proc: proc}
	runFactory := &heartbeatSingleRunnableFactory{runnable: stall}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, runFactory, 999, spyLog)

	_, _ = o.RunBatch(context.Background(), Request{
		Issues:            []int{heartbeatTestIssueNum},
		RunIdleTimeoutSet: true,
		RunIdleTimeout:    heartbeatTestIdle,
	})

	evt := findEvent(spyLog.events, "run.idle_timeout")
	if evt == nil {
		t.Fatalf("expected run.idle_timeout event, got %v", spyLog.events)
	}
	if got := evt.Payload["idle_timeout_seconds"]; got != heartbeatTestIdle {
		t.Errorf("idle_timeout_seconds = %v, want %d (request should override config=999)", got, heartbeatTestIdle)
	}
}

func TestRunBatch_IdleTimeoutConfigUsedWhenRequestUnset(t *testing.T) {
	client, proc, _, factory, workDir := heartbeatTestSetup(t)
	logPath := filepath.Join(workDir, ".sandman", "logs", "42.log")
	stall := &heartbeatStallRunnable{logPath: logPath, proc: proc}
	runFactory := &heartbeatSingleRunnableFactory{runnable: stall}
	spyLog := &spyEventLog{}
	o := newHeartbeatOrchestrator(client, factory, runFactory, heartbeatTestIdle, spyLog)

	_, _ = o.RunBatch(context.Background(), Request{
		Issues: []int{heartbeatTestIssueNum},
	})

	evt := findEvent(spyLog.events, "run.idle_timeout")
	if evt == nil {
		t.Fatalf("expected run.idle_timeout event, got %v", spyLog.events)
	}
	if got := evt.Payload["idle_timeout_seconds"]; got != heartbeatTestIdle {
		t.Errorf("idle_timeout_seconds = %v, want %d (config value should be used)", got, heartbeatTestIdle)
	}
}

func TestResolveRunIdleTimeout(t *testing.T) {
	if got := resolveRunIdleTimeout(Request{}, &config.Config{RunIdleTimeout: 0}); got != 0 {
		t.Errorf("resolveRunIdleTimeout unset/config0 = %d, want 0", got)
	}
	if got := resolveRunIdleTimeout(Request{}, &config.Config{RunIdleTimeout: 3600}); got != 3600 {
		t.Errorf("resolveRunIdleTimeout unset/config3600 = %d, want 3600", got)
	}
	if got := resolveRunIdleTimeout(Request{RunIdleTimeoutSet: true, RunIdleTimeout: 0}, &config.Config{RunIdleTimeout: 3600}); got != 0 {
		t.Errorf("resolveRunIdleTimeout set0/overrides = %d, want 0", got)
	}
	if got := resolveRunIdleTimeout(Request{RunIdleTimeoutSet: true, RunIdleTimeout: 42}, &config.Config{RunIdleTimeout: 3600}); got != 42 {
		t.Errorf("resolveRunIdleTimeout set42/overrides = %d, want 42", got)
	}
	if got := resolveRunIdleTimeout(Request{RunIdleTimeoutSet: true, RunIdleTimeout: 42}, nil); got != 42 {
		t.Errorf("resolveRunIdleTimeout set42/nil = %d, want 42", got)
	}
}

func TestResolveReviewTimeout(t *testing.T) {
	tests := []struct {
		name string
		req  Request
		cfg  *config.Config
		want int
	}{
		{name: "request overrides config", req: Request{ReviewTimeout: 240, ReviewTimeoutSet: true}, cfg: &config.Config{ReviewTimeout: 600}, want: 240},
		{name: "config when request unset", cfg: &config.Config{ReviewTimeout: 600}, want: 600},
		{name: "default when config absent", cfg: nil, want: config.DefaultReviewTimeout},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveReviewTimeout(tt.req, tt.cfg)
			if err != nil {
				t.Fatalf("resolveReviewTimeout: %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolveReviewTimeout = %d, want %d", got, tt.want)
			}
		})
	}
}
