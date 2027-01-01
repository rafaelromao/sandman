package batch

import (
	"errors"
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// everyCapabilityClient has every optional capability a Run may use.
type everyCapabilityClient struct {
	*githubtest.Client
	githubtest.IssueContentFetcher
	githubtest.IssueStateFetcher
	githubtest.DefaultBranchFetcher
	githubtest.ImplementedPRFinder
	githubtest.MergedClosingPRFinder
	githubtest.OpenIssueLister
	githubtest.IssueCommentPoster
	githubtest.IssueLabeler
	githubtest.PRReviewLister
	githubtest.PRReviewCommentLister
	githubtest.CIRerunClient
	githubtest.ManagedCIPullRequestIdentityProvider
	githubtest.ManagedCIObserver
	githubtest.ManagedCIExecutionJobsReader
	githubtest.ManagedCIActiveExecutionObserver
	githubtest.ManagedCIExecutionRefresher
	githubtest.ManagedCIExecutionFailureObserver
	githubtest.ManagedCIReplacementFinder
	githubtest.ManagedCIRerunner
}

// resolvedRoles returns the type behind each role, by field name. It reports an
// optional role that tells its callers the opposite of what is behind it.
func resolvedRoles(t *testing.T, roles githubRoles) map[string]reflect.Type {
	t.Helper()
	resolved := map[string]reflect.Type{}
	value := reflect.ValueOf(roles)
	for i := range value.NumField() {
		name, field := value.Type().Field(i).Name, value.Field(i)
		if name == "client" {
			continue
		}
		supported, optional := false, field.Kind() == reflect.Struct
		if optional {
			supported, field = field.FieldByName("supported").Bool(), field.FieldByName("role")
		}
		if field.IsNil() {
			t.Errorf("role %s is nil", name)
			continue
		}
		behind := field.Elem().Type()
		if missing := behind == reflect.TypeFor[missingGitHubRole](); optional && supported == missing {
			t.Errorf("role %s: supported = %t behind %s", name, supported, behind)
		}
		resolved[name] = behind
	}
	if len(resolved) != 20 {
		t.Errorf("resolved %d roles, want 20", len(resolved))
	}
	return resolved
}

func TestResolveGitHubRolesUsesEveryCapabilityOfTheClient(t *testing.T) {
	t.Parallel()
	for name, client := range map[string]github.Client{
		"every capability": &everyCapabilityClient{Client: &githubtest.Client{}},
		// A production client that lost a capability would degrade silently.
		"production": &github.CLIClient{},
	} {
		roles := resolveGitHubRoles(client)
		if roles.client != client {
			t.Errorf("%s: the core client is %T", name, roles.client)
		}
		for role, behind := range resolvedRoles(t, roles) {
			if behind != reflect.TypeOf(client) {
				t.Errorf("%s: role %s is %v, want the client", name, role, behind)
			}
		}
	}
}

func TestResolveGitHubRolesFallsBackToNoOps(t *testing.T) {
	t.Parallel()
	for name, client := range map[string]github.Client{"core only": githubtest.Core(&githubtest.Client{}), "no client": nil} {
		for role, behind := range resolvedRoles(t, resolveGitHubRoles(client)) {
			if behind != reflect.TypeFor[missingGitHubRole]() {
				t.Errorf("%s: role %s is %v, want the no-op", name, role, behind)
			}
		}
	}
}

// The callers of these roles ask first. If one ever forgets, the no-op must
// not look like an answer from GitHub.
func TestOptionalGitHubRolesFailClosedWithoutTheCapability(t *testing.T) {
	t.Parallel()
	ctx, roles := t.Context(), resolveGitHubRoles(nil)
	labels, _ := roles.issueLabels.get()
	jobs, _ := roles.workflowJobReruns.get()
	for name, call := range map[string]func() error{
		"issueComments": func() error { return roles.issueComments.role.PostIssueComment(ctx, 1, "body") },
		"implementedPRs": func() error {
			_, err := roles.implementedPRs.role.FindImplementingPRs(ctx, "main", []int{1})
			return err
		},
		"mergedClosingPRs": func() error {
			_, err := roles.mergedClosingPRs.role.FindMergedClosingPRs(ctx, []int{1})
			return err
		},
		"ensure label":   func() error { return labels.EnsureLabel(ctx, github.StatusLabel{}) },
		"add label":      func() error { return labels.AddIssueLabel(ctx, 1, "label") },
		"remove label":   func() error { return labels.RemoveIssueLabel(ctx, 1, "label") },
		"reviews":        func() error { _, err := roles.reviews.role.ListPRReviews(ctx, 1); return err },
		"reviewComments": func() error { _, err := roles.reviewComments.role.ListPRReviewComments(ctx, 1); return err },
		"pullRequest":    func() error { _, err := roles.pullRequest.role.FetchManagedCIPullRequestIdentity(ctx, 1); return err },
		"managedCI": func() error {
			_, err := roles.managedCI.role.ObserveManagedCI(ctx, github.ManagedCIRequest{})
			return err
		},
		"executionRefresh": func() error {
			_, err := roles.executionRefresh.role.RefreshManagedCIExecution(ctx, github.ManagedCIExecution{})
			return err
		},
		"replacements": func() error {
			_, err := roles.replacements.role.FindManagedCIReplacement(ctx, github.ManagedCIExecution{})
			return err
		},
		"list jobs": func() error { _, err := jobs.ListWorkflowJobs(ctx, "1"); return err },
		"rerun job": func() error { return jobs.RerunWorkflowJob(ctx, 1) },
	} {
		if err := call(); !errors.Is(err, errMissingGitHubRole) {
			t.Errorf("%s = %v, want %v", name, err, errMissingGitHubRole)
		}
	}
	if result := roles.managedCIReruns.role.RerunFailedManagedCIJobs(ctx, github.ManagedCIExecution{}); result.Outcome != github.ManagedCIRerunNotSent || result.Committed() {
		t.Errorf("managedCIReruns = %+v, want no request sent", result)
	}
}
