package github

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// scriptedRunner answers gh invocations in order. An entry with fail set
// exits non-zero with its output on stderr, as gh does for an API error.
type scriptedRunner struct {
	calls     [][]string
	responses []scriptedResponse
}

type scriptedResponse struct {
	output string
	fail   bool
}

func (r *scriptedRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	r.calls = append(r.calls, append([]string{name}, arg...))
	index := len(r.calls) - 1
	if index >= len(r.responses) {
		return exec.CommandContext(ctx, "sh", "-c", "echo unexpected call >&2; exit 1")
	}
	response := r.responses[index]
	if response.fail {
		return exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$1" >&2; exit 1`, "sh", response.output)
	}
	return exec.CommandContext(ctx, "printf", "%s", response.output)
}

func (r *scriptedRunner) posts() []string {
	var posts []string
	for _, call := range r.calls {
		joined := strings.Join(call, " ")
		if strings.Contains(strings.ToUpper(joined), "POST") {
			posts = append(posts, joined)
		}
	}
	return posts
}

const (
	rerunRepoJSON = `{"name":"sandman","owner":{"login":"rafaelromao"}}`
	rerunPRJSON   = `{"state":"open","number":3029,"base":{"ref":"main","sha":"base-sha","repo":{"full_name":"rafaelromao/sandman"}},"head":{"sha":"head-sha"}}`
)

func rerunRunJSON(attempt, status, conclusion string) string {
	return `{"id":45270155099,"run_number":5288,"run_attempt":` + attempt + `,"workflow_id":273743359,` +
		`"event":"pull_request","status":"` + status + `","conclusion":` + conclusion + `,"head_sha":"head-sha",` +
		`"pull_requests":[{"number":3029,"base":{"ref":"main","sha":"base-sha"},"head":{"sha":"head-sha"}}]}`
}

func rerunWorkflowList() string {
	return `{"total_count":1,"workflow_runs":[` + rerunRunJSON("1", "completed", `"failure"`) + `]}`
}

func rerunSource() ManagedCIExecution {
	return ManagedCIExecution{
		Repository: "rafaelromao/sandman", PullRequest: 3029, BaseRefName: "main", BaseSHA: "base-sha",
		HeadSHA: "head-sha", WorkflowID: 273743359, Event: "pull_request", RunID: 45270155099,
		RunNumber: 5288, Attempt: 1, Status: "completed", Conclusion: "failure",
	}
}

func TestCLIClient_RerunFailedManagedCIJobsSendsOneWorkflowRequest(t *testing.T) {
	runner := &scriptedRunner{responses: []scriptedResponse{
		{output: rerunRepoJSON},
		{output: rerunPRJSON},
		{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
		{output: ""},
		{output: rerunRunJSON("2", "queued", "null")},
	}}
	result := (&CLIClient{runner: runner}).RerunFailedManagedCIJobs(context.Background(), rerunSource())

	if result.Outcome != ManagedCIRerunConfirmed {
		t.Fatalf("outcome = %q (%s), want confirmed", result.Outcome, result.Cause)
	}
	if result.Replacement == nil || result.Replacement.RunID != 45270155099 || result.Replacement.Attempt != 2 {
		t.Fatalf("replacement = %+v, want attempt 2 of the source run", result.Replacement)
	}
	posts := runner.posts()
	if len(posts) != 1 || !strings.HasSuffix(posts[0], "repos/rafaelromao/sandman/actions/runs/45270155099/rerun-failed-jobs") {
		t.Fatalf("mutations = %v, want exactly one rerun-failed-jobs request for the source run", posts)
	}
}

func TestCLIClient_RerunFailedManagedCIJobsClassifiesResponses(t *testing.T) {
	tests := []struct {
		name      string
		responses []scriptedResponse
		want      ManagedCIRerunOutcome
		posts     int
	}{
		{
			name: "accepted without a visible new attempt",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()}, {output: ""},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
			},
			want: ManagedCIRerunAcceptedUnconfirmed, posts: 1,
		},
		{
			name: "workflow already running",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: This workflow is already running (HTTP 403)", fail: true},
			},
			want: ManagedCIRerunAlreadyRunning, posts: 1,
		},
		{
			name: "permission refusal",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Resource not accessible by integration (HTTP 403)", fail: true},
			},
			want: ManagedCIRerunRefused, posts: 1,
		},
		{
			name: "eligibility refusal",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Unable to retry this workflow run because it was created over a month ago (HTTP 422)", fail: true},
			},
			want: ManagedCIRerunRefused, posts: 1,
		},
		{
			name: "secondary rate limit is not a refusal",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: You have exceeded a secondary rate limit (HTTP 403); Retry-After: 1", fail: true},
			},
			want: ManagedCIRerunRejected, posts: 1,
		},
		{
			name: "already running validation is not a refusal",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Workflow run is already queued (HTTP 422)", fail: true},
			},
			want: ManagedCIRerunAlreadyRunning, posts: 1,
		},
		{
			name: "expired credentials are not a refusal",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Bad credentials (HTTP 401)", fail: true},
			},
			want: ManagedCIRerunRejected, posts: 1,
		},
		{
			name: "generic validation error is ambiguous",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Validation Failed (HTTP 422)", fail: true},
			},
			want: ManagedCIRerunAmbiguous, posts: 1,
		},
		{
			name: "server error is ambiguous",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "gh: Bad Gateway (HTTP 502)", fail: true},
			},
			want: ManagedCIRerunAmbiguous, posts: 1,
		},
		{
			name: "unclassified failure is ambiguous",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("1", "completed", `"failure"`)}, {output: rerunWorkflowList()},
				{output: "something unexpected", fail: true},
			},
			want: ManagedCIRerunAmbiguous, posts: 1,
		},
		{
			name: "source attempt already superseded",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON},
				{output: rerunRunJSON("2", "in_progress", "null")},
			},
			want: ManagedCIRerunStale, posts: 0,
		},
		{
			name: "pull request head changed",
			responses: []scriptedResponse{
				{output: rerunRepoJSON},
				{output: strings.Replace(rerunPRJSON, `"head":{"sha":"head-sha"}`, `"head":{"sha":"new-head"}`, 1)},
			},
			want: ManagedCIRerunStale, posts: 0,
		},
		{
			name:      "closed pull request",
			responses: []scriptedResponse{{output: rerunRepoJSON}, {output: strings.Replace(rerunPRJSON, `"open"`, `"closed"`, 1)}},
			want:      ManagedCIRerunStale,
		},
		{
			name: "newer distinct workflow run",
			responses: []scriptedResponse{
				{output: rerunRepoJSON}, {output: rerunPRJSON}, {output: rerunRunJSON("1", "completed", `"failure"`)},
				{output: strings.NewReplacer("45270155099", "45270155100", "5288", "5289").Replace(rerunWorkflowList())},
			},
			want: ManagedCIRerunStale,
		},
		{
			name: "pre-mutation read fails",
			responses: []scriptedResponse{
				{output: rerunRepoJSON},
				{output: "gh: Not Found (HTTP 404)", fail: true},
			},
			want: ManagedCIRerunNotSent, posts: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &scriptedRunner{responses: test.responses}
			result := (&CLIClient{runner: runner}).RerunFailedManagedCIJobs(context.Background(), rerunSource())
			if result.Outcome != test.want {
				t.Fatalf("outcome = %q (%s), want %q", result.Outcome, result.Cause, test.want)
			}
			if got := len(runner.posts()); got != test.posts {
				t.Fatalf("mutations = %d (%v), want %d", got, runner.posts(), test.posts)
			}
			if test.want == ManagedCIRerunRefused && strings.TrimSpace(result.Cause) == "" {
				t.Fatal("refusal has no cause")
			}
		})
	}
}

func TestCLIClient_RerunFailedManagedCIJobsRejectsIncompleteSource(t *testing.T) {
	runner := &scriptedRunner{}
	source := rerunSource()
	source.Attempt = 0
	result := (&CLIClient{runner: runner}).RerunFailedManagedCIJobs(context.Background(), source)
	if result.Outcome != ManagedCIRerunNotSent || len(runner.calls) != 0 {
		t.Fatalf("outcome = %q with %d calls, want not-sent without GitHub calls", result.Outcome, len(runner.calls))
	}
}
