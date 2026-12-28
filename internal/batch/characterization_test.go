package batch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

// Characterization net for the Orchestrator's RunBatch external seam.
//
// Load-bearing regression gate for the runSession -> RunExecutor elevation
// (wayfinder map #2226). It pins RunBatch's observable behaviour
// byte-for-byte — every event (type + full payload), every AgentRunResult
// field, the ErrAborted exit semantics, and any run.log the orchestrator
// writes — so the structural refactor (#2228, #2234) is
// provably behaviour-preserving.
//
// Determinism (per the #2232 spec):
//   - RunIDs / BatchIDs are fixed via Request.RunTS / RunShortID.
//   - Timestamps are normalized to <ts> (event timestamps and run.log HH:MM:SS).
//   - The temp working dir is normalized to <tmp> wherever it appears.
//   - Events are partitioned by RunID (each run's lifecycle is pinned in
//     emission order); cross-run interleaving in the shared events.jsonl is
//     allowed to vary, so partitions are sorted by RunID for a stable golden.
//
// Regenerate goldens:
//
//	SANDMAN_CHARNET_UPDATE=1 go test ./internal/batch/ -run TestCharacterizationNet
//
// run.log note: the runnable body is written to run.log by AgentRun.Execute
// (behind the Runnable seam). Fixtures here use fake runnables, so they capture
// only the run.log lines the orchestrator itself writes (retry markers,
// heartbeat context). A fixture using the real AgentRun would deepen the pin.
var charNetTimestampRe = regexp.MustCompile(`\d{2}:\d{2}:\d{2}`)
var charNetUnixTimestampRe = regexp.MustCompile(`("(?:started_unix_seconds|deadline_unix_seconds)":)\d+`)

// charNetFixture is one scenario captured by the net. setup returns the ctx
// RunBatch runs under (so abort fixtures can pre-arm a cancellation).
type charNetFixture struct {
	name  string
	setup func(t *testing.T) (ctx context.Context, req Request, o *Orchestrator, el *events.JSONLLogger, tmpRoot string)
}

func TestCharacterizationNet(t *testing.T) {
	// Goldens anchor to the package source dir. Fixtures chdir into a temp
	// repo (t.Chdir), so capture the original CWD — Go runs package tests with
	// CWD = the package directory — before any subtest runs.
	pkgDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	fixtures := []charNetFixture{
		{name: "issue-driven-success", setup: charNetIssueSuccess},
		{name: "issue-driven-abort-ErrAborted", setup: charNetIssueAbort},
		{name: "prompt-only-success", setup: charNetPromptOnlySuccess},
		{name: "prompt-only-abort-ErrAborted", setup: charNetPromptOnlyAbort},
		{name: "issue-driven-retry-success-after-failure", setup: charNetIssueRetrySuccess},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			ctx, req, o, el, tmpRoot := f.setup(t)
			res, runErr := o.RunBatch(ctx, req)
			captured := charNetCapture(t, o, el, res, runErr, tmpRoot)
			charNetGolden(t, pkgDir, "charnet_"+f.name+".golden", captured)
		})
	}
}

// charNetBase builds the shared per-fixture scaffolding: an isolated git repo
// as CWD, a JSONL event log, an Orchestrator wired with fake sandbox/runnable
// factories, and the canonical issue-42 client/config.
func charNetBase(t *testing.T, opts ...OrchestratorOpt) (*Orchestrator, *events.JSONLLogger, string) {
	t.Helper()
	dir := testenv.MkdirShort(t, "charnet-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &events.JSONLLogger{Path: filepath.Join(dir, "events.jsonl")}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	cfg := &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, el,
		append([]OrchestratorOpt{
			WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(dir, "wt", "42")}}),
			WithRunSessionOpts(runSessionOptions{foregroundLifecycle: true}),
		}, opts...)...,
	)
	return o, el, dir
}

func charNetIssueSuccess(t *testing.T) (context.Context, Request, *Orchestrator, *events.JSONLLogger, string) {
	o, el, dir := charNetBase(t, WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: "42-fix-bug"},
	}}))
	req := Request{Issues: []int{42}, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID}
	return context.Background(), req, o, el, dir
}

func charNetIssueAbort(t *testing.T) (context.Context, Request, *Orchestrator, *events.JSONLLogger, string) {
	// charNetIssueAbort constructs its own NewOrchestrator (rather than
	// reusing charNetBase) because its sandboxFactory override depends on
	// the dir that charNetBase returns — and options are applied at
	// construction, before dir is known. Building the orchestrator here
	// keeps the override on the seam (no private-field poke) at the cost
	// of duplicating charNetBase's small setup.
	t.Helper()
	dir := testenv.MkdirShort(t, "charnet-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &events.JSONLLogger{Path: filepath.Join(dir, "events.jsonl")}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	runnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: make(chan struct{})}
	cfg := &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, el,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{process: makeFakeProcess(), workDir: filepath.Join(dir, "wt", "42")}}),
		WithRunnableFactory(&blockingRunnableFactory{runnable: runnable}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-runnable.running
		cancel()
	}()
	req := Request{Issues: []int{42}, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID}
	return ctx, req, o, el, dir
}

// charNetPromptOnlyBase builds the prompt-only half of the net: an isolated
// git repo, a JSONL event log, an Orchestrator with a prompt-only fake
// sandbox/runnable. Prompt-only fixtures reuse the prompt-only RunID minting
// surface (BatchTS + BatchShortID) and force a fixed PromptConfig.Branch so
// `promptOnlyBranch` does not fall through to `time.Now().UnixNano()`.
func charNetPromptOnlyBase(t *testing.T, opts ...OrchestratorOpt) (*Orchestrator, *events.JSONLLogger, string) {
	t.Helper()
	dir := testenv.MkdirShort(t, "charnet-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &events.JSONLLogger{Path: filepath.Join(dir, "events.jsonl")}
	client := &fakeGitHubClient{}
	cfg := &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, el,
		append([]OrchestratorOpt{
			WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(dir, "wt", "prompt-only")}}),
		}, opts...)...,
	)
	return o, el, dir
}

func charNetPromptOnlySuccess(t *testing.T) (context.Context, Request, *Orchestrator, *events.JSONLLogger, string) {
	o, el, dir := charNetPromptOnlyBase(t, WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
		{Status: "success"},
	}}))
	req := Request{
		Issues:       nil,
		BatchTS:      orchTestRunTS,
		BatchShortID: orchTestRunShortID,
		PromptConfig: prompt.RenderConfig{
			Branch:     "test-prompt-only",
			TaskPrompt: "charnet prompt-only success",
		},
	}
	return context.Background(), req, o, el, dir
}

func charNetPromptOnlyAbort(t *testing.T) (context.Context, Request, *Orchestrator, *events.JSONLLogger, string) {
	t.Helper()
	dir := testenv.MkdirShort(t, "charnet-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &events.JSONLLogger{Path: filepath.Join(dir, "events.jsonl")}
	client := &fakeGitHubClient{}
	runnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: make(chan struct{})}
	cfg := &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, el,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{process: makeFakeProcess(), workDir: filepath.Join(dir, "wt", "prompt-only")}}),
		WithRunnableFactory(&blockingRunnableFactory{runnable: runnable}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-runnable.running
		cancel()
	}()
	req := Request{
		Issues:       nil,
		BatchTS:      orchTestRunTS,
		BatchShortID: orchTestRunShortID,
		PromptConfig: prompt.RenderConfig{
			Branch:     "test-prompt-only",
			TaskPrompt: "charnet prompt-only abort",
		},
	}
	return ctx, req, o, el, dir
}

// charNetIssueRetrySuccess pins the post-elevation retry semantics on the
// issue-driven path: fake runnable returns failure twice then success on
// the third attempt (Request.Retries=2). retryReset is overridden so
// resetRetryBranch does not try to `git reset --hard` on the fake sandbox
// (whose Exec would error and short-circuit the loop with a failure
// errResult). The PR is left unmerged so the post-attempt check after
// each attempt does not flip a failure into a terminal success and
// short-circuit the loop — the retry path is what we're pinning here.
// Result.RetriesTotal reaches 3 (one initial attempt + two retries), the
// event stream shows two run.retry events (attempt 1→2 and 2→3
// transitions), and run.finished emits retries_total=2 (the configured
// ceiling), retries_done=2 (the actual count, = RetriesTotal - 1), and
// a legacy gate blocker because the agent's third-attempt success is
// awaiting the open PR's CI/review gate.
func charNetIssueRetrySuccess(t *testing.T) (context.Context, Request, *Orchestrator, *events.JSONLLogger, string) {
	t.Helper()
	dir := testenv.MkdirShort(t, "charnet-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &events.JSONLLogger{Path: filepath.Join(dir, "events.jsonl")}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": {Number: 1, State: "open", Merged: false, HeadRefName: "42-fix-bug", HeadRefOid: "current-sha", StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}},
	}
	cfg := &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, el,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(dir, "wt", "42")}}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{
			{IssueNumber: 42, Status: "failure", Branch: "42-fix-bug"},
			{IssueNumber: 42, Status: "failure", Branch: "42-fix-bug"},
			{IssueNumber: 42, Status: "success", Branch: "42-fix-bug"},
		}}),
		WithRunSessionOpts(runSessionOptions{currentHead: func(string) (string, error) { return "current-sha", nil }, retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}, lifecyclePollPlan: []time.Duration{0}, lifecycleWait: func(context.Context, time.Duration) error {
			return errLifecycleObservationTestStop
		}}),
	)
	req := Request{Issues: []int{42}, Retries: 2, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID}
	return context.Background(), req, o, el, dir
}

// --- capture + serialize ---

type charNetCaptured struct {
	Error   string
	Results []AgentRunResult
	Events  []events.Event
	RunLogs map[string]string // runID -> normalized run.log content
}

func charNetCapture(t *testing.T, o *Orchestrator, el *events.JSONLLogger, res *Result, err error, tmpRoot string) string {
	t.Helper()
	evs, readErr := el.Read()
	if readErr != nil {
		t.Fatalf("read events: %v", readErr)
	}
	var c charNetCaptured
	if err != nil {
		c.Error = err.Error()
	} else {
		c.Error = "<nil>"
	}
	if res != nil {
		c.Results = res.Runs
	}
	c.Events = evs
	c.RunLogs = charNetReadRunLogs(o)
	return charNetNormalize(charNetSerialize(c), tmpRoot)
}

// charNetReadRunLogs walks the batch dir for any run.log files the orchestrator
// wrote (retry markers / heartbeat context). Fake runnables don't write the
// body, so this is often empty — captured as "<none>".
func charNetReadRunLogs(o *Orchestrator) map[string]string {
	out := map[string]string{}
	_ = filepath.WalkDir(o.layout.BatchesDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || filepath.Base(path) != "run.log" {
			return nil
		}
		runID := filepath.Base(filepath.Dir(path))
		data, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		out[runID] = charNetTimestampRe.ReplaceAllString(string(data), "<ts>")
		return nil
	})
	return out
}

func charNetSerialize(c charNetCaptured) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== error ===\n%s\n", c.Error)

	fmt.Fprintf(&b, "\n=== results (%d) ===\n", len(c.Results))
	for i, r := range c.Results {
		fmt.Fprintf(&b, "--- result[%d] ---\n", i)
		fmt.Fprintf(&b, "IssueNumber: %d\n", r.IssueNumber)
		if r.Issue != nil {
			fmt.Fprintf(&b, "Issue: %d\n", *r.Issue)
		} else {
			fmt.Fprintf(&b, "Issue: <nil>\n")
		}
		fmt.Fprintf(&b, "Status: %s\n", r.Status)
		fmt.Fprintf(&b, "RetriesTotal: %d\n", r.RetriesTotal)
		fmt.Fprintf(&b, "Branch: %s\n", r.Branch)
		fmt.Fprintf(&b, "WorktreePath: %s\n", r.WorktreePath)
		fmt.Fprintf(&b, "Review: %v\n", r.Review)
		fmt.Fprintf(&b, "RunID: %s\n", r.RunID)
	}

	// Partition events by RunID; sort RunIDs for a stable golden; preserve
	// emission order within each RunID.
	byRun := map[string][]events.Event{}
	var runIDs []string
	for _, e := range c.Events {
		k := e.RunID
		if k == "" {
			k = "<no-run-id>"
		}
		if _, ok := byRun[k]; !ok {
			runIDs = append(runIDs, k)
		}
		byRun[k] = append(byRun[k], e)
	}
	sort.Strings(runIDs)
	fmt.Fprintf(&b, "\n=== events (partitioned by RunID, emission order) ===\n")
	for _, k := range runIDs {
		fmt.Fprintf(&b, "## RunID: %s\n", k)
		for _, e := range byRun[k] {
			payload := "<nil>"
			if e.Payload != nil {
				if js, jerr := json.Marshal(e.Payload); jerr == nil {
					payload = charNetUnixTimestampRe.ReplaceAllString(string(js), `${1}"<unix>"`)
				} else {
					payload = fmt.Sprintf("<marshal-error: %v>", jerr)
				}
			}
			fmt.Fprintf(&b, "<ts>\t%s\t%s\n", e.Type, payload)
		}
	}

	if len(c.RunLogs) > 0 {
		var logIDs []string
		for id := range c.RunLogs {
			logIDs = append(logIDs, id)
		}
		sort.Strings(logIDs)
		fmt.Fprintf(&b, "\n=== run.log ===\n")
		for _, id := range logIDs {
			fmt.Fprintf(&b, "## RunID: %s\n%s\n", id, c.RunLogs[id])
		}
	} else {
		fmt.Fprintf(&b, "\n=== run.log ===\n<none>\n")
	}

	return b.String()
}

// charNetNormalize replaces the temp working dir with <tmp> wherever it appears
// (event payload paths, result paths, logs).
func charNetNormalize(s, tmpRoot string) string {
	if tmpRoot == "" {
		return s
	}
	return strings.ReplaceAll(s, tmpRoot, "<tmp>")
}

// --- golden compare / update ---

func charNetGolden(t *testing.T, pkgDir, name, captured string) {
	t.Helper()
	// Goldens live in a committed `characterization_test/` dir (NOT testdata/,
	// which this repo gitignores — baselines there are run-generated, not
	// committed). The `_test` suffix is the Go-idiomatic signal for test-only
	// data; it also future-proofs against someone adding a .go file to the
	// directory (which would silently turn it into a separate package).
	goldenPath := filepath.Join(pkgDir, "characterization_test", name)
	if os.Getenv("SANDMAN_CHARNET_UPDATE") == "1" {
		if mErr := os.MkdirAll(filepath.Dir(goldenPath), 0o755); mErr != nil {
			t.Fatalf("mkdir golden dir: %v", mErr)
		}
		if wErr := os.WriteFile(goldenPath, []byte(captured), 0o644); wErr != nil {
			t.Fatalf("write golden: %v", wErr)
		}
		t.Logf("updated golden %s", goldenPath)
		return
	}
	want, rErr := os.ReadFile(goldenPath)
	if rErr != nil {
		t.Fatalf("missing golden %s (run with SANDMAN_CHARNET_UPDATE=1 to create): %v", goldenPath, rErr)
	}
	if string(want) != captured {
		t.Fatalf("characterization drift for %s:\n--- want ---\n%s\n--- got ---\n%s", name, want, captured)
	}
}
