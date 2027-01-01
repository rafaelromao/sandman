package github

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// mergedClosingLookup runs FindMergedClosingPRs against one canned GraphQL
// answer, the same way implementedLookup drives FindImplementingPRs.
func mergedClosingLookup(t *testing.T, issues []int, graphql string) (map[int]ClosingPRs, *fakeRunner, error) {
	t.Helper()
	runner := &fakeRunner{responses: []fakeResponse{{output: implementedRepoResponse}, {output: graphql}}}
	client := &CLIClient{runner: runner}
	got, err := client.FindMergedClosingPRs(context.Background(), issues)
	return got, runner, err
}

func TestFindMergedClosingPRs_ListsMergedPRsTargetingAnotherBranch(t *testing.T) {
	// The pull request merged into feature/x, not main: its change now lives
	// wherever that branch went, but the closing link still closes the issue.
	graphql := lookupResponse(tipOID, nativeLinks(17, closingNode(42, "feature/x", beforeOID, tipOID)))
	got, runner, err := mergedClosingLookup(t, []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindMergedClosingPRs() error = %v", err)
	}
	want := map[int]ClosingPRs{17: {Merged: []ImplementingPR{{Number: 42, BaseRefName: "feature/x"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindMergedClosingPRs() = %+v, want %+v", got, want)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("gh calls = %d, want repository lookup and one GraphQL request", len(runner.calls))
	}
	// The lookup resolves through HEAD and runs no git command.
	if args := runner.calls[1].args; !slices.Contains(args, "ref=HEAD") {
		t.Fatalf("args %v do not resolve the query through HEAD", args)
	}
	query := queryArgument(t, runner.calls[1].args)
	for _, want := range []string{"pageInfo{hasNextPage}", "pageInfo{hasPreviousPage}"} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q does not contain %q", query, want)
		}
	}
}

func TestFindMergedClosingPRs_ListsBodyReferenceOnlyPR(t *testing.T) {
	// No native closing link: the merged pull request closes the issue only
	// through the keyword in its body.
	body := "Closes #17"
	graphql := lookupResponse(tipOID, fmt.Sprintf(`"i17":{"closedByPullRequestsReferences":{"nodes":[]},"timelineItems":{"nodes":[{"isCrossRepository":false,"source":{"number":50,"merged":true,"baseRefName":"main","repository":{"nameWithOwner":"owner/sandman"},"body":%q}}]}}`, body))
	got, _, err := mergedClosingLookup(t, []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindMergedClosingPRs() error = %v", err)
	}
	want := map[int]ClosingPRs{17: {Merged: []ImplementingPR{{Number: 50, BaseRefName: "main"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindMergedClosingPRs() = %+v, want %+v", got, want)
	}
}

func TestFindMergedClosingPRs_NoMergedPRWithCompletePageHasNoEntry(t *testing.T) {
	// Only an open pull request closes the issue, and the page is complete,
	// so the item has no entry at all.
	unmerged := `{"number":40,"merged":false,"baseRefName":"main","repository":{"nameWithOwner":"owner/sandman"}}`
	graphql := lookupResponse(tipOID, nativeLinks(17, unmerged))
	got, _, err := mergedClosingLookup(t, []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindMergedClosingPRs() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("FindMergedClosingPRs() = %+v, want no entry", got)
	}
}

func TestFindMergedClosingPRs_NoMergedPRWithMorePagesIsTruncated(t *testing.T) {
	// No merged pull request on the page, but GitHub holds more references,
	// so the entry says the empty list proves nothing.
	graphql := lookupResponse(tipOID, `"i17":{"closedByPullRequestsReferences":{"pageInfo":{"hasNextPage":true},"nodes":[]},"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":[]}}`)
	got, _, err := mergedClosingLookup(t, []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindMergedClosingPRs() error = %v", err)
	}
	want := map[int]ClosingPRs{17: {Truncated: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindMergedClosingPRs() = %+v, want %+v", got, want)
	}
}

func TestFindMergedClosingPRs_GraphQLErrorFails(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: implementedRepoResponse},
		{output: `{"errors":[{"message":"Something went wrong"}]}`},
	}}
	client := &CLIClient{runner: runner}

	got, err := client.FindMergedClosingPRs(context.Background(), []int{17})
	if err == nil {
		t.Fatalf("FindMergedClosingPRs() = %+v, want an error", got)
	}
	if got != nil {
		t.Fatalf("FindMergedClosingPRs() = %+v with error %v, want no partial result", got, err)
	}
}

// An omitted item carries no pull request, so it keeps the answer a closed item
// had before this lookup, as the implemented-work lookup does.
func TestFindMergedClosingPRs_MissingAliasHasNoEntry(t *testing.T) {
	got, _, err := mergedClosingLookup(t, []int{17}, `{"data":{"repository":{}}}`)
	if err != nil || len(got) != 0 {
		t.Fatalf("FindMergedClosingPRs() = %+v, %v; want no entry and no error", got, err)
	}
}
