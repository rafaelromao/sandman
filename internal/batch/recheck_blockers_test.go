package batch

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestRecheckBlockedBy_BlockersAreSatisfiedByClosureOrByImplementationIntoTheRowsBase(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{
			5: {Number: 5, State: "closed"},
			6: {Number: 6, State: "open"},
			7: {Number: 7, State: "open"},
			8: {Number: 8, State: "open"},
			9: {Number: 9, State: "open"},
		}},
		merged:        map[string]map[int]int{"main": {6: 60}, "feature/x": {8: 80}},
		defaultBranch: "trunk",
	}

	// blocked_by keeps the order the blockers were given, whatever they are
	// satisfied by.
	got, err := recheckBlockedBy(context.Background(), resolveGitHubRoles(client), []int{9, 5, 8, 7, 6}, "main")
	if err != nil {
		t.Fatalf("recheckBlockedBy() error = %v", err)
	}
	if want := []int{9, 8, 7}; !reflect.DeepEqual(got, want) {
		t.Fatalf("recheckBlockedBy() = %v, want %v", got, want)
	}
	if client.defaultCalls != 0 {
		t.Fatalf("default branch reads = %d, want none: the row's Base is always explicit", client.defaultCalls)
	}
	if want := []implementedLookupCall{{base: "main", issues: []int{6, 7, 8, 9}}}; !reflect.DeepEqual(client.lookups, want) {
		t.Fatalf("lookups = %+v, want one grouped lookup of the open blockers: %+v", client.lookups, want)
	}
}

func TestRecheckBlockedBy_ARowOnAnotherBaseIsNotReleasedByTheDefaultBranch(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{7: {Number: 7, State: "open"}}},
		merged:           map[string]map[int]int{"main": {7: 70}},
	}

	onMain, err := recheckBlockedBy(context.Background(), resolveGitHubRoles(client), []int{7}, "main")
	if err != nil || len(onMain) != 0 {
		t.Fatalf("recheckBlockedBy(main) = %v, %v, want 7 satisfied", onMain, err)
	}
	onSavedBase, err := recheckBlockedBy(context.Background(), resolveGitHubRoles(client), []int{7}, "release/1")
	if err != nil || !reflect.DeepEqual(onSavedBase, []int{7}) {
		t.Fatalf("recheckBlockedBy(release/1) = %v, %v, want 7 still blocking a row cut from release/1", onSavedBase, err)
	}
}

func TestRecheckBlockedBy_FailsClosedWhenImplementedStateCannotBeRead(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{7: {Number: 7, State: "open"}}},
		lookupErr:        errors.New("graphql down"),
	}

	got, err := recheckBlockedBy(context.Background(), resolveGitHubRoles(client), []int{7}, "main")

	if err == nil || !strings.Contains(err.Error(), "graphql down") || got != nil {
		t.Fatalf("recheckBlockedBy() = %v, %v, want the lookup error and no verdict", got, err)
	}
}

func TestRecheckBlockedBy_ClosedBlockersNeedNoLookup(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{7: {Number: 7, State: "closed"}}},
		lookupErr:        errors.New("must not be asked"),
	}

	got, err := recheckBlockedBy(context.Background(), resolveGitHubRoles(client), []int{7}, "main")

	if err != nil || len(got) != 0 {
		t.Fatalf("recheckBlockedBy() = %v, %v, want 7 satisfied by closure", got, err)
	}
	if len(client.lookups) != 0 {
		t.Fatalf("lookups = %+v, want none", client.lookups)
	}
}

// runExternallyBlocked runs issue 100, which Prepare left with external
// blocker 7, on baseBranch ("" is main) and returns its status and its
// run.blocked event, if any. A failed row also returns RunBatch's error.
func runExternallyBlocked(t *testing.T, client github.Client, baseBranch string) (string, *events.Event, error) {
	t.Helper()
	status, log, err := runExternallyBlockedLog(t, client, baseBranch)
	return status, lastIssueEvent(log, "run.blocked"), err
}

func lastIssueEvent(log *spyEventLog, eventType string) *events.Event {
	var found *events.Event
	for i := range log.events {
		if log.events[i].Type == eventType && log.events[i].Issue == 100 {
			found = &log.events[i]
		}
	}
	return found
}

// runExternallyBlockedLog is runExternallyBlocked returning the whole event log.
func runExternallyBlockedLog(t *testing.T, client github.Client, baseBranch string) (string, *spyEventLog, error) {
	t.Helper()
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	if baseBranch != "" {
		if out, err := exec.Command("git", "push", "origin", "main:refs/heads/"+baseBranch).CombinedOutput(); err != nil {
			t.Fatalf("publish %s: %v: %s", baseBranch, err, out)
		}
	}

	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}}},
	}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	result, err := o.RunBatch(context.Background(), Request{
		Issues:     []int{100},
		Blocked:    map[int][]int{100: {7}},
		BaseBranch: baseBranch,
		Parallel:   1,
	})
	if result == nil || len(result.Runs) != 1 {
		t.Fatalf("RunBatch() = %+v, %v, want one run", result, err)
	}
	return result.Runs[0].Status, spyLog, err
}

func externalBlockerFixture(merged map[string]map[int]int) *implementedLookupClient {
	return &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{
				100: {Number: 100, Title: "Dependent", BlockedBy: []int{7}},
				7:   {Number: 7, Title: "External blocker", State: "open"},
			},
			PRs: map[string]*github.PR{"100-dependent": mergedPR("100-dependent", "")},
		},
		merged: merged,
	}
}

func TestRunBatch_ExternalBlockerImplementedIntoTheRowsBaseLetsTheDependentLaunch(t *testing.T) {
	status, blocked, err := runExternallyBlocked(t, externalBlockerFixture(map[string]map[int]int{"main": {7: 70}}), "")

	if err != nil || status != "success" || blocked != nil {
		t.Fatalf("status = %q, blocked event = %+v, error = %v, want the dependent launched", status, blocked, err)
	}
}

func TestRunBatch_ExternalBlockerImplementedOnlyIntoAnotherBaseStillBlocks(t *testing.T) {
	// The row is cut from release/1; the blocker reached main only.
	status, blocked, err := runExternallyBlocked(t, externalBlockerFixture(map[string]map[int]int{"main": {7: 70}}), "release/1")

	if err != nil || status != "blocked" || blocked == nil {
		t.Fatalf("status = %q, blocked event = %+v, error = %v, want run.blocked", status, blocked, err)
	}
	if got, ok := blocked.Payload["blocked_by"].([]int); !ok || !reflect.DeepEqual(got, []int{7}) {
		t.Fatalf("blocked_by = %#v, want [7]", blocked.Payload["blocked_by"])
	}
}

func TestRunBatch_UnimplementedExternalBlockerStillBlocksWithTheSamePayload(t *testing.T) {
	status, blocked, err := runExternallyBlocked(t, externalBlockerFixture(nil), "")

	if err != nil || status != "blocked" || blocked == nil {
		t.Fatalf("status = %q, blocked event = %+v, error = %v, want run.blocked", status, blocked, err)
	}
	if got, ok := blocked.Payload["blocked_by"].([]int); !ok || !reflect.DeepEqual(got, []int{7}) {
		t.Fatalf("blocked_by = %#v, want [7]", blocked.Payload["blocked_by"])
	}
}

func TestRunBatch_FailsTheRowEarlyWhenImplementedStateCannotBeRead(t *testing.T) {
	client := externalBlockerFixture(nil)
	client.lookupErr = errors.New("graphql down")

	status, log, _ := runExternallyBlockedLog(t, client, "")

	if status != "failure" || lastIssueEvent(log, "run.blocked") != nil {
		t.Fatalf("status = %q, blocked event = %+v, want a failure and no run.blocked", status, lastIssueEvent(log, "run.blocked"))
	}
	failure := lastIssueEvent(log, "run.finished")
	if failure == nil {
		t.Fatalf("no run.finished event in %+v, want the recheck blockers early failure", log.events)
	}
	if failure.Payload["error"] != "recheck blockers" || failure.Payload["early_failure"] != true || !strings.Contains(failure.Payload["error_message"].(string), "graphql down") {
		t.Fatalf("run.finished payload = %+v, want an early failure %q caused by the lookup error", failure.Payload, "recheck blockers")
	}
}
