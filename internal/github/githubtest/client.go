// Package githubtest provides the programmable GitHub client for tests.
//
// Client answers the core github.Client interface from fixture fields. A hook
// replaces the answer of one method. Optional capabilities are separate
// adapters (see capabilities.go), so the type of a test's client says which
// capabilities it offers, and a missing one is a choice of that test:
//
//	client := struct {
//		*githubtest.Client
//		githubtest.PRReviewLister
//	}{&githubtest.Client{}, func(context.Context, int) ([]github.PRReview, error) { return reviews, nil }}
package githubtest

import (
	"context"
	"strings"
	"sync"

	"github.com/rafaelromao/sandman/internal/github"
)

// Client is a fake github.Client. Its zero value finds nothing and accepts
// every write. Set the fixtures and hooks before the client is shared between
// goroutines; the methods themselves are safe to call from several.
//
// Client also reports collaborator permissions, because review evidence counts
// only from authors with write access and nearly every review test needs that.
// Use Core for a client that cannot report them.
type Client struct {
	// Issues answers FetchIssue and FetchIssueDependencies by number.
	Issues map[int]*github.Issue
	// PRs answers FindPRByBranch by head branch.
	PRs map[string]*github.PR
	// IssueComments and SubIssues answer ListIssueComments and ListSubIssues
	// by Issue number.
	IssueComments map[int][]github.IssueComment
	SubIssues     map[int][]int
	// SearchResult answers every SearchIssues query.
	SearchResult []github.Issue
	// Permissions is each login's repository permission. A login it does not
	// name has write access.
	Permissions map[string]string

	// IssueErr fails FetchIssue and FetchIssueDependencies; every other error
	// fails the one method it names.
	IssueErr      error
	FindPRErr     error
	SearchErr     error
	SubIssuesErr  error
	PermissionErr error

	// OnFindPRByBranch runs before each FindPRByBranch answer, so a test can
	// count the lookups or change the fixtures between two of them. The client
	// holds no lock while it runs: if lookups can overlap, it must lock itself.
	OnFindPRByBranch func()

	// Each hook replaces the answer of its method. A call that has a field
	// under "Calls" below is still recorded.
	FetchIssueFunc             func(ctx context.Context, number int) (*github.Issue, error)
	FetchIssueDependenciesFunc func(ctx context.Context, number int) ([]int, error)
	FetchPRFunc                func(ctx context.Context, number int) (*github.PR, error)
	FindPRByBranchFunc         func(ctx context.Context, branch string) (*github.PR, error)
	SearchIssuesFunc           func(ctx context.Context, query string) ([]github.Issue, error)
	ListOpenPRsFunc            func(ctx context.Context) ([]github.PR, error)
	ListPRCommentsFunc         func(ctx context.Context, number int) ([]github.PRComment, error)
	CollaboratorPermissionFunc func(ctx context.Context, login string) (string, error)
	AuthenticatedLoginFunc     func(ctx context.Context) (string, error)
	ListIssueCommentsFunc      func(ctx context.Context, number int) ([]github.IssueComment, error)
	ListSubIssuesFunc          func(ctx context.Context, parent int) ([]int, error)
	RepoNameFunc               func(ctx context.Context) (string, error)
	EditCommentFunc            func(ctx context.Context, commentID, body string) error
	EditPRBodyFunc             func(ctx context.Context, prNumber int, body string) error
	AddCommentReactionFunc     func(ctx context.Context, commentID, content string) (string, error)
	AddIssueReactionFunc       func(ctx context.Context, issueNumber int, content string) (string, error)
	RemoveCommentReactionFunc  func(ctx context.Context, commentID, reactionID string) error
	RemoveIssueReactionFunc    func(ctx context.Context, issueNumber int, reactionID string) error
	ClosePRFunc                func(ctx context.Context, prNumber int) error

	// Calls a test asserts on, in order. Read them once the calls are done.
	SearchCalls            []string // queries
	ListIssueCommentsCalls []int    // Issue numbers
	ListSubIssuesCalls     []int    // parent Issue numbers
	EditPRBodyCalls        []int    // pull request numbers
	ClosePRCalls           []int    // pull request numbers

	mu sync.Mutex
}

var (
	_ github.Client                       = (*Client)(nil)
	_ github.CollaboratorPermissionReader = (*Client)(nil)
)

// Core returns client without any optional capability.
func Core(client github.Client) github.Client {
	return struct{ github.Client }{client}
}

func (c *Client) FetchIssue(ctx context.Context, number int) (*github.Issue, error) {
	if c.FetchIssueFunc != nil {
		return c.FetchIssueFunc(ctx, number)
	}
	if c.IssueErr != nil {
		return nil, c.IssueErr
	}
	return c.Issues[number], nil
}

func (c *Client) FetchIssueDependencies(ctx context.Context, number int) ([]int, error) {
	if c.FetchIssueDependenciesFunc != nil {
		return c.FetchIssueDependenciesFunc(ctx, number)
	}
	if c.IssueErr != nil {
		return nil, c.IssueErr
	}
	if issue := c.Issues[number]; issue != nil {
		return issue.BlockedBy, nil
	}
	return nil, nil
}

// FetchPR returns the pull request of PRs with that number, or nil.
func (c *Client) FetchPR(ctx context.Context, number int) (*github.PR, error) {
	if c.FetchPRFunc != nil {
		return c.FetchPRFunc(ctx, number)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, pr := range c.PRs {
		if pr != nil && pr.Number == number {
			found := *pr
			return &found, nil
		}
	}
	return nil, nil
}

func (c *Client) FindPRByBranch(ctx context.Context, branch string) (*github.PR, error) {
	if c.OnFindPRByBranch != nil {
		c.OnFindPRByBranch()
	}
	if c.FindPRByBranchFunc != nil {
		return c.FindPRByBranchFunc(ctx, branch)
	}
	if c.FindPRErr != nil {
		return nil, c.FindPRErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pr := c.PRs[branch]
	if pr == nil {
		return nil, nil
	}
	found := *pr
	return &found, nil
}

func (c *Client) SearchIssues(ctx context.Context, query string) ([]github.Issue, error) {
	record(c, &c.SearchCalls, query)
	if c.SearchIssuesFunc != nil {
		return c.SearchIssuesFunc(ctx, query)
	}
	return c.SearchResult, c.SearchErr
}

// ListOpenPRs returns the open pull requests of PRs, in no fixed order.
func (c *Client) ListOpenPRs(ctx context.Context) ([]github.PR, error) {
	if c.ListOpenPRsFunc != nil {
		return c.ListOpenPRsFunc(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var open []github.PR
	for _, pr := range c.PRs {
		if pr != nil && strings.EqualFold(pr.State, "open") {
			open = append(open, *pr)
		}
	}
	return open, nil
}

func (c *Client) ListPRComments(ctx context.Context, number int) ([]github.PRComment, error) {
	if c.ListPRCommentsFunc != nil {
		return c.ListPRCommentsFunc(ctx, number)
	}
	return nil, nil
}

func (c *Client) CollaboratorPermission(ctx context.Context, login string) (string, error) {
	if c.CollaboratorPermissionFunc != nil {
		return c.CollaboratorPermissionFunc(ctx, login)
	}
	if c.PermissionErr != nil {
		return "", c.PermissionErr
	}
	if permission, ok := c.Permissions[login]; ok {
		return permission, nil
	}
	return "write", nil
}

func (c *Client) AuthenticatedLogin(ctx context.Context) (string, error) {
	if c.AuthenticatedLoginFunc != nil {
		return c.AuthenticatedLoginFunc(ctx)
	}
	return "sandman", nil
}

func (c *Client) ListIssueComments(ctx context.Context, number int) ([]github.IssueComment, error) {
	record(c, &c.ListIssueCommentsCalls, number)
	if c.ListIssueCommentsFunc != nil {
		return c.ListIssueCommentsFunc(ctx, number)
	}
	return c.IssueComments[number], nil
}

func (c *Client) ListSubIssues(ctx context.Context, parent int) ([]int, error) {
	record(c, &c.ListSubIssuesCalls, parent)
	if c.ListSubIssuesFunc != nil {
		return c.ListSubIssuesFunc(ctx, parent)
	}
	if c.SubIssuesErr != nil {
		return nil, c.SubIssuesErr
	}
	return c.SubIssues[parent], nil
}

func (c *Client) RepoName(ctx context.Context) (string, error) {
	if c.RepoNameFunc != nil {
		return c.RepoNameFunc(ctx)
	}
	return "owner/repo", nil
}

func (c *Client) EditComment(ctx context.Context, commentID, body string) error {
	if c.EditCommentFunc != nil {
		return c.EditCommentFunc(ctx, commentID, body)
	}
	return nil
}

func (c *Client) EditPRBody(ctx context.Context, prNumber int, body string) error {
	record(c, &c.EditPRBodyCalls, prNumber)
	if c.EditPRBodyFunc != nil {
		return c.EditPRBodyFunc(ctx, prNumber, body)
	}
	return nil
}

func (c *Client) AddCommentReaction(ctx context.Context, commentID, content string) (string, error) {
	if c.AddCommentReactionFunc != nil {
		return c.AddCommentReactionFunc(ctx, commentID, content)
	}
	return "reaction", nil
}

func (c *Client) AddIssueReaction(ctx context.Context, issueNumber int, content string) (string, error) {
	if c.AddIssueReactionFunc != nil {
		return c.AddIssueReactionFunc(ctx, issueNumber, content)
	}
	return "reaction", nil
}

func (c *Client) RemoveCommentReaction(ctx context.Context, commentID, reactionID string) error {
	if c.RemoveCommentReactionFunc != nil {
		return c.RemoveCommentReactionFunc(ctx, commentID, reactionID)
	}
	return nil
}

func (c *Client) RemoveIssueReaction(ctx context.Context, issueNumber int, reactionID string) error {
	if c.RemoveIssueReactionFunc != nil {
		return c.RemoveIssueReactionFunc(ctx, issueNumber, reactionID)
	}
	return nil
}

// ClosePR marks the pull request of PRs with that number closed.
func (c *Client) ClosePR(ctx context.Context, prNumber int) error {
	record(c, &c.ClosePRCalls, prNumber)
	if c.ClosePRFunc != nil {
		return c.ClosePRFunc(ctx, prNumber)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for branch, pr := range c.PRs {
		if pr != nil && pr.Number == prNumber {
			closed := *pr
			closed.State = "closed"
			c.PRs[branch] = &closed
		}
	}
	return nil
}

func record[T any](c *Client, calls *[]T, call T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*calls = append(*calls, call)
}
