package githubtest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

func offers[T any](client github.Client) bool {
	_, ok := any(client).(T)
	return ok
}

type replacementFinder interface {
	FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error)
}

// A capability a fake gains by accident silently changes which path a test
// takes. Client offers only collaborator permissions, Core offers nothing, and
// an adapter adds its own capability and no other.
func TestCapabilitiesAreOptIn(t *testing.T) {
	t.Parallel()
	core := Core(&Client{})
	tests := []struct {
		name    string
		offered func(github.Client) bool
		with    github.Client
	}{
		{"CollaboratorPermissionReader", offers[github.CollaboratorPermissionReader], &Client{}},
		{"IssueContentFetcher", offers[github.IssueContentFetcher], struct {
			github.Client
			IssueContentFetcher
		}{Client: core}},
		{"IssueStateFetcher", offers[github.IssueStateFetcher], struct {
			github.Client
			IssueStateFetcher
		}{Client: core}},
		{"DefaultBranchFetcher", offers[github.DefaultBranchFetcher], struct {
			github.Client
			DefaultBranchFetcher
		}{Client: core}},
		{"ImplementedPRFinder", offers[github.ImplementedPRFinder], struct {
			github.Client
			ImplementedPRFinder
		}{Client: core}},
		{"OpenIssueLister", offers[github.OpenIssueLister], struct {
			github.Client
			OpenIssueLister
		}{Client: core}},
		{"IssueCommentPoster", offers[github.IssueCommentPoster], struct {
			github.Client
			IssueCommentPoster
		}{Client: core}},
		{"IssueLabeler", offers[github.IssueLabeler], struct {
			github.Client
			IssueLabeler
		}{Client: core}},
		{"PRReviewLister", offers[github.PRReviewLister], struct {
			github.Client
			PRReviewLister
		}{Client: core}},
		{"PRReviewCommentLister", offers[github.PRReviewCommentLister], struct {
			github.Client
			PRReviewCommentLister
		}{Client: core}},
		{"CIRerunClient", offers[github.CIRerunClient], struct {
			github.Client
			CIRerunClient
		}{Client: core}},
		{"ManagedCIPullRequestIdentityProvider", offers[github.ManagedCIPullRequestIdentityProvider], struct {
			github.Client
			ManagedCIPullRequestIdentityProvider
		}{Client: core}},
		{"ManagedCIObserver", offers[github.ManagedCIObserver], struct {
			github.Client
			ManagedCIObserver
		}{Client: core}},
		{"ManagedCIExecutionJobsReader", offers[github.ManagedCIExecutionJobsReader], struct {
			github.Client
			ManagedCIExecutionJobsReader
		}{Client: core}},
		{"ManagedCIActiveExecutionObserver", offers[github.ManagedCIActiveExecutionObserver], struct {
			github.Client
			ManagedCIActiveExecutionObserver
		}{Client: core}},
		{"ManagedCIExecutionRefresher", offers[github.ManagedCIExecutionRefresher], struct {
			github.Client
			ManagedCIExecutionRefresher
		}{Client: core}},
		{"ManagedCIExecutionFailureObserver", offers[github.ManagedCIExecutionFailureObserver], struct {
			github.Client
			ManagedCIExecutionFailureObserver
		}{Client: core}},
		{"ManagedCIReplacementFinder", offers[replacementFinder], struct {
			github.Client
			ManagedCIReplacementFinder
		}{Client: core}},
		{"ManagedCIRerunner", offers[github.ManagedCIRerunner], struct {
			github.Client
			ManagedCIRerunner
		}{Client: core}},
	}
	for _, capability := range tests {
		if capability.offered(core) {
			t.Errorf("Core offers %s", capability.name)
		}
		for _, other := range tests {
			if want, got := capability.name == other.name, capability.offered(other.with); got != want {
				t.Errorf("client with %s offers %s = %t, want %t", other.name, capability.name, got, want)
			}
		}
	}
}

func TestClientAnswersFromFixtures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := &Client{
		Issues:        map[int]*github.Issue{42: {Number: 42, BlockedBy: []int{7}}},
		PRs:           map[string]*github.PR{"42-work": {Number: 17, State: "open", HeadRefName: "42-work"}, "gone": nil},
		IssueComments: map[int][]github.IssueComment{42: {{ID: "1"}}},
		SubIssues:     map[int][]int{42: {43}},
		SearchResult:  []github.Issue{{Number: 9}},
		Permissions:   map[string]string{"visitor": "read"},
	}

	issue, err := client.FetchIssue(ctx, 42)
	if err != nil || issue == nil || issue.Number != 42 {
		t.Errorf("FetchIssue = %+v, %v", issue, err)
	}
	if missing, err := client.FetchIssue(ctx, 1); missing != nil || err != nil {
		t.Errorf("FetchIssue of an unknown Issue = %+v, %v, want nothing", missing, err)
	}
	if blockers, err := client.FetchIssueDependencies(ctx, 42); err != nil || !slices.Equal(blockers, []int{7}) {
		t.Errorf("FetchIssueDependencies = %v, %v", blockers, err)
	}
	for _, branch := range []string{"gone", "unknown"} {
		if pr, err := client.FindPRByBranch(ctx, branch); pr != nil || err != nil {
			t.Errorf("FindPRByBranch(%q) = %+v, %v, want nothing", branch, pr, err)
		}
	}
	if found, err := client.SearchIssues(ctx, "q"); err != nil || len(found) != 1 || found[0].Number != 9 {
		t.Errorf("SearchIssues = %v, %v", found, err)
	}
	if comments, err := client.ListIssueComments(ctx, 42); err != nil || len(comments) != 1 {
		t.Errorf("ListIssueComments = %v, %v", comments, err)
	}
	if children, err := client.ListSubIssues(ctx, 42); err != nil || !slices.Equal(children, []int{43}) {
		t.Errorf("ListSubIssues = %v, %v", children, err)
	}
	for login, want := range map[string]string{"visitor": "read", "maintainer": "write"} {
		if permission, err := client.CollaboratorPermission(ctx, login); err != nil || permission != want {
			t.Errorf("CollaboratorPermission(%q) = %q, %v, want %q", login, permission, err, want)
		}
	}

	if open, err := client.ListOpenPRs(ctx); err != nil || len(open) != 1 {
		t.Errorf("ListOpenPRs = %v, %v, want the open pull request", open, err)
	}
	if err := client.ClosePR(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if pr, err := client.FetchPR(ctx, 17); err != nil || pr == nil || pr.State != "closed" {
		t.Errorf("FetchPR after ClosePR = %+v, %v, want it closed", pr, err)
	}
	if open, err := client.ListOpenPRs(ctx); err != nil || len(open) != 0 {
		t.Errorf("ListOpenPRs after ClosePR = %v, %v, want none", open, err)
	}
	if !slices.Equal(client.ClosePRCalls, []int{17}) || !slices.Equal(client.SearchCalls, []string{"q"}) ||
		!slices.Equal(client.ListIssueCommentsCalls, []int{42}) || !slices.Equal(client.ListSubIssuesCalls, []int{42}) {
		t.Errorf("recorded calls = close %v, search %v, comments %v, sub-issues %v",
			client.ClosePRCalls, client.SearchCalls, client.ListIssueCommentsCalls, client.ListSubIssuesCalls)
	}
}

func TestClientErrorsFailTheirMethod(t *testing.T) {
	t.Parallel()
	ctx, boom := t.Context(), errors.New("boom")
	client := &Client{IssueErr: boom, FindPRErr: boom, SearchErr: boom, SubIssuesErr: boom, PermissionErr: boom}
	for method, call := range map[string]func() error{
		"FetchIssue":             func() error { _, err := client.FetchIssue(ctx, 1); return err },
		"FetchIssueDependencies": func() error { _, err := client.FetchIssueDependencies(ctx, 1); return err },
		"FindPRByBranch":         func() error { _, err := client.FindPRByBranch(ctx, "b"); return err },
		"SearchIssues":           func() error { _, err := client.SearchIssues(ctx, "q"); return err },
		"ListSubIssues":          func() error { _, err := client.ListSubIssues(ctx, 1); return err },
		"CollaboratorPermission": func() error { _, err := client.CollaboratorPermission(ctx, "l"); return err },
	} {
		if err := call(); !errors.Is(err, boom) {
			t.Errorf("%s error = %v, want the programmed one", method, err)
		}
	}
}

// Every core method can be reprogrammed on its own.
func TestClientHooksReplaceTheAnswer(t *testing.T) {
	t.Parallel()
	ctx, hooked := t.Context(), errors.New("hooked")
	client := &Client{
		FetchIssueFunc:             func(context.Context, int) (*github.Issue, error) { return nil, hooked },
		FetchIssueDependenciesFunc: func(context.Context, int) ([]int, error) { return nil, hooked },
		FetchPRFunc:                func(context.Context, int) (*github.PR, error) { return nil, hooked },
		FindPRByBranchFunc:         func(context.Context, string) (*github.PR, error) { return nil, hooked },
		SearchIssuesFunc:           func(context.Context, string) ([]github.Issue, error) { return nil, hooked },
		ListOpenPRsFunc:            func(context.Context) ([]github.PR, error) { return nil, hooked },
		ListPRCommentsFunc:         func(context.Context, int) ([]github.PRComment, error) { return nil, hooked },
		CollaboratorPermissionFunc: func(context.Context, string) (string, error) { return "", hooked },
		AuthenticatedLoginFunc:     func(context.Context) (string, error) { return "", hooked },
		ListIssueCommentsFunc:      func(context.Context, int) ([]github.IssueComment, error) { return nil, hooked },
		ListSubIssuesFunc:          func(context.Context, int) ([]int, error) { return nil, hooked },
		RepoNameFunc:               func(context.Context) (string, error) { return "", hooked },
		EditCommentFunc:            func(context.Context, string, string) error { return hooked },
		EditPRBodyFunc:             func(context.Context, int, string) error { return hooked },
		AddCommentReactionFunc:     func(context.Context, string, string) (string, error) { return "", hooked },
		AddIssueReactionFunc:       func(context.Context, int, string) (string, error) { return "", hooked },
		RemoveCommentReactionFunc:  func(context.Context, string, string) error { return hooked },
		RemoveIssueReactionFunc:    func(context.Context, int, string) error { return hooked },
		ClosePRFunc:                func(context.Context, int) error { return hooked },
	}
	calls := func(client *Client) map[string]error {
		errs := map[string]error{}
		_, errs["FetchIssue"] = client.FetchIssue(ctx, 1)
		_, errs["FetchIssueDependencies"] = client.FetchIssueDependencies(ctx, 1)
		_, errs["FetchPR"] = client.FetchPR(ctx, 1)
		_, errs["FindPRByBranch"] = client.FindPRByBranch(ctx, "b")
		_, errs["SearchIssues"] = client.SearchIssues(ctx, "q")
		_, errs["ListOpenPRs"] = client.ListOpenPRs(ctx)
		_, errs["ListPRComments"] = client.ListPRComments(ctx, 1)
		_, errs["CollaboratorPermission"] = client.CollaboratorPermission(ctx, "l")
		_, errs["AuthenticatedLogin"] = client.AuthenticatedLogin(ctx)
		_, errs["ListIssueComments"] = client.ListIssueComments(ctx, 1)
		_, errs["ListSubIssues"] = client.ListSubIssues(ctx, 1)
		_, errs["RepoName"] = client.RepoName(ctx)
		errs["EditComment"] = client.EditComment(ctx, "1", "body")
		errs["EditPRBody"] = client.EditPRBody(ctx, 1, "body")
		_, errs["AddCommentReaction"] = client.AddCommentReaction(ctx, "1", "eyes")
		_, errs["AddIssueReaction"] = client.AddIssueReaction(ctx, 1, "eyes")
		errs["RemoveCommentReaction"] = client.RemoveCommentReaction(ctx, "1", "2")
		errs["RemoveIssueReaction"] = client.RemoveIssueReaction(ctx, 1, "2")
		errs["ClosePR"] = client.ClosePR(ctx, 1)
		return errs
	}
	for method, err := range calls(client) {
		if !errors.Is(err, hooked) {
			t.Errorf("%s ignored its hook: %v", method, err)
		}
	}
	for method, err := range calls(&Client{}) {
		if err != nil {
			t.Errorf("zero-value %s error = %v, want none", method, err)
		}
	}
	if len(client.EditPRBodyCalls) != 1 || len(client.ClosePRCalls) != 1 || len(client.SearchCalls) != 1 {
		t.Error("a hooked call was not recorded")
	}
}

func TestClientRunsOnFindPRByBranchBeforeEachAnswer(t *testing.T) {
	t.Parallel()
	pr := &github.PR{Number: 7, State: "open"}
	client := &Client{PRs: map[string]*github.PR{"b": pr}}
	lookups := 0
	client.OnFindPRByBranch = func() {
		if lookups++; lookups == 2 {
			pr.State = "closed"
		}
	}
	for _, want := range []string{"open", "closed"} {
		if got, err := client.FindPRByBranch(t.Context(), "b"); err != nil || got.State != want {
			t.Fatalf("lookup %d = %+v, %v, want state %q", lookups, got, err, want)
		}
	}
	client.FindPRByBranchFunc = func(context.Context, string) (*github.PR, error) { return nil, nil }
	if _, err := client.FindPRByBranch(t.Context(), "b"); err != nil || lookups != 3 {
		t.Fatalf("lookups = %d, %v, want 3: the hook runs before a replaced answer too", lookups, err)
	}
}

func TestClientIsSafeForConcurrentCalls(t *testing.T) {
	t.Parallel()
	client := &Client{PRs: map[string]*github.PR{"b": {Number: 1, State: "open"}}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = client.SearchIssues(t.Context(), "q")
			_ = client.ClosePR(t.Context(), 1)
			_, _ = client.FindPRByBranch(t.Context(), "b")
		})
	}
	wg.Wait()
	if len(client.SearchCalls) != 8 || len(client.ClosePRCalls) != 8 {
		t.Fatalf("recorded %d searches and %d closes, want 8 each", len(client.SearchCalls), len(client.ClosePRCalls))
	}
}
