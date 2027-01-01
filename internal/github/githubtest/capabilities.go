package githubtest

import (
	"context"

	"github.com/rafaelromao/sandman/internal/github"
)

// The adapters below each give a test client one optional capability. Embed
// one next to *Client, and only that capability is added. An adapter without
// its function panics when it is called, so a test cannot take an unprogrammed
// answer for a real one.

// IssueContentFetcher implements github.IssueContentFetcher.
type IssueContentFetcher func(ctx context.Context, number int) (*github.Issue, error)

func (f IssueContentFetcher) FetchIssueContent(ctx context.Context, number int) (*github.Issue, error) {
	return f(ctx, number)
}

// IssueStateFetcher implements github.IssueStateFetcher.
type IssueStateFetcher func(ctx context.Context, number int) (string, error)

func (f IssueStateFetcher) FetchIssueState(ctx context.Context, number int) (string, error) {
	return f(ctx, number)
}

// DefaultBranchFetcher implements github.DefaultBranchFetcher.
type DefaultBranchFetcher func(ctx context.Context) (string, error)

func (f DefaultBranchFetcher) FetchDefaultBranch(ctx context.Context) (string, error) {
	return f(ctx)
}

// ImplementedPRFinder implements github.ImplementedPRFinder.
type ImplementedPRFinder func(ctx context.Context, baseBranch string, issues []int) (map[int]github.ImplementingPR, error)

func (f ImplementedPRFinder) FindImplementingPRs(ctx context.Context, baseBranch string, issues []int) (map[int]github.ImplementingPR, error) {
	return f(ctx, baseBranch, issues)
}

// MergedClosingPRFinder implements github.MergedClosingPRFinder.
type MergedClosingPRFinder func(ctx context.Context, issues []int) (map[int]github.ClosingPRs, error)

func (f MergedClosingPRFinder) FindMergedClosingPRs(ctx context.Context, issues []int) (map[int]github.ClosingPRs, error) {
	return f(ctx, issues)
}

// OpenIssueLister implements github.OpenIssueLister.
type OpenIssueLister func(ctx context.Context) ([]github.Issue, error)

func (f OpenIssueLister) ListOpenIssues(ctx context.Context) ([]github.Issue, error) {
	return f(ctx)
}

// IssueCommentPoster implements github.IssueCommentPoster.
type IssueCommentPoster func(ctx context.Context, issueNumber int, body string) error

func (f IssueCommentPoster) PostIssueComment(ctx context.Context, issueNumber int, body string) error {
	return f(ctx, issueNumber, body)
}

// IssueLabeler implements github.IssueLabeler.
type IssueLabeler struct {
	EnsureLabelFunc      func(ctx context.Context, label github.StatusLabel) error
	AddIssueLabelFunc    func(ctx context.Context, issueNumber int, name string) error
	RemoveIssueLabelFunc func(ctx context.Context, issueNumber int, name string) error
}

func (l IssueLabeler) EnsureLabel(ctx context.Context, label github.StatusLabel) error {
	return l.EnsureLabelFunc(ctx, label)
}

func (l IssueLabeler) AddIssueLabel(ctx context.Context, issueNumber int, name string) error {
	return l.AddIssueLabelFunc(ctx, issueNumber, name)
}

func (l IssueLabeler) RemoveIssueLabel(ctx context.Context, issueNumber int, name string) error {
	return l.RemoveIssueLabelFunc(ctx, issueNumber, name)
}

// PRReviewLister implements github.PRReviewLister.
type PRReviewLister func(ctx context.Context, number int) ([]github.PRReview, error)

func (f PRReviewLister) ListPRReviews(ctx context.Context, number int) ([]github.PRReview, error) {
	return f(ctx, number)
}

// PRReviewCommentLister implements github.PRReviewCommentLister.
type PRReviewCommentLister func(ctx context.Context, number int) ([]github.PRReviewComment, error)

func (f PRReviewCommentLister) ListPRReviewComments(ctx context.Context, number int) ([]github.PRReviewComment, error) {
	return f(ctx, number)
}

// CIRerunClient implements github.CIRerunClient.
type CIRerunClient struct {
	ListWorkflowJobsFunc func(ctx context.Context, runID string) ([]github.CIWorkflowJob, error)
	RerunWorkflowJobFunc func(ctx context.Context, jobID int64) error
}

func (c CIRerunClient) ListWorkflowJobs(ctx context.Context, runID string) ([]github.CIWorkflowJob, error) {
	return c.ListWorkflowJobsFunc(ctx, runID)
}

func (c CIRerunClient) RerunWorkflowJob(ctx context.Context, jobID int64) error {
	return c.RerunWorkflowJobFunc(ctx, jobID)
}

// ManagedCIPullRequestIdentityProvider implements
// github.ManagedCIPullRequestIdentityProvider.
type ManagedCIPullRequestIdentityProvider func(ctx context.Context, pullRequest int) (github.ManagedCIPullRequestIdentity, error)

func (f ManagedCIPullRequestIdentityProvider) FetchManagedCIPullRequestIdentity(ctx context.Context, pullRequest int) (github.ManagedCIPullRequestIdentity, error) {
	return f(ctx, pullRequest)
}

// ManagedCIObserver implements github.ManagedCIObserver.
type ManagedCIObserver func(ctx context.Context, request github.ManagedCIRequest) (github.ManagedCIObservation, error)

func (f ManagedCIObserver) ObserveManagedCI(ctx context.Context, request github.ManagedCIRequest) (github.ManagedCIObservation, error) {
	return f(ctx, request)
}

// ManagedCIExecutionJobsReader implements github.ManagedCIExecutionJobsReader.
type ManagedCIExecutionJobsReader func(ctx context.Context, execution github.ManagedCIExecution) ([]github.ManagedCIJobEvidence, error)

func (f ManagedCIExecutionJobsReader) ReadManagedCIExecutionJobs(ctx context.Context, execution github.ManagedCIExecution) ([]github.ManagedCIJobEvidence, error) {
	return f(ctx, execution)
}

// ManagedCIActiveExecutionObserver implements
// github.ManagedCIActiveExecutionObserver.
type ManagedCIActiveExecutionObserver func(ctx context.Context, request github.ManagedCIActiveExecutionRequest) (github.ManagedCIExecution, error)

func (f ManagedCIActiveExecutionObserver) ObserveManagedCIActiveExecution(ctx context.Context, request github.ManagedCIActiveExecutionRequest) (github.ManagedCIExecution, error) {
	return f(ctx, request)
}

// ManagedCIExecutionRefresher implements github.ManagedCIExecutionRefresher.
type ManagedCIExecutionRefresher func(ctx context.Context, execution github.ManagedCIExecution) (github.ManagedCIExecution, error)

func (f ManagedCIExecutionRefresher) RefreshManagedCIExecution(ctx context.Context, execution github.ManagedCIExecution) (github.ManagedCIExecution, error) {
	return f(ctx, execution)
}

// ManagedCIExecutionFailureObserver implements
// github.ManagedCIExecutionFailureObserver.
type ManagedCIExecutionFailureObserver func(ctx context.Context, execution github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error)

func (f ManagedCIExecutionFailureObserver) DiagnoseManagedCIExecutionFailure(ctx context.Context, execution github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error) {
	return f(ctx, execution)
}

// ManagedCIReplacementFinder finds the execution that replaced a completed
// source, as github.CLIClient does.
type ManagedCIReplacementFinder func(ctx context.Context, source github.ManagedCIExecution) (*github.ManagedCIExecution, error)

func (f ManagedCIReplacementFinder) FindManagedCIReplacement(ctx context.Context, source github.ManagedCIExecution) (*github.ManagedCIExecution, error) {
	return f(ctx, source)
}

// ManagedCIRerunner implements github.ManagedCIRerunner.
type ManagedCIRerunner func(ctx context.Context, source github.ManagedCIExecution) github.ManagedCIRerunResult

func (f ManagedCIRerunner) RerunFailedManagedCIJobs(ctx context.Context, source github.ManagedCIExecution) github.ManagedCIRerunResult {
	return f(ctx, source)
}
