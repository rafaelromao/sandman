package github

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/testenv"
)

type fakeRunner struct {
	calls     []fakeCall
	responses []fakeResponse
}

type fakeCall struct {
	ctx  context.Context
	name string
	args []string
}

type fakeResponse struct {
	output string
	err    error
	// failure is gh's error output for a command that exits 1.
	failure string
}

type rateLimitRunner struct {
	calls int
}

func (r *rateLimitRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	r.calls++
	if r.calls == 1 {
		return exec.CommandContext(ctx, "sh", "-c", "printf 'rate limit; retry-after: 1' >&2; exit 1")
	}
	return exec.CommandContext(ctx, "echo", `{"login":"octocat"}`)
}

func (f *fakeRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	f.calls = append(f.calls, fakeCall{ctx: ctx, name: name, args: append([]string(nil), arg...)})
	idx := len(f.calls) - 1
	if idx < len(f.responses) && f.responses[idx].err != nil {
		return exec.Command("sh", "-c", "echo error >&2; exit 1")
	}
	if idx < len(f.responses) && f.responses[idx].failure != "" {
		return exec.Command("sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", f.responses[idx].failure)
	}
	if idx < len(f.responses) {
		return exec.CommandContext(ctx, "echo", f.responses[idx].output)
	}
	return exec.CommandContext(ctx, "echo")
}

func TestCLIClient_CIWorkflowRerunCapabilityUsesCurrentJobAPIEndpoints(t *testing.T) {
	t.Run("lists latest-attempt jobs", func(t *testing.T) {
		runner := &fakeRunner{responses: []fakeResponse{
			{output: `{"name":"sandman","owner":{"login":"owner"}}`},
			{output: `{"total_count":2,"jobs":[{"id":11,"run_id":101,"run_attempt":3,"name":"opencode-canary","status":"completed","conclusion":"failure"},{"id":12,"run_id":101,"run_attempt":3,"name":"quality-gate","status":"completed","conclusion":"failure"}]}`},
		}}
		client := &CLIClient{runner: runner}
		jobs, err := client.ListWorkflowJobs(context.Background(), "101")
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != 2 || jobs[0].ID != 11 || jobs[0].RunAttempt != 3 || jobs[1].Name != "quality-gate" {
			t.Fatalf("jobs = %+v, want both current-attempt jobs", jobs)
		}
		if got := strings.Join(runner.calls[1].args, " "); got != "api repos/owner/sandman/actions/runs/101/jobs?filter=latest&per_page=100" {
			t.Fatalf("jobs command = %q", got)
		}
	})

	t.Run("posts one targeted job rerun without retry", func(t *testing.T) {
		runner := &fakeRunner{responses: []fakeResponse{
			{output: `{"name":"sandman","owner":{"login":"owner"}}`},
			{},
		}}
		client := &CLIClient{runner: runner}
		if err := client.RerunWorkflowJob(context.Background(), 11); err != nil {
			t.Fatal(err)
		}
		if len(runner.calls) != 2 {
			t.Fatalf("API calls = %d, want repository lookup and one mutation", len(runner.calls))
		}
		got := strings.Join(runner.calls[1].args, " ")
		if !strings.Contains(got, "--method POST") || !strings.HasSuffix(got, "repos/owner/sandman/actions/jobs/11/rerun") {
			t.Fatalf("rerun command = %q", got)
		}
	})

	t.Run("rejects invalid IDs before API calls", func(t *testing.T) {
		runner := &fakeRunner{}
		client := &CLIClient{runner: runner}
		if _, err := client.ListWorkflowJobs(context.Background(), "not-a-run"); err == nil {
			t.Fatal("invalid run ID was accepted")
		}
		if err := client.RerunWorkflowJob(context.Background(), 0); err == nil {
			t.Fatal("invalid job ID was accepted")
		}
		if len(runner.calls) != 0 {
			t.Fatalf("invalid IDs made %d API calls", len(runner.calls))
		}
	})
}

// blockingFakeRunner blocks the supplied *exec.Cmd on ctx cancellation.
// Used to prove that CLIClient honours the caller's ctx and the
// configured per-call Timeout.
type blockingFakeRunner struct {
	startCount        int
	hasDeadline       bool
	deadlineRemaining time.Duration
}

func (b *blockingFakeRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	b.startCount++
	if deadline, ok := ctx.Deadline(); ok {
		b.hasDeadline = true
		b.deadlineRemaining = time.Until(deadline)
	}
	cmd := exec.CommandContext(ctx, "sleep", "60")
	configureCancelProcessGroup(cmd)
	return cmd
}

// blockingCmd returns an *exec.Cmd whose Run blocks until ctx is
// cancelled. The returned error is the ctx error after cancellation.
func blockingCmd(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sleep", "60")
	configureCancelProcessGroup(cmd)
	return cmd
}

func TestCLIClient_ListIssueComments_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[{"id":200,"body":"referencing #42 and #7","user":{"login":"alice"},"created_at":"2026-06-01T12:00:00Z"}]`},
	}}
	client := &CLIClient{runner: runner}

	comments, err := client.ListIssueComments(context.Background(), 895)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(comments))
	}
	if comments[0].ID != "200" {
		t.Errorf("expected ID 200, got %q", comments[0].ID)
	}
	if comments[0].Body != "referencing #42 and #7" {
		t.Errorf("unexpected body: %q", comments[0].Body)
	}
	apiArgs := runner.calls[1].args
	found := false
	for _, arg := range apiArgs {
		if strings.Contains(arg, "sort=created&direction=asc") && strings.Contains(arg, "issues/895/comments") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("API args should target issues/895/comments with sort=created, got %v", apiArgs)
	}
}

func TestCLIClient_ListSubIssues_ReturnsIssueNumbers(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[{"number":42},{"number":43}]`},
	}}
	client := &CLIClient{runner: runner}

	nums, err := client.ListSubIssues(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(nums, []int{42, 43}) {
		t.Errorf("expected [42 43], got %v", nums)
	}
	apiArgs := runner.calls[1].args
	found := false
	for _, arg := range apiArgs {
		if strings.Contains(arg, "issues/62/sub_issues") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("API args should target issues/62/sub_issues, got %v", apiArgs)
	}
}

func TestCLIClient_ListSubIssues_EmptyResponse(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[]`},
	}}
	client := &CLIClient{runner: runner}

	nums, err := client.ListSubIssues(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if nums == nil {
		t.Errorf("expected non-nil empty slice, got nil")
	}
	if len(nums) != 0 {
		t.Errorf("expected empty slice, got %v", nums)
	}
}

func TestCLIClient_ListSubIssues_TransientFailure(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: errors.New("gh api boom")},
	}}
	client := &CLIClient{runner: runner}

	if _, err := client.ListSubIssues(context.Background(), 62); err == nil {
		t.Fatal("expected error from transient gh failure, got nil")
	}
}

func TestCLIClient_SearchIssues_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":1,"state":"open","title":"Bug","body":"bug body","labels":[{"name":"bug"}]},{"number":2,"state":"closed","title":"Feature","body":"feat body","labels":[]}]`}}}
	client := &CLIClient{runner: runner}

	issues, err := client.SearchIssues(context.Background(), "is:open label:bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %d", len(issues))
	}
	if issues[0].Number != 1 {
		t.Errorf("expected issue 1, got %d", issues[0].Number)
	}
	if issues[0].Title != "Bug" {
		t.Errorf("expected title 'Bug', got %q", issues[0].Title)
	}
	if issues[0].State != "open" {
		t.Errorf("expected state 'open', got %q", issues[0].State)
	}
	if issues[0].Body != "bug body" {
		t.Errorf("expected body 'bug body', got %q", issues[0].Body)
	}
	if len(issues[0].Labels) != 1 || issues[0].Labels[0] != "bug" {
		t.Errorf("expected labels [bug], got %v", issues[0].Labels)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 command, got %d", len(runner.calls))
	}
	if runner.calls[0].name != "gh" {
		t.Errorf("expected command gh, got %q", runner.calls[0].name)
	}
	expectedArgs := []string{"issue", "list", "--search", "is:open label:bug", "--json", "number,state,title,body,labels", "--limit", "1000"}
	if len(runner.calls[0].args) != len(expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[0].args)
	}
	for i, arg := range expectedArgs {
		if runner.calls[0].args[i] != arg {
			t.Errorf("expected arg[%d] = %q, got %q", i, arg, runner.calls[0].args[i])
		}
	}
}

func TestCLIClient_SearchIssues_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{err: exec.ErrNotFound}}}
	client := &CLIClient{runner: runner}

	_, err := client.SearchIssues(context.Background(), "is:open")
	if err == nil {
		t.Fatal("expected error when gh issue list fails")
	}
}

func TestCLIClient_SearchIssues_SortsByNumberAscending(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":921,"state":"open","title":"Newer","body":"","labels":[]},{"number":903,"state":"open","title":"Middle","body":"","labels":[]},{"number":902,"state":"open","title":"Oldest","body":"","labels":[]},{"number":904,"state":"open","title":"Just After","body":"","labels":[]}]`}}}
	client := &CLIClient{runner: runner}

	issues, err := client.SearchIssues(context.Background(), "is:open")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 4 {
		t.Fatalf("expected 4 issues, got %d", len(issues))
	}
	want := []int{902, 903, 904, 921}
	for i, n := range want {
		if issues[i].Number != n {
			t.Errorf("expected issue %d at index %d, got %d", n, i, issues[i].Number)
		}
	}
}

func TestCLIClient_FindPRByBranch_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":17,"state":"open","body":"Refs #386","mergedAt":null,"headRefName":"issue-386/smart-completion-detection-phase-aware-retry","headRefOid":"abc123","baseRefName":"release","updatedAt":"2026-08-01T12:00:00Z","reviewDecision":"APPROVED","mergeStateStatus":"CLEAN","statusCheckRollup":"success","closingIssuesReferences":[{"number":999},{"number":386}]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "issue-386/smart-completion-detection-phase-aware-retry")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.Number != 17 {
		t.Fatalf("expected PR 17, got %d", pr.Number)
	}
	if pr.State != "open" {
		t.Fatalf("expected state open, got %q", pr.State)
	}
	if pr.Merged {
		t.Fatal("expected merged false")
	}
	if pr.HeadRefName != "issue-386/smart-completion-detection-phase-aware-retry" {
		t.Fatalf("expected head ref name to round-trip, got %q", pr.HeadRefName)
	}
	if pr.HeadRefOid != "abc123" {
		t.Fatalf("expected head ref oid to round-trip, got %q", pr.HeadRefOid)
	}
	if pr.BaseRefName != "release" {
		t.Fatalf("expected base ref name to round-trip, got %q", pr.BaseRefName)
	}
	if len(runner.calls) != 1 || !strings.Contains(strings.Join(runner.calls[0].args, " "), "baseRefName") {
		t.Fatalf("branch lookup must request baseRefName, calls = %#v", runner.calls)
	}
	if got := pr.UpdatedAt.Format(time.RFC3339); got != "2026-08-01T12:00:00Z" {
		t.Fatalf("UpdatedAt = %q", got)
	}
	if pr.Body != "Refs #386" {
		t.Fatalf("expected body to round-trip, got %q", pr.Body)
	}
	if pr.ReviewDecision != "APPROVED" {
		t.Errorf("ReviewDecision = %q, want APPROVED", pr.ReviewDecision)
	}
	if pr.MergeStateStatus != "CLEAN" {
		t.Errorf("MergeStateStatus = %q, want CLEAN", pr.MergeStateStatus)
	}
	if pr.StatusCheckRollup != "success" {
		t.Errorf("StatusCheckRollup = %q, want success", pr.StatusCheckRollup)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 command, got %d", len(runner.calls))
	}
	expectedArgs := []string{"pr", "list", "--head", "issue-386/smart-completion-detection-phase-aware-retry", "--state", "all", "--json", "number,state,body,mergedAt,headRefName,headRefOid,baseRefName,updatedAt,closedAt,reviewDecision,mergeStateStatus,statusCheckRollup", "--limit", "1"}
	if !reflect.DeepEqual(runner.calls[0].args, expectedArgs) {
		t.Fatalf("unexpected args: %v", runner.calls[0].args)
	}
}

// Issue #2940: closure time is independent of later updates to a closed PR.
func TestCLIClient_FindPRByBranch_ParsesClosedAt(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `[{"number":29,"state":"CLOSED","headRefName":"2-old","headRefOid":"old","updatedAt":"2026-10-30T09:00:00Z","closedAt":"2026-10-24T12:00:00Z"}]`},
	}}
	pr, err := (&CLIClient{runner: runner}).FindPRByBranch(context.Background(), "2-old")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch = %v, %v", pr, err)
	}
	if want := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC); !pr.ClosedAt.Equal(want) {
		t.Fatalf("ClosedAt = %v, want %v", pr.ClosedAt, want)
	}
	if want := time.Date(2026, 10, 30, 9, 0, 0, 0, time.UTC); !pr.UpdatedAt.Equal(want) {
		t.Fatalf("UpdatedAt = %v, want %v", pr.UpdatedAt, want)
	}
}

func TestCLIClient_FindPRByBranch_MergedFetchesAllNativeClosingReferences(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `[{"number":17,"state":"closed","mergedAt":"2026-08-01T12:00:00Z","headRefName":"merged-branch","headRefOid":"abc123","statusCheckRollup":"success"}]`},
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":999},{"number":386}]}}}}}`},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "merged-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil || !pr.ClosesIssue(386) {
		t.Fatalf("merged PR native closing references = %#v, want issue 386", pr)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("gh calls = %d, want list, repo view, and GraphQL", len(runner.calls))
	}
}

func TestCLIClient_FindPRByBranch_MergedNativeReferenceFailurePreservesBodyIntent(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `[{
			"number":17,"state":"closed","body":"Closes #386","mergedAt":"2026-08-01T12:00:00Z",
			"headRefName":"merged-branch","headRefOid":"abc123","statusCheckRollup":"success"
		}]`},
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: errors.New("temporary GraphQL failure")},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "merged-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil || !pr.ClosesIssue(386) {
		t.Fatalf("merged PR body closing intent = %#v, want issue 386", pr)
	}
}

// TestCLIClient_FindPRByBranch_StatusCheckRollupArrayAllSuccess asserts
// that gh CLI ≥ 2.65's array-shaped statusCheckRollup with all SUCCESS
// checks collapses to the canonical "success" rollup string the rest of
// the codebase compares against in T4CheapGate.
func TestCLIClient_FindPRByBranch_StatusCheckRollupArrayAllSuccess(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":17,"state":"open","mergedAt":null,"headRefName":"issue-65/make-orchestrator-execute-resolvedbatch","headRefOid":"abc123","reviewDecision":"APPROVED","mergeStateStatus":"CLEAN","statusCheckRollup":[{"__typename":"CheckRun","conclusion":"SUCCESS","status":"COMPLETED","name":"build"},{"__typename":"CheckRun","conclusion":"SUCCESS","status":"COMPLETED","name":"test"}]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "issue-65/make-orchestrator-execute-resolvedbatch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.StatusCheckRollup != "success" {
		t.Fatalf("StatusCheckRollup = %q, want success", pr.StatusCheckRollup)
	}
}

func TestCLIClientCIRerunIdentityChangesOnlyWithExecution(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `[{"number":17,"state":"open","headRefOid":"same-head","statusCheckRollup":[{"status":"COMPLETED","conclusion":"CANCELLED","detailsUrl":"https://github.com/o/r/actions/runs/1/job/10"}]}]`},
		{output: `[{"number":17,"state":"open","headRefOid":"same-head","statusCheckRollup":[{"status":"QUEUED","detailsUrl":"https://github.com/o/r/actions/runs/1/job/11"}]}]`},
		{output: `[{"number":17,"state":"open","headRefOid":"same-head","statusCheckRollup":[{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/1/job/11"}]}]`},
		{output: `[{"number":17,"state":"open","headRefOid":"same-head","statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/o/r/actions/runs/1/job/11"}]}]`},
	}}
	client := &CLIClient{runner: runner}
	var ids []string
	for range 4 {
		pr, err := client.FindPRByBranch(context.Background(), "branch")
		if err != nil || pr == nil || pr.CIExecutionID == "" {
			t.Fatalf("execution identity missing: pr=%+v error=%v", pr, err)
		}
		ids = append(ids, pr.CIExecutionID)
	}
	if ids[0] == ids[1] || ids[1] != ids[2] || ids[2] != ids[3] {
		t.Fatalf("same-head rerun identity changed with status or retained old execution: %v", ids)
	}
	a := ciExecutionIDFromJSON([]byte(`[{"status":"QUEUED","detailsUrl":"job/1"},{"status":"COMPLETED","detailsUrl":"job/2"}]`))
	b := ciExecutionIDFromJSON([]byte(`[{"status":"COMPLETED","detailsUrl":"job/2"},{"status":"IN_PROGRESS","detailsUrl":"job/1"}]`))
	if a == "" || a != b {
		t.Fatalf("API ordering/status renewed execution: %q %q", a, b)
	}
	for _, raw := range []string{`"pending"`, `[]`, `[{"state":"PENDING"}]`, `[{"status":"IN_PROGRESS"}]`, `[{"status":"COMPLETED","detailsUrl":"job/1"},{"state":"PENDING"}]`} {
		if got := ciExecutionIDFromJSON([]byte(raw)); got != "" {
			t.Fatalf("incomplete observation fabricated identity: %s => %s", raw, got)
		}
	}
}

func TestCLIClient_FindPRByBranch_StatusContextFailure(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":21,"state":"open","headRefName":"legacy-status","statusCheckRollup":[{"__typename":"StatusContext","context":"legacy-ci","state":"FAILURE"}]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "legacy-status")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.StatusCheckRollup != "failure" {
		t.Fatalf("StatusCheckRollup = %q, want failure", pr.StatusCheckRollup)
	}
}

func TestRollupStateFromJSON_MixedPendingAndFailureIsFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
	}{
		{
			name: "pending check before legacy failure",
			raw:  `[{"__typename":"CheckRun","status":"IN_PROGRESS"},{"__typename":"StatusContext","state":"FAILURE"}]`,
		},
		{
			name: "legacy failure before pending check",
			raw:  `[{"__typename":"StatusContext","state":"FAILURE"},{"__typename":"CheckRun","status":"IN_PROGRESS"}]`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := rollupStateFromJSON([]byte(test.raw)); got != "failure" {
				t.Fatalf("rollupStateFromJSON() = %q, want failure", got)
			}
		})
	}
}

func TestCLIClient_FindPRByBranch_PreservesActiveSiblingsAlongsideFailure(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefName":"failure-branch","headRefOid":"source-head","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},{"__typename":"CheckRun","status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},{"__typename":"CheckRun","status":"IN_PROGRESS","name":"portal-browser","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"}]}]`}}}
	client := &CLIClient{runner: runner}
	pr, err := client.FindPRByBranch(context.Background(), "failure-branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	if pr.StatusCheckRollup != "failure" || !pr.CIHasActiveChecks {
		t.Fatalf("mixed failed/pending rollup = (%q, active=%t), want failure plus active siblings", pr.StatusCheckRollup, pr.CIHasActiveChecks)
	}
	if pr.CIActiveFailedWorkflowRunID != "101" {
		t.Fatalf("same-workflow rerun prerequisite = %q, want workflow run 101", pr.CIActiveFailedWorkflowRunID)
	}
	if len(pr.CIActiveFailedWorkflowRunFailedCheckNames) != 1 || pr.CIActiveFailedWorkflowRunFailedCheckNames[0] != "opencode-canary" {
		t.Fatalf("failed check identities = %v, want the failed canary", pr.CIActiveFailedWorkflowRunFailedCheckNames)
	}
	if !reflect.DeepEqual(pr.CIActiveWorkflowChecks, []CIWorkflowCheck{
		{Name: "build-macos", DetailsURL: "https://github.com/o/r/actions/runs/101/job/12", Repository: "o/r", RunID: 101},
		{Name: "portal-browser", DetailsURL: "https://github.com/o/r/actions/runs/202/job/21", Repository: "o/r", RunID: 202},
	}) {
		t.Fatalf("active workflow check links = %+v, want links for every queued/running Actions job", pr.CIActiveWorkflowChecks)
	}
}

func TestCLIClient_FindPRByBranch_PreservesPendingOnlyWorkflowLinks(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefOid":"source-head","statusCheckRollup":[{"__typename":"CheckRun","status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/102/job/21"},{"__typename":"CheckRun","status":"QUEUED","name":"quality-gate","detailsUrl":"https://github.com/o/r/actions/runs/102/job/22"}]}]`}}}
	pr, err := (&CLIClient{runner: runner}).FindPRByBranch(t.Context(), "pending-only")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	if pr.StatusCheckRollup != "pending" || !pr.CIHasActiveChecks ||
		!reflect.DeepEqual(pr.CIActiveWorkflowChecks, []CIWorkflowCheck{
			{Name: "build-macos", DetailsURL: "https://github.com/o/r/actions/runs/102/job/21", Repository: "o/r", RunID: 102},
			{Name: "quality-gate", DetailsURL: "https://github.com/o/r/actions/runs/102/job/22", Repository: "o/r", RunID: 102},
		}) {
		t.Fatalf("pending-only rollup lost its linked current Actions jobs: %+v", pr)
	}
}

func TestCIHasActiveChecksFromJSONRequiresRecognizedActiveEvidence(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "in-progress check run", raw: `[{"status":"IN_PROGRESS"}]`, want: true},
		{name: "stale check run", raw: `[{"status":"STALE"}]`},
		{name: "expected status context", raw: `[{"state":"EXPECTED"}]`},
		{name: "legacy pending context", raw: `[{"state":"PENDING"}]`, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ciHasActiveChecksFromJSON([]byte(test.raw)); got != test.want {
				t.Fatalf("active checks = %t, want %t for %s", got, test.want, test.raw)
			}
		})
	}
}

func TestCLIClient_FindPRByBranch_PreservesMultipleFailedChecksInRerunWorkflow(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefName":"failure-branch","headRefOid":"source-head","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"TIMED_OUT","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"source-tests","detailsUrl":"https://github.com/o/r/actions/runs/101/job/13"},{"__typename":"CheckRun","status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"}]}]`}}}
	client := &CLIClient{runner: runner}
	pr, err := client.FindPRByBranch(context.Background(), "failure-branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	if pr.CIActiveFailedWorkflowRunID != "101" {
		t.Fatalf("identified workflow = %q, want run 101", pr.CIActiveFailedWorkflowRunID)
	}
	want := []string{"opencode-canary", "source-tests"}
	if !reflect.DeepEqual(pr.CIActiveFailedWorkflowRunFailedCheckNames, want) {
		t.Fatalf("failed check identities = %v, want %v", pr.CIActiveFailedWorkflowRunFailedCheckNames, want)
	}
	wantWorkflowNames := []string{"build-macos", "opencode-canary", "source-tests"}
	if !reflect.DeepEqual(pr.CIActiveFailedWorkflowRunCheckNames, wantWorkflowNames) {
		t.Fatalf("all workflow check names = %v, want %v", pr.CIActiveFailedWorkflowRunCheckNames, wantWorkflowNames)
	}
}

func TestCLIClient_FindPRByBranch_DistinguishesCompletedFailureFromActiveRerun(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefOid":"source-head","statusCheckRollup":[{"status":"COMPLETED","conclusion":"TIMED_OUT","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},{"status":"COMPLETED","conclusion":"FAILURE","name":"quality-gate","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"}]}]`}}}
	pr, err := (&CLIClient{runner: runner}).FindPRByBranch(t.Context(), "failure-branch")
	if err != nil || pr == nil || pr.CIFailedWorkflow == nil || pr.CIFailedWorkflow.RunID != "101" ||
		pr.CIActiveFailedWorkflowRunID != "" || pr.CIHasActiveChecks {
		t.Fatalf("FindPRByBranch = (%+v, %v), want a failed workflow with no active rerun", pr, err)
	}
}

func TestCLIClient_FindPRByBranch_PreservesDuplicateFailedCheckNamesInRerunWorkflow(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefName":"failure-branch","headRefOid":"source-head","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},{"__typename":"CheckRun","status":"COMPLETED","conclusion":"TIMED_OUT","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/14"},{"__typename":"CheckRun","status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"}]}]`}}}
	client := &CLIClient{runner: runner}
	pr, err := client.FindPRByBranch(context.Background(), "failure-branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	want := []string{"opencode-canary", "opencode-canary"}
	if !reflect.DeepEqual(pr.CIActiveFailedWorkflowRunFailedCheckNames, want) {
		t.Fatalf("failed check multiplicity = %v, want %v", pr.CIActiveFailedWorkflowRunFailedCheckNames, want)
	}
	wantWorkflowNames := []string{"build-macos", "opencode-canary", "opencode-canary"}
	if !reflect.DeepEqual(pr.CIActiveFailedWorkflowRunCheckNames, wantWorkflowNames) {
		t.Fatalf("all workflow check names = %v, want %v", pr.CIActiveFailedWorkflowRunCheckNames, wantWorkflowNames)
	}
	if len(pr.CIActiveFailedWorkflowRunFailedChecks) != 2 {
		t.Fatalf("failed check execution identities = %v, want both checks", pr.CIActiveFailedWorkflowRunFailedChecks)
	}
	first, second := pr.CIActiveFailedWorkflowRunFailedChecks[0], pr.CIActiveFailedWorkflowRunFailedChecks[1]
	if first.Name != second.Name || first.DetailsURL == second.DetailsURL ||
		!strings.Contains(first.DetailsURL, "/job/11") || !strings.Contains(second.DetailsURL, "/job/14") {
		t.Fatalf("duplicate-name failures lost their distinct browser execution links: %+v", pr.CIActiveFailedWorkflowRunFailedChecks)
	}
}

func TestCLIClient_FindPRByBranch_DoesNotSelectRerunPrerequisiteOverSeparateFailure(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","headRefName":"failure-branch","headRefOid":"source-head","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},{"__typename":"CheckRun","status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE","name":"source-tests","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"}]}]`}}}
	client := &CLIClient{runner: runner}
	pr, err := client.FindPRByBranch(context.Background(), "failure-branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	if pr.StatusCheckRollup != "failure" || !pr.CIHasActiveChecks {
		t.Fatalf("mixed failed/pending rollup = (%q, active=%t), want failure plus active checks", pr.StatusCheckRollup, pr.CIHasActiveChecks)
	}
	if pr.CIActiveFailedWorkflowRunID != "" {
		t.Fatalf("selected rerun prerequisite %q despite independent failed workflow 202", pr.CIActiveFailedWorkflowRunID)
	}
	if !pr.CIMultipleFailedWorkflows {
		t.Fatal("lost positive evidence of failures in separate workflows")
	}
}

func TestCIRerunBlockedWorkflowRunIDRequiresFailedAndActiveJobsInSameRun(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "same workflow with unrelated active workflow",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","name":"build-macos","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"}]`,
			want: "101",
		},
		{
			name: "unnamed same-workflow execution is ambiguous",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","name":"opencode-canary","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"}]`,
		},
		{
			name: "separate completed failure remains actionable",
			raw: `[ {"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},` +
				`{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"} ]`,
		},
		{
			name: "unidentified failure remains actionable",
			raw: `[ {"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},` +
				`{"__typename":"StatusContext","state":"FAILURE","context":"legacy-failing-check"} ]`,
		},
		{
			name: "unidentified error remains actionable",
			raw: `[ {"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},` +
				`{"__typename":"StatusContext","state":"ERROR","context":"legacy-error-check"} ]`,
		},
		{
			name: "only unrelated active workflow",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"}]`,
		},
		{
			name: "missing workflow identity",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://example.test/check/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://example.test/check/12"}]`,
		},
		{
			name: "lookalike host is not GitHub execution identity",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://evil.example/github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://evil.example/o/r/actions/runs/101/job/12"}]`,
		},
		{
			name: "unknown check status is not active evidence",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"STALE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"}]`,
		},
		{
			name: "ambiguous multiple blocked workflows",
			raw: `[{"status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},` +
				`{"status":"IN_PROGRESS","detailsUrl":"https://github.com/o/r/actions/runs/101/job/12"},` +
				`{"status":"COMPLETED","conclusion":"TIMED_OUT","detailsUrl":"https://github.com/o/r/actions/runs/202/job/21"},` +
				`{"status":"QUEUED","detailsUrl":"https://github.com/o/r/actions/runs/202/job/22"}]`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ciRerunBlockedWorkflowRunIDFromJSON([]byte(test.raw)); got != test.want {
				t.Fatalf("blocked workflow run id = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCLIClient_FindPRByBranch_StatusCheckRollupArrayWithFailure(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":18,"state":"open","mergedAt":null,"headRefName":"failure-branch","headRefOid":"def456","reviewDecision":"APPROVED","mergeStateStatus":"DIRTY","statusCheckRollup":[{"__typename":"CheckRun","conclusion":"SUCCESS","status":"COMPLETED","name":"build"},{"__typename":"CheckRun","conclusion":"FAILURE","status":"COMPLETED","name":"lint"}]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "failure-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.StatusCheckRollup != "failure" {
		t.Fatalf("StatusCheckRollup = %q, want failure", pr.StatusCheckRollup)
	}
}

func TestCLIClient_FindPRByBranch_StatusCheckRollupArrayInProgress(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":19,"state":"open","mergedAt":null,"headRefName":"pending-branch","headRefOid":"ghi789","reviewDecision":"","mergeStateStatus":"BLOCKED","statusCheckRollup":[{"__typename":"CheckRun","conclusion":"","status":"IN_PROGRESS","name":"build"}]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "pending-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.StatusCheckRollup != "pending" {
		t.Fatalf("StatusCheckRollup = %q, want pending", pr.StatusCheckRollup)
	}
}

func TestCLIClient_FindPRByBranch_StatusCheckRollupArrayEmpty(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":20,"state":"open","mergedAt":null,"headRefName":"empty-checks-branch","headRefOid":"jkl012","reviewDecision":"APPROVED","mergeStateStatus":"CLEAN","statusCheckRollup":[]}]`}}}
	client := &CLIClient{runner: runner}

	pr, err := client.FindPRByBranch(context.Background(), "empty-checks-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.StatusCheckRollup != "" {
		t.Fatalf("StatusCheckRollup = %q, want empty", pr.StatusCheckRollup)
	}
}

func TestCLIClient_ResolveRepo_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`}}}
	client := &CLIClient{runner: runner}

	owner, repo, err := client.resolveRepo(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if owner != "rafaelromao" {
		t.Fatalf("expected owner rafaelromao, got %q", owner)
	}
	if repo != "sandman" {
		t.Fatalf("expected repo sandman, got %q", repo)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 command, got %d", len(runner.calls))
	}
	expectedArgs := []string{"repo", "view", "--json", "owner,name"}
	if len(runner.calls[0].args) != len(expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[0].args)
	}
	for i, arg := range expectedArgs {
		if runner.calls[0].args[i] != arg {
			t.Errorf("expected arg[%d] = %q, got %q", i, arg, runner.calls[0].args[i])
		}
	}
}

func TestCLIClient_ResolveRepo_CachesResult(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`}}}
	client := &CLIClient{runner: runner}

	owner1, repo1, err := client.resolveRepo(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	owner2, repo2, err := client.resolveRepo(context.Background())
	if err != nil {
		t.Fatalf("unexpected error on cached lookup: %v", err)
	}
	if owner1 != owner2 || repo1 != repo2 {
		t.Fatalf("expected cached repo to match first lookup, got %q/%q then %q/%q", owner1, repo1, owner2, repo2)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected cached lookup to avoid a second gh call, got %d calls", len(runner.calls))
	}
}

func TestCLIClient_ResolveRepo_UsesRepoOverride(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`}}}
	client := &CLIClient{runner: runner, RepoOverride: "octo/sandman"}

	_, _, err := client.resolveRepo(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 command, got %d", len(runner.calls))
	}
	expectedArgs := []string{"repo", "view", "--json", "owner,name", "--repo", "octo/sandman"}
	if len(runner.calls[0].args) != len(expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[0].args)
	}
	for i, arg := range expectedArgs {
		if runner.calls[0].args[i] != arg {
			t.Errorf("expected arg[%d] = %q, got %q", i, arg, runner.calls[0].args[i])
		}
	}
}

func TestCLIClient_ResolveRepo_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{err: exec.ErrNotFound}}}
	client := &CLIClient{runner: runner}

	_, _, err := client.resolveRepo(context.Background())
	if err == nil {
		t.Fatal("expected error when gh repo view fails")
	}
}

func TestClassifyRateLimit(t *testing.T) {
	for _, message := range []string{"API rate limit exceeded", "secondary rate limit; retry-after: 30"} {
		if !IsRateLimited(classifyRateLimit(errors.New(message))) {
			t.Fatalf("%q was not classified as rate limited", message)
		}
	}
	if IsRateLimited(classifyRateLimit(errors.New("network unavailable"))) {
		t.Fatal("ordinary command error was classified as rate limited")
	}
}

func TestParseRateLimitRetryAfter(t *testing.T) {
	if got := parseRateLimitRetryAfter("secondary rate limit; retry-after: 30", time.Now()); got != 30*time.Second {
		t.Fatalf("retry-after = %s, want 30s", got)
	}
}

func TestCLIClientRetriesRateLimitedCommandThroughRunner(t *testing.T) {
	runner := &rateLimitRunner{}
	client := &CLIClient{runner: runner}

	login, err := client.AuthenticatedLogin(context.Background())
	if err != nil {
		t.Fatalf("AuthenticatedLogin() error = %v", err)
	}
	if login != "octocat" {
		t.Fatalf("AuthenticatedLogin() = %q, want octocat", login)
	}
	if runner.calls != 2 {
		t.Fatalf("runner calls = %d, want initial request plus retry", runner.calls)
	}
}

func TestCLIClient_FetchIssue_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":61,"state":"closed","title":"Implement FetchIssue","body":"## Blocked by\n- #60\n- #7","labels":[{"name":"enhancement"},{"name":"ready-for-agent"}]}`},
		// /dependencies/blocked_by reports no blockers; the events endpoint
		// also reports an empty timeline.
		{output: `[]`},
		{output: `[]`},
	}}
	client := &CLIClient{runner: runner}

	issue, err := client.FetchIssue(context.Background(), 61)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if issue.Number != 61 {
		t.Fatalf("expected issue 61, got %d", issue.Number)
	}
	if issue.State != "closed" {
		t.Fatalf("expected state closed, got %q", issue.State)
	}
	if issue.Title != "Implement FetchIssue" {
		t.Fatalf("expected title %q, got %q", "Implement FetchIssue", issue.Title)
	}
	if issue.Body != "## Blocked by\n- #60\n- #7" {
		t.Fatalf("expected body to round-trip, got %q", issue.Body)
	}
	if !reflect.DeepEqual(issue.Labels, []string{"enhancement", "ready-for-agent"}) {
		t.Fatalf("expected labels to be mapped, got %v", issue.Labels)
	}
	if !reflect.DeepEqual(issue.BlockedBy, []int{60, 7}) {
		t.Fatalf("expected blocked-by references [60 7], got %v", issue.BlockedBy)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected fetch args %v, got %v", expectedArgs, runner.calls[1].args)
	}
	if !reflect.DeepEqual(runner.calls[2].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61/dependencies/blocked_by"}) {
		t.Fatalf("unexpected deps args: %v", runner.calls[2].args)
	}
	if !reflect.DeepEqual(runner.calls[3].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61/events"}) {
		t.Fatalf("unexpected events args: %v", runner.calls[3].args)
	}
}

func TestCLIClient_FetchIssueContentAndStateSkipDependencyReads(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":61,"state":"open","title":"Render me","body":"Body","labels":[]}`},
		{output: `{"number":62,"state":"closed","title":"Blocker","body":"","labels":[]}`},
	}}
	client := &CLIClient{runner: runner}

	issue, err := client.FetchIssueContent(context.Background(), 61)
	if err != nil {
		t.Fatalf("FetchIssueContent() error = %v", err)
	}
	if issue.Body != "Body" || len(issue.BlockedBy) != 0 {
		t.Fatalf("FetchIssueContent() = %#v, want content without blockers", issue)
	}
	state, err := client.FetchIssueState(context.Background(), 62)
	if err != nil {
		t.Fatalf("FetchIssueState() error = %v", err)
	}
	if state != "closed" {
		t.Fatalf("FetchIssueState() = %q, want closed", state)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("commands = %d, want repo lookup plus two issue reads", len(runner.calls))
	}
}

func TestCLIClient_FetchIssueDependencies_FromIssuePayload(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"","labels":[],"blocked_by":[{"number":60},{"number":7}]}`},
	}}
	client := &CLIClient{runner: runner}

	blockedBy, err := client.FetchIssueDependencies(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(blockedBy, []int{60, 7}) {
		t.Fatalf("expected direct native blockers [60 7], got %v", blockedBy)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	if !reflect.DeepEqual(runner.calls[1].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62"}) {
		t.Fatalf("unexpected issue fetch args: %v", runner.calls[1].args)
	}
}

func TestCLIClient_FetchIssueDependencies_FallsBackToEvents(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"","labels":[],"issue_dependencies_summary":{"blocked_by":2,"total_blocked_by":2,"blocking":0,"total_blocking":0}}`},
		// The dedicated /dependencies/blocked_by endpoint reports an empty
		// array for this issue, so the client falls through to the events
		// endpoint to pick up the legacy event-time blockers. The events
		// payload uses the real GitHub `blocked_by` field name, not the
		// legacy `blocking_issue` guess.
		{output: `[]`},
		{output: `[{"event":"labeled"},{"event":"blocked_by_added","blocked_by":{"number":60}},{"event":"blocked_by_added","blocked_by":{"number":7}},{"event":"blocked_by_removed","blocked_by":{"number":7}}]`},
	}}
	client := &CLIClient{runner: runner}

	blockedBy, err := client.FetchIssueDependencies(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(blockedBy, []int{60}) {
		t.Fatalf("expected event-derived blockers [60], got %v", blockedBy)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 commands, got %d", len(runner.calls))
	}
	if !reflect.DeepEqual(runner.calls[2].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/dependencies/blocked_by"}) {
		t.Fatalf("unexpected deps fetch args: %v", runner.calls[2].args)
	}
	if !reflect.DeepEqual(runner.calls[3].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/events"}) {
		t.Fatalf("unexpected events fetch args: %v", runner.calls[3].args)
	}
}

func TestCLIClient_FetchIssueDependencies_FallsBackToCrossReferencesWithoutSummaryHint(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"","labels":[]}`},
		// /dependencies/blocked_by reports no blockers; the events endpoint
		// is the cross-reference source for this fixture.
		{output: `[]`},
		{output: `[{"event":"cross-referenced","source":{"issue":{"number":61}}}]`},
	}}
	client := &CLIClient{runner: runner}

	blockedBy, err := client.FetchIssueDependencies(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(blockedBy, []int{61}) {
		t.Fatalf("expected cross-referenced blockers [61], got %v", blockedBy)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 commands, got %d", len(runner.calls))
	}
	if !reflect.DeepEqual(runner.calls[2].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/dependencies/blocked_by"}) {
		t.Fatalf("unexpected deps fetch args: %v", runner.calls[2].args)
	}
	if !reflect.DeepEqual(runner.calls[3].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/events"}) {
		t.Fatalf("unexpected events fetch args: %v", runner.calls[3].args)
	}
}

func TestCLIClient_FetchIssueDependencies_IgnoresSummaryCountsInsidePayload(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"","labels":[],"blocked_by":{"total_count":2,"nodes":[{"number":60},{"number":7}]}}`},
	}}
	client := &CLIClient{runner: runner}

	blockedBy, err := client.FetchIssueDependencies(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := append([]int(nil), blockedBy...)
	want := []int{7, 60}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected payload blockers %v, got %v", want, blockedBy)
	}
}

func TestCLIClient_FetchIssue_UnionBodyAndNativeDependencies(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"## Blocked by\n- #60\n- #7","labels":[{"name":"enhancement"}],"blocked_by":[{"number":7},{"number":99}]}`},
	}}
	client := &CLIClient{runner: runner}

	issue, err := client.FetchIssue(context.Background(), 62)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(issue.BlockedBy, []int{60, 7, 99}) {
		t.Fatalf("expected unioned blockers [60 7 99], got %v", issue.BlockedBy)
	}
}

func TestCLIClient_FetchIssue_GracefullyFallsBackToBodyOnly(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":62,"title":"Native dependencies","body":"## Blocked by\n- #60","labels":[],"issue_dependencies_summary":{"blocked_by":1,"total_blocked_by":1,"blocking":0,"total_blocking":0}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	issue, err := client.FetchIssue(context.Background(), 62)
	if err != nil {
		t.Fatalf("expected body-only fallback, got error: %v", err)
	}
	if !reflect.DeepEqual(issue.BlockedBy, []int{60}) {
		t.Fatalf("expected body-only blockers [60], got %v", issue.BlockedBy)
	}
}

// TestCLIClient_FetchIssue_ReadsNativeBlockersFromDependenciesEndpoint pins the
// real-world threeterm #278 repro: the public issue REST endpoint returns
// `blocked_by: null` and `issue_dependencies: null` for the issue, but the
// dedicated `GET /repos/{o}/{r}/issues/{n}/dependencies/blocked_by` endpoint
// surfaces the *current* set of native blockers (here: 232, 246, 127, 128, 129).
// The client must query that endpoint and surface the result so the dependency
// resolver can gate the dependent.
func TestCLIClient_FetchIssue_ReadsNativeBlockersFromDependenciesEndpoint(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"threeterm","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":278,"state":"open","title":"Viewport cache exclusions","body":"## Blocked by\n\n- None — can start immediately.\n","labels":[],"issue_dependencies_summary":{"blocked_by":4,"total_blocked_by":5,"blocking":0,"total_blocking":0}}`},
		{output: `[{"number":232,"title":"Pinned Rust toolchain","state":"closed"},{"number":246,"title":"Viewport cache reuses Layer 1","state":"open"},{"number":127,"title":"Layer 1 derived results","state":"open"},{"number":128,"title":"Layer 2 viewport cache","state":"open"},{"number":129,"title":"Cache exclusion policy","state":"open"}]`},
	}}
	client := &CLIClient{runner: runner}

	issue, err := client.FetchIssue(context.Background(), 278)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []int{232, 246, 127, 128, 129}
	if !reflect.DeepEqual(issue.BlockedBy, want) {
		t.Fatalf("expected native blockers %v, got %v", want, issue.BlockedBy)
	}
	// Confirm the dedicated endpoint was queried, not just the events endpoint.
	if len(runner.calls) < 3 {
		t.Fatalf("expected at least 3 calls (repo, issue, deps), got %d", len(runner.calls))
	}
	var foundDeps bool
	for _, call := range runner.calls {
		for _, arg := range call.args {
			if strings.Contains(arg, "issues/278/dependencies/blocked_by") {
				foundDeps = true
				break
			}
		}
	}
	if !foundDeps {
		t.Fatalf("expected call to issues/278/dependencies/blocked_by, calls: %v", runner.calls)
	}
}

// TestCLIClient_FetchIssueDependencies_ReadsFromCurrentStateEndpoint pins the
// lower-level client method: when the issue payload carries no native blocker
// data (the public REST shape), the client must consult the dedicated
// `/dependencies/blocked_by` endpoint for the *current* set of blockers
// before falling back to the events endpoint.
func TestCLIClient_FetchIssueDependencies_ReadsFromCurrentStateEndpoint(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"threeterm","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":278,"state":"open","title":"Viewport cache exclusions","body":"","labels":[],"issue_dependencies_summary":{"blocked_by":4,"total_blocked_by":5,"blocking":0,"total_blocking":0}}`},
		{output: `[{"number":232,"state":"closed"},{"number":246,"state":"open"},{"number":127,"state":"open"},{"number":128,"state":"open"},{"number":129,"state":"open"}]`},
	}}
	client := &CLIClient{runner: runner}

	blockedBy, err := client.FetchIssueDependencies(context.Background(), 278)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []int{232, 246, 127, 128, 129}
	if !reflect.DeepEqual(blockedBy, want) {
		t.Fatalf("expected current-state blockers %v, got %v", want, blockedBy)
	}
	if len(runner.calls) < 3 {
		t.Fatalf("expected 3 calls (repo, issue, deps), got %d", len(runner.calls))
	}
	depsArgs := runner.calls[2].args
	foundDeps := false
	for _, arg := range depsArgs {
		if strings.Contains(arg, "issues/278/dependencies/blocked_by") {
			foundDeps = true
			break
		}
	}
	if !foundDeps {
		t.Fatalf("expected call to issues/278/dependencies/blocked_by, got %v", depsArgs)
	}
}

// TestParseDependencyEvents_RealGitHubShape pins the public GitHub events
// shape: the blocker object on a `blocked_by_added` event is keyed as
// `blocked_by` (not `blocking_issue`). The previous `blocking_issue` field
// was a guess that matched the GraphQL schema but not the REST events
// payload, so the parser silently returned nothing for real GitHub events.
func TestParseDependencyEvents_RealGitHubShape(t *testing.T) {
	events := []issueEventPayload{
		{Event: "labeled"},
		{Event: "blocked_by_added", BlockedBy: &dependencyIssueRef{Number: 232}},
		{Event: "blocked_by_added", BlockedBy: &dependencyIssueRef{Number: 246}},
		{Event: "blocked_by_added", BlockedBy: &dependencyIssueRef{Number: 127}},
		{Event: "blocked_by_added", BlockedBy: &dependencyIssueRef{Number: 128}},
		{Event: "blocked_by_added", BlockedBy: &dependencyIssueRef{Number: 129}},
		{Event: "blocked_by_removed", BlockedBy: &dependencyIssueRef{Number: 7}},
	}
	got := parseDependencyEvents(events)
	want := []int{232, 246, 127, 128, 129}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected real-shape event blockers %v, got %v", want, got)
	}
}

// TestParseBlockedBy_Matrix pins every supported non-inline
// blocker-discovery source end-to-end. The matrix covers:
//   - heading aliases (`## Blocked by` / `## Depends on` / `## Blocked-by`)
//   - body bare `#N` / link / titled-link bullet forms
//   - body trailing-annotation bullets
//   - GitHub-native dependency data merged via FetchIssue
//   - heading-free bodies that should be empty
//
// Each case exercises a single source in isolation. The shared
// parseBlockedBy path is the heading-only contract; the native
// merge is the FetchIssue-level union. Inline phrases outside a
// heading are explicitly excluded from every case.
func TestParseBlockedBy_Matrix(t *testing.T) {
	t.Run("heading aliases", func(t *testing.T) {
		for _, heading := range []string{"## Blocked by", "## Depends on", "## Blocked-by"} {
			t.Run(heading, func(t *testing.T) {
				body := heading + "\n- #42\n- #43"
				got := parseBlockedBy(body)
				if !slices.Equal(got, []int{42, 43}) {
					t.Fatalf("expected [42 43] for %q, got %v", heading, got)
				}
			})
		}
	})

	t.Run("case-insensitive heading", func(t *testing.T) {
		body := "## BLOCKED-BY\n- #100"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{100}) {
			t.Fatalf("expected [100], got %v", got)
		}
	})

	t.Run("body bare bullet", func(t *testing.T) {
		body := "## Blocked by\n- #1\n- #2\n- #3"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{1, 2, 3}) {
			t.Fatalf("expected [1 2 3], got %v", got)
		}
	})

	t.Run("body link bullet", func(t *testing.T) {
		body := "## Blocked by\n- [#382](https://github.com/rafaelromao/sandman/issues/382)\n- [#60](https://github.com/rafaelromao/sandman/issues/60)"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{382, 60}) {
			t.Fatalf("expected [382 60], got %v", got)
		}
	})

	t.Run("body titled-link bullet", func(t *testing.T) {
		body := "## Blocked by\n\n[Real issue](https://github.com/rafaelromao/slotmerge/issues/42)"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{42}) {
			t.Fatalf("expected [42], got %v", got)
		}
	})

	t.Run("body trailing-annotation bullet", func(t *testing.T) {
		body := "## Blocked by\n- [Issue #288](https://github.com/rafaelromao/slotmerge/issues/288) (T2: description)\n- #289"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{288, 289}) {
			t.Fatalf("expected [288 289], got %v", got)
		}
	})

	t.Run("heading ends at next H2", func(t *testing.T) {
		body := "## What to build\n\nSome description.\n\n## Blocked by\n\n- #382\n- #60\n\n## Runtime Context"
		got := parseBlockedBy(body)
		if !slices.Equal(got, []int{382, 60}) {
			t.Fatalf("expected [382 60], got %v", got)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		if got := parseBlockedBy(""); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
	})

	t.Run("body without heading", func(t *testing.T) {
		body := "## What to build\n\n- #1\n- #2"
		if got := parseBlockedBy(body); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
	})
}

func TestCLIClient_FetchIssue_BlockedByMatrix(t *testing.T) {
	type tc struct {
		name     string
		body     string
		native   string
		wantBody []int
	}
	cases := []tc{
		{
			name:     "heading only",
			body:     "## Blocked by\n- #60\n- #7",
			wantBody: []int{60, 7},
		},
		{
			name:     "heading with native events-API union",
			body:     "## Blocked by\n- #60\n- #7",
			native:   `[{"event":"blocked_by_added","blocked_by":{"number":99}},{"event":"blocked_by_added","blocked_by":{"number":60}}]`,
			wantBody: []int{60, 7, 99},
		},
		{
			name:     "native only with body event fallback",
			body:     "",
			native:   `[{"event":"blocked_by_added","blocked_by":{"number":60}},{"event":"blocked_by_added","blocked_by":{"number":7}}]`,
			wantBody: []int{60, 7},
		},
		{
			name:     "no heading and no native",
			body:     "## What to build\n\n- #1",
			wantBody: nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			responses := []fakeResponse{
				{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
				{output: `{"number":61,"state":"open","title":"Issue 61","body":` + jsonQuote(c.body) + `,"labels":[],"issue_dependencies_summary":{"blocked_by":0,"total_blocked_by":0,"blocking":0,"total_blocking":0}}`},
				// The dedicated /dependencies/blocked_by endpoint reports no
				// blockers for this fixture, so the client falls through to
				// the events endpoint to honour the matrix's event-driven
				// shape.
				{output: `[]`},
				{output: c.native},
			}
			if c.native == "" {
				responses[3] = fakeResponse{output: `[]`}
			}
			runner := &fakeRunner{responses: responses}
			client := &CLIClient{runner: runner}
			issue, err := client.FetchIssue(context.Background(), 61)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(issue.BlockedBy, c.wantBody) {
				t.Fatalf("expected BlockedBy %v, got %v", c.wantBody, issue.BlockedBy)
			}
		})
	}
}

// jsonQuote escapes a Go string for inclusion as a JSON literal value.
func jsonQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func TestCLIClient_FetchIssue_CachesResolvedRepo(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":61,"title":"Issue 61","body":"","labels":[]}`},
		// /dependencies/blocked_by reports no blockers for issue 61.
		{output: `[]`},
		// Events for issue 61 also empty.
		{output: `[]`},
		{output: `{"number":62,"title":"Issue 62","body":"","labels":[]}`},
		// /dependencies/blocked_by reports no blockers for issue 62.
		{output: `[]`},
		// Events for issue 62 also empty.
		{output: `[]`},
	}}
	client := &CLIClient{runner: runner}

	if _, err := client.FetchIssue(context.Background(), 61); err != nil {
		t.Fatalf("unexpected error on first fetch: %v", err)
	}
	if _, err := client.FetchIssue(context.Background(), 62); err != nil {
		t.Fatalf("unexpected error on second fetch: %v", err)
	}
	if len(runner.calls) != 7 {
		t.Fatalf("expected 7 commands, got %d", len(runner.calls))
	}
	if !reflect.DeepEqual(runner.calls[1].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61"}) {
		t.Fatalf("unexpected first fetch args: %v", runner.calls[1].args)
	}
	if !reflect.DeepEqual(runner.calls[2].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61/dependencies/blocked_by"}) {
		t.Fatalf("unexpected first deps args: %v", runner.calls[2].args)
	}
	if !reflect.DeepEqual(runner.calls[3].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/61/events"}) {
		t.Fatalf("unexpected first events args: %v", runner.calls[3].args)
	}
	if !reflect.DeepEqual(runner.calls[4].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62"}) {
		t.Fatalf("unexpected second fetch args: %v", runner.calls[4].args)
	}
	if !reflect.DeepEqual(runner.calls[5].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/dependencies/blocked_by"}) {
		t.Fatalf("unexpected second deps args: %v", runner.calls[5].args)
	}
	if !reflect.DeepEqual(runner.calls[6].args, []string{"api", "-H", "Accept: application/vnd.github+json", "repos/rafaelromao/sandman/issues/62/events"}) {
		t.Fatalf("unexpected second events args: %v", runner.calls[6].args)
	}
}

func TestCLIClient_FetchIssue_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.FetchIssue(context.Background(), 61)
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestParseBlockedBy(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []int
	}{
		{
			name: "ignores plain issue references without phrase",
			body: "## Not a blocker heading\n- #60",
			want: nil,
		},
		{
			name: "heading plus bullet list extracts numbers",
			body: "## Blocked by\n- #382\n- #60",
			want: []int{382, 60},
		},
		{
			name: "heading plus markdown link bullets extracts numbers",
			body: "## Blocked by\n- [#382](https://github.com/rafaelromao/sandman/issues/382)\n- [#60](https://github.com/rafaelromao/sandman/issues/60)",
			want: []int{382, 60},
		},
		{
			name: "heading plain-link line extracts numbers",
			body: "## Blocked by\n\n[Ephemeral PostgreSQL database with per-test reset](https://github.com/rafaelromao/slotmerge/issues/65)\n",
			want: []int{65},
		},
		{
			name: "heading plain-link line mixes with existing bullet forms",
			body: "## Blocked by\n\n[Mock email delivery adapter records sends, delivery state, and retries](https://github.com/rafaelromao/slotmerge/issues/66)\n- #65\n- [#67](https://github.com/rafaelromao/slotmerge/issues/67)\n",
			want: []int{66, 65, 67},
		},
		{
			name: "heading plain-link line ignores trailing prose",
			body: "## Blocked by\n\n[Ephemeral PostgreSQL database with per-test reset](https://github.com/rafaelromao/slotmerge/issues/65) with extra text\n",
			want: nil,
		},
		{
			name: "bullet with trailing parenthetical annotation",
			body: "## Blocked by\n- [Issue #288](https://github.com/rafaelromao/slotmerge/issues/288) (T2: description)",
			want: []int{288},
		},
		{
			name: "bullet with in-title annotation",
			body: "## Blocked by\n- [Issue #288: T2 URL tree and auth/CSRF seams](https://github.com/rafaelromao/slotmerge/issues/288)",
			want: []int{288},
		},
		{
			name: "multiple bullets with mixed trailing text",
			body: "## Blocked by\n- [Issue #288](https://github.com/rafaelromao/slotmerge/issues/288) (T2: URL tree and auth/CSRF seams)\n- [Issue #289: T2 identity seams](https://github.com/rafaelromao/slotmerge/issues/289)\n- #290 — follow-up",
			want: []int{288, 289, 290},
		},
		{
			name: "plain-link line with trailing prose and no bullet prefix is still ignored",
			body: "## Blocked by\n[Issue #288](https://github.com/rafaelromao/slotmerge/issues/288) with extra text",
			want: nil,
		},
		{
			name: "heading with multiple bullets",
			body: "## Blocked by\n- #1\n- #2\n- #3",
			want: []int{1, 2, 3},
		},
		{
			name: "depends on heading with bullet",
			body: "## Depends on\n- #5",
			want: []int{5},
		},
		{
			name: "blocked-by heading case insensitive",
			body: "## BLOCKED-BY\n- #100",
			want: []int{100},
		},
		{
			name: "heading blocks with real issue body format",
			body: "## What to build\n\nSome description\n\n## Blocked by\n\n- #382\n- #60\n\n## Runtime Context",
			want: []int{382, 60},
		},
		{
			name: "heading bullets with full GitHub URL and title text",
			body: "## Blocked by\n\n- [Provision app shell, auth, and Postgres bootstrap](https://github.com/rafaelromao/slotmerge/issues/20)\n- [Provision GCP project and deployment foundation](https://github.com/rafaelromao/slotmerge/issues/132)\n",
			want: []int{20, 132},
		},
		{
			name: "heading bullets with full GitHub URL and title text mixed with bare #N",
			body: "## Blocked by\n\n- [Provision app shell](https://github.com/rafaelromao/slotmerge/issues/20)\n- #99\n- [Provision GCP foundation](https://github.com/rafaelromao/slotmerge/issues/132)\n",
			want: []int{20, 99, 132},
		},
		{
			name: "heading bullets ignore non-issue URLs",
			body: "## Blocked by\n\n- [Some doc](https://example.com/page)\n- [Real issue](https://github.com/rafaelromao/slotmerge/issues/42)\n",
			want: []int{42},
		},
		{
			name: "matches the actual slotmerge issue 133 body",
			body: "## Parent\n\nPRD link.\n\n## What to build\n\nSome build description.\n\n## Blocked by\n\n- [Provision app shell, auth, and Postgres bootstrap](https://github.com/rafaelromao/slotmerge/issues/20)\n- [Provision GCP project and deployment foundation](https://github.com/rafaelromao/slotmerge/issues/132)\n",
			want: []int{20, 132},
		},
		{
			name: "rejects inline phrase without heading",
			body: "Blocked by #1",
			want: nil,
		},
		{
			name: "rejects depends on without heading",
			body: "Depends on #5\n",
			want: nil,
		},
		{
			name: "rejects blocked-by colon variant without heading",
			body: "blocked-by: #123",
			want: nil,
		},
		{
			name: "rejects inline markdown link without heading",
			body: "Blocked by [#1](https://github.com/rafaelromao/sandman/issues/1)",
			want: nil,
		},
		{
			name: "rejects inline phrase inside child-list annotation",
			body: "## Children\n- #10 (blocked by #2319)",
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseBlockedBy(tt.body)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestParseChildrenFromBody(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []int
	}{
		{
			name: "heading children section",
			body: "## Children\n- #10\n- #11",
			want: []int{10, 11},
		},
		{
			name: "heading child issues section",
			body: "## Child Issues\n- #20\n- #21",
			want: []int{20, 21},
		},
		{
			name: "heading with trailing annotation",
			body: "## Children\n- [#10](https://github.com/example/project/issues/10) (T1: text)",
			want: []int{10},
		},
		{
			name: "heading with in-title annotation",
			body: "## Children\n- [Issue #10: T1 text](https://github.com/example/project/issues/10)",
			want: []int{10},
		},
		{
			name: "heading bounded by next section",
			body: "## Children\n- #10\n\n## Blocked by\n- #20",
			want: []int{10},
		},
		{
			name: "case insensitive heading children",
			body: "## CHILDREN\n- #100",
			want: []int{100},
		},
		{
			name: "case insensitive heading child issues",
			body: "## CHILD ISSUES\n- #200",
			want: []int{200},
		},
		{
			name: "rejects inline children colon variant",
			body: "Children: #42",
			want: nil,
		},
		{
			name: "rejects inline child issues colon variant",
			body: "Child Issues: #99",
			want: nil,
		},
		{
			name: "rejects inline children with markdown link",
			body: "children [#1](https://github.com/example/project/issues/1)",
			want: nil,
		},
		{
			name: "no match for body without child heading",
			body: "## What to build\n\n- #1\n- #2",
			want: nil,
		},
		{
			name: "no match for standalone number without heading",
			body: "Related #42.",
			want: nil,
		},
		{
			name: "parenthesised child mention in prose is ignored",
			body: "## Children\n- #10 (blocked by #2319)",
			want: []int{10},
		},
		{
			name: "leaf children heading with table cell",
			body: "## Leaf children\n\n| Slug | Issue |\n| --- | --- |\n| `slug` | [#232](https://github.com/rafaelromao/threeterm/issues/232) |\n",
			want: []int{232},
		},
		{
			name: "leaf children heading with bullet reference",
			body: "## Leaf children\n\n- #232",
			want: []int{232},
		},
		{
			name: "children in title heading variant",
			body: "## Children in this area\n\n- #42",
			want: []int{42},
		},
		{
			name: "child issues variant with surrounding text",
			body: "## My child issues\n\n- #7",
			want: []int{7},
		},
		{
			name: "sub-issues heading variant with surrounding text",
			body: "## SUB-Issues\n\n- #314",
			want: []int{314},
		},
		{
			name: "subissues heading",
			body: "## Subissues\n\n- #315",
			want: []int{315},
		},
		{
			name: "sub issues heading",
			body: "## Sub Issues\n\n- #316",
			want: []int{316},
		},
		{
			name: "subissues prose only",
			body: "## Subissues\n\nTracking #317 here.",
			want: nil,
		},
		{
			name: "subissues h3 is ignored",
			body: "### Subissues\n\n- #318",
			want: nil,
		},
		{
			name: "sub-children heading is recognised",
			body: "## Sub-children\n\n- #55",
			want: []int{55},
		},
		{
			name: "child tasks heading is recognised",
			body: "## Child tasks for slice\n\n- [#88](https://github.com/rafaelromao/sandman/issues/88)",
			want: []int{88},
		},
		{
			name: "children word anywhere in heading",
			body: "## All children we promised\n\n- #11",
			want: []int{11},
		},
		{
			name: "child word anywhere in heading",
			body: "## Each child issue with its slug\n\n- #13",
			want: []int{13},
		},
		{
			// Regression for the PR Review Agent's "first-match-only"
			// finding: a body that carries an earlier empty
			// `## Child notes` heading followed by a populated
			// `## Leaf children` heading must harvest the later
			// section, not return an empty list because the first
			// match was empty. Iterating every matching H2 (ADR-0045)
			// is what makes the broadened matcher behave like the
			// broadened parent matcher (ADR-0042).
			name: "empty child notes then populated leaf children",
			body: "## Child notes\n\nNo rows here.\n\n## Leaf children\n\n| Slug | Issue |\n| --- | --- |\n| x | [#232](https://github.com/rafaelromao/threeterm/issues/232) |\n",
			want: []int{232},
		},
		{
			name: "empty child safety then populated children",
			body: "## Child safety notes\n\nProse only.\n\n## Children\n\n- #30\n",
			want: []int{30},
		},
		{
			name: "two matching sections are unioned in body order",
			body: "## Child notes\n\n- #30\n\n## Leaf children\n\n- #31\n",
			want: []int{30, 31},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseChildrenFromBody(tt.body)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestCLIClient_FetchPR_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":42,"state":"open","title":"Add review command","body":"Adds the sandman review one-shot.","mergedAt":null,"headRefName":"issue-381/sandman-review-config-default-prompt-and-one-shot-mode","headRefOid":"deadbeef","baseRefName":"release"}`},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FetchPR(context.Background(), 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr == nil {
		t.Fatal("expected PR, got nil")
	}
	if pr.Number != 42 {
		t.Errorf("expected number 42, got %d", pr.Number)
	}
	if pr.State != "open" {
		t.Errorf("expected state open, got %q", pr.State)
	}
	if pr.Title != "Add review command" {
		t.Errorf("expected title to round-trip, got %q", pr.Title)
	}
	if pr.Body != "Adds the sandman review one-shot." {
		t.Errorf("expected body to round-trip, got %q", pr.Body)
	}
	if pr.Merged {
		t.Error("expected merged false")
	}
	if pr.HeadRefName != "issue-381/sandman-review-config-default-prompt-and-one-shot-mode" {
		t.Errorf("expected head ref name to round-trip, got %q", pr.HeadRefName)
	}
	if pr.HeadRefOid != "deadbeef" {
		t.Errorf("expected head ref oid to round-trip, got %q", pr.HeadRefOid)
	}
	if pr.BaseRefName != "release" {
		t.Errorf("expected PR comparison base to round-trip, got %q", pr.BaseRefName)
	}
	if pr.BaseRefOid != "" {
		t.Errorf("base oid should be omitted from gh CLI reads for compatibility, got %q", pr.BaseRefOid)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	if runner.calls[0].name != "gh" {
		t.Errorf("expected command gh, got %q", runner.calls[0].name)
	}
	if runner.calls[1].name != "gh" {
		t.Errorf("expected command gh, got %q", runner.calls[1].name)
	}
	expectedArgs := []string{"pr", "view", "42", "--json", "number,title,body,state,mergedAt,headRefName,headRefOid,baseRefName,closingIssuesReferences"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Errorf("unexpected fetch args: %v", runner.calls[1].args)
	}
}

func TestCLIClient_FetchPR_DetectsMerged(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":7,"state":"closed","title":"Merged PR","body":"","mergedAt":"2026-06-08T12:00:00Z","headRefName":"x","headRefOid":"abc"}`},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FetchPR(context.Background(), 7)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !pr.Merged {
		t.Error("expected merged true when mergedAt is set")
	}
}

func TestCLIClient_FetchPR_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.FetchPR(context.Background(), 99)
	if err == nil {
		t.Fatal("expected error when gh pr view fails")
	}
}

func TestCLIClient_FetchPR_ClosingIssuesReferences(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":55,"state":"open","title":"Fix bug","body":"","mergedAt":null,"headRefName":"fix/bug","headRefOid":"abc","closingIssuesReferences":[{"number":42}]}`},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FetchPR(context.Background(), 55)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr.Number != 55 {
		t.Errorf("expected number 55, got %d", pr.Number)
	}
	if pr.linkedIssueNumber != 42 {
		t.Errorf("expected linkedIssueNumber 42, got %d", pr.linkedIssueNumber)
	}
	if pr.LinkedIssueNumber() != 42 {
		t.Errorf("LinkedIssueNumber() = %d, want 42", pr.LinkedIssueNumber())
	}
}

func TestCLIClient_FetchPR_LinkedIssueFallsBackToBody(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{"number":77,"state":"open","title":"Fix bug","body":"Fixes #99","mergedAt":null,"headRefName":"fix/bug","headRefOid":"abc"}`},
	}}
	client := &CLIClient{runner: runner}

	pr, err := client.FetchPR(context.Background(), 77)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr.linkedIssueNumber != 0 {
		t.Errorf("expected linkedIssueNumber 0 when closingIssuesReferences absent, got %d", pr.linkedIssueNumber)
	}
	if pr.LinkedIssueNumber() != 99 {
		t.Errorf("LinkedIssueNumber() = %d, want 99 (fallback to body)", pr.LinkedIssueNumber())
	}
}

func TestCLIClient_ListOpenPRs_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":7,"state":"open","title":"Fix login","body":"x","mergedAt":null,"headRefName":"fix/login","headRefOid":"abc"},{"number":8,"state":"open","title":"Add feature","body":"y","mergedAt":null,"headRefName":"feat/x","headRefOid":"def"}]`}}}
	client := &CLIClient{runner: runner}

	prs, err := client.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(prs) != 2 {
		t.Fatalf("expected 2 PRs, got %d", len(prs))
	}
	if prs[0].Number != 7 {
		t.Errorf("expected PR 7, got %d", prs[0].Number)
	}
	if prs[1].Number != 8 {
		t.Errorf("expected PR 8, got %d", prs[1].Number)
	}
	if runner.calls[0].name != "gh" {
		t.Errorf("expected command gh, got %q", runner.calls[0].name)
	}
	if len(runner.calls[0].args) < 4 || runner.calls[0].args[0] != "pr" || runner.calls[0].args[1] != "list" {
		t.Errorf("expected args starting with 'pr list', got %v", runner.calls[0].args)
	}
}

func TestCLIClient_ListOpenPRs_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{err: exec.ErrNotFound}}}
	client := &CLIClient{runner: runner}

	_, err := client.ListOpenPRs(context.Background())
	if err == nil {
		t.Fatal("expected error when gh pr list fails")
	}
}

// TestCLIClient_ListOpenIssues_Success pins the constructed gh
// invocation: `gh api repos/<owner>/<repo>/issues?state=open&per_page=100
// --paginate` (not `gh issue list --paginate`, which is unsupported
// by the gh CLI and would silently fail at runtime). The response is
// the REST API shape: each item carries a `pull_request` field that
// is null for issues and populated for PRs; PRs must be filtered
// out so the Specification resolver's open-issue scan only sees real
// issues. Results are sorted by issue number ascending so callers
// get a deterministic batch order.
func TestCLIClient_ListOpenIssues_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[
			{"number":1,"state":"open","title":"Bug","body":"bug body","labels":[{"name":"bug"}],"pull_request":null},
			{"number":2,"state":"open","title":"PR-shaped thing","body":"pr body","labels":[],"pull_request":{"url":"https://api.github.com/repos/rafaelromao/sandman/pulls/2"}},
			{"number":3,"state":"open","title":"Feature","body":"feat body","labels":[{"name":"feat"}],"pull_request":null}
		]`},
	}}
	client := &CLIClient{runner: runner}

	issues, err := client.ListOpenIssues(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues (PR filtered), got %d: %+v", len(issues), issues)
	}
	// Sorted ascending by number — issue 1 first, issue 3 second.
	if issues[0].Number != 1 {
		t.Errorf("expected issue 1 first, got %d", issues[0].Number)
	}
	if issues[0].Title != "Bug" {
		t.Errorf("expected title 'Bug', got %q", issues[0].Title)
	}
	if issues[0].Body != "bug body" {
		t.Errorf("expected body 'bug body', got %q", issues[0].Body)
	}
	if len(issues[0].Labels) != 1 || issues[0].Labels[0] != "bug" {
		t.Errorf("expected labels [bug], got %v", issues[0].Labels)
	}
	if issues[1].Number != 3 {
		t.Errorf("expected issue 3 second (PR 2 filtered), got %d", issues[1].Number)
	}
	// Verify the constructed gh invocation.
	apiCall := runner.calls[1]
	if apiCall.name != "gh" {
		t.Errorf("expected second call to gh, got %q", apiCall.name)
	}
	if apiCall.args[0] != "api" {
		t.Errorf("expected first arg 'api', got %q", apiCall.args[0])
	}
	if !slices.Contains(apiCall.args, "--paginate") {
		t.Errorf("expected --paginate flag, got %v", apiCall.args)
	}
	// No `gh issue list` invocation: the open-issue scan must use gh
	// api with --paginate, not the unsupported gh issue list combo.
	for _, call := range runner.calls {
		if len(call.args) >= 2 && call.args[0] == "issue" && call.args[1] == "list" {
			t.Errorf("must not invoke `gh issue list` for the open-issue scan; got %v", call.args)
		}
	}
	found := false
	for _, arg := range apiCall.args {
		if strings.Contains(arg, "issues?state=open") && strings.Contains(arg, "rafaelromao/sandman") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("API args should target issues?state=open on rafaelromao/sandman, got %v", apiCall.args)
	}
}

// TestCLIClient_ListOpenIssues_MultiPage handles paginated responses
// (one JSON array per page) the same way ListIssueComments does,
// proving the streaming decoder preserves cross-page order.
func TestCLIClient_ListOpenIssues_MultiPage(t *testing.T) {
	page1 := `[{"number":10,"state":"open","title":"p1","body":"","labels":[],"pull_request":null}]`
	page2 := `[{"number":20,"state":"open","title":"p2","body":"","labels":[],"pull_request":null}]`
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: page1 + "\n" + page2},
	}}
	client := &CLIClient{runner: runner}

	issues, err := client.ListOpenIssues(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues across two pages, got %d", len(issues))
	}
	if issues[0].Number != 10 || issues[1].Number != 20 {
		t.Errorf("expected [10 20] in order, got [%d %d]", issues[0].Number, issues[1].Number)
	}
}

// TestCLIClient_ListOpenIssues_Error verifies the failure path bubbles
// up a meaningful error rather than silently returning empty.
func TestCLIClient_ListOpenIssues_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.ListOpenIssues(context.Background())
	if err == nil {
		t.Fatal("expected error when gh api issues fails")
	}
	if !strings.Contains(err.Error(), "gh api issues") {
		t.Errorf("error should mention 'gh api issues'; got %q", err.Error())
	}
}

func TestCLIClient_ListPRComments_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[{"id":123,"body":"/sandman review focus on tests","user":{"login":"alice"}},{"id":124,"body":"unrelated","user":{"login":"bob"}}]`},
	}}
	client := &CLIClient{runner: runner}

	comments, err := client.ListPRComments(context.Background(), 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(comments))
	}
	if comments[0].ID != "123" {
		t.Errorf("expected ID 123, got %q", comments[0].ID)
	}
	if comments[0].Body != "/sandman review focus on tests" {
		t.Errorf("unexpected body: %q", comments[0].Body)
	}
	if comments[0].AuthorLogin != "alice" {
		t.Errorf("author login = %q, want alice", comments[0].AuthorLogin)
	}
	if runner.calls[1].name != "gh" {
		t.Errorf("expected second call to gh, got %q", runner.calls[1].name)
	}
}

func TestCLIClient_AuthenticatedLogin(t *testing.T) {
	tests := []struct {
		name     string
		response fakeResponse
		want     string
		wantErr  string
	}{
		{name: "success", response: fakeResponse{output: `{"login":"sandman"}`}, want: "sandman"},
		{name: "command failure", response: fakeResponse{err: exec.ErrNotFound}, wantErr: "gh api authenticated user"},
		{name: "malformed response", response: fakeResponse{output: `{`}, wantErr: "parse authenticated user"},
		{name: "empty login", response: fakeResponse{output: `{"login":" "}`}, wantErr: "empty login"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &fakeRunner{responses: []fakeResponse{tt.response}}
			client := &CLIClient{runner: runner}

			got, err := client.AuthenticatedLogin(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("AuthenticatedLogin error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("AuthenticatedLogin: %v", err)
			}
			if got != tt.want {
				t.Fatalf("AuthenticatedLogin = %q, want %q", got, tt.want)
			}
			if len(runner.calls) != 1 || !reflect.DeepEqual(runner.calls[0].args, []string{"api", "user"}) {
				t.Fatalf("gh args = %#v, want [api user]", runner.calls)
			}
		})
	}
}

func TestCLIClient_CollaboratorPermission(t *testing.T) {
	repoView := fakeResponse{output: `{"name":"sandman","owner":{"login":"owner"}}`}
	tests := []struct {
		name     string
		login    string
		response fakeResponse
		want     string
		wantPath string
		wantErr  string
	}{
		{name: "write", login: "alice", response: fakeResponse{output: `{"permission":"write","role_name":"maintain"}`}, want: "write", wantPath: "repos/owner/sandman/collaborators/alice/permission"},
		{name: "admin", login: " alice ", response: fakeResponse{output: `{"permission":"ADMIN"}`}, want: "admin", wantPath: "repos/owner/sandman/collaborators/alice/permission"},
		{name: "app bot", login: "review-app[bot]", response: fakeResponse{output: `{"permission":"none"}`}, want: "none", wantPath: "repos/owner/sandman/collaborators/review-app%5Bbot%5D/permission"},
		{name: "not a user", login: "ghost-account", response: fakeResponse{failure: "gh: ghost-account is not a user (HTTP 404)"}, want: "none", wantPath: "repos/owner/sandman/collaborators/ghost-account/permission"},
		{name: "forbidden", login: "alice", response: fakeResponse{failure: "gh: Must have push access to view collaborator permission. (HTTP 403)"}, wantErr: "gh api collaborator permission"},
		{name: "malformed", login: "alice", response: fakeResponse{output: `{`}, wantErr: "parse collaborator permission"},
		{name: "no permission", login: "alice", response: fakeResponse{output: `{"user":{"login":"alice"}}`}, wantErr: "empty permission"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &fakeRunner{responses: []fakeResponse{repoView, tt.response}}
			client := &CLIClient{runner: runner}
			got, err := client.CollaboratorPermission(context.Background(), tt.login)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("CollaboratorPermission error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CollaboratorPermission: %v", err)
			}
			if got != tt.want {
				t.Fatalf("CollaboratorPermission = %q, want %q", got, tt.want)
			}
			if len(runner.calls) != 2 || !reflect.DeepEqual(runner.calls[1].args, []string{"api", tt.wantPath}) {
				t.Fatalf("gh calls = %+v, want one permission read of %s", runner.calls, tt.wantPath)
			}
		})
	}

	t.Run("empty login", func(t *testing.T) {
		runner := &fakeRunner{}
		client := &CLIClient{runner: runner}
		if _, err := client.CollaboratorPermission(context.Background(), "  "); err == nil {
			t.Fatal("CollaboratorPermission accepted an empty login")
		}
		if len(runner.calls) != 0 {
			t.Fatalf("gh calls = %+v, want none for an empty login", runner.calls)
		}
	})
}

func TestPermissionAllowsWrite(t *testing.T) {
	for permission, want := range map[string]bool{
		"admin": true, "maintain": true, "write": true, " Write ": true,
		"triage": false, "read": false, "none": false, "": false, "unsupported": false,
	} {
		if got := PermissionAllowsWrite(permission); got != want {
			t.Errorf("PermissionAllowsWrite(%q) = %v, want %v", permission, got, want)
		}
	}
}

func TestCLIClient_ListPRComments_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.ListPRComments(context.Background(), 42)
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_EditComment_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{}`},
	}}
	client := &CLIClient{runner: runner}

	err := client.EditComment(context.Background(), "123", "updated body")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "PATCH", "repos/rafaelromao/sandman/issues/comments/123", "-f", "body=updated body"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_EditComment_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	err := client.EditComment(context.Background(), "123", "body")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_EditPRBody_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `{}`},
	}}
	client := &CLIClient{runner: runner}

	err := client.EditPRBody(context.Background(), 42, "updated body")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "PATCH", "repos/rafaelromao/sandman/pulls/42", "-f", "body=updated body"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_EditPRBody_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	err := client.EditPRBody(context.Background(), 42, "body")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_ListPRComments_SortParams(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[]`},
	}}
	client := &CLIClient{runner: runner}

	if _, err := client.ListPRComments(context.Background(), 42); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) < 2 {
		t.Fatalf("expected at least 2 calls, got %d", len(runner.calls))
	}
	apiArgs := runner.calls[1].args
	found := false
	for _, arg := range apiArgs {
		if strings.Contains(arg, "sort=created&direction=asc") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("API args should include sort=created&direction=asc, got %v", apiArgs)
	}
}

func TestCLIClient_ListPRComments_PopulatesCreatedAt(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[{"id":123,"body":"/sandman review","user":{"login":"alice"},"created_at":"2026-06-01T12:00:00Z","updated_at":"2026-06-01T13:00:00Z"},{"id":124,"body":"later comment","user":{"login":"bob"},"created_at":"2026-06-02T12:00:00Z","updated_at":"2026-06-02T14:00:00Z"}]`},
	}}
	client := &CLIClient{runner: runner}

	comments, err := client.ListPRComments(context.Background(), 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(comments))
	}
	wantTimes := []string{"2026-06-01T12:00:00Z", "2026-06-02T12:00:00Z"}
	for i, want := range wantTimes {
		wantTime, _ := time.Parse(time.RFC3339, want)
		if !comments[i].CreatedAt.Equal(wantTime) {
			t.Errorf("comment %d CreatedAt = %v, want %v", i, comments[i].CreatedAt, wantTime)
		}
		if !comments[i].UpdatedAt.After(comments[i].CreatedAt) {
			t.Errorf("comment %d UpdatedAt = %v, want after CreatedAt %v", i, comments[i].UpdatedAt, comments[i].CreatedAt)
		}
	}
}

func TestCLIClient_ListPRComments_Paginated(t *testing.T) {
	// `gh api --paginate` concatenates raw JSON array pages. The decoder
	// must parse each page independently rather than treating the joined
	// body as a single JSON document.
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: `[{"id":1,"body":"first","user":{"login":"a"}},{"id":2,"body":"second","user":{"login":"b"}}][{"id":3,"body":"third","user":{"login":"c"}}]`},
	}}
	client := &CLIClient{runner: runner}

	comments, err := client.ListPRComments(context.Background(), 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(comments) != 3 {
		t.Fatalf("expected 3 comments across two pages, got %d", len(comments))
	}
	wantBodies := []string{"first", "second", "third"}
	for i, want := range wantBodies {
		if comments[i].Body != want {
			t.Errorf("comment %d body = %q, want %q", i, comments[i].Body, want)
		}
	}
}

func TestCLIClient_AddCommentReaction_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: "123"},
	}}
	client := &CLIClient{runner: runner}

	id, err := client.AddCommentReaction(context.Background(), "100", "eyes")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != "123" {
		t.Errorf("expected reaction ID 123, got %q", id)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "POST", "repos/rafaelromao/sandman/issues/comments/100/reactions", "-f", "content=eyes", "--jq", ".id"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_AddCommentReaction_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.AddCommentReaction(context.Background(), "100", "eyes")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_AddCommentReaction_EmptyID(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.AddCommentReaction(context.Background(), "100", "eyes")
	if err == nil {
		t.Fatal("expected error for empty reaction ID")
	}
}

func TestCLIClient_AddIssueReaction_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: "456"},
	}}
	client := &CLIClient{runner: runner}

	id, err := client.AddIssueReaction(context.Background(), 42, "eyes")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != "456" {
		t.Errorf("expected reaction ID 456, got %q", id)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "POST", "repos/rafaelromao/sandman/issues/42/reactions", "-f", "content=eyes", "--jq", ".id"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_AddIssueReaction_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.AddIssueReaction(context.Background(), 42, "eyes")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_AddIssueReaction_EmptyID(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	_, err := client.AddIssueReaction(context.Background(), 42, "eyes")
	if err == nil {
		t.Fatal("expected error for empty reaction ID")
	}
}

func TestCLIClient_RemoveCommentReaction_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	err := client.RemoveCommentReaction(context.Background(), "100", "123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "DELETE", "repos/rafaelromao/sandman/issues/comments/100/reactions/123"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_RemoveCommentReaction_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	err := client.RemoveCommentReaction(context.Background(), "100", "123")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_RemoveIssueReaction_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	err := client.RemoveIssueReaction(context.Background(), 42, "456")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"api", "-X", "DELETE", "repos/rafaelromao/sandman/issues/42/reactions/456"}
	if !reflect.DeepEqual(runner.calls[1].args, expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
}

func TestCLIClient_RemoveIssueReaction_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	err := client.RemoveIssueReaction(context.Background(), 42, "456")
	if err == nil {
		t.Fatal("expected error when gh api fails")
	}
}

func TestCLIClient_ClosePR_Success(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	err := client.ClosePR(context.Background(), 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(runner.calls))
	}
	expectedArgs := []string{"pr", "close", "42", "--repo", "rafaelromao/sandman"}
	if len(runner.calls[1].args) != len(expectedArgs) {
		t.Fatalf("expected args %v, got %v", expectedArgs, runner.calls[1].args)
	}
	for i, arg := range expectedArgs {
		if runner.calls[1].args[i] != arg {
			t.Errorf("expected arg[%d] = %q, got %q", i, arg, runner.calls[1].args[i])
		}
	}
}

func TestCLIClient_ClosePR_Error(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{err: exec.ErrNotFound},
	}}
	client := &CLIClient{runner: runner}

	err := client.ClosePR(context.Background(), 42)
	if err == nil {
		t.Fatal("expected error when gh pr close fails")
	}
}

func TestCLIClient_ClosePR_UsesCachedRepo(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{
		{output: `{"name":"sandman","owner":{"login":"rafaelromao"}}`},
		{output: ""},
		{output: ""},
	}}
	client := &CLIClient{runner: runner}

	for _, number := range []int{42, 43} {
		if err := client.ClosePR(context.Background(), number); err != nil {
			t.Fatalf("ClosePR(%d): unexpected error: %v", number, err)
		}
	}
	if len(runner.calls) != 3 {
		t.Fatalf("expected one repo lookup and two close commands, got %d calls", len(runner.calls))
	}
	if got := runner.calls[2].args; !reflect.DeepEqual(got, []string{"pr", "close", "43", "--repo", "rafaelromao/sandman"}) {
		t.Fatalf("unexpected cached-repo close args: %v", got)
	}
}

func TestCLIClient_ClosePR_InvalidNumber(t *testing.T) {
	client := &CLIClient{runner: &fakeRunner{}}
	if err := client.ClosePR(context.Background(), 0); err == nil {
		t.Fatal("expected error for zero pr number")
	}
	if err := client.ClosePR(context.Background(), -1); err == nil {
		t.Fatal("expected error for negative pr number")
	}
}

// ctx threading — recorded ctx must equal the caller's ctx so
// downstream layers can plumb it through unchanged.
func TestFakeRunner_RecordsCallerContext(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":1,"state":"open","title":"","body":"","labels":[]}]`}}}
	client := &CLIClient{runner: runner}

	type contextKey struct{}
	parent := context.WithValue(context.Background(), contextKey{}, "marker")
	if _, err := client.SearchIssues(parent, "is:open"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 command, got %d", len(runner.calls))
	}
	got := runner.calls[0].ctx.Value(contextKey{})
	if got != "marker" {
		t.Errorf("expected ctx value 'marker' to flow into fakeRunner, got %v", got)
	}
}

// a fake execRunner whose returned cmd blocks until ctx is
// cancelled. The CLIClient must honour the caller's ctx via the
// underlying exec.CommandContext even when no Timeout is configured
// (zero-value test path).
func TestCLIClient_CancelledContextReturnsError(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := &CLIClient{runner: runner}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.SearchIssues(ctx, "is:open")
		done <- err
	}()

	// Give the goroutine a moment to enter the blocking cmd.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from cancelled ctx, got nil")
		}
		if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled") {
			t.Errorf("expected ctx-cancelled error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SearchIssues did not return within 2 s after ctx cancel; hung")
	}
	if runner.startCount == 0 {
		t.Fatal("expected fakeRunner.Run to have been invoked at least once")
	}
}

// when the caller's ctx has a tight deadline and the
// client has no Timeout (zero-value), the caller's deadline wins.
// The blocking cmd returns the deadline-exceeded error in bounded time.
func TestCLIClient_CallerDeadlineWinsOverNoClientTimeout(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := &CLIClient{runner: runner}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.SearchIssues(ctx, "is:open")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from caller deadline, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("expected context-deadline-exceeded error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("SearchIssues did not honour caller deadline; elapsed=%v", elapsed)
	}
}

// NewCLIClient applies the 30 s default timeout. A cancellation
// without a caller-side deadline still completes in bounded time.
func TestNewCLIClient_DefaultTimeoutBoundsCall(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := NewCLIClient(WithRunner(runner))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := client.SearchIssues(ctx, "is:open")
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from cancellation, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SearchIssues did not return within 2 s after ctx cancel; call hung")
	}
}

// when both the caller's ctx has a deadline and the client
// has a Timeout, the earlier deadline wins. A caller deadline of 30 ms
// must beat a client Timeout of 30 s.
func TestCLIClient_CallerDeadlineWinsOverClientTimeout(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := NewCLIClient(WithRunner(runner), WithTimeout(30*time.Second))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.SearchIssues(ctx, "is:open")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from caller deadline, got nil")
	}
	if elapsed > 2*time.Second {
		t.Errorf("expected caller's 50 ms deadline to bound the call, elapsed=%v", elapsed)
	}
}

// when the client's Timeout is the only deadline, an unset
// caller ctx gets the Timeout applied. A short Timeout (50 ms) bounds
// the call even though the caller's ctx has no deadline.
func TestCLIClient_ClientTimeoutBoundsCallWithoutCallerDeadline(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := NewCLIClient(WithRunner(runner), WithTimeout(50*time.Millisecond))

	_, err := client.SearchIssues(context.Background(), "is:open")

	if err == nil {
		t.Fatal("expected error from client-side timeout, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("expected context-deadline-exceeded error, got %v", err)
	}
	// Check the deadline reaching the command rather than runner scheduling
	// latency: a saturated CI host can resume this goroutine seconds later.
	if !runner.hasDeadline || runner.deadlineRemaining > 50*time.Millisecond {
		t.Errorf("expected at most 50 ms deadline at command entry, got deadline=%t remaining=%v", runner.hasDeadline, runner.deadlineRemaining)
	}
}

// WithTimeout(0) keeps the zero-value behaviour — no per-call
// timeout is applied. A blocking call with no caller deadline waits
// for cancellation rather than timing out. We use a short test by
// cancelling the caller's ctx explicitly.
func TestCLIClient_WithTimeoutZeroPreservesNoTimeout(t *testing.T) {
	runner := &blockingFakeRunner{}
	client := NewCLIClient(WithRunner(runner), WithTimeout(0))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.SearchIssues(ctx, "is:open")
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from cancellation, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SearchIssues did not return within 2 s after ctx cancel")
	}
}

func TestNewCLIClient_CancelsSpawnedGHProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group cancellation is Unix-specific")
	}

	dir := t.TempDir()
	childPIDPath := filepath.Join(dir, "child.pid")
	ghPath := filepath.Join(dir, "gh")
	ghScript := "#!/bin/sh\n/bin/sleep 60 &\nchild=$!\nprintf '%s\\n' \"$child\" > \"$SANDMAN_TEST_CHILD_PID\"\nwait \"$child\"\n"
	if err := os.WriteFile(ghPath, []byte(ghScript), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SANDMAN_TEST_CHILD_PID", childPIDPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewCLIClient()
	done := make(chan error, 1)
	go func() {
		_, err := client.RepoName(ctx)
		done <- err
	}()

	var childPID int
	readyDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(readyDeadline) {
		data, err := os.ReadFile(childPIDPath)
		if err == nil {
			childPID, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil && testenv.ProcessAlive(childPID) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID == 0 || !testenv.ProcessAlive(childPID) {
		t.Fatalf("fake gh did not publish a live child process")
	}
	t.Cleanup(func() {
		cancel()
		if childPID != 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	cancelStarted := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RepoName error = %v, want context cancellation", err)
		}
		if elapsed := time.Since(cancelStarted); elapsed > time.Second {
			t.Fatalf("RepoName took %v to return after cancellation", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RepoName did not return within 2 s after cancellation")
	}

	processGoneDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(processGoneDeadline) && testenv.ProcessAlive(childPID) {
		time.Sleep(10 * time.Millisecond)
	}
	if testenv.ProcessAlive(childPID) {
		t.Fatalf("fake gh child process %d survived cancellation", childPID)
	}
}

func TestNewCLIClient_WithRunnerOverridesProductionRunner(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `{"name":"repo","owner":{"login":"owner"}}`}}}
	client := NewCLIClient(WithRunner(runner))

	got, err := client.RepoName(context.Background())
	if err != nil {
		t.Fatalf("RepoName: %v", err)
	}
	if got != "owner/repo" {
		t.Fatalf("RepoName = %q, want owner/repo", got)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("injected runner calls = %d, want 1", len(runner.calls))
	}
}

func TestCLIClient_ZeroValueRemainsUsable(t *testing.T) {
	dir := t.TempDir()
	ghPath := filepath.Join(dir, "gh")
	ghScript := "#!/bin/sh\nprintf '%s\\n' '{\"name\":\"repo\",\"owner\":{\"login\":\"owner\"}}'\n"
	if err := os.WriteFile(ghPath, []byte(ghScript), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var client CLIClient

	got, err := client.RepoName(context.Background())
	if err != nil {
		t.Fatalf("RepoName: %v", err)
	}
	if got != "owner/repo" {
		t.Fatalf("RepoName = %q, want owner/repo", got)
	}
}

// The repository default is whatever GitHub reports for the repository the
// commands act on, never a local remote-tracking ref, which goes stale when
// the default is renamed or changed.
func TestCLIClient_FetchDefaultBranch_ReportsTheBranchGitHubNames(t *testing.T) {
	runner := &fakeRunner{responses: []fakeResponse{{output: `{"defaultBranchRef":{"name":"trunk"}}`}}}
	client := &CLIClient{runner: runner}

	branch, err := client.FetchDefaultBranch(context.Background())
	if err != nil {
		t.Fatalf("FetchDefaultBranch: %v", err)
	}
	if branch != "trunk" {
		t.Fatalf("default branch = %q, want trunk", branch)
	}
	wantArgs := []string{"repo", "view", "--json", "defaultBranchRef"}
	if len(runner.calls) != 1 || !reflect.DeepEqual(runner.calls[0].args, wantArgs) {
		t.Fatalf("calls = %+v, want one %v", runner.calls, wantArgs)
	}
}

func TestCLIClient_FetchDefaultBranch_FailsClosedWhenGitHubNamesNone(t *testing.T) {
	for name, output := range map[string]string{
		"empty repository":   `{"defaultBranchRef":null}`,
		"blank name":         `{"defaultBranchRef":{"name":"  "}}`,
		"missing field":      `{}`,
		"unparseable output": `not json`,
	} {
		t.Run(name, func(t *testing.T) {
			client := &CLIClient{runner: &fakeRunner{responses: []fakeResponse{{output: output}}}}

			branch, err := client.FetchDefaultBranch(context.Background())

			if err == nil || branch != "" {
				t.Fatalf("default branch = %q, err = %v, want an error and no guess", branch, err)
			}
		})
	}
}

func TestCLIClient_FetchDefaultBranch_ReportsAFailedLookup(t *testing.T) {
	client := &CLIClient{runner: &fakeRunner{responses: []fakeResponse{{output: "no auth", err: errors.New("exit status 1")}}}}

	if branch, err := client.FetchDefaultBranch(context.Background()); err == nil || branch != "" {
		t.Fatalf("default branch = %q, err = %v, want the lookup failure", branch, err)
	}
}

func TestCLIClient_ImplementsTheDefaultBranchCapability(t *testing.T) {
	var _ DefaultBranchFetcher = (*CLIClient)(nil)
}
