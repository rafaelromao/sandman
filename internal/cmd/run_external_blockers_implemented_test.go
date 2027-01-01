package cmd

import (
	"context"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/github"
)

// implementedPlanningGitHub answers the Implemented lookup for the prepared
// execution scenarios: merged maps a Base branch to the issues implemented
// into it and the pull request that did so.
type implementedPlanningGitHub struct {
	*specDiscoveryGitHubClient
	merged    map[string]map[int]int
	lookupErr error

	lookupMu sync.Mutex
	lookups  []string
	// lookedUp is every issue number asked about, across all lookups.
	lookedUp []int
}

func (c *implementedPlanningGitHub) FindImplementingPRs(_ context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
	c.lookupMu.Lock()
	defer c.lookupMu.Unlock()
	c.lookups = append(c.lookups, base)
	c.lookedUp = append(c.lookedUp, issues...)
	if c.lookupErr != nil {
		return nil, c.lookupErr
	}
	found := map[int]github.ImplementingPR{}
	for _, issue := range issues {
		if number, ok := c.merged[base][issue]; ok {
			found[issue] = github.ImplementingPR{Number: number, BaseRefName: base}
		}
	}
	return found, nil
}

func (c *implementedPlanningGitHub) lookupBases() []string {
	c.lookupMu.Lock()
	defer c.lookupMu.Unlock()
	return slices.Clone(c.lookups)
}

func newImplementedBlockerGitHub(merged map[string]map[int]int) *implementedPlanningGitHub {
	return &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			9:  {Number: 9, State: "open", Title: "External blocker"},
			10: {Number: 10, State: "open", Title: "Dependent", BlockedBy: []int{9}},
			11: {Number: 11, State: "open", Title: "Independent"},
		}),
		merged: merged,
	}
}

func TestRun_ExternalBlockerImplementedIntoTheBaseBranchLetsTheDependentLaunch(t *testing.T) {
	gh := newImplementedBlockerGitHub(map[string]map[int]int{"main": {9: 90}})
	f := newPlanningRunnables(gh.specDiscoveryGitHubClient)
	ctx, done, log, _, errorLog := startPreparedExecution(t, gh, f, func(req batch.Request) {
		// Prepare released 9, but the launch still verifies it against the
		// Base branch of the Run itself.
		if !slices.Equal(req.Blocked[10], []int{9}) {
			t.Errorf("released external blocker was not carried to the launch recheck: %v", req.Blocked)
		}
	}, "10", "11")

	for range 2 {
		n := nextPlanningStart(t, ctx, done, f, log, errorLog)
		close(f.release[n])
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	assertPreparedEvents(t, log, map[int]string{10: "success", 11: "success"})
	if got, want := gh.lookupBases(), []string{"main", "main", "main"}; !slices.Equal(got, want) {
		t.Fatalf("Implemented lookups ran against %v, want selection, preparation and the launch recheck against main", got)
	}
}

func TestRun_ExternalBlockerIsJudgedAgainstTheBaseBranchFlag(t *testing.T) {
	// The configured base is main; the flag moves the batch onto release/1,
	// where the blocker was implemented.
	gh := newImplementedBlockerGitHub(map[string]map[int]int{"release/1": {9: 90}})
	f := newPlanningRunnables(gh.specDiscoveryGitHubClient)
	f.base = "release/1"
	ctx, done, log, _, errorLog := startPreparedExecution(t, gh, f, func(req batch.Request) {
		if req.BaseBranch != "release/1" {
			t.Errorf("request base = %q, want the flag's release/1", req.BaseBranch)
		}
		// The rows are cut from release/1, so the test remote needs it.
		if out, err := exec.Command("git", "push", "origin", "main:refs/heads/release/1").CombinedOutput(); err != nil {
			t.Errorf("publish release/1: %v: %s", err, out)
		}
	}, "10", "11", "--base-branch", "release/1")

	for range 2 {
		n := nextPlanningStart(t, ctx, done, f, log, errorLog)
		close(f.release[n])
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	assertPreparedEvents(t, log, map[int]string{10: "success", 11: "success"})
	if got, want := gh.lookupBases(), []string{"release/1", "release/1", "release/1"}; !slices.Equal(got, want) {
		t.Fatalf("Implemented lookups ran against %v, want selection, preparation and the launch recheck against the flag's base %v", got, want)
	}
}

func TestRun_ExternalBlockerImplementedOnlyIntoAnotherBaseStillBlocksWithTheSamePayload(t *testing.T) {
	gh := newImplementedBlockerGitHub(map[string]map[int]int{"release/1": {9: 90}})
	f := newPlanningRunnables(gh.specDiscoveryGitHubClient)
	ctx, done, log, _, errorLog := startPreparedExecution(t, gh, f, func(req batch.Request) {
		if !slices.Equal(req.Blocked[10], []int{9}) {
			t.Errorf("external blocker lost during preparation: %v", req.Blocked)
		}
	}, "10", "11")

	n := nextPlanningStart(t, ctx, done, f, log, errorLog)
	close(f.release[n])
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	assertPreparedEvents(t, log, map[int]string{10: "blocked", 11: "success"})
	rows, _ := log.Read()
	for _, e := range rows {
		if e.Type != "run.blocked" {
			continue
		}
		if got, ok := e.Payload["blocked_by"].([]int); !ok || !reflect.DeepEqual(got, []int{9}) {
			t.Fatalf("run.blocked blocked_by = %#v, want [9]", e.Payload["blocked_by"])
		}
	}
}

func TestRun_ExternalBlockerLostBeforeLaunch(t *testing.T) {
	gh := newImplementedBlockerGitHub(map[string]map[int]int{"main": {9: 90}})
	f := newPlanningRunnables(gh.specDiscoveryGitHubClient)
	ctx, done, log, _, errorLog := startPreparedExecution(t, gh, f, func(req batch.Request) {
		if !slices.Equal(req.Blocked[10], []int{9}) {
			t.Errorf("released external blocker was not carried to the launch recheck: %v", req.Blocked)
		}
		// The remote proof disappears after preparation, so the launch
		// recheck finds nothing implemented and must keep 10 blocked.
		gh.lookupMu.Lock()
		gh.merged = nil
		gh.lookupMu.Unlock()
	}, "10", "11")

	// Only the independent row can start; 10 stays blocked.
	n := nextPlanningStart(t, ctx, done, f, log, errorLog)
	close(f.release[n])
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	assertPreparedEvents(t, log, map[int]string{10: "blocked", 11: "success"})
	if got, want := gh.lookupBases(), []string{"main", "main", "main"}; !slices.Equal(got, want) {
		t.Fatalf("Implemented lookups ran against %v, want selection, preparation and the launch recheck against main", got)
	}
	rows, _ := log.Read()
	for _, e := range rows {
		if e.Type != "run.blocked" {
			continue
		}
		if got, ok := e.Payload["blocked_by"].([]int); !ok || !reflect.DeepEqual(got, []int{9}) {
			t.Fatalf("run.blocked blocked_by = %#v, want [9]", e.Payload["blocked_by"])
		}
	}
}

func TestRun_ImplementedStateThatCannotBeReadFailsTheCommandBeforeAnyAgentRunStarts(t *testing.T) {
	gh := newImplementedBlockerGitHub(nil)
	gh.lookupErr = context.DeadlineExceeded
	f := newPlanningRunnables(gh.specDiscoveryGitHubClient)
	ctx, done, _, _, _ := startPreparedExecution(t, gh, f, nil, "10", "11")

	select {
	case err := <-done:
		// Selection is the first stage to ask, so it is the one that fails; the
		// dependency resolution failure is covered by the Preparer's own tests.
		if err == nil || !strings.Contains(err.Error(), "check implemented work items") || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
			t.Fatalf("command error = %v, want the Implemented lookup failure", err)
		}
	case n := <-f.started:
		t.Fatalf("AgentRun #%d started although blockers could not be judged", n)
	case <-time.After(15 * time.Second):
		t.Fatal("command did not fail")
	case <-ctx.Done():
		t.Fatal("deadline before the command failed")
	}
}
