package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// GitHub closes an issue when its closing pull request merges, so a Run that
// is continued after the merge sees a closed issue. The merge still has to be
// verified against the saved Base branch by the Run lifecycle, which the closed
// filter must not pre-empt.
func TestRun_Continue_RoutesAMergedPullRequestOfAnAutoClosedIssueToTheLifecycle(t *testing.T) {
	for _, issueState := range []string{"open", "closed"} {
		t.Run("issue "+issueState, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.GitHubClient = &fakeGitHubClient{
				issues: map[int]*github.Issue{42: {Number: 42, State: issueState}},
				prs: map[string]*github.PR{"42-fix-bug": {
					Number: 9, State: "MERGED", Merged: true, Body: "Closes #42",
					HeadRefName: "42-fix-bug", BaseRefName: "main",
				}},
			}

			if _, err := f.run(t, "--continue", "42"); err != nil {
				t.Fatalf("run --continue 42: %v", err)
			}

			if !f.spy.called || len(f.spy.req.Issues) != 1 || f.spy.req.Issues[0] != 42 {
				t.Fatalf("batch ran = %t with issues %v, want the lifecycle to receive #42", f.spy.called, f.spy.req.Issues)
			}
			if got := f.spy.req.Mode[42]; got != batch.ModeContinue {
				t.Fatalf("mode = %v, want continue", got)
			}
			if got := f.spy.req.BaseBranches[42]; got != "main" {
				t.Fatalf("saved Base = %q, want main", got)
			}
		})
	}
}

// The merged continuation must not depend on the rest of the selection: when
// every other explicit issue is closed, the closed filter reports a fully
// closed selection, which must not drop the merged continuation.
func TestRun_Continue_KeepsAMergedContinuationWhenEveryOtherSelectedIssueIsClosed(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.GitHubClient = &fakeGitHubClient{
		issues: map[int]*github.Issue{
			42: {Number: 42, State: "closed"},
			43: {Number: 43, State: "closed"},
		},
		prs: map[string]*github.PR{"42-fix-bug": {
			Number: 9, State: "MERGED", Merged: true, Body: "Closes #42",
			HeadRefName: "42-fix-bug", BaseRefName: "main",
		}},
	}

	if _, err := f.run(t, "--continue", "42", "43"); err != nil {
		t.Fatalf("run --continue 42 43: %v", err)
	}

	if !f.spy.called || len(f.spy.req.Issues) != 1 || f.spy.req.Issues[0] != 42 {
		t.Fatalf("batch ran = %t with issues %v, want only the merged continuation #42", f.spy.called, f.spy.req.Issues)
	}
	if got := f.spy.req.Mode[42]; got != batch.ModeContinue {
		t.Fatalf("mode = %v, want continue", got)
	}
}

// Only a merged pull request earns the exemption: a closed issue with no
// merged pull request is still skipped as closed.
func TestRun_Continue_StillSkipsAClosedIssueWithoutAMergedPullRequest(t *testing.T) {
	for name, prs := range map[string]map[string]*github.PR{
		"no pull request":       {},
		"open pull request":     {"42-fix-bug": {Number: 9, State: "OPEN", HeadRefName: "42-fix-bug", BaseRefName: "main"}},
		"closed pull request":   {"42-fix-bug": {Number: 9, State: "CLOSED", HeadRefName: "42-fix-bug", BaseRefName: "main"}},
		"merged other branch":   {"43-other": {Number: 9, State: "MERGED", Merged: true, Body: "Closes #42", HeadRefName: "43-other", BaseRefName: "main"}},
		"unknown PR lookup nil": {"42-fix-bug": nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.GitHubClient = &fakeGitHubClient{issues: map[int]*github.Issue{42: {Number: 42, State: "closed"}}, prs: prs}

			_, err := f.run(t, "--continue", "42")

			if !errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called {
				t.Fatalf("err = %v, batch ran = %t, want the closed issue to be skipped", err, f.spy.called)
			}
		})
	}
}

// A closed issue whose preserved worktree is gone cannot continue, so it keeps
// today's closed handling instead of reaching the lifecycle or a launch.
func TestRun_Continue_StillSkipsAClosedMergedIssueWithoutAPreservedWorktree(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.GitHubClient = &fakeGitHubClient{
		issues: map[int]*github.Issue{42: {Number: 42, State: "closed"}},
		prs: map[string]*github.PR{"42-fix-bug": {
			Number: 9, State: "MERGED", Merged: true, Body: "Closes #42", HeadRefName: "42-fix-bug", BaseRefName: "main",
		}},
	}
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(f.taskPath))); err != nil {
		t.Fatal(err)
	}

	_, err := f.run(t, "--continue", "42")

	if !errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called {
		t.Fatalf("err = %v, batch ran = %t, want the closed issue to be skipped", err, f.spy.called)
	}
}

// A failed pull request lookup must not silently turn a merged Run back into a
// skipped closed issue.
func TestRun_Continue_ReportsAFailedMergedPullRequestLookupForAClosedIssue(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.GitHubClient = &failingFindPRClient{
		fakeGitHubClient: &fakeGitHubClient{issues: map[int]*github.Issue{42: {Number: 42, State: "closed"}}, prs: map[string]*github.PR{}},
		err:              errors.New("gh unavailable"),
	}

	_, err := f.run(t, "--continue", "42")

	if err == nil || !strings.Contains(err.Error(), "gh unavailable") || errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called {
		t.Fatalf("err = %v, batch ran = %t, want the lookup failure reported", err, f.spy.called)
	}
}

type failingFindPRClient struct {
	*fakeGitHubClient
	err error
}

func (c *failingFindPRClient) FindPRByBranch(_ context.Context, _ string) (*github.PR, error) {
	return nil, c.err
}

// Merged continuations retain their saved Base; fresh rows use the configured Base.
func TestRun_Continue_KeepsAMergedContinuationBesideAnImplementedIssueAndJudgesItAgainstTheConfiguredBranch(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			42: {Number: 42, State: "closed"},
			43: {Number: 43, State: "open", Title: "Implemented"},
		}),
		merged: map[string]map[int]int{"main": {42: 9, 43: 70}, "develop": {43: 71}},
	}
	gh.prs = map[string]*github.PR{"42-fix-bug": {
		Number: 9, State: "MERGED", Merged: true, Body: "Closes #42",
		HeadRefName: "42-fix-bug", BaseRefName: "main",
	}}
	f.deps.GitHubClient = gh

	out, err := f.run(t, "--continue", "42", "43")

	if err != nil || !f.spy.called || len(f.spy.req.Issues) != 1 || f.spy.req.Issues[0] != 42 {
		t.Fatalf("err = %v, batch ran = %t with issues %v, want only the merged continuation #42\n%s", err, f.spy.called, f.spy.req.Issues, out)
	}
	if !strings.Contains(out, "Issue #43 is implemented (PR #71 merged into develop), skipping") {
		t.Fatalf("output = %q, want #43 skipped as Implemented into the configured branch", out)
	}
	if !slices.Equal(gh.lookedUp, []int{43}) || !slices.Equal(gh.lookupBases(), []string{"develop"}) {
		t.Fatalf("looked up %v against %v, want only #43 against develop", gh.lookedUp, gh.lookupBases())
	}
}

func TestRun_Continue_PromotedRowsUseConfiguredBaseForSelection(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			43: {Number: 43, State: "open"}, 44: {Number: 44, State: "open"},
		}),
		merged: map[string]map[int]int{"main": {43: 70}, "develop": {44: 71}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "43", "44")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{43}) || f.spy.req.BaseBranch != "develop" {
		t.Fatalf("err=%v called=%v issues=%v base=%q output=%s", err, f.spy.called, f.spy.req.Issues, f.spy.req.BaseBranch, out)
	}
}

func TestRun_Continue_UsesSavedBaseForSelectionAndDependencies(t *testing.T) {
	for _, include := range []bool{false, true} {
		t.Run(fmt.Sprint("include-dependencies=", include), func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
					42: {Number: 42, State: "open", BlockedBy: []int{50}},
					50: {Number: 50, State: "open"},
				}),
				merged: map[string]map[int]int{"develop": {42: 71}, "main": {50: 72}},
			}
			f.deps.GitHubClient = gh
			args := []string{"--continue", "42"}
			if include {
				args = append(args, "--include-dependencies")
			}
			out, err := f.run(t, args...)
			if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{42}) || f.spy.req.BaseBranches[42] != "main" {
				t.Fatalf("err=%v called=%v issues=%v bases=%v output=%s", err, f.spy.called, f.spy.req.Issues, f.spy.req.BaseBranches, out)
			}
			if slices.Contains(gh.lookupBases(), "develop") {
				t.Fatalf("lookups used configured rather than saved Base: %v", gh.lookupBases())
			}
		})
	}
}

func TestRun_Continue_LabelKeepsMergedContinuation(t *testing.T) {
	f := newCompactFixture(t, nil)
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			42: {Number: 42, State: "open", Labels: []string{"bug"}},
		}),
		merged: map[string]map[int]int{"main": {42: 9}},
	}
	gh.prs = map[string]*github.PR{"42-fix-bug": {
		Number: 9, State: "MERGED", Merged: true, Body: "Closes #42", HeadRefName: "42-fix-bug", BaseRefName: "main",
	}}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "--label", "bug")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{42}) || f.spy.req.Mode[42] != batch.ModeContinue {
		t.Fatalf("err=%v called=%v issues=%v output=%s", err, f.spy.called, f.spy.req.Issues, out)
	}
}

func TestRun_Continue_MergedContinuationInPickerAndRange(t *testing.T) {
	for _, args := range [][]string{{}, {"42:"}, {"--query", "author:me"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			f := newCompactFixture(t, nil)
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
					42: {Number: 42, State: "open"},
				}),
				merged: map[string]map[int]int{"main": {42: 9}},
			}
			gh.prs = map[string]*github.PR{"42-fix-bug": {
				Number: 9, State: "MERGED", Merged: true, Body: "Closes #42", HeadRefName: "42-fix-bug", BaseRefName: "main",
			}}
			gh.searchIssuesResult = []github.Issue{{Number: 42, State: "open"}}
			f.deps.GitHubClient = gh
			f.deps.IsTTY = func() bool { return true }
			f.deps.IssuePicker = &recordingIssuePicker{}
			out, err := f.run(t, append([]string{"--continue"}, args...)...)
			if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{42}) || f.spy.req.Mode[42] != batch.ModeContinue {
				t.Fatalf("err=%v called=%v issues=%v output=%s", err, f.spy.called, f.spy.req.Issues, out)
			}
		})
	}
}

func TestRun_Continue_GroupsSelectionByEffectiveBase(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			42: {Number: 42, State: "open"}, 43: {Number: 43, State: "open"},
			44: {Number: 44, State: "open"},
		}),
		merged: map[string]map[int]int{"develop": {44: 71}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "42", "43", "44")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{42, 43}) {
		t.Fatalf("err=%v issues=%v output=%s", err, f.spy.req.Issues, out)
	}
	if got := gh.lookupBases(); !slices.Equal(got, []string{"main", "develop"}) {
		t.Fatalf("lookup bases = %v, want one grouped lookup per base", got)
	}
}

func TestRun_ContinueInvalidSelectionDoesNotRewriteUnrelatedWorktree(t *testing.T) {
	f := newCompactFixture(t, nil)
	worktree := filepath.Dir(filepath.Dir(f.taskPath))
	gitPath := filepath.Join(worktree, ".git")
	content, err := os.ReadFile(gitPath)
	if err != nil {
		t.Fatal(err)
	}
	containerPointer := strings.Replace(string(content), f.deps.RepoRoot, "/workspace", 1)
	if containerPointer == string(content) {
		t.Fatalf("fixture pointer %q does not contain repo root", content)
	}
	if err := os.WriteFile(gitPath, []byte(containerPointer), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = f.run(t, "--continue", "invalid-number")
	if err == nil {
		t.Fatal("invalid selection unexpectedly succeeded")
	}
	got, err := os.ReadFile(gitPath)
	if err != nil || string(got) != containerPointer {
		t.Fatalf("unrelated worktree pointer changed: %q, err=%v", got, err)
	}
}

// A row --continue promotes to --override executes on the request Base, and is
// judged Implemented against that same Base. The request Base keeps main's
// precedence (#3068): with no --base-branch, a selection whose every row
// carries a saved Base from its earlier Run stays on that Base without reading
// the default branch; a selection with a fresh row uses git.base_branch. These
// cases replace two earlier tests of this pull request that judged a single
// promoted row on git.base_branch while launch executed it on its saved Base.
func TestRun_ContinuePromotedRowIsJudgedOnTheBaseItExecutesOn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withFresh   bool
		mergedInto  string
		wantBase    string
		wantSkipped bool
	}{
		{name: "alone, Implemented into another Base", mergedInto: "develop", wantBase: "main"},
		{name: "alone, Implemented into its saved Base", mergedInto: "main", wantBase: "main", wantSkipped: true},
		{name: "beside a fresh row, Implemented into another Base", withFresh: true, mergedInto: "main", wantBase: "develop"},
		{name: "beside a fresh row, Implemented into the request Base", withFresh: true, mergedInto: "develop", wantBase: "develop", wantSkipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
			worktree := filepath.Dir(filepath.Dir(f.taskPath))
			if out, err := exec.Command("git", "-C", worktree, "switch", "--detach").CombinedOutput(); err != nil {
				t.Fatalf("detach fixture worktree: %v: %s", err, out)
			}
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
					42: {Number: 42, State: "open"}, 43: {Number: 43, State: "open"},
				}),
				merged: map[string]map[int]int{tc.mergedInto: {42: 70}},
			}
			gh.defaultBranchErr = errors.New("the default branch must not be read")
			f.deps.GitHubClient = gh
			args := []string{"--continue", "42"}
			if tc.withFresh {
				args = append(args, "43")
			}

			out, err := f.run(t, args...)

			skipMessage := "Issue #42 is implemented (PR #70 merged into " + tc.mergedInto + "), skipping"
			if got := gh.lookupBases(); !slices.Equal(got, []string{tc.wantBase}) {
				t.Fatalf("lookup bases = %v, want one lookup on %q; output=%s", got, tc.wantBase, out)
			}
			if tc.wantSkipped && !tc.withFresh {
				if !errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called || !strings.Contains(out, skipMessage) {
					t.Fatalf("err=%v called=%v output=%s, want #42 skipped and the all-satisfied refusal", err, f.spy.called, out)
				}
				return
			}
			if err != nil || !f.spy.called || f.spy.req.BaseBranch != tc.wantBase {
				t.Fatalf("err=%v called=%v base=%q output=%s, want a launch on %q", err, f.spy.called, f.spy.req.BaseBranch, out, tc.wantBase)
			}
			if got := slices.Contains(f.spy.req.Issues, 42); got == tc.wantSkipped || strings.Contains(out, skipMessage) != tc.wantSkipped {
				t.Fatalf("issues=%v output=%s, want #42 skipped = %v", f.spy.req.Issues, out, tc.wantSkipped)
			}
			if !tc.wantSkipped && (f.spy.req.Mode[42] != batch.ModeOverride || f.spy.req.BaseBranches[42] != tc.wantBase) {
				t.Fatalf("mode=%v row base=%q, want #42 promoted on %q, the Base it was judged on", f.spy.req.Mode[42], f.spy.req.BaseBranches[42], tc.wantBase)
			}
		})
	}
}

func TestRun_ContinuePromotedRowBesideFreshUsesSameBaseForSelectionAndLaunch(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	worktree := filepath.Dir(filepath.Dir(f.taskPath))
	if out, err := exec.Command("git", "-C", worktree, "switch", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("detach fixture worktree: %v: %s", err, out)
	}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			42: {Number: 42, State: "open"}, 43: {Number: 43, State: "open"},
		}),
		merged: map[string]map[int]int{"develop": {42: 71}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "42", "43")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{43}) ||
		!strings.Contains(out, "Issue #42 is implemented (PR #71 merged into develop), skipping") {
		t.Fatalf("err=%v called=%v issues=%v output=%s", err, f.spy.called, f.spy.req.Issues, out)
	}
}

func TestRun_ContinueDoesNotReaddSkippedBlockerOnAnotherBase(t *testing.T) {
	f := newCompactFixture(t, nil)
	f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			42: {Number: 42, State: "open", BlockedBy: []int{50}},
			50: {Number: 50, State: "open"},
		}),
		merged: map[string]map[int]int{"develop": {50: 70}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "--include-dependencies", "42", "50")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{42}) || !slices.Equal(f.spy.req.Blocked[42], []int{50}) {
		t.Fatalf("err=%v called=%v issues=%v blocked=%v output=%s", err, f.spy.called, f.spy.req.Issues, f.spy.req.Blocked, out)
	}
}

func TestRun_ContinueDiscoversMergedContinuation(t *testing.T) {
	f := newCompactFixture(t, nil)
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #42\n- #50\n"},
			42: {Number: 42, State: "open", Title: "Continued child"},
			50: {Number: 50, State: "open", Title: "Other child"},
		}),
		merged: map[string]map[int]int{"main": {42: 9, 50: 70}},
	}
	gh.prs = map[string]*github.PR{"42-fix-bug": {
		Number: 9, State: "MERGED", Merged: true, Body: "Closes #42", HeadRefName: "42-fix-bug", BaseRefName: "main",
	}}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--continue", "10")
	if err != nil || !f.spy.called || !slices.Contains(f.spy.req.Issues, 42) || slices.Contains(f.spy.req.Issues, 50) || !slices.Contains(f.spy.req.Dependencies[10], 42) || f.spy.req.Mode[42] != batch.ModeContinue {
		t.Fatalf("err=%v called=%v issues=%v deps=%v modes=%v output=%s", err, f.spy.called, f.spy.req.Issues, f.spy.req.Dependencies, f.spy.req.Mode, out)
	}
}

// A child Implemented only into another Base never releases a Specification
// continued on main. Where the child goes depends on how it would run:
//
//   - without an earlier Run it executes on the request Base, which the
//     selection (#42, saved on main) pins to main before discovery, so it joins
//     the batch and gates its Parent there. Earlier, this pull request judged it
//     on git.base_branch, which launch did not use for it;
//   - continued on develop, where it is Implemented, it needs no Run, and the
//     Parent stays blocked on main.
func TestRun_ContinueSpecificationDoesNotReleaseChildMergedIntoAnotherBase(t *testing.T) {
	for _, childContinued := range []bool{false, true} {
		t.Run(fmt.Sprint("child continued=", childContinued), func(t *testing.T) {
			f := newCompactFixture(t, nil)
			f.deps.ConfigStore.(*fakeStore).config.Git.BaseBranch = "develop"
			if childContinued {
				worktreeBase := filepath.Dir(filepath.Dir(filepath.Dir(f.taskPath)))
				addRegisteredContinuationWorktree(t, f.deps.RepoRoot, worktreeBase, "50-child")
				log := f.deps.EventLog.(*fakeEventLog)
				log.events = append(log.events, events.Event{Type: "run.started", RunID: "260101000000-abcd-50", Issue: 50, Payload: map[string]any{"branch": "50-child", "base_branch": "develop", "agent": "opencode"}})
			}
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
					42: {Number: 42, State: "open", Title: "Specification", Body: "## Children\n\n- #50\n"},
					50: {Number: 50, State: "open", Title: "Child"},
				}),
				merged: map[string]map[int]int{"develop": {50: 70}},
			}
			gh.defaultBranchErr = errors.New("the default branch must not be read")
			f.deps.GitHubClient = gh

			out, err := f.run(t, "--continue", "42")

			if err != nil || !f.spy.called || f.spy.req.BaseBranch != "main" || f.spy.req.BaseBranches[42] != "main" {
				t.Fatalf("err=%v called=%v base=%q bases=%v output=%s", err, f.spy.called, f.spy.req.BaseBranch, f.spy.req.BaseBranches, out)
			}
			if !childContinued {
				if !slices.Equal(f.spy.req.Issues, []int{50, 42}) || !slices.Equal(f.spy.req.Dependencies[42], []int{50}) || len(f.spy.req.Blocked[42]) != 0 || f.spy.req.Mode[50] != batch.ModeOverride {
					t.Fatalf("issues=%v deps=%v blocked=%v modes=%v output=%s, want #50 run on main before its Parent", f.spy.req.Issues, f.spy.req.Dependencies, f.spy.req.Blocked, f.spy.req.Mode, out)
				}
				return
			}
			if !slices.Equal(f.spy.req.Issues, []int{42}) || !slices.Equal(f.spy.req.Blocked[42], []int{50}) ||
				!strings.Contains(out, "Issue #50 is implemented (PR #70 merged into develop), skipping") {
				t.Fatalf("issues=%v blocked=%v output=%s, want #50 skipped on develop and #42 blocked on main", f.spy.req.Issues, f.spy.req.Blocked, out)
			}
		})
	}
}
