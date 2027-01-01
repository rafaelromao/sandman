package batch

import (
	"context"
	"errors"

	"github.com/rafaelromao/sandman/internal/github"
)

// githubRoles is what this package needs from GitHub: the core client and one role
// per optional capability. resolveGitHubRoles asks the client once which
// capabilities it has; no other code may ask it again (see
// github_role_guard_test.go).
//
// The client is a named field, so the roles cannot stand in for it and lose
// the capabilities on the way. The zero value has no client and no roles.
type githubRoles struct {
	client github.Client

	// These roles are called without asking first: the no-op's answer is what
	// the callers do without the capability. The two Issue roles then read the
	// full Issue, so they need a client.
	issueContent      github.IssueContentFetcher
	issueState        github.IssueStateFetcher
	openIssues        github.OpenIssueLister
	defaultBranch     github.DefaultBranchFetcher
	permissions       github.CollaboratorPermissionReader
	executionJobs     github.ManagedCIExecutionJobsReader
	activeExecution   github.ManagedCIActiveExecutionObserver
	executionFailures github.ManagedCIExecutionFailureObserver

	// The callers of these roles ask first, because they do something else
	// without the capability. Two callers of one role may do different things.
	issueComments     optionalRole[github.IssueCommentPoster]
	implementedPRs    optionalRole[github.ImplementedPRFinder]
	mergedClosingPRs  optionalRole[github.MergedClosingPRFinder]
	issueLabels       optionalRole[github.IssueLabeler]
	reviews           optionalRole[github.PRReviewLister]
	reviewComments    optionalRole[github.PRReviewCommentLister]
	pullRequest       optionalRole[github.ManagedCIPullRequestIdentityProvider]
	managedCI         optionalRole[github.ManagedCIObserver]
	executionRefresh  optionalRole[github.ManagedCIExecutionRefresher]
	replacements      optionalRole[managedCIReplacementLookup]
	managedCIReruns   optionalRole[github.ManagedCIRerunner]
	workflowJobReruns optionalRole[github.CIRerunClient]
}

// managedCIReplacementLookup finds the execution that replaced a completed
// source execution, whoever started it.
type managedCIReplacementLookup interface {
	FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error)
}

// optionalRole is a role whose callers must know whether the client has it.
type optionalRole[T any] struct {
	role      T
	supported bool
}

// get returns the role and whether the client has it. Once resolved, the role
// is never nil: without the capability it is the no-op.
func (r optionalRole[T]) get() (T, bool) { return r.role, r.supported }

// githubRole asks client for the capability T, and answers with missing when
// client does not have it.
func githubRole[T any](client github.Client, missing T) optionalRole[T] {
	if role, ok := any(client).(T); ok {
		return optionalRole[T]{role: role, supported: true}
	}
	return optionalRole[T]{role: missing}
}

// resolveGitHubRoles is the one place that finds out what client can do. A
// nil client has no capability.
func resolveGitHubRoles(client github.Client) githubRoles {
	missing := missingGitHubRole{client}
	return githubRoles{
		client: client,

		issueContent:      githubRole[github.IssueContentFetcher](client, missing).role,
		issueState:        githubRole[github.IssueStateFetcher](client, missing).role,
		openIssues:        githubRole[github.OpenIssueLister](client, missing).role,
		defaultBranch:     githubRole[github.DefaultBranchFetcher](client, missing).role,
		permissions:       githubRole[github.CollaboratorPermissionReader](client, missing).role,
		executionJobs:     githubRole[github.ManagedCIExecutionJobsReader](client, missing).role,
		activeExecution:   githubRole[github.ManagedCIActiveExecutionObserver](client, missing).role,
		executionFailures: githubRole[github.ManagedCIExecutionFailureObserver](client, missing).role,

		issueComments:     githubRole[github.IssueCommentPoster](client, missing),
		implementedPRs:    githubRole[github.ImplementedPRFinder](client, missing),
		mergedClosingPRs:  githubRole[github.MergedClosingPRFinder](client, missing),
		issueLabels:       githubRole[github.IssueLabeler](client, missing),
		reviews:           githubRole[github.PRReviewLister](client, missing),
		reviewComments:    githubRole[github.PRReviewCommentLister](client, missing),
		pullRequest:       githubRole[github.ManagedCIPullRequestIdentityProvider](client, missing),
		managedCI:         githubRole[github.ManagedCIObserver](client, missing),
		executionRefresh:  githubRole[github.ManagedCIExecutionRefresher](client, missing),
		replacements:      githubRole[managedCIReplacementLookup](client, missing),
		managedCIReruns:   githubRole[github.ManagedCIRerunner](client, missing),
		workflowJobReruns: githubRole[github.CIRerunClient](client, missing),
	}
}

// missingGitHubRole is the no-op of every role: what the callers get from a
// client without the capability.
type missingGitHubRole struct{ client github.Client }

// errMissingGitHubRole is the answer of a no-op whose caller should have asked
// first. An empty answer would claim that GitHub was read.
var errMissingGitHubRole = errors.New("the GitHub client does not support this operation")

// FetchIssueContent reads the full Issue instead.
func (m missingGitHubRole) FetchIssueContent(ctx context.Context, number int) (*github.Issue, error) {
	return m.client.FetchIssue(ctx, number)
}

// FetchIssueState reads the full Issue instead. An unknown Issue has no state.
func (m missingGitHubRole) FetchIssueState(ctx context.Context, number int) (string, error) {
	issue, err := m.client.FetchIssue(ctx, number)
	if err != nil || issue == nil {
		return "", err
	}
	return issue.State, nil
}

// ListOpenIssues finds nothing, so Specification discovery adds no child.
func (missingGitHubRole) ListOpenIssues(context.Context) ([]github.Issue, error) { return nil, nil }

// FetchDefaultBranch leaves the Base branch unknown.
func (missingGitHubRole) FetchDefaultBranch(context.Context) (string, error) {
	return "", errors.New("the GitHub client cannot report it")
}

// CollaboratorPermission names a permission that never allows a write, so no
// review author is trusted.
func (missingGitHubRole) CollaboratorPermission(context.Context, string) (string, error) {
	return "unsupported", nil
}

// ReadManagedCIExecutionJobs reports no job, so no job supersedes a failure of
// the source.
func (missingGitHubRole) ReadManagedCIExecutionJobs(context.Context, github.ManagedCIExecution) ([]github.ManagedCIJobEvidence, error) {
	return nil, nil
}

// ObserveManagedCIActiveExecution fails, so the caller refreshes the retained
// execution instead.
func (missingGitHubRole) ObserveManagedCIActiveExecution(context.Context, github.ManagedCIActiveExecutionRequest) (github.ManagedCIExecution, error) {
	return github.ManagedCIExecution{}, errors.New("managed CI active execution observer is unavailable")
}

// DiagnoseManagedCIExecutionFailure reports no evidence. The failure stays
// unknown, which is not a failed read.
func (missingGitHubRole) DiagnoseManagedCIExecutionFailure(context.Context, github.ManagedCIExecution) ([]github.ManagedCIFailureEvidence, error) {
	return nil, nil
}

// The callers of the methods below ask first and never reach them.

func (missingGitHubRole) PostIssueComment(context.Context, int, string) error {
	return errMissingGitHubRole
}

func (missingGitHubRole) FindImplementingPRs(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) FindMergedClosingPRs(context.Context, []int) (map[int]github.ClosingPRs, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) EnsureLabel(context.Context, github.StatusLabel) error {
	return errMissingGitHubRole
}

func (missingGitHubRole) AddIssueLabel(context.Context, int, string) error {
	return errMissingGitHubRole
}

func (missingGitHubRole) RemoveIssueLabel(context.Context, int, string) error {
	return errMissingGitHubRole
}

func (missingGitHubRole) ListPRReviews(context.Context, int) ([]github.PRReview, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) ListPRReviewComments(context.Context, int) ([]github.PRReviewComment, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) FetchManagedCIPullRequestIdentity(context.Context, int) (github.ManagedCIPullRequestIdentity, error) {
	return github.ManagedCIPullRequestIdentity{}, errMissingGitHubRole
}

func (missingGitHubRole) ObserveManagedCI(context.Context, github.ManagedCIRequest) (github.ManagedCIObservation, error) {
	return github.ManagedCIObservation{}, errMissingGitHubRole
}

func (missingGitHubRole) RefreshManagedCIExecution(context.Context, github.ManagedCIExecution) (github.ManagedCIExecution, error) {
	return github.ManagedCIExecution{}, errMissingGitHubRole
}

func (missingGitHubRole) FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) RerunFailedManagedCIJobs(context.Context, github.ManagedCIExecution) github.ManagedCIRerunResult {
	return github.ManagedCIRerunResult{Outcome: github.ManagedCIRerunNotSent, Cause: errMissingGitHubRole.Error()}
}

func (missingGitHubRole) ListWorkflowJobs(context.Context, string) ([]github.CIWorkflowJob, error) {
	return nil, errMissingGitHubRole
}

func (missingGitHubRole) RerunWorkflowJob(context.Context, int64) error { return errMissingGitHubRole }
