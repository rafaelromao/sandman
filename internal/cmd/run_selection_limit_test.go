package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/spf13/cobra"
)

func TestRun_PositionalSearchRejectsPotentiallyTruncatedResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"explicit unbounded", []string{"42:"}},
		{"locally filtered unbounded", []string{"--label", "bug", "42:"}},
		{"remote filtered positional", []string{"--query", "author:me", "42"}},
	} {
		for _, count := range []int{1000, 1001} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, count), func(t *testing.T) {
				results := make([]github.Issue, count)
				for i := range results {
					results[i] = github.Issue{Number: i + 1, State: "open", Labels: []string{"bug"}}
				}
				gh := &fakeGitHubClient{searchIssuesResult: results}
				spy, _, err := runSelection(t, gh, nil, tc.args...)
				var usage *UsageError
				if !errors.As(err, &usage) || err.Error() != "issue selection exceeds search result limit" || spy.called {
					t.Fatalf("run %v: err=%v, launched=%t; want limit usage error and no launch", tc.args, err, spy.called)
				}
			})
		}
	}
}

func TestSearchPositionalIssuesPreservesCompleteResults(t *testing.T) {
	results := make([]github.Issue, 999)
	for i := range results {
		results[i] = github.Issue{Number: len(results) - i, State: "open"}
	}
	client := &fakeGitHubClient{searchIssuesResult: results}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	r := runInvocation{cmd: cmd, githubClient: newCachedGitHubClient(client)}
	got, err := r.searchPositionalIssues("author:me")
	if err != nil || len(got) != len(results) || client.searchIssuesQuery != "author:me" {
		t.Fatalf("search returned %d results, err=%v, query=%q", len(got), err, client.searchIssuesQuery)
	}
	for i := range got {
		if got[i].Number != results[i].Number || got[i].State != results[i].State {
			t.Fatalf("result %d changed: %+v, want %+v", i, got[i], results[i])
		}
	}
}

func TestSearchPositionalIssuesPreservesSearchError(t *testing.T) {
	sentinel := errors.New("search unavailable")
	client := &fakeGitHubClient{searchIssuesResult: make([]github.Issue, 1000), searchIssuesError: sentinel}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	r := runInvocation{cmd: cmd, githubClient: newCachedGitHubClient(client)}
	got, err := r.searchPositionalIssues("is:open")
	var usage *UsageError
	if got != nil || !errors.Is(err, sentinel) || errors.As(err, &usage) || err.Error() != "search issues: search unavailable" {
		t.Fatalf("got %d results, err=%v, want wrapped search error and no results", len(got), err)
	}
}

// Query-only selection is deliberately not subject to the positional guard.
func TestSelectIssues_QueryOnlyPreservesSearchAtPositionalLimit(t *testing.T) {
	results := make([]github.Issue, 1000)
	for i := range results {
		results[i] = github.Issue{Number: i + 1, State: "closed"}
	}
	results[41].State = "open"
	gh := &fakeGitHubClient{
		searchIssuesResult: results,
		issues:             map[int]*github.Issue{42: &results[41]},
	}
	// Exercise production selection and admission, stopping before Run launch.
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	r := runInvocation{
		cmd: cmd, query: "author:me", issueSelectionProvided: true,
		githubClient: newCachedGitHubClient(gh),
		admission:    newRunAdmission(gh, io.Discard, "", "main", false, nil, nil, "", ""),
	}
	s := runCandidates{resultStates: make(map[int]string)}
	if err := r.selectIssues(nil, &s); err != nil || !slices.Equal(s.issues, []int{42}) {
		t.Fatalf("query-only selection = %v, err=%v; want [42]", s.issues, err)
	}
}
