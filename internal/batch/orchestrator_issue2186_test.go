package batch

import (
	"bytes"
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestRunBatch_InBatchBlockerOrdering_ResolverWired(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}

	if len(resolved.Deps[100]) != 1 || resolved.Deps[100][0] != 42 {
		t.Fatalf("expected resolver to wire in-batch blocker 100->[42], got %v", resolved.Deps[100])
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent started before blocker completed")
	close(releaseBlocker)
	waitForSignal(t, dependentStarted, "expected dependent to start after blocker completed")
	waitForSignal(t, done, "expected batch to complete")
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}

	if len(factory.created) != 2 {
		t.Fatalf("expected both runnables to be created, got %v", factory.created)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "success" {
		t.Fatalf("expected blocker success, got %q", statuses[42])
	}
	if statuses[100] != "success" {
		t.Fatalf("expected dependent success, got %q", statuses[100])
	}

	var queuedFound bool
	var started100 bool
	var blocked100 bool
	for _, e := range spyLog.events {
		switch e.Type {
		case "run.queued":
			if e.Issue == 100 {
				if blockedBy, ok := e.Payload["blocked_by"].([]int); !ok || !reflect.DeepEqual(blockedBy, []int{42}) {
					t.Fatalf("expected run.queued for 100 to declare blocked_by [42], got %#v", e.Payload)
				}
				queuedFound = true
			}
		case "run.started":
			if e.Issue == 100 {
				started100 = true
			}
		case "run.blocked":
			if e.Issue == 100 {
				blocked100 = true
			}
		}
	}
	if !queuedFound {
		t.Fatal("expected run.queued event for dependent with blocked_by payload")
	}
	if !started100 {
		t.Fatal("expected run.started event for dependent after blocker closed")
	}
	if blocked100 {
		t.Fatal("did not expect run.blocked event for dependent")
	}
}

func TestRunBatch_InBatchBlockerFailure_EmitsRunBlocked(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "open"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		},
	}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "failure"}, started: blockerStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	waitForSignal(t, done, "expected batch to complete")
	if runErr == nil {
		t.Fatal("expected error when in-batch blocker fails")
	}

	if len(factory.created) != 1 || factory.created[0] != 42 {
		t.Fatalf("expected only blocker runnable to be created, got %v", factory.created)
	}

	var blockedEvent *events.Event
	for i := range spyLog.events {
		e := spyLog.events[i]
		if e.Type == "run.blocked" && e.Issue == 100 {
			blockedEvent = &e
		}
		if e.Type == "run.started" && e.Issue == 100 {
			t.Fatal("did not expect run.started for blocked dependent")
		}
	}
	if blockedEvent == nil {
		t.Fatal("expected run.blocked event for dependent")
	}
	blockedBy, ok := blockedEvent.Payload["blocked_by"].([]int)
	if !ok || !reflect.DeepEqual(blockedBy, []int{42}) {
		t.Fatalf("expected blocked_by [42], got %#v", blockedEvent.Payload["blocked_by"])
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}
}

// issueReadSpyClient records every issue read so a test can prove that
// in-batch admission never consults GitHub issue state (ADR-0069).
type issueReadSpyClient struct {
	*fakeGitHubClient
	mu    sync.Mutex
	reads []int
}

func (c *issueReadSpyClient) FetchIssue(ctx context.Context, number int) (*github.Issue, error) {
	c.mu.Lock()
	c.reads = append(c.reads, number)
	c.mu.Unlock()
	return c.fakeGitHubClient.FetchIssue(ctx, number)
}

func (c *issueReadSpyClient) readsOf(number int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, read := range c.reads {
		if read == number {
			count++
		}
	}
	return count
}

func TestRunBatch_InBatchBlockerSuccessWithOpenIssue_LaunchesDependent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &issueReadSpyClient{fakeGitHubClient: &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "open"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent started before blocker completed")
	// The blocker's own run reads its issue while it prepares. Count only the
	// reads made after the blocker is released, where the dependent is admitted.
	readsBeforeRelease := client.readsOf(42)
	close(releaseBlocker)
	waitForSignal(t, dependentStarted, "expected dependent to start once the in-batch blocker succeeded, even though its issue is still open")
	waitForSignal(t, done, "expected batch to complete")
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}

	for _, e := range spyLog.events {
		if e.Type == "run.blocked" && e.Issue == 100 {
			t.Fatalf("did not expect run.blocked for a dependent whose in-batch blocker succeeded: %#v", e.Payload)
		}
	}
	var started100 bool
	for _, e := range spyLog.events {
		if e.Type == "run.started" && e.Issue == 100 {
			started100 = true
		}
	}
	if !started100 {
		t.Fatal("expected run.started for the dependent once its in-batch blocker succeeded")
	}
	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}
	for _, run := range result.Runs {
		if run.Status != "success" {
			t.Fatalf("expected #%d success, got %q", run.IssueNumber, run.Status)
		}
	}
	if got := client.readsOf(42); got != readsBeforeRelease {
		t.Fatalf("expected no GitHub issue-state read of blocker #42 at in-batch admission, got %d reads after the blocker finished", got-readsBeforeRelease)
	}
}

// TestRunBatch_RetainedSpecificationStartsAfterOpenChildrenSucceed pins the
// Parent completion gate: the in-memory edges from a retained Specification to
// its children release it once every child succeeds in the batch, whatever the
// children's GitHub state is (ADR-0069).
func TestRunBatch_RetainedSpecificationStartsAfterOpenChildrenSucceed(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &issueReadSpyClient{fakeGitHubClient: &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1:  {Number: 1, Title: "Retained specification", State: "open"},
			10: {Number: 10, Title: "Child one", State: "open"},
			11: {Number: 11, Title: "Child two", State: "open"},
		},
		PRs: map[string]*github.PR{
			"1-retained-specification": mergedPR("1-retained-specification", ""),
			"10-child-one":             mergedPR("10-child-one", ""),
			"11-child-two":             mergedPR("11-child-two", ""),
		},
	}}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{10, 11, 1}, true, map[int][]int{1: {10, 11}})
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	if !reflect.DeepEqual(resolved.Deps[1], []int{10, 11}) {
		t.Fatalf("expected the parent gate to hold #1 behind [10 11], got %v", resolved.Deps[1])
	}

	spyLog := &spyEventLog{}
	child10Started := make(chan struct{})
	child11Started := make(chan struct{})
	release10 := make(chan struct{})
	release11 := make(chan struct{})
	parentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			10: &controlledRunnable{result: AgentRunResult{IssueNumber: 10, Status: "success"}, started: child10Started, release: release10},
			11: &controlledRunnable{result: AgentRunResult{IssueNumber: 11, Status: "success"}, started: child11Started, release: release11},
			1:  &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: parentStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     3,
		})
	}()

	waitForSignal(t, child10Started, "expected first child to start")
	waitForSignal(t, child11Started, "expected second child to start")
	// Each child's own run reads its issue while it prepares. Count only the
	// reads made once the children finish, where the parent is admitted.
	readsBeforeRelease := client.readsOf(10) + client.readsOf(11)
	close(release10)
	assertNoSignal(t, parentStarted, "retained Specification started before every child succeeded")
	close(release11)
	waitForSignal(t, parentStarted, "expected the retained Specification to start once its open children succeeded")
	waitForSignal(t, done, "expected batch to complete")
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}

	for _, e := range spyLog.events {
		if e.Type == "run.blocked" {
			t.Fatalf("did not expect run.blocked once the children succeeded: issue #%d %#v", e.Issue, e.Payload)
		}
	}
	for _, run := range result.Runs {
		if run.Status != "success" {
			t.Fatalf("expected #%d success, got %q", run.IssueNumber, run.Status)
		}
	}
	if got := client.readsOf(10) + client.readsOf(11); got != readsBeforeRelease {
		t.Fatalf("expected no GitHub issue-state read of the children at Parent completion gate admission, got %d reads after the children finished", got-readsBeforeRelease)
	}
}

func TestRunBatch_InBatchBlockerStaysQueuedUntilBlockerTerminal(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")

	var queuedSeenFor100 bool
	for _, e := range spyLog.events {
		if e.Type == "run.queued" && e.Issue == 100 {
			queuedSeenFor100 = true
		}
		if e.Type == "run.started" && e.Issue == 100 {
			t.Fatal("dependent started while blocker was still running")
		}
	}
	if !queuedSeenFor100 {
		t.Fatal("expected run.queued event for dependent at batch start")
	}

	assertNoSignal(t, dependentStarted, "dependent started while blocker was still running")

	close(releaseBlocker)
	waitForSignal(t, dependentStarted, "expected dependent to start after blocker completes")
	waitForSignal(t, done, "expected batch to complete")
	if runErr != nil {
		t.Fatalf("unexpected error: %v", runErr)
	}
	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}
}

func TestRunBatch_MergedBlockerCompletesDespiteAbortedAgentAttempt(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	resolver := NewDependencyResolver(client)
	resolver.warningWriter = &bytes.Buffer{}
	resolved, err := resolver.Resolve(context.Background(), []int{42, 100}, true, nil)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "aborted"}, started: blockerStarted},
		},
	}

	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog, WithRunnableFactory(factory))

	done := make(chan struct{})
	var result *Result
	go func() {
		defer close(done)
		result, _ = o.RunBatch(context.Background(), Request{
			Issues:       resolved.Issues,
			Dependencies: resolved.Deps,
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	waitForSignal(t, done, "expected batch to complete")

	if len(factory.created) != 2 || factory.created[0] != 42 || factory.created[1] != 100 {
		t.Fatalf("expected blocker and dependent runnables, got %v", factory.created)
	}

	var queuedEvent *events.Event
	var blockerFinished *events.Event
	for i := range spyLog.events {
		e := spyLog.events[i]
		if e.Type == "run.queued" && e.Issue == 100 {
			queuedEvent = &e
		}
		if e.Type == "run.finished" && e.Issue == 42 {
			blockerFinished = &e
		}
	}
	if queuedEvent == nil {
		t.Fatal("expected run.queued for dependent")
	}
	if blockerFinished == nil || blockerFinished.Payload["status"] != "success" {
		t.Fatalf("expected merged blocker success, got %#v", blockerFinished)
	}
	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}
	statuses := map[int]string{}
	for _, r := range result.Runs {
		statuses[r.IssueNumber] = r.Status
	}
	if statuses[42] != "success" || statuses[100] != "success" {
		t.Fatalf("expected both runs to succeed, got %#v", statuses)
	}
	runs := events.ProjectRunStates(spyLog.events)
	var depRun *events.RunState
	for i := range runs {
		if runs[i].IssueNumber() == 100 {
			depRun = &runs[i]
			break
		}
	}
	if depRun == nil {
		t.Fatal("expected projected run for dependent")
	}
	if depRun.Status() != "success" {
		t.Fatalf("expected projected status success, got %q", depRun.Status())
	}
}
