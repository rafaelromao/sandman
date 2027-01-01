package batch

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type immutableMergedLookupClient struct {
	*fakeGitHubClient
	merged      *github.PR
	legacy      *github.PR
	legacyErr   error
	mergedCalls int
	calls       int
	legacyCalls int
}

func (c *immutableMergedLookupClient) FindPRByBranch(context.Context, string) (*github.PR, error) {
	c.calls++
	if c.calls <= c.mergedCalls {
		copy := *c.merged
		return &copy, nil
	}
	c.legacyCalls++
	if c.legacy != nil {
		copy := *c.legacy
		return &copy, nil
	}
	return nil, c.legacyErr
}

// runLifecycleCaseForIssue runs one issue-driven session through the
// production RunExecutor path with the given mode, mirroring
// runCleanGateCaseForIssue but parameterizing continuation so a fresh run and
// a --continue can be compared with the identical PR facts.
func runLifecycleCaseForIssue(t *testing.T, pr *github.PR, mode IssueMode, prevRunID string) (AgentRunResult, []events.Event, int) {
	return runLifecycleCaseForIssueWithAttemptStatus(t, pr, mode, prevRunID, "success")
}

func runLifecycleCaseForIssueWithAttemptStatus(t *testing.T, pr *github.PR, mode IssueMode, prevRunID, attemptStatus string) (AgentRunResult, []events.Event, int) {
	return runLifecycleCaseForIssueWithAttemptStatusAndUsage(t, pr, mode, prevRunID, attemptStatus, false)
}

func runLifecycleCaseForIssueWithAttemptStatusAndUsage(t *testing.T, pr *github.PR, mode IssueMode, prevRunID, attemptStatus string, usageLimit bool) (AgentRunResult, []events.Event, int) {
	return runLifecycleCaseWithIssueState(t, "open", pr, mode, prevRunID, attemptStatus, usageLimit)
}

func runLifecycleCaseWithIssueState(t *testing.T, issueState string, pr *github.PR, mode IssueMode, prevRunID, attemptStatus string, usageLimit bool) (AgentRunResult, []events.Event, int) {
	return runLifecycleCaseWithIssueStateWrapped(t, nil, issueState, pr, mode, prevRunID, attemptStatus, usageLimit)
}

// runLifecycleCaseWithIssueStateWrapped runs the same lifecycle case but lets
// the caller wrap the fake GitHub client, for example to add an optional
// capability interface before the orchestrator resolves its GitHub roles.
// taskContent replaces the seeded "# Task\n" when given.
func runLifecycleCaseWithIssueStateWrapped(t *testing.T, wrap func(*fakeGitHubClient) github.Client, issueState string, pr *github.PR, mode IssueMode, prevRunID, attemptStatus string, usageLimit bool, taskContent ...string) (AgentRunResult, []events.Event, int) {
	return runLifecycleCaseWithIssueStateWrappedWithVerify(t, wrap, issueState, pr, mode, prevRunID, attemptStatus, usageLimit, nil, taskContent...)
}

// runLifecycleCaseWithIssueStateWrappedWithVerify runs the same lifecycle case
// with an injected verification path; verify nil keeps the orchestrator
// default.
func runLifecycleCaseWithIssueStateWrappedWithVerify(t *testing.T, wrap func(*fakeGitHubClient) github.Client, issueState string, pr *github.PR, mode IssueMode, prevRunID, attemptStatus string, usageLimit bool, verify VerifyPathFunc, taskContent ...string) (AgentRunResult, []events.Event, int) {
	t.Helper()
	if pr != nil && pr.HeadRefOid == "" {
		pr.HeadRefOid = "current-sha"
	}
	if pr != nil && (pr.Merged || strings.EqualFold(pr.State, "merged")) && pr.BaseRefName == "" {
		pr.BaseRefName = "main"
	}
	workDir := testenv.MkdirShort(t, "sm-orch-")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("change working directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	sb := &retrySandbox{workDir: filepath.Join(workDir, "worktree")}
	worktreePath := sb.WorkDir()
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0o755); err != nil {
		t.Fatalf("create worktree task directory: %v", err)
	}
	seed := "# Task\n"
	if len(taskContent) > 0 {
		seed = taskContent[0]
	}
	if err := os.WriteFile(filepath.Join(worktreePath, ".sandman", "task.md"), []byte(seed), 0o644); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	factory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: attemptStatus, UsageLimitReached: usageLimit, Branch: gateTestBranch},
		{IssueNumber: 42, Status: attemptStatus, UsageLimitReached: usageLimit, Branch: gateTestBranch},
		{IssueNumber: 42, Status: attemptStatus, UsageLimitReached: usageLimit, Branch: gateTestBranch},
		{IssueNumber: 42, Status: attemptStatus, UsageLimitReached: usageLimit, Branch: gateTestBranch},
	}}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, State: issueState, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{gateTestBranch: pr},
	}
	runOpts := gateTestRunOptions()
	if mode == ModeContinue {
		runOpts.awaitResumeMax = 1
	}
	ghClient := github.Client(client)
	if wrap != nil {
		ghClient = wrap(client)
	}
	opts := []OrchestratorOpt{
		WithErrorLog(io.Discard),
		WithSandboxFactory(&retrySandboxFactory{sandbox: sb}),
		WithRunnableFactory(factory),
		WithRunSessionOpts(runOpts),
	}
	if verify != nil {
		opts = append(opts, WithVerifyPath(verify))
	}
	o := newTestOrchestrator(ghClient, &retryRenderer{result: "rendered prompt"}, nil, eventLog, opts...)

	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          3,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: gateTestBranch},
		BaseBranch:  "main",
	}
	if mode == ModeContinue {
		row.Mode = ModeContinue
		row.PreviousRunIDs = map[int]string{42: prevRunID}
	}
	sbFactory := &retrySandboxFactory{sandbox: sb}
	result, started := o.newRunExecutor(context.Background(), bc, sbFactory, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("expected run to start, status=%q", result.Status)
	}
	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	return result, logs, len(factory.created)
}

func TestLifecycle_VerifiedMergeWinsOverFailedAgentAttempt(t *testing.T) {
	pr := &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		BaseRefName: "main",
		Body:        "Closes #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
	}
	result, logs, launches := runLifecycleCaseForIssueWithAttemptStatus(t, pr, ModeFresh, "", "failure")
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if launches != 1 {
		t.Fatalf("agent launches = %d, want one completed attempt", launches)
	}
	if got := countEventsByType(logs, "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	if got := finishedStatus(t, logs); got != "success" {
		t.Fatalf("finished status = %q, want success", got)
	}
}

func TestLifecycle_MergedWithoutClosingIntentFailsAfterFailedAgentAttempt(t *testing.T) {
	pr := &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		BaseRefName: "main",
		Body:        "Refs #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
	}
	result, logs, launches := runLifecycleCaseForIssueWithAttemptStatus(t, pr, ModeFresh, "", "failure")
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if launches != 1 {
		t.Fatalf("agent launches = %d, want one completed attempt", launches)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatal("run.finished event not found")
	}
	completion, ok := finished.Payload["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-missing-closing-reference" {
		t.Fatalf("completion diagnostic = %#v, want missing-closing-reference", finished.Payload["completion"])
	}
}

func TestLifecycle_MergedWrongBaseFailsAcrossFreshAndContinue(t *testing.T) {
	pr := &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		Body:        "Closes #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
		BaseRefName: "release",
	}
	for _, tc := range []struct {
		name    string
		mode    IssueMode
		priorID string
		launch  int
	}{
		{name: "fresh", mode: ModeFresh, launch: 1},
		{name: "continue", mode: ModeContinue, priorID: "prior-run", launch: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, logs, launches := runLifecycleCaseForIssue(t, pr, tc.mode, tc.priorID)
			if result.Status != "failure" || finishedStatus(t, logs) != "failure" {
				t.Fatalf("run status = %q, finished = %q, want failure", result.Status, finishedStatus(t, logs))
			}
			if launches != tc.launch {
				t.Fatalf("agent launches = %d, want %d (no relaunch)", launches, tc.launch)
			}
			if got := countEventsByType(logs, "run.retry"); got != 0 {
				t.Fatalf("run.retry events = %d, want 0", got)
			}
			finished := findEvent(logs, "run.finished")
			completion, ok := finished.Payload["completion"].(map[string]any)
			if !ok || completion["reason"] != "merged-pr-base-mismatch" ||
				completion["pull_request"] != float64(42) || completion["actual_base"] != "release" || completion["expected_base"] != "main" {
				t.Fatalf("completion diagnostic = %#v, want PR 42 targeting release instead of main", finished.Payload["completion"])
			}
		})
	}
}

// A whitespace-only base models a merged pull request whose base could not be
// read: the lifecycle helpers only fill a literally empty base with main.
func TestLifecycle_MergedUnreadableBaseFailsAcrossFreshAndContinue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    IssueMode
		priorID string
		launch  int
	}{
		{name: "fresh", mode: ModeFresh, launch: 1},
		{name: "continue", mode: ModeContinue, priorID: "prior-run", launch: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := &github.PR{
				Number: 42, State: "merged", Merged: true, Body: "Closes #42",
				HeadRefOid: "current-sha", HeadRefName: gateTestBranch, BaseRefName: "  ",
			}
			result, logs, launches := runLifecycleCaseForIssue(t, pr, tc.mode, tc.priorID)
			if result.Status != "failure" || finishedStatus(t, logs) != "failure" {
				t.Fatalf("run status = %q, finished = %q, want failure", result.Status, finishedStatus(t, logs))
			}
			if launches != tc.launch {
				t.Fatalf("agent launches = %d, want %d (no relaunch)", launches, tc.launch)
			}
			completion, ok := findEvent(logs, "run.finished").Payload["completion"].(map[string]any)
			if !ok || completion["reason"] != "merged-pr-base-mismatch" || completion["actual_base"] != "" || completion["expected_base"] != "main" {
				t.Fatalf("completion diagnostic = %#v, want an unreadable base against main", completion)
			}
		})
	}
}

// GitHub closes an issue when its pull request merges, so a continued Run sees
// the same merged pull request whatever the issue state.
func TestLifecycle_ContinueDecidesAMergedPullRequestWhateverTheIssueState(t *testing.T) {
	for _, issueState := range []string{"open", "closed"} {
		for _, tc := range []struct {
			name       string
			base       string
			wantStatus string
			wantReason string
		}{
			{name: "matching base", base: "main", wantStatus: "success"},
			{name: "other base", base: "release", wantStatus: "failure", wantReason: "merged-pr-base-mismatch"},
			{name: "unreadable base", base: "  ", wantStatus: "failure", wantReason: "merged-pr-base-mismatch"},
		} {
			t.Run(issueState+"/"+tc.name, func(t *testing.T) {
				pr := &github.PR{
					Number: 42, State: "merged", Merged: true, Body: "Closes #42",
					HeadRefOid: "current-sha", HeadRefName: gateTestBranch, BaseRefName: tc.base,
				}
				result, logs, launches := runLifecycleCaseWithIssueState(t, issueState, pr, ModeContinue, "prior-run", "success", false)
				if result.Status != tc.wantStatus || finishedStatus(t, logs) != tc.wantStatus {
					t.Fatalf("run status = %q, finished = %q, want %s", result.Status, finishedStatus(t, logs), tc.wantStatus)
				}
				if launches != 0 {
					t.Fatalf("agent launches = %d, want 0", launches)
				}
				completion, _ := findEvent(logs, "run.finished").Payload["completion"].(map[string]any)
				if got, _ := completion["reason"].(string); got != tc.wantReason {
					t.Fatalf("completion reason = %q, want %q", got, tc.wantReason)
				}
			})
		}
	}
}

func TestLifecycle_MergedWithoutClosingIntentUsageLimitRemainsTerminalFailure(t *testing.T) {
	result, logs, launches := runLifecycleCaseForIssueWithAttemptStatusAndUsage(t, &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		BaseRefName: "main",
		Body:        "Refs #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
	}, ModeFresh, "", "failure", true)
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if !result.UsageLimitReached {
		t.Fatal("usage-limit result flag was lost")
	}
	if launches != 1 {
		t.Fatalf("agent launches = %d, want one completed attempt", launches)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatal("run.finished event not found")
	}
	completion, ok := finished.Payload["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-missing-closing-reference" {
		t.Fatalf("completion diagnostic = %#v, want missing-closing-reference", finished.Payload["completion"])
	}
}

func TestLifecycle_FailedAttemptDecidesPendingCIBeforeRetry(t *testing.T) {
	for _, status := range []string{"failure", "aborted"} {
		t.Run(status, func(t *testing.T) {
			result, logs, launches := runLifecycleCaseForIssueWithAttemptStatus(t, &github.PR{
				Number:            42,
				State:             "open",
				HeadRefOid:        "current-sha",
				HeadRefName:       gateTestBranch,
				StatusCheckRollup: "pending",
				MergeStateStatus:  "BLOCKED",
			}, ModeFresh, "", status)
			if result.Status != "await" {
				t.Fatalf("status = %q, want await", result.Status)
			}
			if launches != 1 {
				t.Fatalf("agent launches = %d, want one completed attempt", launches)
			}
			if got := countEventsByType(logs, "run.retry"); got != 0 {
				t.Fatalf("run.retry events = %d, want 0", got)
			}
			assertExternalGateTerminal(t, logs, "await", string(lifecycleGatePending))
		})
	}
}

func TestLifecycle_FailedAttemptsLoadRetainedReviewEvidenceBeforeRetry(t *testing.T) {
	cases := []struct {
		name           string
		writeState     func(*testing.T, string)
		reviewDecision string
		wantGate       gate
	}{
		{name: "actionable feedback", writeState: func(t *testing.T, workDir string) {
			writeInformalRespondedClassification(t, workDir, "Please fix the race in internal/socketpath/socketpath.go.")
		}, reviewDecision: "REVIEW_REQUIRED", wantGate: gateActionableFeedback},
		{name: "approval", writeState: writeCurrentHeadApprovalClassification, reviewDecision: "APPROVED", wantGate: gateReadyToMerge},
	}
	for _, tc := range cases {
		for _, attemptStatus := range []string{"failure", "aborted"} {
			t.Run(tc.name+"/"+attemptStatus, func(t *testing.T) {
				workDir := testenv.MkdirShort(t, "sm-orch-")
				tc.writeState(t, workDir)
				session := &runSession{
					issueNumber: 42,
					deps: runDeps{
						github: resolveGitHubRoles(&fakeGitHubClient{PRs: map[string]*github.PR{gateTestBranch: {
							Number:            17,
							State:             "open",
							HeadRefName:       gateTestBranch,
							HeadRefOid:        "current-sha",
							StatusCheckRollup: "success",
							ReviewDecision:    tc.reviewDecision,
							MergeStateStatus:  "CLEAN",
						}}}),
						errorLog: io.Discard,
					},
					opts: runSessionOptions{
						currentHead: func(string) (string, error) { return "current-sha", nil },
					},
					renderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
				}
				observedLifecycle272 := session.observeLifecycleAttemptForTest(context.Background(), workDir, gateTestBranch, "", "run-test", true, attemptStatus)
				status, extras, handled := observedLifecycle272.status(), observedLifecycle272.Evidence, observedLifecycle272.handled()
				if !handled || status != "resume" {
					t.Fatalf("lifecycle result = (%q, %#v, %t), want handled resume", status, extras, handled)
				}
				if got, _ := extras["gate"].(string); got != string(tc.wantGate) {
					t.Fatalf("resume gate = %q, want %q", got, tc.wantGate)
				}
			})
		}
	}
}

// finishedStatus is the terminal-status extraction helper: it looks up the last
// run.finished event and asserts it exists before returning its status.
func finishedStatus(t *testing.T, logs []events.Event) string {
	t.Helper()
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatalf("run.finished event not found: %v", logs)
	}
	status, _ := finished.Payload["status"].(string)
	return status
}

// Slice 1 of the implementation-PR lifecycle consolidation (issue #2596):
// every merged-PR outcome funnels through decideImplementationPRLifecycle so
// the run session has one decision point to fold the remaining gates into in
// later slices.

func TestDecideImplementationPRLifecycle_MergedWithClosingIntent(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Closes #42", BaseRefName: "main"},
		headSHA:    "current-sha",
		baseBranch: "main",
		mergeFacts: &mergedMergeFacts{
			mergedWithClosingIntent: true,
		},
	})
	if d.action != lifecycleSuccess || !d.handled {
		t.Fatalf("decision = %+v, want handled lifecycleSuccess", d)
	}
	if d.completionFailure || d.needMergeFacts {
		t.Fatalf("decision carries unexpected flags: %+v", d)
	}
	if extras := lifecycleFailureExtras(d, 42); extras != nil {
		t.Fatalf("success extras = %#v, want nil", extras)
	}
}

func TestDecideImplementationPRLifecycle_MergedWrongBaseFailsBeforeClosingIntent(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Closes #42", BaseRefName: "release"},
		headSHA:    "current-sha",
		baseBranch: "main",
	})
	if d.action != lifecycleFailure || !d.handled || !d.completionFailure || d.needMergeFacts {
		t.Fatalf("decision = %+v, want terminal base-mismatch failure without fetching closing facts", d)
	}
	extras := lifecycleFailureExtras(d, 42)
	completion, ok := extras["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-base-mismatch" ||
		completion["pull_request"] != 42 || completion["actual_base"] != "release" || completion["expected_base"] != "main" {
		t.Fatalf("completion diagnostic = %#v, want PR 42 base release and expected base main", extras["completion"])
	}
}

func TestDecideImplementationPRLifecycle_MergedUnreadableBaseFailsClosed(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Closes #42"},
		headSHA:    "current-sha",
		baseBranch: "main",
		mergeFacts: &mergedMergeFacts{mergedWithClosingIntent: true},
	})
	if d.action != lifecycleFailure || !d.handled || !d.completionFailure {
		t.Fatalf("decision = %+v, want terminal failure for unreadable PR base", d)
	}
	extras := lifecycleFailureExtras(d, 42)
	completion, ok := extras["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-base-mismatch" || completion["actual_base"] != "" || completion["expected_base"] != "main" {
		t.Fatalf("completion diagnostic = %#v, want unreadable actual base and expected main", extras["completion"])
	}
}

func TestDecideImplementationPRLifecycle_MergedStateWithoutMergedFlag(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: false, Body: "Closes #42", BaseRefName: "main"},
		headSHA:    "current-sha",
		baseBranch: "main",
		mergeFacts: &mergedMergeFacts{
			mergedWithClosingIntent: true,
		},
	})
	if d.action != lifecycleSuccess || !d.handled {
		t.Fatalf("decision = %+v, want handled lifecycleSuccess (State=merged gate resolves)", d)
	}
}

func TestDecideImplementationPRLifecycle_MergedMissingClosingRefRequestsFacts(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Refs #42", BaseRefName: "main"},
		headSHA:    "current-sha",
		baseBranch: "main",
	})
	if !d.needMergeFacts || d.handled {
		t.Fatalf("decision = %+v, want needMergeFacts without a terminal action", d)
	}

	withRef := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Refs #42", BaseRefName: "main"},
		headSHA:    "current-sha",
		baseBranch: "main",
		mergeFacts: &mergedMergeFacts{
			mergedWithoutClosingRef: true,
		},
	})
	if withRef.action != lifecycleFailure || !withRef.handled || !withRef.completionFailure {
		t.Fatalf("decision = %+v, want handled lifecycleFailure with completionFailure", withRef)
	}
	extras := lifecycleFailureExtras(withRef, 42)
	completion, ok := extras["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-missing-closing-reference" {
		t.Fatalf("failure extras = %#v, want completion missing-closing-reference", extras)
	}
}

func TestDecideImplementationPRLifecycle_UnverifiableMergedFails(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:         &github.PR{Number: 42, State: "merged", Merged: true, Body: "Refs #42", BaseRefName: "main"},
		headSHA:    "current-sha",
		baseBranch: "main",
		mergeFacts: &mergedMergeFacts{
			mergedWithClosingIntent: false,
			mergedWithoutClosingRef: false,
		},
	})
	if !d.handled || d.needMergeFacts || d.action != lifecycleFailure || !d.completionFailure {
		t.Fatalf("decision = %+v, want handled completion failure for unverifiable merge", d)
	}
	if d.gate != lifecycleGateResolved {
		t.Fatalf("gate = %q, want resolved failure", d.gate)
	}
}

func TestDecideImplementationPRLifecycle_NonResolvedGates(t *testing.T) {
	cases := []struct {
		name       string
		pr         *github.PR
		wantGate   gate
		wantAction lifecycleAction
	}{
		{
			name: "pending ci",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "pending",
				ReviewDecision: "APPROVED", MergeStateStatus: "BLOCKED", HeadRefOid: "current-sha"},
			wantGate: lifecycleGatePending, wantAction: lifecycleAwait,
		},
		{
			name: "ci failure",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "failure",
				ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
			wantGate: gate("ci-failure"), wantAction: lifecycleResume,
		},
		{
			name: "merge conflict",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
				ReviewDecision: "APPROVED", MergeStateStatus: "CONFLICTING", HeadRefOid: "current-sha"},
			wantGate: gate("merge-conflict"), wantAction: lifecycleResume,
		},
		{
			name: "dirty merge takes priority over failed CI",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "failure",
				ReviewDecision: "APPROVED", MergeStateStatus: "DIRTY", HeadRefOid: "current-sha"},
			wantGate: gate("merge-conflict"), wantAction: lifecycleResume,
		},
		{
			name: "conflicting merge takes priority over failed CI",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "failure",
				ReviewDecision: "APPROVED", MergeStateStatus: "CONFLICTING", HeadRefOid: "current-sha"},
			wantGate: gate("merge-conflict"), wantAction: lifecycleResume,
		},
		{
			// A stale changes-requested decision with no actionable
			// evidence and no confirmed request has no active resolver:
			// fail instead of waiting (issue #2743).
			name: "changes requested",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
				ReviewDecision: "CHANGES_REQUESTED", MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
			wantGate: lifecycleGateFailed, wantAction: lifecycleFailure,
		},
		{
			name: "required review blocked with empty checks",
			pr: &github.PR{Number: 42, State: "open", ReviewDecision: "REVIEW_REQUIRED",
				MergeStateStatus: "BLOCKED", HeadRefOid: "current-sha"},
			wantGate: lifecycleGatePending, wantAction: lifecycleFailure,
		},
		{
			// A ready gate is no longer externally resolving; merge work
			// resumes under the implementor rather than waiting.
			name: "ready to merge",
			pr: &github.PR{Number: 42, State: "open", MergeStateStatus: "CLEAN",
				HeadRefOid: "current-sha"},
			wantGate: gateReadyToMerge, wantAction: lifecycleResume,
		},
		{
			// A drifted head with no running CI and no confirmed request
			// has no active resolver: fail instead of waiting (issue
			// #2743).
			name: "head drifted",
			pr: &github.PR{Number: 42, State: "open", MergeStateStatus: "CLEAN",
				HeadRefOid: "other-sha"},
			wantGate: lifecycleGatePending, wantAction: lifecycleFailure,
		},
		{
			name: "pending checks on stale head",
			pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "pending",
				MergeStateStatus: "BLOCKED", HeadRefOid: "other-sha"},
			wantGate: lifecycleGatePending, wantAction: lifecycleFailure,
		},
		{
			name:     "unavailable state",
			pr:       &github.PR{Number: 42, State: "closed", Merged: false},
			wantGate: lifecycleGateUnavailable, wantAction: lifecycleFailure,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr:      tc.pr,
				headSHA: "current-sha",
			})
			if !d.handled || d.needMergeFacts || d.action != tc.wantAction {
				t.Fatalf("decision = %+v, want handled %v", d, tc.wantAction)
			}
			if d.gate != tc.wantGate {
				t.Fatalf("gate = %q, want %q", d.gate, tc.wantGate)
			}
		})
	}
}

func TestDecideImplementationPRLifecycle_FailedAttemptsKeepExternalGates(t *testing.T) {
	for _, status := range []string{"failure", "aborted"} {
		t.Run(status+" CI failure", func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "failure",
					MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
				headSHA:       "current-sha",
				attemptStatus: status,
			})
			if !d.handled || d.action != lifecycleResume || d.gate != gate("ci-failure") {
				t.Fatalf("decision = %+v, want handled CI remediation resume", d)
			}
		})

		t.Run(status+" merge conflict", func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
					MergeStateStatus: "CONFLICTING", HeadRefOid: "current-sha"},
				headSHA:       "current-sha",
				attemptStatus: status,
			})
			if !d.handled || d.action != lifecycleResume || d.gate != gate("merge-conflict") {
				t.Fatalf("decision = %+v, want handled conflict remediation resume", d)
			}
		})

		t.Run(status+" pending CI", func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "pending",
					MergeStateStatus: "BLOCKED", HeadRefOid: "current-sha"},
				headSHA:       "current-sha",
				attemptStatus: status,
			})
			if !d.handled || d.action != lifecycleAwait || d.gate != lifecycleGatePending {
				t.Fatalf("decision = %+v, want handled pending await", d)
			}
		})

		t.Run(status+" request-scoped feedback", func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
					ReviewDecision: "CHANGES_REQUESTED", MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
				headSHA:       "current-sha",
				attemptStatus: status,
				retainedEvidence: retainedReviewEvidence{
					actionable: true,
				},
			})
			if !d.handled || d.action != lifecycleResume || d.gate != gate("actionable-feedback") {
				t.Fatalf("decision = %+v, want handled feedback resume", d)
			}
		})

		t.Run(status+" request-scoped approval", func(t *testing.T) {
			d := decideImplementationPRLifecycle(implementationPRFacts{
				pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
					ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
				headSHA:       "current-sha",
				attemptStatus: status,
				retainedEvidence: retainedReviewEvidence{
					outcome: retainedReviewApproval,
				},
			})
			if !d.handled || d.action != lifecycleResume || d.gate != gateReadyToMerge {
				t.Fatalf("decision = %+v, want handled approval resume", d)
			}
		})
	}
}

func TestDecideImplementationPRLifecycle_ClosedPRFailsAfterFailedAttempt(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:            &github.PR{Number: 42, State: "closed", Merged: false},
		headSHA:       "current-sha",
		attemptStatus: "failure",
	})
	if !d.handled || d.action != lifecycleFailure || d.gate != lifecycleGateUnavailable {
		t.Fatalf("decision = %+v, want handled closed failure", d)
	}
	if d.failureExtras["reason"] != "PULL_REQUEST_CLOSED" {
		t.Fatalf("failure extras = %#v, want PULL_REQUEST_CLOSED", d.failureExtras)
	}
}

func TestDecideImplementationPRLifecycle_EmptyPRHeadFailsIdle(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr:      &github.PR{Number: 42, State: "open", MergeStateStatus: "CLEAN"},
		headSHA: "",
	})
	if !d.handled || d.action != lifecycleFailure || d.gate != lifecycleGatePending {
		t.Fatalf("empty head decision = %+v, want handled pending idle failure", d)
	}
	if d.failureExtras["reason"] != string(idleGateReason) {
		t.Fatalf("failure reason = %v, want %q", d.failureExtras["reason"], idleGateReason)
	}
}

// Issue #2743: only actively resolving external work authorizes waiting.
// A confirmed in-deadline review request admits waiting even before the
// review run starts; corrupt retained state and expired requests fail.
func TestDecideImplementationPRLifecycle_ActiveResolutionGatesWaiting(t *testing.T) {
	pendingPR := func() *github.PR {
		return &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
			ReviewDecision: "REVIEW_REQUIRED", MergeStateStatus: "BLOCKED", HeadRefOid: "current-sha"}
	}
	idle := decideImplementationPRLifecycle(implementationPRFacts{pr: pendingPR(), headSHA: "current-sha"})
	if !idle.handled || idle.action != lifecycleFailure || idle.failureExtras["reason"] != string(idleGateReason) {
		t.Fatalf("idle decision = %+v, want handled idle failure", idle)
	}
	requested := decideImplementationPRLifecycle(implementationPRFacts{pr: pendingPR(), headSHA: "current-sha", reviewRequested: true})
	if !requested.handled || requested.action != lifecycleAwait || requested.gate != lifecycleGatePending {
		t.Fatalf("requested decision = %+v, want handled pending await", requested)
	}
	approved := &github.PR{Number: 42, State: "open", ReviewDecision: "APPROVED",
		MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"}
	readyResume := decideImplementationPRLifecycle(implementationPRFacts{pr: approved, headSHA: "current-sha"})
	if !readyResume.handled || readyResume.action != lifecycleResume || readyResume.gate != gateReadyToMerge {
		t.Fatalf("ready gate decision = %+v, want implementor resume", readyResume)
	}
	requestScopedApproval := decideImplementationPRLifecycle(implementationPRFacts{
		pr: approved, headSHA: "current-sha",
		retainedEvidence: retainedReviewEvidence{outcome: retainedReviewApproval},
	})
	if !requestScopedApproval.handled || requestScopedApproval.action != lifecycleResume || requestScopedApproval.gate != gateReadyToMerge {
		t.Fatalf("request-scoped approval decision = %+v, want ready resume", requestScopedApproval)
	}
	stateErr := decideImplementationPRLifecycle(implementationPRFacts{
		pr: pendingPR(), headSHA: "current-sha",
		retainedEvidence: retainedReviewEvidence{present: true, stateError: true},
	})
	if !stateErr.handled || stateErr.action != lifecycleFailure || stateErr.failureExtras["reason"] != string(stateErrorReason) {
		t.Fatalf("state-error decision = %+v, want handled state-error failure", stateErr)
	}
	expired := decideImplementationPRLifecycle(implementationPRFacts{
		pr: pendingPR(), headSHA: "current-sha",
		retainedEvidence: retainedReviewEvidence{present: true, outcome: retainedReviewTimeout},
	})
	if !expired.handled || expired.action != lifecycleFailure || expired.failureExtras["reason"] != string(reviewTimeoutReason) {
		t.Fatalf("expired decision = %+v, want handled review-timeout failure", expired)
	}
}

func TestDecideImplementationPRLifecycle_PendingReviewOnReadyPRStillAwaits(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{
		pr: &github.PR{Number: 42, State: "open", StatusCheckRollup: "success",
			ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN", HeadRefOid: "current-sha"},
		headSHA:         "current-sha",
		reviewRequested: true,
	})
	if !d.handled || d.action != lifecycleAwait || d.gate != gateReadyToMerge {
		t.Fatalf("pending review on ready PR = %+v, want await on ready gate", d)
	}
}

func TestDecideImplementationPRLifecycle_NilPRUnhandled(t *testing.T) {
	d := decideImplementationPRLifecycle(implementationPRFacts{headSHA: "current-sha"})
	if d.handled || d.gate != lifecycleGateNone {
		t.Fatalf("nil PR decision = %+v, want unhandled none", d)
	}
}

// Characterization: terminal merged outcomes must not write an ## External
// Gate task section, a gate log line, or a blocker key on their finished
// event. These are the invariants the lifecycle adapter preserves when the
// merged arm no longer has a separate retained-evidence terminal fallback.
func TestLifecycle_MergedWithClosingIntentTerminalizesWithoutBlocker(t *testing.T) {
	result, logs, launches := runCleanGateCaseForIssue(t, "open", &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		BaseRefName: "main",
		Body:        "Closes #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
	})
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if launches != 1 {
		t.Fatalf("agent launches = %d, want 1", launches)
	}
	if got := countEventsByType(logs, "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	if got := countEventsByType(logs, "run.await"); got != 0 {
		t.Fatalf("run.await events = %d, want 0", got)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatal("run.finished event not found")
	}
	if got := finished.Payload["status"]; got != "success" {
		t.Fatalf("terminal status = %v, want success", got)
	}
	for _, key := range []string{"blocker", "gate", "completion"} {
		if _, ok := finished.Payload[key]; ok {
			t.Fatalf("finished payload carries unexpected terminal key %q: %#v", key, finished.Payload)
		}
	}
}

func TestLifecycle_MergedWithoutClosingReferenceTerminalizesFailure(t *testing.T) {
	result, logs, launches := runCleanGateCaseForIssue(t, "open", &github.PR{
		Number:      42,
		State:       "merged",
		Merged:      true,
		BaseRefName: "main",
		Body:        "Refs #42",
		HeadRefOid:  "current-sha",
		HeadRefName: gateTestBranch,
	})
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if launches != 1 {
		t.Fatalf("agent launches = %d, want 1", launches)
	}
	if got := countEventsByType(logs, "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	if got := countEventsByType(logs, "run.await"); got != 0 {
		t.Fatalf("run.await events = %d, want 0", got)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil {
		t.Fatal("run.finished event not found")
	}
	if got := finished.Payload["status"]; got != "failure" {
		t.Fatalf("terminal status = %v, want failure", got)
	}
	completion, ok := finished.Payload["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-missing-closing-reference" {
		t.Fatalf("completion diagnostic = %#v, want merged-pr-missing-closing-reference", finished.Payload["completion"])
	}
	for _, key := range []string{"blocker", "gate"} {
		if _, ok := finished.Payload[key]; ok {
			t.Fatalf("finished payload carries unexpected terminal key %q: %#v", key, finished.Payload)
		}
	}
}

// Determinism (B1.3): a fresh run and a --continue must produce the identical
// lifecycle decision and terminal event for the same PR facts. Both merged
// arms (verified merge with closing intent, merge without closing reference)
// are exercised against the production RunExecutor path.
func TestLifecycle_MergedDeterministicAcrossFreshAndContinue(t *testing.T) {
	pr := func(body string) *github.PR {
		return &github.PR{
			Number:      42,
			State:       "merged",
			Merged:      true,
			BaseRefName: "main",
			Body:        body,
			HeadRefOid:  "current-sha",
			HeadRefName: gateTestBranch,
		}
	}

	// Arm 1: merged with closing intent terminalizes success, identically for
	// a fresh run and a continuation.
	freshResult, freshLogs, freshLaunches := runLifecycleCaseForIssue(t, pr("Closes #42"), ModeFresh, "")
	continueResult, continueLogs, continueLaunches := runLifecycleCaseForIssue(t, pr("Closes #42"), ModeContinue, "prior-run")
	if freshLaunches != 1 || continueLaunches != 0 {
		t.Fatalf("merged-with-closing launches = fresh %d, continue %d; want 1, 0", freshLaunches, continueLaunches)
	}
	if s := finishedStatus(t, freshLogs); s != "success" {
		t.Fatalf("fresh merged-with-closing status = %q, want success", s)
	}
	if s := finishedStatus(t, continueLogs); s != "success" {
		t.Fatalf("continue merged-with-closing status = %q, want success", s)
	}
	freshFinished := findEvent(freshLogs, "run.finished")
	continueFinished := findEvent(continueLogs, "run.finished")
	for _, key := range []string{"status", "blocker", "gate", "completion"} {
		if got := freshFinished.Payload[key]; got != continueFinished.Payload[key] {
			t.Fatalf("merged-with-closing payload key %q differs: fresh=%v continue=%v", key, got, continueFinished.Payload[key])
		}
	}
	if freshFinished.Payload["status"] != "success" {
		t.Fatalf("merged-with-closing terminal = %#v, want success", freshFinished.Payload)
	}

	// Arm 2: merged without closing reference terminalizes failure with the
	// completion diagnostic, identically for a fresh run and a continuation.
	freshResult2, freshLogs2, freshLaunches2 := runLifecycleCaseForIssue(t, pr("Refs #42"), ModeFresh, "")
	continueResult2, continueLogs2, continueLaunches2 := runLifecycleCaseForIssue(t, pr("Refs #42"), ModeContinue, "prior-run")
	if freshLaunches2 != 1 || continueLaunches2 != 0 {
		t.Fatalf("merged-without-closing launches = fresh %d, continue %d; want 1, 0", freshLaunches2, continueLaunches2)
	}
	if s := finishedStatus(t, freshLogs2); s != "failure" {
		t.Fatalf("fresh merged-without-closing status = %q, want failure", s)
	}
	if s := finishedStatus(t, continueLogs2); s != "failure" {
		t.Fatalf("continue merged-without-closing status = %q, want failure", s)
	}
	fresh2Finished := findEvent(freshLogs2, "run.finished")
	continue2Finished := findEvent(continueLogs2, "run.finished")
	fresh2Completion, _ := fresh2Finished.Payload["completion"].(map[string]any)
	continue2Completion, _ := continue2Finished.Payload["completion"].(map[string]any)
	if fresh2Completion["reason"] != "merged-pr-missing-closing-reference" || continue2Completion["reason"] != fresh2Completion["reason"] {
		t.Fatalf("merged-without-closing completion differs: fresh=%#v continue=%#v", fresh2Completion, continue2Completion)
	}

	_ = freshResult
	_ = continueResult
	_ = freshResult2
	_ = continueResult2
	if freshFinished.Payload["status"] != continueFinished.Payload["status"] {
		t.Fatal("fresh and continue terminal events differ")
	}
}

// Terminal merged-policy arms must not write a legacy gate task section
// into the worktree task.md (B1.4). The terminal tests above already pin the
// payload cleanliness; this pins the filesystem side for both merged arms.
func TestLifecycle_MergedTerminalWritesNoExternalGateTaskSection(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)

	branch := gateTestBranch
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0o755); err != nil {
		t.Fatalf("create worktree task directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, ".sandman", "task.md"), []byte("# Task\n"), 0o644); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	sb := &retrySandbox{workDir: worktreePath}
	sbFactory := &retrySandboxFactory{sandbox: sb}
	cases := []struct {
		name string
		pr   *github.PR
		want string
	}{
		{
			name: "merged with closing intent",
			pr:   &github.PR{Number: 42, State: "merged", Merged: true, BaseRefName: "main", Body: "Closes #42", HeadRefOid: "current-sha", HeadRefName: branch},
			want: "success",
		},
		{
			name: "merged without closing reference",
			pr:   &github.PR{Number: 42, State: "merged", Merged: true, BaseRefName: "main", Body: "Refs #42", HeadRefOid: "current-sha", HeadRefName: branch},
			want: "failure",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success", Branch: branch}}}
			eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
			client := &fakeGitHubClient{
				Issues: map[int]*github.Issue{42: {Number: 42, State: "open", Title: "Fix bug"}},
				PRs:    map[string]*github.PR{branch: tc.pr},
			}
			o := newTestOrchestrator(client, &retryRenderer{result: "rendered prompt"}, nil, eventLog,
				WithErrorLog(io.Discard), WithSandboxFactory(sbFactory), WithRunnableFactory(factory), WithRunSessionOpts(gateTestRunOptions()))
			bc := BatchConfig{
				Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
				AgentName:        "opencode",
				AgentCfg:         config.Agent{Command: "echo hi"},
				IdentityResolver: noopIdentityResolver(),
				Retries:          3,
			}
			result, started := o.newRunExecutor(context.Background(), bc, sbFactory, nil).Execute(context.Background(), RowSpec{
				IssueNumber: 42, Branches: map[int]string{42: branch}, BaseBranch: "main",
			})
			if !started || result.Status != tc.want {
				t.Fatalf("result = (%t, %q), want started %s", started, result.Status, tc.want)
			}
			if strings.Contains(result.Status, "blocked") {
				t.Fatalf("terminal %s arrived via blocked", tc.want)
			}
			task, err := os.ReadFile(filepath.Join(worktreePath, ".sandman", "task.md"))
			if err != nil {
				t.Fatalf("read task: %v", err)
			}
			if strings.Contains(string(task), "External Gate") || strings.Contains(string(task), "external gate") {
				t.Fatalf("task.md gained a legacy gate section:\n%s", task)
			}
			logs, err := eventLog.Read()
			if err != nil {
				t.Fatalf("read events: %v", err)
			}
			finished := findEvent(logs, "run.finished")
			if finished == nil {
				t.Fatalf("run.finished event not found: %v", logs)
			}
			if finished.Payload["status"] != tc.want {
				t.Fatalf("terminal status = %v, want %s", finished.Payload["status"], tc.want)
			}
			for _, key := range []string{"blocker", "gate"} {
				if _, ok := finished.Payload[key]; ok {
					t.Fatalf("finished payload carries %q: %#v", key, finished.Payload)
				}
			}
		})
	}
}

func TestLifecycle_VerifiedMergedCompletionSurvivesLaterLegacyLookup(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	client := &immutableMergedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, State: "open", Title: "Fix bug"}}},
		merged:           &github.PR{Number: 17, State: "merged", Merged: true, Body: "Closes #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", BaseRefName: "main"},
		mergedCalls:      1,
		legacyErr:        errors.New("legacy lookup unavailable"),
	}
	session := &runSession{
		issueNumber: 42,
		deps:        runDeps{github: resolveGitHubRoles(client), errorLog: io.Discard},
		opts:        gateTestRunOptions(),
	}
	observedLifecycle870 := session.observeLifecycleForTest(context.Background(), workDir, gateTestBranch, "", "run-test")
	status, extras, handled := observedLifecycle870.status(), observedLifecycle870.Evidence, observedLifecycle870.handled()
	if !handled || status != "success" || extras != nil {
		t.Fatalf("lifecycle result = (%q, %#v, %t), want immutable success", status, extras, handled)
	}
	if client.calls != 1 {
		t.Fatalf("PR lookups = %d, want only the authoritative lifecycle snapshot", client.calls)
	}
}

func TestLifecycle_FreshRunKeepsVerifiedMergeBeforeLegacyArbitration(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)
	legacyLookupCalls := 0
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0o755); err != nil {
		t.Fatalf("create worktree task directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, ".sandman", "task.md"), []byte("# Task\n"), 0o644); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	sb := &retrySandbox{workDir: worktreePath}
	sbFactory := &retrySandboxFactory{sandbox: sb}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success", Branch: gateTestBranch}}}
	client := &immutableMergedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, State: "open", Title: "Fix bug"}}},
		merged:           &github.PR{Number: 17, State: "merged", Merged: true, Body: "Closes #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", BaseRefName: "main"},
		mergedCalls:      1,
		legacy:           &github.PR{Number: 17, State: "open", Body: "Refs #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"},
	}
	o := newTestOrchestrator(client, &retryRenderer{result: "rendered prompt"}, nil, eventLog,
		WithErrorLog(io.Discard), WithSandboxFactory(sbFactory), WithRunnableFactory(factory), WithRunSessionOpts(gateTestRunOptions()))
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          0,
	}
	o.runSessionOpts.lookupOpenPR = func(string) (bool, int, string, error) {
		legacyLookupCalls++
		return true, 99, "CONFLICTING", nil
	}
	result, started := o.newRunExecutor(context.Background(), bc, sbFactory, nil).Execute(context.Background(), RowSpec{
		IssueNumber: 42, Branches: map[int]string{42: gateTestBranch}, BaseBranch: "main",
	})
	if !started || result.Status != "success" {
		t.Fatalf("result = (%t, %q), want started success", started, result.Status)
	}
	if client.calls != 1 {
		t.Fatalf("PR lookups = %d, want one shared lifecycle observation", client.calls)
	}
	if client.legacyCalls != 0 {
		t.Fatalf("legacy PR observations = %d, want 0", client.legacyCalls)
	}
	if legacyLookupCalls != 0 {
		t.Fatalf("legacy conflict lookups = %d, want 0", legacyLookupCalls)
	}
	if len(factory.created) != 1 {
		t.Fatalf("agent launches = %d, want 1", len(factory.created))
	}
	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if countEventsByType(logs, "run.finished") != 1 {
		t.Fatalf("run.finished events = %d, want 1", countEventsByType(logs, "run.finished"))
	}
	for _, eventType := range []string{"run.await", "run.retry", "run.blocked"} {
		if got := countEventsByType(logs, eventType); got != 0 {
			t.Fatalf("%s events = %d, want 0", eventType, got)
		}
	}
	finished := findEvent(logs, "run.finished")
	if finished.Payload["status"] != "success" {
		t.Fatalf("finished status = %v, want success", finished.Payload["status"])
	}
	for _, key := range []string{"completion", "gate", "blocker"} {
		if _, ok := finished.Payload[key]; ok {
			t.Fatalf("success payload carries %q: %#v", key, finished.Payload)
		}
	}
}

func TestLifecycle_FreshRunKeepsMergedFailureBeforeLegacyArbitration(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0o755); err != nil {
		t.Fatalf("create worktree task directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, ".sandman", "task.md"), []byte("# Task\n"), 0o644); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	sb := &retrySandbox{workDir: worktreePath}
	sbFactory := &retrySandboxFactory{sandbox: sb}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success", Branch: gateTestBranch}}}
	client := &immutableMergedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, State: "open", Title: "Fix bug"}}},
		merged:           &github.PR{Number: 17, State: "merged", Merged: true, Body: "Refs #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", BaseRefName: "main"},
		mergedCalls:      1,
		legacy:           &github.PR{Number: 17, State: "open", Body: "Closes #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"},
	}
	o := newTestOrchestrator(client, &retryRenderer{result: "rendered prompt"}, nil, eventLog,
		WithErrorLog(io.Discard), WithSandboxFactory(sbFactory), WithRunnableFactory(factory), WithRunSessionOpts(gateTestRunOptions()))
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          0,
	}
	result, started := o.newRunExecutor(context.Background(), bc, sbFactory, nil).Execute(context.Background(), RowSpec{
		IssueNumber: 42, Branches: map[int]string{42: gateTestBranch}, BaseBranch: "main",
	})
	if !started || result.Status != "failure" {
		t.Fatalf("result = (%t, %q), want started failure", started, result.Status)
	}
	if client.calls != 1 {
		t.Fatalf("PR lookups = %d, want one shared lifecycle observation", client.calls)
	}
	if client.legacyCalls != 0 {
		t.Fatalf("legacy PR observations = %d, want 0", client.legacyCalls)
	}
	if len(factory.created) != 1 {
		t.Fatalf("agent launches = %d, want 1", len(factory.created))
	}
	logs, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if countEventsByType(logs, "run.finished") != 1 {
		t.Fatalf("run.finished events = %d, want 1", countEventsByType(logs, "run.finished"))
	}
	finished := findEvent(logs, "run.finished")
	completion, ok := finished.Payload["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-missing-closing-reference" {
		t.Fatalf("completion diagnostic = %#v, want merged-pr-missing-closing-reference", finished.Payload["completion"])
	}
	for _, eventType := range []string{"run.await", "run.retry", "run.blocked"} {
		if got := countEventsByType(logs, eventType); got != 0 {
			t.Fatalf("%s events = %d, want 0", eventType, got)
		}
	}
}

func TestLifecycle_EntryTerminalDecisionsSkipLegacyArbitration(t *testing.T) {
	tests := []struct {
		name   string
		pr     *github.PR
		cancel bool
		want   string
	}{
		{
			name: "success",
			pr:   &github.PR{Number: 17, State: "merged", Merged: true, Body: "Closes #42", HeadRefName: gateTestBranch, HeadRefOid: "current-sha", BaseRefName: "main"},
			want: "success",
		},
		{
			name: "failure",
			pr:   &github.PR{Number: 17, State: "closed", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"},
			want: "failure",
		},
		{
			name:   "aborted",
			pr:     &github.PR{Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha"},
			cancel: true,
			want:   "aborted",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			legacyLookupCalls := 0
			ctx := context.Background()
			if tc.cancel {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelCtx
			}
			workDir := t.TempDir()
			log := &spyEventLog{}
			session := &runSession{
				deps: runDeps{
					github: resolveGitHubRoles(&fakeGitHubClient{
						PRs: map[string]*github.PR{gateTestBranch: tc.pr},
					}),
					eventLog: log,
					errorLog: io.Discard,
					layout:   paths.NewLayout(&config.Config{}, t.TempDir()),
				},
				issueNumber: 42,
				baseBranch:  "main",
				mode:        ModeContinue,
				opts:        gateTestRunOptions(),
			}
			session.opts.lookupOpenPR = func(string) (bool, int, string, error) {
				legacyLookupCalls++
				return true, 99, "CONFLICTING", nil
			}
			wt := &retrySandbox{workDir: workDir}

			result, started, handled := session.tryEntryResume(ctx, gateTestBranch, wt, "", "run-id")
			if !handled || !started {
				t.Fatalf("entry result = (%#v, %t, %t), want handled started terminal", result, started, handled)
			}
			if result.Status != tc.want {
				t.Fatalf("entry status = %q, want %q", result.Status, tc.want)
			}
			if legacyLookupCalls != 0 {
				t.Fatalf("legacy conflict lookups = %d, want 0", legacyLookupCalls)
			}
			if len(log.events) != 1 {
				t.Fatalf("events = %d, want one terminal event", len(log.events))
			}
			if _, ok := log.events[0].Payload["merge_conflict"]; ok {
				t.Fatalf("terminal payload carries merge_conflict: %#v", log.events[0].Payload)
			}
		})
	}
}

// TestLifecycle_MergedElsewhereFollowsTheCodeOnTheBase pins that a merged
// closing pull request targeting a branch other than the Run's Base branch
// still succeeds when the client's implemented-PR lookup finds the issue's
// code on the Base branch, and still fails with merged-pr-base-mismatch when
// the lookup comes back empty or errors. A pull request already targeting the
// Base branch never consults the lookup.
func TestLifecycle_MergedElsewhereFollowsTheCodeOnTheBase(t *testing.T) {
	lookupErr := errors.New("implemented lookup exploded")
	for _, mode := range []struct {
		name    string
		mode    IssueMode
		priorID string
		launch  int
	}{
		{name: "fresh", mode: ModeFresh, launch: 1},
		{name: "continue", mode: ModeContinue, priorID: "prior-run", launch: 0},
	} {
		for _, tc := range []struct {
			name       string
			prBase     string
			find       func(context.Context, string, []int) (map[int]github.ImplementingPR, error)
			wantStatus string
			wantReason string
			wantErr    string
			wantCalls  int
		}{
			{
				name: "code on base succeeds",
				find: func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
					return map[int]github.ImplementingPR{42: {Number: 42, BaseRefName: "release"}}, nil
				},
				wantStatus: "success",
				wantCalls:  1,
			},
			{
				name: "code elsewhere fails",
				find: func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
					return map[int]github.ImplementingPR{}, nil
				},
				wantStatus: "failure",
				wantReason: "merged-pr-base-mismatch",
				wantCalls:  1,
			},
			{
				name:       "lookup error fails",
				find:       func(context.Context, string, []int) (map[int]github.ImplementingPR, error) { return nil, lookupErr },
				wantStatus: "failure",
				wantReason: "merged-pr-base-mismatch",
				wantErr:    lookupErr.Error(),
				wantCalls:  1,
			},
			{
				name:       "pr targeting base skips the lookup",
				prBase:     "main",
				find:       func(context.Context, string, []int) (map[int]github.ImplementingPR, error) { return nil, lookupErr },
				wantStatus: "success",
				wantCalls:  0,
			},
		} {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				calls := 0
				pr := &github.PR{
					Number:      42,
					State:       "merged",
					Merged:      true,
					Body:        "Closes #42",
					HeadRefName: gateTestBranch,
					BaseRefName: "release",
				}
				if tc.prBase != "" {
					pr.BaseRefName = tc.prBase
				}
				result, logs, launches := runLifecycleCaseWithIssueStateWrapped(t,
					func(client *fakeGitHubClient) github.Client {
						return struct {
							*githubtest.Client
							githubtest.ImplementedPRFinder
						}{client, githubtest.ImplementedPRFinder(func(ctx context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
							calls++
							return tc.find(ctx, base, issues)
						})}
					},
					"open", pr, mode.mode, mode.priorID, "success", false)
				if launches != mode.launch {
					t.Fatalf("agent launches = %d, want %d", launches, mode.launch)
				}
				if result.Status != tc.wantStatus || finishedStatus(t, logs) != tc.wantStatus {
					t.Fatalf("run status = %q, finished = %q, want %s", result.Status, finishedStatus(t, logs), tc.wantStatus)
				}
				if calls != tc.wantCalls {
					t.Fatalf("implemented-PR lookups = %d, want %d", calls, tc.wantCalls)
				}
				if tc.wantStatus != "failure" {
					return
				}
				finished := findEvent(logs, "run.finished")
				completion, ok := finished.Payload["completion"].(map[string]any)
				if !ok || completion["reason"] != tc.wantReason {
					t.Fatalf("completion diagnostic = %#v, want reason %q", finished.Payload["completion"], tc.wantReason)
				}
				if tc.wantErr != "" {
					if got, _ := completion["evidence_error"].(string); !strings.Contains(got, tc.wantErr) {
						t.Fatalf("evidence_error = %q, want it to contain %q", got, tc.wantErr)
					}
				} else if _, ok := completion["evidence_error"]; ok {
					t.Fatalf("completion diagnostic carries evidence_error without a lookup error: %#v", completion)
				}
			})
		}
	}
}

// A Run that succeeds on a closed work item with no merged pull request of its
// own is judged by the closed-blocker rule: closure is not proof that the code
// is on the Base branch.
func TestLifecycle_ClosedWorkItemWithoutOwnPRNeedsItsCodeOnTheBase(t *testing.T) {
	for _, tc := range []struct {
		name       string
		closingPR  string // target of the merged closing pull request; "" for none
		wantStatus string
	}{
		{name: "no closing pull request", wantStatus: "success"},
		{name: "closing pull request targets the base", closingPR: "main", wantStatus: "success"},
		{name: "code absent from the base", closingPR: "release", wantStatus: "failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, logs, _ := runLifecycleCaseWithIssueStateWrapped(t,
				func(client *fakeGitHubClient) github.Client {
					return struct {
						*githubtest.Client
						githubtest.ImplementedPRFinder
						githubtest.MergedClosingPRFinder
					}{
						client,
						func(context.Context, string, []int) (map[int]github.ImplementingPR, error) { return nil, nil },
						func(context.Context, []int) (map[int]github.ClosingPRs, error) {
							if tc.closingPR == "" {
								return nil, nil
							}
							return map[int]github.ClosingPRs{42: {Merged: []github.ImplementingPR{{Number: 7, BaseRefName: tc.closingPR}}}}, nil
						},
					}
				},
				"closed", nil, ModeFresh, "", "success", false)
			if result.Status != tc.wantStatus || finishedStatus(t, logs) != tc.wantStatus {
				t.Fatalf("run status = %q, want %s; finished %v", result.Status, tc.wantStatus, findEvent(logs, "run.finished").Payload)
			}
		})
	}
}

// A Run whose task says the work item is already resolved is judged like a
// fresh success: a closed work item still needs proof that its code is on the
// Base branch, in a fresh Run and in a --continue.
func TestLifecycle_ClosedWorkItemAlreadyResolvedNeedsItsCodeOnTheBase(t *testing.T) {
	for _, mode := range []struct {
		name    string
		mode    IssueMode
		priorID string
	}{
		{name: "fresh", mode: ModeFresh},
		{name: "continue", mode: ModeContinue, priorID: "prior-run"},
	} {
		for _, tc := range []struct {
			name       string
			closingPR  string // target of the merged closing pull request; "" for none
			oracle     VerifyPathFunc
			wantStatus string
		}{
			{name: "no closing pull request", wantStatus: "success"},
			{name: "code absent from the base", closingPR: "release", wantStatus: "failure"},
			{name: "oracle verifies the work on the base", closingPR: "release",
				oracle:     VerifyPathFunc(func(VerifyInput) (VerifyOutcome, []OracleCheck) { return VerifyVerified, nil }),
				wantStatus: "success"},
			{name: "oracle abstains on absent code", closingPR: "release",
				oracle:     VerifyPathFunc(func(VerifyInput) (VerifyOutcome, []OracleCheck) { return VerifyNoSignal, nil }),
				wantStatus: "failure"},
		} {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				result, logs, _ := runLifecycleCaseWithIssueStateWrappedWithVerify(t,
					func(client *fakeGitHubClient) github.Client {
						return struct {
							*githubtest.Client
							githubtest.ImplementedPRFinder
							githubtest.MergedClosingPRFinder
						}{
							client,
							func(context.Context, string, []int) (map[int]github.ImplementingPR, error) { return nil, nil },
							func(context.Context, []int) (map[int]github.ClosingPRs, error) {
								if tc.closingPR == "" {
									return nil, nil
								}
								return map[int]github.ClosingPRs{42: {Merged: []github.ImplementingPR{{Number: 7, BaseRefName: tc.closingPR}}}}, nil
							},
						}
					},
					"closed", nil, mode.mode, mode.priorID, "success", false, tc.oracle, "## Status: already resolved")
				if result.Status != tc.wantStatus || finishedStatus(t, logs) != tc.wantStatus {
					t.Fatalf("run status = %q, want %s; finished %v", result.Status, tc.wantStatus, findEvent(logs, "run.finished").Payload)
				}
			})
		}
	}
}

// The gathered code-on-base fact reaches the full decision, not only the probe.
func TestDecideLifecycleForAttempt_CodeOnBaseAcceptsMergedElsewhere(t *testing.T) {
	for _, tc := range []struct {
		codeOnBase bool
		want       lifecycleAction
	}{{codeOnBase: true, want: lifecycleSuccess}, {codeOnBase: false, want: lifecycleFailure}} {
		verdict := decideLifecycleForAttempt(lifecycleAttemptSnapshot{
			stage: attemptObserved, branch: gateTestBranch, attemptStatus: "success", issueNumber: 42,
			pr: &github.PR{
				Number: 42, State: "merged", Merged: true, Body: "Closes #42",
				HeadRefOid: "head-1", HeadRefName: gateTestBranch, BaseRefName: "release",
			},
			headSHA: "head-1", worktreeHeadSHA: "head-1", baseBranch: "main",
			mergeFacts: &mergedMergeFacts{mergedWithClosingIntent: true},
			codeOnBase: tc.codeOnBase,
		})
		if verdict.Action != tc.want {
			t.Errorf("codeOnBase = %t: action = %v, want %v", tc.codeOnBase, verdict.Action, tc.want)
		}
	}
}
