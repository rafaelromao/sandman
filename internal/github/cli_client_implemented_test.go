package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const implementedRepoResponse = `{"name":"sandman","owner":{"login":"owner"}}`

// Most lookup fixtures put the remote tip exactly at the PR's merge result.
// Tests of eligibility can then exercise the GitHub response without a clone.
const tipOID = "1111111111111111111111111111111111111111"
const beforeOID = "2222222222222222222222222222222222222222"

func lookupResponse(tip, issues string) string {
	return fmt.Sprintf(`{"data":{"repository":{"ref":{"target":{"oid":%q}},%s}}}`, tip, issues)
}

func closingNode(number int, base, head, merge string) string {
	return fmt.Sprintf(`{"number":%d,"merged":true,"baseRefName":%q,"repository":{"nameWithOwner":"owner/sandman"},"headRefOid":%q,"mergeCommit":{"oid":%q}}`, number, base, head, merge)
}

func nativeLinks(issue int, nodes ...string) string {
	return fmt.Sprintf(`"i%d":{"closedByPullRequestsReferences":{"nodes":[%s]},"timelineItems":{"nodes":[]}}`, issue, strings.Join(nodes, ","))
}

func TestCLIClient_FindImplementingPRs_MergedNativeClosingLinkIntoBase(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: implementedRepoResponse},
		{output: lookupResponse(tipOID, nativeLinks(17, closingNode(40, "main", beforeOID, tipOID)))},
	}}
	client := &CLIClient{runner: runner}

	got, err := client.FindImplementingPRs(context.Background(), "main", []int{17})
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}

	want := map[int]ImplementingPR{17: {Number: 40, BaseRefName: "main"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindImplementingPRs() = %+v, want %+v", got, want)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("gh calls = %d, want repository lookup and one GraphQL request", len(runner.calls))
	}
	// The question that makes closed pull requests and cross-references count.
	query := queryArgument(t, runner.calls[1].args)
	for _, want := range []string{
		"closedByPullRequestsReferences(first:50,includeClosedPrs:true)",
		"itemTypes:[CROSS_REFERENCED_EVENT]",
		"mergeCommit{oid}", "headRefOid", "target{oid}",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q does not contain %q", query, want)
		}
	}
	if args := runner.calls[1].args; !slices.Contains(args, "owner=owner") || !slices.Contains(args, "repo=sandman") {
		t.Fatalf("args %v do not pass owner and repo as variables", args)
	}
}

// implementedLookup runs FindImplementingPRs against one canned GraphQL answer.
func implementedLookup(t *testing.T, base string, issues []int, graphql string) (map[int]ImplementingPR, *fakeRunner, error) {
	t.Helper()
	runner := &fakeRunner{responses: []fakeResponse{{output: implementedRepoResponse}, {output: graphql}}}
	client := &CLIClient{runner: runner}
	got, err := client.FindImplementingPRs(context.Background(), base, issues)
	return got, runner, err
}

func TestCLIClient_FindImplementingPRs_OnlyMergedPRsPresentOnTheBaseCount(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	tests := []struct {
		name  string
		base  string
		nodes string
		want  map[int]ImplementingPR
	}{
		{
			name:  "open pull request never counts",
			base:  "main",
			nodes: `{"number":40,"merged":false,"baseRefName":"main","repository":{"nameWithOwner":"owner/sandman"}}`,
			want:  map[int]ImplementingPR{},
		},
		{
			name:  "closed unmerged pull request never counts",
			base:  "main",
			nodes: `{"number":41,"merged":false,"baseRefName":"main","repository":{"nameWithOwner":"owner/sandman"}}`,
			want:  map[int]ImplementingPR{},
		},
		{
			name:  "other base has changes missing from main",
			base:  "main",
			nodes: closingNode(42, "feature/x", h.tipHead, h.tip),
			want:  map[int]ImplementingPR{},
		},
		{
			name:  "merged into a non-default base implements into that base",
			base:  "feature/x",
			nodes: closingNode(42, "feature/x", h.implementationHead, h.implementation),
			want:  map[int]ImplementingPR{17: {Number: 42, BaseRefName: "feature/x"}},
		},
		{
			name: "lowest qualifying pull request number wins",
			base: "main",
			nodes: strings.Join([]string{
				closingNode(60, "main", h.implementationHead, h.implementation),
				closingNode(45, "main", h.implementationHead, h.implementation),
				closingNode(30, "other", h.tipHead, h.tip),
			}, ","),
			want: map[int]ImplementingPR{17: {Number: 45, BaseRefName: "main"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			graphql := lookupResponse(h.implementation, nativeLinks(17, tt.nodes))
			got, _, err := implementedLookup(t, tt.base, []int{17}, graphql)
			if err != nil {
				t.Fatalf("FindImplementingPRs() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("FindImplementingPRs() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCLIClient_FindImplementingPRs_CrossReferencingPRCountsOnlyWithBodyClosingReference(t *testing.T) {
	t.Chdir(t.TempDir())
	h := newGitHistory(t)
	tests := []struct {
		name       string
		crossRepo  bool
		merged     bool
		base       string
		body       string
		wantNumber int
	}{
		{name: "closing keyword in the body", merged: true, base: "main", body: "Closes #17", wantNumber: 50},
		{name: "fixes keyword in a list of issues", merged: true, base: "main", body: "Fixes #3, #17 and #21", wantNumber: 50},
		{name: "resolves keyword with colon", merged: true, base: "main", body: "Resolves: #17", wantNumber: 50},
		{name: "plain mention never counts", merged: true, base: "main", body: "Refs #17"},
		{name: "see mention never counts", merged: true, base: "main", body: "See #17 for context"},
		{name: "closing keyword for another issue never counts", merged: true, base: "main", body: "Closes #18"},
		{name: "closing keyword for a longer number never counts", merged: true, base: "main", body: "Closes #170"},
		{name: "unmerged pull request never counts", merged: false, base: "main", body: "Closes #17"},
		{name: "other base with missing changes", merged: true, base: "feature/x", body: "Closes #17"},
		{name: "pull request from another repository never counts", crossRepo: true, merged: true, base: "main", body: "Closes #17"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatal(err)
			}
			merge, head := h.implementation, h.implementationHead
			if tt.base == "feature/x" {
				merge, head = h.tip, h.tipHead
			}
			graphql := lookupResponse(h.implementation, fmt.Sprintf(`"i17":{"closedByPullRequestsReferences":{"nodes":[]},"timelineItems":{"nodes":[{"isCrossRepository":%t,"source":{"number":50,"merged":%t,"baseRefName":%q,"repository":{"nameWithOwner":"owner/sandman"},"body":%s,"headRefOid":%q,"mergeCommit":{"oid":%q}}}]}}`,
				tt.crossRepo, tt.merged, tt.base, body, head, merge))
			got, _, err := implementedLookup(t, "main", []int{17}, graphql)
			if err != nil {
				t.Fatalf("FindImplementingPRs() error = %v", err)
			}
			want := map[int]ImplementingPR{}
			if tt.wantNumber != 0 {
				want[17] = ImplementingPR{Number: tt.wantNumber, BaseRefName: "main"}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("FindImplementingPRs() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestCLIClient_FindImplementingPRs_IgnoresTimelineEntriesThatAreNotPullRequests(t *testing.T) {
	// A cross-reference from another issue carries an empty source object.
	graphql := `{"data":{"repository":{"i17":{"closedByPullRequestsReferences":{"nodes":[]},"timelineItems":{"nodes":[{"isCrossRepository":false,"source":{}},{"isCrossRepository":false,"source":null}]}}}}}`
	got, _, err := implementedLookup(t, "main", []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("FindImplementingPRs() = %+v, want none", got)
	}
}

func TestCLIClient_FindImplementingPRs_SendsOneRequestPerBoundedGroup(t *testing.T) {
	issues := make([]int, 0, 45)
	for n := 1; n <= 45; n++ {
		issues = append(issues, n)
	}
	issues = append(issues, 3, 0, -4) // duplicates and non-positive numbers are dropped
	answer := func(number int) string {
		return nativeLinks(number, closingNode(1000+number, "main", beforeOID, tipOID))
	}
	group := func(from, to int) string {
		parts := make([]string, 0, to-from+1)
		for n := from; n <= to; n++ {
			parts = append(parts, answer(n))
		}
		return lookupResponse(tipOID, strings.Join(parts, ","))
	}
	runner := &fakeRunner{responses: []fakeResponse{
		{output: implementedRepoResponse},
		{output: group(1, 20)},
		{output: group(21, 40)},
		{output: group(41, 45)},
	}}
	client := &CLIClient{runner: runner}

	got, err := client.FindImplementingPRs(context.Background(), "main", issues)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}

	if len(got) != 45 || got[45].Number != 1045 || got[1].Number != 1001 {
		t.Fatalf("FindImplementingPRs() returned %d entries (%+v), want all 45 items answered", len(got), got[45])
	}
	if len(runner.calls) != 4 {
		t.Fatalf("gh calls = %d, want the repository lookup and three GraphQL requests", len(runner.calls))
	}
	wantSizes := []int{20, 20, 5}
	for i, size := range wantSizes {
		query := queryArgument(t, runner.calls[i+1].args)
		if got := strings.Count(query, ":issueOrPullRequest(number:"); got != size {
			t.Fatalf("request %d asks about %d items, want %d", i+1, got, size)
		}
	}
	if query := queryArgument(t, runner.calls[1].args); strings.Count(query, "issueOrPullRequest(number:3)") != 1 {
		t.Fatalf("duplicate item 3 was queried more than once: %s", query)
	}
}

func TestCLIClient_FindImplementingPRs_EmptySetSendsNoRequest(t *testing.T) {
	runner := &fakeRunner{}
	client := &CLIClient{runner: runner}

	got, err := client.FindImplementingPRs(context.Background(), "main", []int{0, -1})
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if len(got) != 0 || len(runner.calls) != 0 {
		t.Fatalf("got %+v after %d gh calls, want no result and no calls", got, len(runner.calls))
	}
}

func TestCLIClient_FindImplementingPRs_FailsClosedOnLookupErrors(t *testing.T) {
	tests := []struct {
		name      string
		responses []fakeResponse
	}{
		{name: "repository lookup fails", responses: []fakeResponse{{err: errors.New("boom")}}},
		{name: "graphql command fails", responses: []fakeResponse{{output: implementedRepoResponse}, {err: errors.New("boom")}}},
		{name: "answer is not JSON", responses: []fakeResponse{{output: implementedRepoResponse}, {output: `<html>`}}},
		{name: "answer reports GraphQL errors", responses: []fakeResponse{{output: implementedRepoResponse}, {output: `{"data":{"repository":{"i17":null}},"errors":[{"message":"Something went wrong"}]}`}}},
		{name: "second group fails after first succeeds", responses: []fakeResponse{{output: implementedRepoResponse}, {output: `{"data":{"repository":{}}}`}, {err: errors.New("boom")}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := []int{17}
			if strings.HasPrefix(tt.name, "second group") {
				for n := 1; n <= 21; n++ {
					issues = append(issues, 100+n)
				}
			}
			runner := &fakeRunner{responses: tt.responses}
			client := &CLIClient{runner: runner}
			got, err := client.FindImplementingPRs(context.Background(), "main", issues)
			if err == nil {
				t.Fatalf("FindImplementingPRs() = %+v, want an error", got)
			}
			if got != nil {
				t.Fatalf("FindImplementingPRs() = %+v with error %v, want no partial result", got, err)
			}
			if strings.HasPrefix(tt.name, "second group") && (len(runner.calls) != 3 || !strings.HasPrefix(err.Error(), "gh api graphql:")) {
				t.Fatalf("FindImplementingPRs() error = %v after %d calls, want the second group error", err, len(runner.calls))
			}
		})
	}
}

func TestCLIClient_FindImplementingPRs_ItemGraphQLReportsNullHasNoImplementation(t *testing.T) {
	got, _, err := implementedLookup(t, "main", []int{17}, `{"data":{"repository":{"i17":null}}}`)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("FindImplementingPRs() = %+v, want none", got)
	}
}

func TestCLIClient_FindImplementingPRs_MissingAliasHasNoImplementation(t *testing.T) {
	tests := []struct {
		name    string
		issues  []int
		graphql string
		want    map[int]ImplementingPR
	}{
		{
			name:    "empty repository response used by hermetic gh fixtures",
			issues:  []int{1},
			graphql: `{"data":{"repository":{}}}`,
			want:    map[int]ImplementingPR{},
		},
		{
			name:    "absent and null aliases do not hide a qualifying PR",
			issues:  []int{17, 18, 19, 20},
			graphql: lookupResponse(tipOID, `"i18":null,`+nativeLinks(19, closingNode(40, "main", beforeOID, tipOID))),
			want:    map[int]ImplementingPR{19: {Number: 40, BaseRefName: "main"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := implementedLookup(t, "main", tt.issues, tt.graphql)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("FindImplementingPRs() = %+v, %v; want %+v, nil", got, err, tt.want)
			}
		})
	}
}

func TestCLIClient_FindImplementingPRs_MalformedAliasFailsClosed(t *testing.T) {
	graphql := lookupResponse(tipOID, nativeLinks(17, closingNode(40, "main", beforeOID, tipOID))+`,"i18":"malformed"`)
	got, _, err := implementedLookup(t, "main", []int{17, 18}, graphql)
	if err == nil || !strings.Contains(err.Error(), "parse implementing PRs for #18") || got != nil {
		t.Fatalf("FindImplementingPRs() = %+v, %v; want no partial result and alias parse error", got, err)
	}
}

// queryArgument returns the GraphQL document passed through `-f query=...`.
func queryArgument(t *testing.T, args []string) string {
	t.Helper()
	for _, arg := range args {
		if query, ok := strings.CutPrefix(arg, "query="); ok {
			return query
		}
	}
	t.Fatalf("no query argument in %v", args)
	return ""
}

func TestCLIClient_FindImplementingPRs_NativeClosingLinkFromAnotherRepositoryNeverCounts(t *testing.T) {
	// A pull request in a fork or sibling repository can hold a native closing
	// link to this issue, but its base branch is a branch of that repository.
	graphql := `{"data":{"repository":{"i17":{"closedByPullRequestsReferences":{"nodes":[{"number":40,"merged":true,"baseRefName":"main","repository":{"nameWithOwner":"fork/sandman"}}]},"timelineItems":{"nodes":[]}}}}}`
	got, _, err := implementedLookup(t, "main", []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("FindImplementingPRs() = %+v, want none for a pull request in another repository", got)
	}
}

func TestCLIClient_FindImplementingPRs_RepositoryNameComparisonIgnoresCase(t *testing.T) {
	graphql := lookupResponse(tipOID, nativeLinks(17, strings.Replace(closingNode(40, "main", beforeOID, tipOID), "owner/sandman", "Owner/Sandman", 1)))
	got, _, err := implementedLookup(t, "main", []int{17}, graphql)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if want := (map[int]ImplementingPR{17: {Number: 40, BaseRefName: "main"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("FindImplementingPRs() = %+v, want %+v", got, want)
	}
}

func TestCLIClient_FindImplementingPRs_ABlockerThatIsAPullRequestHasNoImplementation(t *testing.T) {
	// "## Blocked by #N" may name a pull request. GraphQL answers an
	// issueOrPullRequest lookup of one with an empty object for the Issue
	// fragment, where issue(number:) would fail the whole request.
	graphql := lookupResponse(tipOID, `"i17":{},`+nativeLinks(18, closingNode(40, "main", beforeOID, tipOID)))
	got, runner, err := implementedLookup(t, "main", []int{17, 18}, graphql)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if want := (map[int]ImplementingPR{18: {Number: 40, BaseRefName: "main"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("FindImplementingPRs() = %+v, want %+v", got, want)
	}
	query := queryArgument(t, runner.calls[1].args)
	if !strings.Contains(query, "issueOrPullRequest(number:17){... on Issue{") {
		t.Fatalf("query must tolerate a pull request number: %s", query)
	}
}

func TestCLIClient_FindImplementingPRs_ReadsTheNewestCrossReferences(t *testing.T) {
	// Timeline events are oldest first; the pull request that finally merged
	// is among the newest references to the issue.
	_, runner, err := implementedLookup(t, "main", []int{17}, `{"data":{"repository":{"i17":{}}}}`)
	if err != nil {
		t.Fatalf("FindImplementingPRs() error = %v", err)
	}
	if query := queryArgument(t, runner.calls[1].args); !strings.Contains(query, "timelineItems(last:50,") {
		t.Fatalf("query must read the newest cross-references: %s", query)
	}
}
