package batch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// Status label calls as the recording client reports them. The tests assert
// on these strings so each transition reads as the table in the issue.
const (
	ensureImplemented    = "ensure sandman:implemented"
	ensureNeedsAttention = "ensure sandman:needs-attention"
)

func addImplemented(issue int) string { return fmt.Sprintf("add #%d sandman:implemented", issue) }
func addNeedsAttention(issue int) string {
	return fmt.Sprintf("add #%d sandman:needs-attention", issue)
}
func removeNeedsAttention(issue int) string {
	return fmt.Sprintf("remove #%d sandman:needs-attention", issue)
}
func removeImplemented(issue int) string {
	return fmt.Sprintf("remove #%d sandman:implemented", issue)
}

type labelCall struct {
	call string
	// ctxErr is the context error the call saw. The runtime must write labels
	// on a context that survives cancellation, or an abort could never clear
	// the label.
	ctxErr error
	// afterTerminal reports whether a terminal event was already logged when
	// the call arrived: labels project the event, they never gate it.
	afterTerminal bool
	// startedCount is how many run.started or run.continued events were logged when the call
	// arrived: admission labels follow the Run's start.
	startedCount int
	// eventCount is how many events were logged when the call arrived: a
	// label follows the event of the transition it projects.
	eventCount int
}

// labelRecordingClient is the documented fake GitHub client plus the optional
// status label capability. It records every call in order and can fail them on
// demand.
type labelRecordingClient struct {
	*fakeGitHubClient
	log *spyEventLog

	mu    sync.Mutex
	calls []labelCall
	// failOn makes every call whose description it contains fail.
	failOn string
	// failAll makes every call fail.
	failAll bool
}

func (c *labelRecordingClient) record(ctx context.Context, call string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	afterTerminal, startedCount, eventCount := false, 0, 0
	if c.log != nil {
		logged := c.log.snapshot()
		eventCount = len(logged)
		for _, event := range logged {
			switch event.Type {
			case "run.finished", "run.aborted":
				afterTerminal = true
			case "run.started", "run.continued":
				startedCount++
			}
		}
	}
	c.calls = append(c.calls, labelCall{call: call, ctxErr: ctx.Err(), afterTerminal: afterTerminal, startedCount: startedCount, eventCount: eventCount})
	if c.failAll || (c.failOn != "" && call == c.failOn) {
		return fmt.Errorf("simulated label failure: %s", call)
	}
	return nil
}

func (c *labelRecordingClient) AddIssueLabel(ctx context.Context, issue int, name string) error {
	return c.record(ctx, fmt.Sprintf("add #%d %s", issue, name))
}

func (c *labelRecordingClient) RemoveIssueLabel(ctx context.Context, issue int, name string) error {
	return c.record(ctx, fmt.Sprintf("remove #%d %s", issue, name))
}

func (c *labelRecordingClient) EnsureLabel(ctx context.Context, label github.StatusLabel) error {
	return c.record(ctx, "ensure "+label.Name)
}

func (c *labelRecordingClient) callNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.calls))
	for _, call := range c.calls {
		names = append(names, call.call)
	}
	return names
}

var _ github.IssueLabeler = (*labelRecordingClient)(nil)

func statusLabelsOn() *bool {
	on := true
	return &on
}

func statusLabelsConfig(statusLabels *bool) *config.Config {
	return &config.Config{
		Agent:          "test-agent",
		Sandbox:        "worktree",
		WorktreeDir:    ".sandman/worktrees",
		StatusLabels:   statusLabels,
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}
}

// labelRunSpec describes the orchestrator newLabelRunWith builds. The zero
// value is a plain run whose merged pull request makes it finish `success`.
type labelRunSpec struct {
	statusLabels *bool
	command      string
	// noPR leaves the work item without a merged pull request, so a run whose
	// agent exits cleanly still does not finish `success`.
	noPR   bool
	issues map[int]*github.Issue
	// prs, when set, replaces the work item's pull requests (keyed by branch).
	prs  map[string]*github.PR
	opts []OrchestratorOpt
}

func newLabelRunWith(t *testing.T, spec labelRunSpec) (*Orchestrator, *labelRecordingClient, *spyEventLog) {
	t.Helper()
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	if spec.command == "" {
		spec.command = "true"
	}
	if spec.issues == nil {
		spec.issues = map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}
	}
	prs := map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")}
	if spec.noPR {
		prs = nil
	}
	if spec.prs != nil {
		prs = spec.prs
	}
	cfg := statusLabelsConfig(spec.statusLabels)
	cfg.AgentProviders = map[string]config.Agent{"test-agent": {Command: spec.command}}

	spyLog := &spyEventLog{}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: spec.issues, PRs: prs},
		log:              spyLog,
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, spyLog, spec.opts...)
	return o, client, spyLog
}

// newLabelRun builds an orchestrator over a real git repository whose issue 42
// has a merged pull request, so a plain run finishes `success`.
func newLabelRun(t *testing.T, statusLabels *bool) (*Orchestrator, *labelRecordingClient, *spyEventLog) {
	t.Helper()
	return newLabelRunWith(t, labelRunSpec{statusLabels: statusLabels})
}

// wantTail asserts the label calls end with want, and that none of them
// removed sandman:implemented: nothing in Sandman ever does.
func wantTail(t *testing.T, client *labelRecordingClient, want ...string) {
	t.Helper()
	got := client.callNames()
	if len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
		t.Fatalf("label calls = %v, want a tail of %v", got, want)
	}
	for _, call := range got {
		if strings.HasPrefix(call, "remove ") && strings.HasSuffix(call, " sandman:implemented") {
			t.Fatalf("Sandman removed sandman:implemented (%q): it never does", call)
		}
	}
}

func wantNoCall(t *testing.T, client *labelRecordingClient, unwanted string) {
	t.Helper()
	if slices.Contains(client.callNames(), unwanted) {
		t.Fatalf("unexpected label call %q in %v", unwanted, client.callNames())
	}
}

func TestStatusLabels_TerminalSuccessMarksImplementedAndClearsNeedsAttention(t *testing.T) {
	o, client, _ := newLabelRun(t, statusLabelsOn())

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}

	want := []string{ensureImplemented, addImplemented(42), removeNeedsAttention(42)}
	wantTail(t, client, want...)
	terminal := client.calls[len(client.calls)-len(want):]
	for _, call := range terminal {
		if !call.afterTerminal {
			t.Errorf("%q was written before the terminal event: labels must never gate the event", call.call)
		}
		if call.ctxErr != nil {
			t.Errorf("%q saw a cancelled context: %v", call.call, call.ctxErr)
		}
	}
}

func TestStatusLabels_DisabledMakesNoLabelCalls(t *testing.T) {
	off := false
	for name, setting := range map[string]*bool{"unset": nil, "false": &off} {
		t.Run(name, func(t *testing.T) {
			o, client, _ := newLabelRun(t, setting)

			if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if got := client.callNames(); len(got) != 0 {
				t.Fatalf("status_labels %s made label calls: %v", name, got)
			}
		})
	}
}

func TestStatusLabels_TerminalFailureNeedsAttention(t *testing.T) {
	o, client, _ := newLabelRunWith(t, labelRunSpec{statusLabels: statusLabelsOn(), command: "exit 1", noPR: true})

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err == nil {
		t.Fatal("expected the failing agent to fail the batch")
	}

	wantTail(t, client, ensureNeedsAttention, addNeedsAttention(42))
	wantNoCall(t, client, addImplemented(42))
}

func TestStatusLabels_PreStartFailureNeedsAttention(t *testing.T) {
	failing := &fakeSandbox{startErr: errors.New("git worktree add: fatal: branch already exists")}
	o, client, spyLog := newLabelRunWith(t, labelRunSpec{
		statusLabels: statusLabelsOn(),
		opts:         []OrchestratorOpt{WithErrorLog(io.Discard), WithSandboxFactory(&fakeSandboxFactory{sandbox: failing})},
	})

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err == nil {
		t.Fatal("expected the sandbox start failure to fail the batch")
	}

	var finished *events.Event
	for _, event := range spyLog.snapshot() {
		if event.Type == "run.finished" && event.Issue == 42 {
			finished = &event
		}
	}
	if finished == nil || finished.Payload["early_failure"] != true {
		t.Fatalf("expected an early_failure run.finished, got %+v", finished)
	}
	wantTail(t, client, ensureNeedsAttention, addNeedsAttention(42))
	wantNoCall(t, client, addImplemented(42))
}

// A success that terminal normalization flips to failure (a conflicting open
// pull request) is a failure for the label too: it follows the normalized
// status, never the status the agent reported.
func TestStatusLabels_SuccessFlippedToFailureByConflictingPRNeedsAttention(t *testing.T) {
	oldLookup := lookupOpenPRFn
	lookupOpenPRFn = func(string) (bool, int, string, error) { return true, 99, "CONFLICTING", nil }
	t.Cleanup(func() { lookupOpenPRFn = oldLookup })
	spyLog := &spyEventLog{}
	client := &labelRecordingClient{fakeGitHubClient: &fakeGitHubClient{}, log: spyLog}
	s := &runSession{
		deps: runDeps{
			github:   resolveGitHubRoles(client),
			eventLog: spyLog,
			errorLog: io.Discard,
			layout:   paths.NewLayout(&config.Config{}, t.TempDir()),
		},
		cfg:         statusLabelsConfig(statusLabelsOn()),
		issueNumber: 42,
	}

	got := s.emitTerminal(context.Background(), "run-id", AgentRunResult{IssueNumber: 42, Branch: "42-fix-bug", Status: "success", RetriesTotal: 1}, nil)

	if got != "failure" {
		t.Fatalf("emitTerminal = %q, want the normalized failure", got)
	}
	wantTail(t, client, ensureNeedsAttention, addNeedsAttention(42))
	wantNoCall(t, client, addImplemented(42))
}

func TestStatusLabels_BlockedByInBatchBlockerNeedsAttention(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	spyLog := &spyEventLog{}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "open"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		}},
		log: spyLog,
	}
	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	factory := &controlledRunnableFactory{runnables: map[int]Runnable{
		42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "failure"}, started: make(chan struct{})},
	}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: statusLabelsConfig(statusLabelsOn())}, spyLog, WithRunnableFactory(factory))

	if _, err := o.RunBatch(context.Background(), Request{Issues: resolved.Issues, Dependencies: resolved.Deps, Parallel: 2}); err == nil {
		t.Fatal("expected the failed blocker to fail the batch")
	}

	got := client.callNames()
	for _, want := range []string{addNeedsAttention(42), addNeedsAttention(100)} {
		if !slices.Contains(got, want) {
			t.Errorf("label calls = %v, missing %q", got, want)
		}
	}
	wantNoCall(t, client, addImplemented(100))
}

func TestStatusLabels_BlockedByExternalBlockerNeedsAttention(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	spyLog := &spyEventLog{}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{
			42:  {Number: 42, State: "open", Title: "Blocker"},
			100: {Number: 100, State: "open", Title: "Dependent"},
		}},
		log: spyLog,
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: statusLabelsConfig(statusLabelsOn())}, spyLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&byIssueRunnableFactory{}),
		WithRunSessionOpts(runSessionOptions{currentHead: func(string) (string, error) { return "current-sha", nil }}),
	)

	if _, err := o.RunBatch(context.Background(), Request{
		Issues:   []int{100},
		Blocked:  map[int][]int{100: {42}},
		Parallel: 2,
	}); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}

	blocked := false
	for _, event := range spyLog.snapshot() {
		blocked = blocked || (event.Type == "run.blocked" && event.Issue == 100)
	}
	if !blocked {
		t.Fatal("expected a run.blocked event for issue 100")
	}
	wantTail(t, client, ensureNeedsAttention, addNeedsAttention(100))
}

func TestStatusLabels_AdmissionClearsNeedsAttention(t *testing.T) {
	for name, mode := range map[string]IssueMode{"fresh": ModeFresh, "override": ModeOverride} {
		t.Run(name, func(t *testing.T) {
			o, client, _ := newLabelRun(t, statusLabelsOn())

			if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: mode}}); err != nil {
				t.Fatalf("RunBatch: %v", err)
			}

			got := client.callNames()
			if len(got) == 0 || got[0] != removeNeedsAttention(42) {
				t.Fatalf("label calls = %v, want admission to start with %q", got, removeNeedsAttention(42))
			}
			if client.calls[0].startedCount != 1 {
				t.Errorf("admission label was written before the run started (run.started count %d)", client.calls[0].startedCount)
			}
			wantNoCall(t, client, removeImplemented(42))
		})
	}
}

// A continued Run is a new Run on the work item: admitting it clears the label
// the previous Run left, even though the earlier attempt's worktree is kept.
func TestStatusLabels_ContinueAdmissionClearsNeedsAttention(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(".sandman", "worktrees", branch)
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	originalTask := "## Completed\nStaged wording for snapshot.\n"
	if err := os.WriteFile(filepath.Join(worktreePath, ".sandman", "task.md"), []byte(originalTask), 0o644); err != nil {
		t.Fatalf("write task: %v", err)
	}

	spyLog := &spyEventLog{}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		log: spyLog,
	}
	cfg := statusLabelsConfig(statusLabelsOn())
	cfg.Agent = "opencode"
	cfg.WorktreeDir = filepath.Join(".sandman", "worktrees")
	cfg.AgentProviders = map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
			{IssueNumber: 42, Status: "success", Branch: branch, WorktreePath: worktreePath},
			{IssueNumber: 42, Status: "await", Branch: branch, WorktreePath: worktreePath},
		}}),
		WithRunSessionOpts(runSessionOptions{foregroundLifecycle: true}),
	)
	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
		t.Fatalf("initial run: %v", err)
	}
	before := len(client.callNames())
	client.fakeGitHubClient.PRs = map[string]*github.PR{}

	if _, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42},
		Mode:           map[int]IssueMode{42: ModeContinue},
		BaseBranch:     "main",
		PreviousRunIDs: map[int]string{42: spyLog.snapshot()[0].RunID},
		RunTS:          orchTestRunTS,
		RunShortID:     orchTestRunShortID,
		PromptConfig:   prompt.RenderConfig{TaskPrompt: prompt.ContinuationTaskPrompt(originalTask)},
	}); err != nil {
		t.Fatalf("continued run: %v", err)
	}

	got := client.callNames()
	if len(got) != before+1 || got[before] != removeNeedsAttention(42) {
		t.Fatalf("continued run label calls = %v, want exactly the admission %q after the first run's %d calls", got[before:], removeNeedsAttention(42), before)
	}
	if client.calls[before].startedCount != 2 {
		t.Errorf("continue admission was written at run.started count %d, want after the second start", client.calls[before].startedCount)
	}
	wantNoCall(t, client, removeImplemented(42))
}

// callsFor returns the recorded calls that name issue, in order.
func (c *labelRecordingClient) callsFor(issue int) []labelCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	marker := fmt.Sprintf("#%d ", issue)
	var calls []labelCall
	for _, call := range c.calls {
		if strings.Contains(call.call, marker) {
			calls = append(calls, call)
		}
	}
	return calls
}

// wantOnlyCall asserts the work item received exactly one label call, that it
// was want, and that it landed on a live context although the batch may have
// been cancelled: an abort is applied under a cancelled context, yet the write
// must land.
func wantOnlyCall(t *testing.T, client *labelRecordingClient, issue int, want string) labelCall {
	t.Helper()
	calls := client.callsFor(issue)
	if len(calls) != 1 || calls[0].call != want {
		t.Fatalf("label calls for #%d = %+v, want exactly %q", issue, calls, want)
	}
	if calls[0].ctxErr != nil {
		t.Errorf("%q ran on a dead context (%v)", want, calls[0].ctxErr)
	}
	return calls[0]
}

// wantOnlyCallAfterTerminal is wantOnlyCall for a terminal transition: the
// call must follow the terminal event, because labels project events and never
// gate them.
func wantOnlyCallAfterTerminal(t *testing.T, client *labelRecordingClient, issue int, want string) {
	t.Helper()
	if call := wantOnlyCall(t, client, issue, want); !call.afterTerminal {
		t.Errorf("%q arrived before the terminal event: labels project events, they never gate them", want)
	}
}

// wantOnlyCallAfterLastEvent is wantOnlyCall for a wait or resume: the call
// must arrive once the transition's own event is in the log.
func wantOnlyCallAfterLastEvent(t *testing.T, f *heldRunFixture, want string) {
	t.Helper()
	call := wantOnlyCall(t, f.client, 42, want)
	if logged := len(f.log.snapshot()); call.eventCount != logged {
		t.Errorf("%q arrived with %d events logged, want it after the transition's event (%d)", want, call.eventCount, logged)
	}
}

func TestStatusLabels_ExplicitAbortOfUnstartedRunClearsNeedsAttention(t *testing.T) {
	blocker := &blockingRunnable{delayAfterCancel: 50 * time.Millisecond, running: make(chan struct{})}
	o, client, spyLog := newLabelRunWith(t, labelRunSpec{
		statusLabels: statusLabelsOn(),
		noPR:         true,
		issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
		opts: []OrchestratorOpt{
			WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{process: makeFakeProcess()}}),
			WithRunnableFactory(&blockingRunnableFactory{runnable: blocker}),
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(ctx, Request{Issues: []int{42, 100}, Dependencies: map[int][]int{100: {42}}, Parallel: 2})
	}()
	waitForSignal(t, blocker.running, "expected the blocker to start")
	cancel()
	waitForSignal(t, done, "expected the batch to complete")

	_, aborted := findQueuedAndAborted(t, spyLog.snapshot(), 100)
	if status, _ := aborted.Payload["status"].(string); status != "aborted" {
		t.Fatalf("dependent terminal = %q, want aborted", status)
	}
	// #100 never started, so it holds no needs-attention from this Run; the
	// abort still clears a stale one, and writes nothing else.
	wantOnlyCallAfterTerminal(t, client, 100, removeNeedsAttention(100))
	// The cancelled blocker's terminal is rewritten to run.aborted. That is an
	// abort, never a failure, so nothing is flagged.
	wantNoCall(t, client, addNeedsAttention(42))
	wantNoCall(t, client, addNeedsAttention(100))
}

func TestStatusLabels_ExplicitAbortOfStartedRunClearsNeedsAttention(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	initGitRepo(t, root)
	cfg := statusLabelsConfig(statusLabelsOn())
	layout := paths.NewLayout(cfg, root)
	spyLog := &spyEventLog{}
	request := recoveredWaitingRun(t, spyLog, layout)
	request.Issues = append(request.Issues, 43)
	request.Branches[43] = "43-prerequisite"
	request.Dependencies = map[int][]int{42: {43}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prerequisiteStarted := make(chan struct{})
	factory := &controlledRunnableFactory{runnables: map[int]Runnable{
		43: &controlledRunnable{started: prerequisiteStarted, release: ctx.Done(), result: AgentRunResult{IssueNumber: 43, Status: "aborted", Branch: "43-prerequisite"}},
	}}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, State: "open"}, 43: {Number: 43, State: "open"}}},
		log:              spyLog,
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, spyLog,
		WithErrorLog(io.Discard), WithSandboxFactory(reviewWaitSchedulerSandboxFactory{}), WithRunnableFactory(factory))
	go func() {
		<-prerequisiteStarted
		cancel()
	}()

	_, _ = o.RunBatch(ctx, request)

	assertRecoveredRunAbortTerminal(t, spyLog.snapshot(), layout)
	// The started Run is not admitted again, so the abort's removal is the
	// only call for it.
	wantOnlyCallAfterTerminal(t, client, 42, removeNeedsAttention(42))
}

// stalledHoldExtras and continuityHoldExtras are the two ways a Run parks in
// an AFK-continuity wait.
func stalledHoldExtras() map[string]any {
	return map[string]any{"gate": string(gateActionableFeedback), "reason": string(resumeStalledReason), "resume_stalled": true, stalledResumesKey: []any{"sig-1"}}
}

func continuityHoldExtras() map[string]any {
	return map[string]any{"gate": string(lifecycleGatePending), "reason": string(idleGateReason), "continuity_hold": true}
}

// ciWaitExtras is an ordinary external wait: not a hold.
func ciWaitExtras() map[string]any {
	return map[string]any{"gate": "ci-wait", "ci_wait": map[string]any{"deadline_unix_seconds": int64(4102444800)}}
}

// heldRunFixture is a started issue-driven Run of #42 over a log that already
// carries the given wait, with the label client injected where the runtime
// reads it. It exposes the session and executor funnels that write waits.
type heldRunFixture struct {
	client   *labelRecordingClient
	log      *spyEventLog
	session  *runSession
	executor *runExecutor
	row      RowSpec
}

func newHeldRunFixture(t *testing.T, wait map[string]any) *heldRunFixture {
	t.Helper()
	cfg := statusLabelsConfig(statusLabelsOn())
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "run", Issue: 42, Payload: map[string]any{"branch": "42-fix-bug", "batch_id": "batch"}},
	}}
	if wait != nil {
		payload := cloneLifecycleExtras(wait)
		payload["await"] = true
		log.events = append(log.events, events.Event{Type: "run.await", RunID: "run", Issue: 42, Payload: payload})
	}
	client := &labelRecordingClient{fakeGitHubClient: &fakeGitHubClient{}, log: log}
	deps := runDeps{eventLog: log, github: resolveGitHubRoles(client), errorLog: io.Discard}
	return &heldRunFixture{
		client:   client,
		log:      log,
		session:  &runSession{cfg: cfg, issueNumber: 42, deps: deps},
		executor: &runExecutor{bc: BatchConfig{Cfg: cfg}, deps: deps},
		row:      RowSpec{IssueNumber: 42, RunID: "run", BatchID: "batch", BaseBranch: "main", Branches: map[int]string{42: "42-fix-bug"}},
	}
}

// wantFlaggedAfterLastEvent asserts the hold's label calls arrived once the
// wait's own event was logged.
func wantFlaggedAfterLastEvent(t *testing.T, f *heldRunFixture) {
	t.Helper()
	logged := len(f.log.snapshot())
	for _, call := range f.client.callsFor(42) {
		if call.eventCount != logged {
			t.Errorf("%q arrived with %d events logged, want it after the wait's event (%d)", call.call, call.eventCount, logged)
		}
	}
}

func TestStatusLabels_ContinuityHoldNeedsAttention(t *testing.T) {
	idlePR := &github.PR{
		Number: 17, State: "open", HeadRefName: "42-fix-bug", HeadRefOid: "current-sha",
		StatusCheckRollup: "success", MergeStateStatus: "BLOCKED",
	}
	runOpts := gateTestRunOptions()
	runOpts.awaitResumeMax = 1
	o, client, spyLog := newLabelRunWith(t, labelRunSpec{
		statusLabels: statusLabelsOn(),
		prs:          map[string]*github.PR{"42-fix-bug": idlePR},
		opts:         []OrchestratorOpt{WithErrorLog(io.Discard), WithRunSessionOpts(runOpts)},
	})

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID, Retries: 1})
	if err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	if len(result.Runs) != 1 || result.Runs[0].Status != "await" {
		t.Fatalf("result = %+v, want the Run parked in a wait", result.Runs)
	}
	hold := lastEvent(spyLog.snapshot(), "run.await")
	if hold == nil || hold.Payload["continuity_hold"] != true {
		t.Fatalf("wait = %+v, want a continuity hold", hold)
	}
	// Admission clears a stale label, then the hold flags the work item. The
	// Run is not terminal: nothing marks it implemented.
	wantTail(t, client, removeNeedsAttention(42), ensureNeedsAttention, addNeedsAttention(42))
	wantNoCall(t, client, addImplemented(42))
}

func TestStatusLabels_ResumeStalledWaitNeedsAttention(t *testing.T) {
	f := newHeldRunFixture(t, nil)

	f.session.emitAwait(context.Background(), "run", AgentRunResult{Branch: "42-fix-bug"}, stalledHoldExtras())

	wantTail(t, f.client, ensureNeedsAttention, addNeedsAttention(42))
	wantFlaggedAfterLastEvent(t, f)
}

func TestStatusLabels_BatchObservedHoldNeedsAttention(t *testing.T) {
	f := newHeldRunFixture(t, nil)

	if err := f.executor.persistObservedAwait(context.Background(), f.row, continuityHoldExtras()); err != nil {
		t.Fatalf("persistObservedAwait: %v", err)
	}

	wantTail(t, f.client, ensureNeedsAttention, addNeedsAttention(42))
	wantFlaggedAfterLastEvent(t, f)
}

func TestStatusLabels_HoldRecoveredByResumeClearsNeedsAttention(t *testing.T) {
	f := newHeldRunFixture(t, stalledHoldExtras())

	f.session.emitResume(context.Background(), "run", "42-fix-bug", gateReadyToMerge, nil)

	wantOnlyCallAfterLastEvent(t, f, removeNeedsAttention(42))
}

// A recovered hold can pass through the capacity queue before its Run resumes.
// The log then reads capacity-queued rather than awaiting, but the hold is
// still the wait that ended, so its needs-attention label must still clear.
func TestStatusLabels_HoldRecoveredThroughTheCapacityQueueClearsNeedsAttention(t *testing.T) {
	f := newHeldRunFixture(t, continuityHoldExtras())
	if err := f.log.Log(events.Event{
		Type: "run.capacity_queued", RunID: "run", Issue: 42,
		Payload: map[string]any{"ready_continuation": true, "branch": "42-fix-bug", "batch_id": "batch"},
	}); err != nil {
		t.Fatalf("log capacity_queued: %v", err)
	}

	f.session.emitResume(context.Background(), "run", "42-fix-bug", gateReadyToMerge, nil)

	wantOnlyCallAfterLastEvent(t, f, removeNeedsAttention(42))
}

func TestStatusLabels_HoldReplacedByNonHoldWaitClearsNeedsAttention(t *testing.T) {
	t.Run("session wait", func(t *testing.T) {
		f := newHeldRunFixture(t, continuityHoldExtras())

		f.session.emitAwait(context.Background(), "run", AgentRunResult{Branch: "42-fix-bug"}, ciWaitExtras())

		wantOnlyCallAfterLastEvent(t, f, removeNeedsAttention(42))
	})
	t.Run("batch observed wait", func(t *testing.T) {
		f := newHeldRunFixture(t, stalledHoldExtras())

		if err := f.executor.persistObservedAwait(context.Background(), f.row, ciWaitExtras()); err != nil {
			t.Fatalf("persistObservedAwait: %v", err)
		}

		wantOnlyCallAfterLastEvent(t, f, removeNeedsAttention(42))
	})
}

func TestStatusLabels_HoldThenResumeThenNonHoldWaitClearsOnce(t *testing.T) {
	f := newHeldRunFixture(t, continuityHoldExtras())

	f.session.emitResume(context.Background(), "run", "42-fix-bug", gateReadyToMerge, nil)
	f.session.emitAwait(context.Background(), "run", AgentRunResult{Branch: "42-fix-bug"}, ciWaitExtras())

	if got := f.client.callNames(); !slices.Equal(got, []string{removeNeedsAttention(42)}) {
		t.Fatalf("label calls = %v, want the hold cleared exactly once", got)
	}
}

func TestStatusLabels_RepeatedHoldWritesTheLabelOnce(t *testing.T) {
	f := newHeldRunFixture(t, nil)

	f.session.emitAwait(context.Background(), "run", AgentRunResult{Branch: "42-fix-bug"}, stalledHoldExtras())
	again := stalledHoldExtras()
	again[stalledResumesKey] = []any{"sig-1", "sig-2"}
	if err := f.executor.persistObservedAwait(context.Background(), f.row, again); err != nil {
		t.Fatalf("persistObservedAwait: %v", err)
	}

	if got := f.client.callNames(); !slices.Equal(got, []string{ensureNeedsAttention, addNeedsAttention(42)}) {
		t.Fatalf("label calls = %v, want one flag for one continuous hold", got)
	}
}

func TestStatusLabels_OrdinaryWaitsMakeNoLabelCalls(t *testing.T) {
	waits := map[string]map[string]any{
		"ci":                 ciWaitExtras(),
		"review":             {"gate": "review-wait", "review_request": map[string]any{"head_sha": "abc", "deadline_unix_seconds": int64(4102444800)}},
		"quota":              {"gate": "quota-wait", "quota_wait": true},
		"github unavailable": {"gate": "github-recovery", "github_recovery": true},
		"capacity":           {"gate": "capacity", "capacity_queued": true},
	}
	for name, wait := range waits {
		t.Run(name, func(t *testing.T) {
			f := newHeldRunFixture(t, nil)

			f.session.emitAwait(context.Background(), "run", AgentRunResult{Branch: "42-fix-bug"}, wait)
			if err := f.executor.persistObservedAwait(context.Background(), f.row, wait); err != nil {
				t.Fatalf("persistObservedAwait: %v", err)
			}

			if got := f.client.callNames(); len(got) != 0 {
				t.Fatalf("an ordinary wait made label calls %v", got)
			}
		})
	}
}

func TestStatusLabels_TerminalFailureAfterHoldKeepsNeedsAttention(t *testing.T) {
	f := newHeldRunFixture(t, stalledHoldExtras())

	f.session.emitTerminal(context.Background(), "run", AgentRunResult{IssueNumber: 42, Status: "failure", Branch: "42-fix-bug"}, nil)

	wantTail(t, f.client, ensureNeedsAttention, addNeedsAttention(42))
	wantNoCall(t, f.client, removeNeedsAttention(42))
}

// lockedBuffer is an error log the orchestrator's goroutines can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// eventShape reduces the event log to what a label write must never change:
// the ordered event types and the statuses they carry.
func eventShape(logged []events.Event) []string {
	shape := make([]string, 0, len(logged))
	for _, event := range logged {
		status, _ := event.Payload["status"].(string)
		shape = append(shape, event.Type+":"+status)
	}
	return shape
}

func TestStatusLabels_FailingWritesNeverChangeTheRun(t *testing.T) {
	scenarios := map[string]labelRunSpec{
		"success": {},
		"failure": {command: "exit 1", noPR: true},
	}
	for name, spec := range scenarios {
		t.Run(name, func(t *testing.T) {
			runOnce := func(statusLabels *bool, failAll bool) (*Result, []string, *labelRecordingClient, string, error) {
				errorLog := &lockedBuffer{}
				spec := spec
				spec.statusLabels = statusLabels
				spec.opts = []OrchestratorOpt{WithErrorLog(errorLog)}
				o, client, spyLog := newLabelRunWith(t, spec)
				client.failAll = failAll
				result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Retries: 1})
				return result, eventShape(spyLog.snapshot()), client, errorLog.String(), err
			}

			baseResult, baseShape, baseClient, baseLog, baseErr := runOnce(nil, false)
			result, shape, client, errorLog, err := runOnce(statusLabelsOn(), true)

			if len(baseClient.callNames()) != 0 {
				t.Fatalf("baseline Run made label calls: %v", baseClient.callNames())
			}
			if strings.Contains(baseLog, "status label") {
				t.Fatalf("baseline error log mentions labels: %q", baseLog)
			}
			if !slices.Equal(shape, baseShape) {
				t.Fatalf("event sequence changed by failing label writes:\n got  %v\n want %v", shape, baseShape)
			}
			if (err == nil) != (baseErr == nil) {
				t.Fatalf("batch error = %v, want the labels-off outcome %v", err, baseErr)
			}
			if got, want := result.Runs[0].Status, baseResult.Runs[0].Status; got != want {
				t.Fatalf("Run status = %q, want %q", got, want)
			}
			if got, want := result.Runs[0].RetriesTotal, baseResult.Runs[0].RetriesTotal; got != want {
				t.Fatalf("Run retries = %d, want %d", got, want)
			}

			// Every ensure fails, so every add is skipped; nothing else changes
			// and nothing is attempted twice. The reference is the same Run with
			// working writes.
			_, _, healthy, _, _ := runOnce(statusLabelsOn(), false)
			var want []string
			for _, call := range healthy.callNames() {
				if !strings.HasPrefix(call, "add ") {
					want = append(want, call)
				}
			}
			if got := client.callNames(); len(got) == 0 || !slices.Equal(got, want) {
				t.Fatalf("label calls under failure = %v, want the healthy Run's calls without the skipped adds %v: a failed write is never retried", got, want)
			}
			if !strings.Contains(errorLog, "status label") {
				t.Fatalf("a failed label write left no trace in the error log: %q", errorLog)
			}
		})
	}
}

func TestStatusLabels_FailedEnsureSkipsTheAddAndNeverRetries(t *testing.T) {
	o, client, _ := newLabelRun(t, statusLabelsOn())
	client.failOn = ensureImplemented

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}

	wantNoCall(t, client, addImplemented(42))
	if got := countOf(client.callNames(), ensureImplemented); got != 1 {
		t.Fatalf("ensure attempted %d times, want once", got)
	}
}

func countOf(calls []string, call string) int {
	count := 0
	for _, c := range calls {
		if c == call {
			count++
		}
	}
	return count
}

func TestStatusLabels_PromptOnlyAndReviewRunsMakeNoLabelCalls(t *testing.T) {
	requests := map[string]Request{
		"prompt-only": {PromptConfig: prompt.RenderConfig{PromptFlag: "Do the thing."}},
		"review":      {PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."}, Review: true, PRNumber: 17, RunID: "PR17"},
		// A review row linked to an issue carries its number, yet it
		// implements nothing: only an implementation Run marks a work item.
		"review with issue": {PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."}, Review: true, PRNumber: 17, IssueNumber: 42, RunID: "PR17"},
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			dir := testenv.MkdirShort(t, "sm-orch-")
			t.Chdir(dir)
			initGitRepo(t, dir)
			spyLog := &spyEventLog{}
			client := &labelRecordingClient{fakeGitHubClient: &fakeGitHubClient{}, log: spyLog}
			sb := &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "prompt-only")}
			o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: statusLabelsConfig(statusLabelsOn())}, spyLog,
				WithErrorLog(io.Discard),
				WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
				WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(_ *github.Issue, branch string) AgentRunResult {
					return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
				}}),
			)

			if _, err := o.RunBatch(context.Background(), request); err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if len(spyLog.snapshot()) == 0 {
				t.Fatal("the Run logged nothing: the scenario did not run")
			}
			if got := client.callNames(); len(got) != 0 {
				t.Fatalf("%s Run made label calls: %v", name, got)
			}
		})
	}
}

func TestStatusLabels_ClientWithoutLabelCapabilityIsANoOp(t *testing.T) {
	cfg := statusLabelsConfig(statusLabelsOn())
	if w := newStatusLabelWriter(cfg, resolveGitHubRoles(&fakeGitHubClient{}).issueLabels, io.Discard); w != nil {
		t.Fatalf("a client that cannot write labels got a writer: %+v", w)
	}

	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	errorLog := &lockedBuffer{}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, &spyEventLog{}, WithErrorLog(errorLog))

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil || result.Runs[0].Status != "success" {
		t.Fatalf("RunBatch = %+v, %v; want an ordinary success", result, err)
	}
	if strings.Contains(errorLog.String(), "status label") {
		t.Fatalf("a client without the capability logged label errors: %q", errorLog.String())
	}
}

// Labels are a projection of Sandman's transitions and never evidence: an
// open work item that already carries sandman:implemented but has no merged
// implementation is still run and still blocks its dependents, and
// sandman:needs-attention never keeps a work item from running.
func TestStatusLabels_AreNeverReadAsEvidence(t *testing.T) {
	t.Run("implemented label without a merged implementation", func(t *testing.T) {
		o, _, spyLog := newLabelRunWith(t, labelRunSpec{
			statusLabels: statusLabelsOn(),
			noPR:         true,
			command:      "exit 1",
			issues: map[int]*github.Issue{
				42:  {Number: 42, Title: "Fix bug", Labels: []string{"sandman:implemented"}},
				100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
			},
		})

		_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42, 100}, Dependencies: map[int][]int{100: {42}}, Parallel: 1})

		logged := spyLog.snapshot()
		if findEventForIssue(logged, "run.started", 42) == nil {
			t.Fatal("the labelled work item was not run: a label must not select or skip it")
		}
		if findEventForIssue(logged, "run.blocked", 100) == nil {
			t.Fatalf("the dependent was not blocked by the unfinished work item: %v", eventShape(logged))
		}
		if findEventForIssue(logged, "run.started", 100) != nil {
			t.Fatal("the dependent ran although its prerequisite has no merged implementation")
		}
	})
	t.Run("needs-attention label", func(t *testing.T) {
		o, _, spyLog := newLabelRunWith(t, labelRunSpec{
			statusLabels: statusLabelsOn(),
			issues:       map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", Labels: []string{"sandman:needs-attention"}}},
		})

		result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})

		if err != nil || result.Runs[0].Status != "success" {
			t.Fatalf("RunBatch = %+v, %v; want the labelled work item to run to success", result, err)
		}
		if findEventForIssue(spyLog.snapshot(), "run.started", 42) == nil {
			t.Fatal("the labelled work item was not run")
		}
	})
}

func findEventForIssue(logged []events.Event, eventType string, issue int) *events.Event {
	for i := range logged {
		if logged[i].Type == eventType && logged[i].Issue == issue {
			return &logged[i]
		}
	}
	return nil
}
