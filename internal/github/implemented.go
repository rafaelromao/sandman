package github

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ImplementingPR identifies a qualifying pull request. BaseRefName is its
// original target, which can differ from the branch that now includes it.
type ImplementingPR struct {
	Number      int
	BaseRefName string
}

// ImplementedPRFinder optionally reports which merged pull request implements
// each work item into a Base branch. An item with no such pull request has no
// entry in the result. Unlike a closing link, the lookup also answers for pull
// requests into a non-default base, where GitHub records no closing link.
type ImplementedPRFinder interface {
	FindImplementingPRs(ctx context.Context, baseBranch string, issues []int) (map[int]ImplementingPR, error)
}

var _ ImplementedPRFinder = (*CLIClient)(nil)

// ClosingPRs are the merged pull requests that close a work item, whichever
// branch holds their change now.
type ClosingPRs struct {
	Merged []ImplementingPR
	// Truncated reports that GitHub holds more references than one page shows,
	// so an empty Merged proves nothing.
	Truncated bool
}

// MergedClosingPRFinder optionally lists each work item's ClosingPRs. An item
// with no merged closing pull request and a complete page has no entry.
type MergedClosingPRFinder interface {
	FindMergedClosingPRs(ctx context.Context, issues []int) (map[int]ClosingPRs, error)
}

var _ MergedClosingPRFinder = (*CLIClient)(nil)

// implementedLookupGroupSize bounds how many work items one GraphQL request
// asks about, keeping every request small enough for GitHub's node limits.
const implementedLookupGroupSize = 20

// FindImplementingPRs returns, for each work item, the merged pull request
// whose change reached baseBranch. It sends one GraphQL request per group of
// at most implementedLookupGroupSize items.
func (c *CLIClient) FindImplementingPRs(ctx context.Context, baseBranch string, issues []int) (map[int]ImplementingPR, error) {
	result := make(map[int]ImplementingPR)
	numbers := positiveUniqueIssueNumbers(issues)
	if len(numbers) == 0 {
		return result, nil
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(numbers); start += implementedLookupGroupSize {
		group := numbers[start:min(start+implementedLookupGroupSize, len(numbers))]
		found, err := c.findImplementingPRGroup(ctx, owner, repo, baseBranch, group)
		if err != nil {
			return nil, err
		}
		for number, pr := range found {
			result[number] = pr
		}
	}
	return result, nil
}

// FindMergedClosingPRs returns, for each work item, every merged pull request
// that closes it, whichever branch holds their change now. It sends one
// GraphQL request per group of at most implementedLookupGroupSize items,
// resolving the query through HEAD, and runs no git command.
func (c *CLIClient) FindMergedClosingPRs(ctx context.Context, issues []int) (map[int]ClosingPRs, error) {
	result := make(map[int]ClosingPRs)
	numbers := positiveUniqueIssueNumbers(issues)
	if len(numbers) == 0 {
		return result, nil
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(numbers); start += implementedLookupGroupSize {
		group := numbers[start:min(start+implementedLookupGroupSize, len(numbers))]
		found, err := c.findMergedClosingPRGroup(ctx, owner, repo, group)
		if err != nil {
			return nil, err
		}
		for number, prs := range found {
			result[number] = prs
		}
	}
	return result, nil
}

func positiveUniqueIssueNumbers(issues []int) []int {
	seen := make(map[int]struct{}, len(issues))
	numbers := make([]int, 0, len(issues))
	for _, number := range issues {
		if number <= 0 {
			continue
		}
		if _, ok := seen[number]; ok {
			continue
		}
		seen[number] = struct{}{}
		numbers = append(numbers, number)
	}
	return numbers
}

func implementingPRQuery(issues []int) string {
	// mergeCommit and headRefOid let the caller replay the pull request's own
	// commits to verify that a merged pull request really landed in the
	// requested base, instead of trusting the branch name GitHub reports for it.
	const prFields = "number merged baseRefName headRefOid mergeCommit{oid} repository{nameWithOwner}"
	var b strings.Builder
	b.WriteString("query($owner:String!,$repo:String!,$ref:String!){repository(owner:$owner,name:$repo){")
	// Pin every comparison in the group to the same remote tip.
	b.WriteString("ref(qualifiedName:$ref){target{oid}}")
	for _, number := range issues {
		// issueOrPullRequest keeps a blocker that names a pull request from
		// failing the whole request: only an Issue has anything to report.
		// Timeline events are oldest first, so the newest are read: the pull
		// request that finally merged is among the latest references. A page
		// that does not show the implementing pull request leaves the item
		// unsatisfied, never falsely satisfied.
		fmt.Fprintf(&b, "i%d:issueOrPullRequest(number:%d){... on Issue{closedByPullRequestsReferences(first:50,includeClosedPrs:true){pageInfo{hasNextPage} nodes{%s}}timelineItems(last:50,itemTypes:[CROSS_REFERENCED_EVENT]){pageInfo{hasPreviousPage} nodes{... on CrossReferencedEvent{isCrossRepository source{... on PullRequest{%s body}}}}}}}",
			number, number, prFields, prFields)
	}
	b.WriteString("}}")
	return b.String()
}

type implementingPRNode struct {
	Number      int    `json:"number"`
	Merged      bool   `json:"merged"`
	BaseRefName string `json:"baseRefName"`
	HeadRefOID  string `json:"headRefOid"`
	MergeCommit struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	Body       string `json:"body"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

// implementingPRRef is the base branch reference the lookup resolves through
// $ref: its target oid fixes the tip the merge commits are compared against.
type implementingPRRef struct {
	Target struct {
		OID string `json:"oid"`
	} `json:"target"`
}

type implementingPRIssue struct {
	ClosedBy struct {
		PageInfo implementingPRPageInfo `json:"pageInfo"`
		Nodes    []implementingPRNode   `json:"nodes"`
	} `json:"closedByPullRequestsReferences"`
	Timeline struct {
		PageInfo implementingPRPageInfo `json:"pageInfo"`
		Nodes    []struct {
			IsCrossRepository bool                `json:"isCrossRepository"`
			Source            *implementingPRNode `json:"source"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

// implementingPRPageInfo reports whether GitHub holds references beyond the
// requested page, which no answer of that page can prove absent.
type implementingPRPageInfo struct {
	HasNextPage     bool `json:"hasNextPage"`
	HasPreviousPage bool `json:"hasPreviousPage"`
}

// implementingPRFetch is one GraphQL answer to implementingPRQuery: the issue
// node of every requested work item, whether each of those pages was
// truncated, and the reference the query resolved through.
type implementingPRFetch struct {
	ref       implementingPRRef
	nodes     map[int]implementingPRIssue
	truncated map[int]bool
}

// fetchImplementingPRs sends implementingPRQuery through the reference value
// given and parses the whole group's answer.
func (c *CLIClient) fetchImplementingPRs(ctx context.Context, owner, repo, refValue string, issues []int) (implementingPRFetch, error) {
	// owner and repo are Strings: -f sends them as is, where -F would turn a
	// repository named like a number or a boolean into a non-String.
	out, err := c.readCommand(ctx, "gh api graphql", "api", "graphql", "-f", "owner="+owner, "-f", "repo="+repo,
		"-f", "ref="+refValue, "-f", "query="+implementingPRQuery(issues))
	if err != nil {
		return implementingPRFetch{}, fmt.Errorf("gh api graphql: %w", err)
	}
	var payload struct {
		Data struct {
			Repository map[string]json.RawMessage `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return implementingPRFetch{}, fmt.Errorf("parse graphql implementing PRs: %w", err)
	}
	// A partial answer could hide the very pull request that implements an
	// item, so any reported error fails the whole lookup.
	if len(payload.Errors) > 0 {
		return implementingPRFetch{}, fmt.Errorf("graphql implementing PRs: %s", payload.Errors[0].Message)
	}
	fetch := implementingPRFetch{
		nodes:     make(map[int]implementingPRIssue, len(issues)),
		truncated: make(map[int]bool, len(issues)),
	}
	if raw := payload.Data.Repository["ref"]; raw != nil {
		if err := json.Unmarshal(raw, &fetch.ref); err != nil {
			return implementingPRFetch{}, fmt.Errorf("parse ref %q: %w", refValue, err)
		}
	}
	for _, number := range issues {
		raw, ok := payload.Data.Repository[fmt.Sprintf("i%d", number)]
		if !ok {
			// An omitted item is not evidence of implementation. Preserve
			// the pre-history-lookup behavior without masking GraphQL errors.
			continue
		}
		var node implementingPRIssue
		if err := json.Unmarshal(raw, &node); err != nil {
			return implementingPRFetch{}, fmt.Errorf("parse implementing PRs for #%d: %w", number, err)
		}
		fetch.nodes[number] = node
		fetch.truncated[number] = node.ClosedBy.PageInfo.HasNextPage || node.Timeline.PageInfo.HasPreviousPage
	}
	return fetch, nil
}

func (c *CLIClient) findImplementingPRGroup(ctx context.Context, owner, repo, baseBranch string, issues []int) (map[int]ImplementingPR, error) {
	fetch, err := c.fetchImplementingPRs(ctx, owner, repo, "refs/heads/"+baseBranch, issues)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.boundContext(ctx)
	defer cancel()
	found := make(map[int]ImplementingPR, len(issues))
	type outcome struct {
		included bool
		err      error
	}
	checked := make(map[int]outcome)
	for _, number := range issues {
		node := fetch.nodes[number]
		// One unreadable candidate must not hide another that proves
		// inclusion, so its error stands only when no candidate does.
		var failed error
		for _, pr := range node.candidates(number, owner+"/"+repo) {
			result, known := checked[pr.Number]
			if !known {
				result.included, result.err = pr.included(ctx, fetch.ref.Target.OID)
				checked[pr.Number] = result
			}
			if result.included {
				found[number] = ImplementingPR{Number: pr.Number, BaseRefName: pr.BaseRefName}
				failed = nil
				break
			}
			if result.err != nil && failed == nil {
				failed = fmt.Errorf("check PR #%d on %q: %w", pr.Number, baseBranch, withStderr(result.err))
			}
		}
		if failed != nil {
			return nil, failed
		}
	}
	return found, nil
}

func (c *CLIClient) findMergedClosingPRGroup(ctx context.Context, owner, repo string, issues []int) (map[int]ClosingPRs, error) {
	// HEAD needs no replayed merge commit: a merged pull request closes the
	// work item whichever branch now holds its change.
	fetch, err := c.fetchImplementingPRs(ctx, owner, repo, "HEAD", issues)
	if err != nil {
		return nil, err
	}
	found := make(map[int]ClosingPRs, len(issues))
	for _, number := range issues {
		node := fetch.nodes[number]
		var merged []ImplementingPR
		for _, pr := range node.candidates(number, owner+"/"+repo) {
			merged = append(merged, ImplementingPR{Number: pr.Number, BaseRefName: pr.BaseRefName})
		}
		// An item with nothing merged and a complete page has no entry; a
		// truncated page only says the empty list proves nothing.
		if len(merged) == 0 && !fetch.truncated[number] {
			continue
		}
		found[number] = ClosingPRs{Merged: merged, Truncated: fetch.truncated[number]}
	}
	return found, nil
}

// Search in number order so the lowest qualifying PR wins regardless of
// whether GitHub supplied a native link, a closing body reference, or both.
func (node *implementingPRIssue) candidates(issue int, repository string) []implementingPRNode {
	prs := node.ClosedBy.Nodes
	for _, entry := range node.Timeline.Nodes {
		// A pull request in another repository numbers its issues in that
		// repository, so its closing keywords say nothing about this issue.
		if entry.IsCrossRepository || entry.Source == nil || entry.Source.Number <= 0 {
			continue
		}
		if !(&PR{Body: entry.Source.Body}).ClosesIssue(issue) {
			continue
		}
		prs = append(prs, *entry.Source)
	}
	prs = slices.DeleteFunc(prs, func(pr implementingPRNode) bool {
		return pr.Number <= 0 || !pr.Merged || !strings.EqualFold(pr.Repository.NameWithOwner, repository)
	})
	slices.SortFunc(prs, func(a, b implementingPRNode) int { return cmp.Compare(a.Number, b.Number) })
	return prs
}
