package cmd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/github"
)

// admissionOrigin is one way a work item reaches `sandman run`.
type admissionOrigin struct {
	name string
	args []string
	// search narrows the open-issue search the origin reads to the two
	// candidates, as a label, query or picker would.
	search bool
	picker bool
	// dependent is the row that reaches the candidates through a
	// Specification or a declared blocker, 0 when the candidates are selected
	// directly.
	dependent int
}

func admissionOrigins(continued int) []admissionOrigin {
	n := fmt.Sprint(continued)
	return []admissionOrigin{
		{name: "explicit numbers", args: []string{n, "45"}},
		{name: "unbounded range", args: []string{n + ":"}},
		{name: "label", args: []string{"--label", "bug"}, search: true},
		{name: "query", args: []string{"--query", "author:me"}, search: true},
		{name: "picker", search: true, picker: true},
		{name: "Specification discovery", args: []string{"10"}, dependent: 10},
		{name: "dependency expansion", args: []string{"--include-dependencies", "11"}, dependent: 11},
	}
}

// admissionGitHub seeds Specification #10 with children #candidate and #45,
// #11 blocked by both, and the two open candidates with the bug label.
// #candidate is Implemented into mergedInto; #45 is Implemented nowhere.
func admissionGitHub(candidate int, mergedInto string) *implementedPlanningGitHub {
	body := fmt.Sprintf("## Children\n\n- #%d\n- #45\n", candidate)
	return &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10:        {Number: 10, State: "open", Title: "Specification", Body: body},
			11:        {Number: 11, State: "open", Title: "Dependent", BlockedBy: []int{candidate, 45}},
			candidate: {Number: candidate, State: "open", Title: "Candidate", Labels: []string{"bug"}},
			45:        {Number: 45, State: "open", Title: "Todo", Labels: []string{"bug"}},
		}),
		merged: map[string]map[int]int{mergedInto: {candidate: 70}},
	}
}

func sortedIssues(issues []int) []int {
	sorted := slices.Clone(issues)
	slices.Sort(sorted)
	return sorted
}

// A fresh work item Implemented into the request Base is never admitted,
// whichever way it reaches the command, and #45 beside it always is. The
// request Base (the default branch here) is read once and every lookup uses
// it.
func TestRun_AFreshImplementedWorkItemIsAdmittedAlikeFromEveryOrigin(t *testing.T) {
	for _, origin := range admissionOrigins(44) {
		t.Run(origin.name, func(t *testing.T) {
			gh := admissionGitHub(44, "main")
			if origin.search {
				gh.searchIssuesResult = []github.Issue{{Number: 44, State: "open"}, {Number: 45, State: "open"}}
			}
			var picker IssuePicker
			if origin.picker {
				picker = &recordingIssuePicker{}
			}

			spy, stderr, err := runSelection(t, gh, picker, origin.args...)

			want := []int{45}
			if origin.dependent != 0 {
				want = sortedIssues([]int{origin.dependent, 45})
			}
			requireSelected(t, spy, stderr, err, want...)
			// The satisfied #44 is released, not run: it stays among the
			// external blockers only for the live recheck at launch.
			if origin.dependent != 0 {
				if !slices.Equal(spy.req.Dependencies[origin.dependent], []int{45}) || !slices.Equal(spy.req.Blocked[origin.dependent], []int{44}) {
					t.Fatalf("deps=%v external=%v, want #%d gated in-batch on #45 and rechecking #44", spy.req.Dependencies, spy.req.Blocked, origin.dependent)
				}
			}
			skip := "Issue #44 is implemented (PR #70 merged into main), skipping"
			if wantSkip := origin.dependent != 11; strings.Contains(stderr, skip) != wantSkip {
				t.Fatalf("stderr = %q, want the skip message = %v", stderr, wantSkip)
			}
			for _, base := range gh.lookupBases() {
				if base != "main" {
					t.Fatalf("lookup bases = %v, want only the request Base", gh.lookupBases())
				}
			}
			if gh.defaultBranchCalls != 1 || spy.req.BaseBranch != "main" {
				t.Fatalf("default reads = %d, request Base = %q, want one read naming main", gh.defaultBranchCalls, spy.req.BaseBranch)
			}
		})
	}
}

// A continued work item Implemented into its own saved Base needs no Run,
// whichever way it reaches the command. It still does not satisfy a dependent
// that executes on another Base: that dependent stays blocked instead of being
// released or running beside it.
func TestRun_AContinuedImplementedWorkItemIsAdmittedAlikeFromEveryOrigin(t *testing.T) {
	for _, origin := range admissionOrigins(42) {
		t.Run(origin.name, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
			gh := admissionGitHub(42, "main")
			gh.defaultBranchErr = errors.New("the default branch must not be read")
			if origin.search {
				gh.searchIssuesResult = []github.Issue{{Number: 42, State: "open"}, {Number: 45, State: "open"}}
			}
			f.deps.GitHubClient = gh
			if origin.picker {
				f.deps.IsTTY = func() bool { return true }
				f.deps.IssuePicker = &recordingIssuePicker{}
			}

			out, err := f.run(t, append([]string{"--continue"}, origin.args...)...)

			if err != nil || !f.spy.called || slices.Contains(f.spy.req.Issues, 42) || !slices.Contains(f.spy.req.Issues, 45) {
				t.Fatalf("err=%v called=%v issues=%v output=%s, want #45 without #42", err, f.spy.called, f.spy.req.Issues, out)
			}
			if f.spy.req.BaseBranch != "develop" {
				t.Fatalf("request Base = %q, want develop", f.spy.req.BaseBranch)
			}
			skip := "Issue #42 is implemented (PR #70 merged into main), skipping"
			if wantSkip := origin.dependent != 11; strings.Contains(out, skip) != wantSkip {
				t.Fatalf("output = %q, want the skip message = %v", out, wantSkip)
			}
			if origin.dependent != 0 && !slices.Equal(f.spy.req.Blocked[origin.dependent], []int{42}) {
				t.Fatalf("blocked = %v, want #%d blocked by #42, which is not Implemented into develop", f.spy.req.Blocked, origin.dependent)
			}
		})
	}
}

// Round-6 finding 1: a blocker --include-dependencies adds is judged on the
// Base it would execute on. #42 is promoted (its worktree is detached), so it
// runs on the request Base, develop, where it is not Implemented: it needs its
// own Run even though its saved Base, main, already has it.
func TestRun_ContinueIncludeDependenciesJudgesAPromotedBlockerOnTheRequestBase(t *testing.T) {
	for _, tc := range []struct {
		mergedInto string
		wantAdded  bool
	}{
		{mergedInto: "main", wantAdded: true},
		{mergedInto: "develop", wantAdded: false},
	} {
		t.Run("Implemented into "+tc.mergedInto, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
			worktree := filepath.Dir(filepath.Dir(f.taskPath))
			if out, err := exec.Command("git", "-C", worktree, "switch", "--detach").CombinedOutput(); err != nil {
				t.Fatalf("detach fixture worktree: %v: %s", err, out)
			}
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
					42: {Number: 42, State: "open", Title: "Blocker"},
					43: {Number: 43, State: "open", Title: "Dependent", BlockedBy: []int{42}},
				}),
				merged: map[string]map[int]int{tc.mergedInto: {42: 70}},
			}
			gh.defaultBranchErr = errors.New("the default branch must not be read")
			f.deps.GitHubClient = gh

			out, err := f.run(t, "--continue", "--include-dependencies", "43")

			if err != nil || !f.spy.called || f.spy.req.BaseBranch != "develop" {
				t.Fatalf("err=%v called=%v base=%q output=%s", err, f.spy.called, f.spy.req.BaseBranch, out)
			}
			if slices.Contains(gh.lookupBases(), "main") {
				t.Fatalf("lookup bases = %v, want none on the promoted row's saved Base", gh.lookupBases())
			}
			if !tc.wantAdded {
				// Released for #43, so only the live recheck at launch reads it.
				if !slices.Equal(f.spy.req.Issues, []int{43}) || !slices.Equal(f.spy.req.Blocked[43], []int{42}) {
					t.Fatalf("issues=%v external=%v, want #42 satisfied for #43 and left out", f.spy.req.Issues, f.spy.req.Blocked)
				}
				return
			}
			if !slices.Equal(f.spy.req.Issues, []int{42, 43}) || !slices.Equal(f.spy.req.Dependencies[43], []int{42}) || len(f.spy.req.Blocked[43]) != 0 {
				t.Fatalf("issues=%v deps=%v, want #42 added before #43", f.spy.req.Issues, f.spy.req.Dependencies)
			}
			if f.spy.req.Mode[42] != batch.ModeOverride || f.spy.req.BaseBranches[42] != "develop" {
				t.Fatalf("mode=%v row base=%q, want #42 promoted on develop", f.spy.req.Mode[42], f.spy.req.BaseBranches[42])
			}
		})
	}
}

// staleChildGitHub answers the first read of #50 with the open state discovery
// saw, and every later read with its closed state. The open-issue search is
// unavailable, so closure is confirmed by the live read. An Implemented lookup
// that asks about #50 fails.
type staleChildGitHub struct {
	*implementedPlanningGitHub
	reads int
}

func (c *staleChildGitHub) FetchIssue(ctx context.Context, number int) (*github.Issue, error) {
	issue, err := c.implementedPlanningGitHub.FetchIssue(ctx, number)
	if err != nil || number != 50 {
		return issue, err
	}
	c.reads++
	state := "closed"
	if c.reads == 1 {
		state = "open"
	}
	copy := *issue
	copy.State = state
	return &copy, nil
}

func (c *staleChildGitHub) SearchIssues(ctx context.Context, query string) ([]github.Issue, error) {
	if query == "is:open" {
		return nil, errors.New("search unavailable")
	}
	return c.implementedPlanningGitHub.SearchIssues(ctx, query)
}

func (c *staleChildGitHub) FindImplementingPRs(ctx context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
	if slices.Contains(issues, 50) {
		return nil, errors.New("the lookup of #50 must not be needed")
	}
	return c.implementedPlanningGitHub.FindImplementingPRs(ctx, base, issues)
}

// Round-6 finding 2: a closure confirmed while expanding a Specification is
// the Parent gate's evidence too, even though the discovery snapshot still
// reads the child as open.
func TestRun_AChildConfirmedClosedDuringExpansionDoesNotBlockItsParent(t *testing.T) {
	gh := &staleChildGitHub{implementedPlanningGitHub: &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #50\n"},
			50: {Number: 50, State: "open", Title: "Child"},
		}),
	}}

	spy, stderr, err := runSelection(t, gh, nil, "10")

	requireSelected(t, spy, stderr, err, 10)
	if len(spy.req.Dependencies[10]) != 0 || len(spy.req.Blocked[10]) != 0 {
		t.Fatalf("deps=%v blocked=%v, want the Parent runnable", spy.req.Dependencies, spy.req.Blocked)
	}
	if !strings.Contains(stderr, "Issue #50 is closed, skipping") {
		t.Fatalf("stderr = %q, want the closed child reported", stderr)
	}
	if gh.reads < 2 {
		t.Fatalf("#50 read %d times, want the stale discovery read and the live confirmation", gh.reads)
	}
}

// --base-branch moves a continued row to that Base, so its admission is judged
// there too.
func TestRun_ContinueBaseBranchFlagJudgesAContinuedRowOnTheFlag(t *testing.T) {
	for _, tc := range []struct {
		mergedInto string
		wantRun    bool
	}{
		{mergedInto: "develop", wantRun: false},
		{mergedInto: "main", wantRun: true},
	} {
		t.Run("Implemented into "+tc.mergedInto, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{42: {Number: 42, State: "open"}}),
				merged:                    map[string]map[int]int{tc.mergedInto: {42: 70}},
			}
			f.deps.GitHubClient = gh

			out, err := f.run(t, "--continue", "--base-branch", "develop", "42")

			if got := gh.lookupBases(); !slices.Equal(got, []string{"develop"}) {
				t.Fatalf("lookup bases = %v, want one on the flag's Base; output=%s", got, out)
			}
			if !tc.wantRun {
				if !errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called || !strings.Contains(out, "merged into develop") {
					t.Fatalf("err=%v called=%v output=%s, want #42 skipped on develop", err, f.spy.called, out)
				}
				return
			}
			if err != nil || !f.spy.called || f.spy.req.Mode[42] != batch.ModeContinue || f.spy.req.BaseBranches[42] != "develop" {
				t.Fatalf("err=%v called=%v mode=%v row base=%q output=%s, want #42 continued on develop", err, f.spy.called, f.spy.req.Mode[42], f.spy.req.BaseBranches[42], out)
			}
		})
	}
}

// Classification is read-only and happens before launch, so a preserved
// worktree can change in between. Launch holds a continued row to what
// selection decided: it fails instead of quietly promoting the row onto
// another Base than the one it was admitted for.
func TestRunAdmission_LaunchFailsWhenAContinuedWorktreeChangedAfterSelection(t *testing.T) {
	f := newCompactFixture(t, nil)
	log := f.deps.EventLog.(*fakeEventLog)
	worktree := filepath.Dir(filepath.Dir(f.taskPath))
	admission := newRunAdmission(f.deps.GitHubClient, &strings.Builder{}, "", "develop", true, log.events, nil, f.deps.RepoRoot, filepath.Dir(worktree))

	candidate, err := admission.ClassifyCandidate(context.Background(), 42)
	if err != nil || candidate.Base != "main" || candidate.Continuation {
		t.Fatalf("ClassifyCandidate(42) = %+v, %v, want a continued row on its saved Base", candidate, err)
	}
	if out, err := exec.Command("git", "-C", worktree, "switch", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("detach fixture worktree: %v: %s", err, out)
	}

	_, err = admission.routeContinuation(42)

	if err == nil || !strings.Contains(err.Error(), "changed after selection") {
		t.Fatalf("routeContinuation(42) error = %v, want the changed worktree refused", err)
	}
}

// The picker offers rows judged against the Base a fresh request would use,
// but the request Base follows what is picked: a lone promoted row keeps its
// saved Base. The picked row is judged again there before it is admitted.
func TestRun_ContinuePickerJudgesPickedRowsAgainOnThePinnedBase(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	worktree := filepath.Dir(filepath.Dir(f.taskPath))
	if out, err := exec.Command("git", "-C", worktree, "switch", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("detach fixture worktree: %v: %s", err, out)
	}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{42: {Number: 42, State: "open"}}),
		merged:                    map[string]map[int]int{"main": {42: 70}},
	}
	gh.defaultBranchErr = errors.New("the default branch must not be read")
	f.deps.GitHubClient = gh
	picker := &recordingIssuePicker{}
	f.deps.IsTTY = func() bool { return true }
	f.deps.IssuePicker = picker

	out, err := f.run(t, "--continue")

	if !slices.Equal(picker.offered, []int{42}) || !slices.Equal(gh.lookupBases(), []string{"develop", "main"}) {
		t.Fatalf("offered %v after lookups on %v, want #42 offered on develop and judged again on main", picker.offered, gh.lookupBases())
	}
	if err == nil || !strings.Contains(err.Error(), "no issues selected") || f.spy.called ||
		!strings.Contains(out, "Issue #42 is implemented (PR #70 merged into main), skipping") {
		t.Fatalf("err=%v called=%v output=%s, want #42 skipped on main", err, f.spy.called, out)
	}
}

// openSearchOf answers the closure filter's is:open search with the given
// open issues.
func openSearchOf(open ...int) func(context.Context, string) ([]github.Issue, error) {
	return func(context.Context, string) ([]github.Issue, error) {
		issues := make([]github.Issue, 0, len(open))
		for _, number := range open {
			issues = append(issues, github.Issue{Number: number, State: "open"})
		}
		return issues, nil
	}
}

func noFetch(t *testing.T) func(context.Context, int) (*github.Issue, error) {
	t.Helper()
	return func(_ context.Context, number int) (*github.Issue, error) {
		t.Errorf("unexpected per-issue fetch of #%d", number)
		return nil, nil
	}
}

// selectionAdmission is a fresh (not --continue) admission on gh, the way
// explicit numbers are admitted: closure first, then the Implemented lookup on
// the request Base.
func selectionAdmission(gh github.Client, warnings *strings.Builder) *runAdmission {
	return newRunAdmission(gh, warnings, "", "", false, nil, nil, "", "")
}

func TestRunAdmission_ClosedCandidatesKeepTheirMessageAndNeverReachTheLookup(t *testing.T) {
	// #41 is closed (and has a merged pull request), #42 is open and
	// Implemented, #43 is open.
	gh := newSatisfiedSelectionGitHub()
	gh.merged["main"][41] = 60
	var warnings strings.Builder
	admission := selectionAdmission(gh, &warnings)

	open, err := admission.filterClosed(context.Background(), []int{41, 42, 43}, openSearchOf(42, 43), noFetch(t))
	if err != nil {
		t.Fatal(err)
	}
	admission.pin(open)
	kept, skipped, err := admission.admit(context.Background(), open)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(kept, []int{43}) || skipped != 1 {
		t.Fatalf("kept %v skipped %d, want [43] and one skip", kept, skipped)
	}
	if want := "Issue #41 is closed, skipping\nIssue #42 is implemented (PR #70 merged into main), skipping\n"; warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
	if !slices.Equal(gh.lookedUp, []int{42, 43}) || !slices.Equal(gh.lookupBases(), []string{"main"}) {
		t.Fatalf("looked up %v on %v, want only the open #42 and #43 in one lookup on main", gh.lookedUp, gh.lookupBases())
	}
	for _, number := range []int{41, 42} {
		if _, ok := admission.excluded[number]; !ok {
			t.Fatalf("excluded = %v, want #%d remembered so expansion never re-adds it", admission.excluded, number)
		}
	}
}

func TestRunAdmission_AnAllClosedSelectionNeedsNoLookupAndNoDefaultBranch(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	var warnings strings.Builder

	_, err := selectionAdmission(gh, &warnings).filterClosed(context.Background(), []int{42}, openSearchOf(), noFetch(t))

	if !errors.Is(err, batch.ErrAllExplicitClosed) || len(gh.lookupBases()) != 0 || gh.defaultBranchCalls != 0 {
		t.Fatalf("err = %v with lookups %v and %d default reads, want the all-closed refusal and neither", err, gh.lookupBases(), gh.defaultBranchCalls)
	}
	if want := "Issue #42 is closed, skipping\n"; warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
}

func TestRunAdmission_TheClosureFilterFallsBackToLiveReadsWhenTheSearchFails(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	search := func(context.Context, string) ([]github.Issue, error) { return nil, errors.New("search down") }
	fetch := func(_ context.Context, number int) (*github.Issue, error) {
		return &github.Issue{Number: number, State: "open"}, nil
	}
	admission := selectionAdmission(gh, &strings.Builder{})

	open, err := admission.filterClosed(context.Background(), []int{42, 43}, search, fetch)
	if err != nil {
		t.Fatal(err)
	}
	admission.pin(open)
	kept, _, err := admission.admit(context.Background(), open)

	if err != nil || !slices.Equal(kept, []int{43}) {
		t.Fatalf("kept %v, err %v, want [43]", kept, err)
	}
}

func TestRunAdmission_AnUnreadableImplementedStateFailsTheSelection(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	gh.lookupErr = errors.New("graphql down")
	admission := selectionAdmission(gh, &strings.Builder{})
	admission.pin([]int{42, 43})

	kept, _, err := admission.admit(context.Background(), []int{42, 43})

	if err == nil || !strings.Contains(err.Error(), "graphql down") || errors.Is(err, batch.ErrAllExplicitClosed) || len(kept) != 0 {
		t.Fatalf("admit() = %v, %v, want an error naming the cause and no selection", kept, err)
	}
}

// The request Base is decided only from a settled selection; asking for it
// earlier is a programming error, not a guess.
func TestRunAdmission_TheRequestBaseWaitsForTheSelection(t *testing.T) {
	admission := selectionAdmission(newSatisfiedSelectionGitHub(), &strings.Builder{})

	if _, err := admission.requestBase(context.Background()); err == nil {
		t.Fatal("requestBase() before pin succeeded, want an error")
	}
}
