package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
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
