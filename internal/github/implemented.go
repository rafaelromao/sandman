package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ImplementingPR identifies the merged pull request that implements a work
// item into a Base branch.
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

// implementedLookupGroupSize bounds how many work items one GraphQL request
// asks about, keeping every request small enough for GitHub's node limits.
const implementedLookupGroupSize = 20

// FindImplementingPRs returns, for each work item, the merged pull request
// into baseBranch that implements it. It sends one GraphQL request per group of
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
	const prFields = "number merged baseRefName repository{nameWithOwner}"
	var b strings.Builder
	b.WriteString("query($owner:String!,$repo:String!){repository(owner:$owner,name:$repo){")
	for _, number := range issues {
		// issueOrPullRequest keeps a blocker that names a pull request from
		// failing the whole request: only an Issue has anything to report.
		// Timeline events are oldest first, so the newest are read: the pull
		// request that finally merged is among the latest references. A page
		// that does not show the implementing pull request leaves the item
		// unsatisfied, never falsely satisfied.
		fmt.Fprintf(&b, "i%d:issueOrPullRequest(number:%d){... on Issue{closedByPullRequestsReferences(first:50,includeClosedPrs:true){nodes{%s}}timelineItems(last:50,itemTypes:[CROSS_REFERENCED_EVENT]){nodes{... on CrossReferencedEvent{isCrossRepository source{... on PullRequest{%s body}}}}}}}",
			number, number, prFields, prFields)
	}
	b.WriteString("}}")
	return b.String()
}

type implementingPRNode struct {
	Number      int    `json:"number"`
	Merged      bool   `json:"merged"`
	BaseRefName string `json:"baseRefName"`
	Body        string `json:"body"`
	Repository  struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

type implementingPRIssue struct {
	ClosedBy struct {
		Nodes []implementingPRNode `json:"nodes"`
	} `json:"closedByPullRequestsReferences"`
	Timeline struct {
		Nodes []struct {
			IsCrossRepository bool                `json:"isCrossRepository"`
			Source            *implementingPRNode `json:"source"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

func (c *CLIClient) findImplementingPRGroup(ctx context.Context, owner, repo, baseBranch string, issues []int) (map[int]ImplementingPR, error) {
	// owner and repo are Strings: -f sends them as is, where -F would turn a
	// repository named like a number or a boolean into a non-String.
	out, err := c.readCommand(ctx, "gh api graphql", "api", "graphql", "-f", "owner="+owner, "-f", "repo="+repo, "-f", "query="+implementingPRQuery(issues))
	if err != nil {
		return nil, fmt.Errorf("gh api graphql: %w", err)
	}
	var payload struct {
		Data struct {
			Repository map[string]*implementingPRIssue `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("parse graphql implementing PRs: %w", err)
	}
	// A partial answer could hide the very pull request that implements an
	// item, so any reported error fails the whole lookup.
	if len(payload.Errors) > 0 {
		return nil, fmt.Errorf("graphql implementing PRs: %s", payload.Errors[0].Message)
	}
	found := make(map[int]ImplementingPR, len(issues))
	for _, number := range issues {
		node := payload.Data.Repository[fmt.Sprintf("i%d", number)]
		if node == nil {
			continue
		}
		if pr, ok := implementingPR(number, owner+"/"+repo, baseBranch, node); ok {
			found[number] = pr
		}
	}
	return found, nil
}

// implementingPR picks the lowest-numbered pull request that implements the
// issue into baseBranch. A pull request counts only when it is merged into
// baseBranch of this repository, and either holds a native closing link to the
// issue or carries a closing reference to it in its body; a plain mention
// never counts.
func implementingPR(issue int, repository, baseBranch string, node *implementingPRIssue) (ImplementingPR, bool) {
	var best ImplementingPR
	consider := func(pr implementingPRNode) {
		// A pull request from a fork or another repository targets a branch
		// of that repository, whatever its name.
		if !pr.Merged || pr.BaseRefName != baseBranch || !strings.EqualFold(pr.Repository.NameWithOwner, repository) {
			return
		}
		if best.Number == 0 || pr.Number < best.Number {
			best = ImplementingPR{Number: pr.Number, BaseRefName: pr.BaseRefName}
		}
	}
	for _, pr := range node.ClosedBy.Nodes {
		consider(pr)
	}
	for _, entry := range node.Timeline.Nodes {
		// A pull request in another repository numbers its issues in that
		// repository, so its closing keywords say nothing about this issue.
		if entry.IsCrossRepository || entry.Source == nil || entry.Source.Number <= 0 {
			continue
		}
		if !(&PR{Body: entry.Source.Body}).ClosesIssue(issue) {
			continue
		}
		consider(*entry.Source)
	}
	return best, best.Number > 0
}
