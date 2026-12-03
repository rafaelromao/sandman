package github

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// stderrRunner answers the repository lookup, then fails the mutation with
// the given gh stderr, as gh api reports REST errors.
type stderrRunner struct {
	calls  [][]string
	stderr string
}

func (r *stderrRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	r.calls = append(r.calls, append([]string(nil), arg...))
	if len(r.calls) == 1 {
		return exec.CommandContext(ctx, "echo", `{"name":"sandman","owner":{"login":"owner"}}`)
	}
	if r.stderr == "" {
		return exec.CommandContext(ctx, "echo")
	}
	return exec.CommandContext(ctx, "sh", "-c", "printf '%s' \"$0\" >&2; exit 1", r.stderr)
}

func TestCLIClient_ManagedCIRerunFailedJobsPostsOneWorkflowAttemptRequest(t *testing.T) {
	runner := &stderrRunner{}
	client := &CLIClient{runner: runner}
	var rerun CIShortageRerunClient = client
	if err := rerun.RerunFailedWorkflowJobs(context.Background(), 101); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("API calls = %d, want repository lookup and exactly one mutation", len(runner.calls))
	}
	got := strings.Join(runner.calls[1], " ")
	if !strings.Contains(got, "--method POST") || !strings.HasSuffix(got, "repos/owner/sandman/actions/runs/101/rerun-failed-jobs") {
		t.Fatalf("rerun command = %q, want one rerun-failed-jobs request", got)
	}
}

func TestCLIClient_ManagedCIRerunFailedJobsRejectsInvalidRunBeforeAPICalls(t *testing.T) {
	runner := &stderrRunner{}
	client := &CLIClient{runner: runner}
	if err := client.RerunFailedWorkflowJobs(context.Background(), 0); err == nil {
		t.Fatal("invalid run ID was accepted")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("invalid run ID made %d API calls", len(runner.calls))
	}
}

func TestCLIClient_ManagedCIRerunFailedJobsClassifiesErrors(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   CIRerunErrorKind
	}{
		{"already running", `{"message":"This workflow is already running"} (HTTP 403)`, CIRerunAlreadyRunning},
		{"permission", `{"message":"Resource not accessible by integration"} (HTTP 403)`, CIRerunRefused},
		{"missing run", `{"message":"Not Found"} (HTTP 404)`, CIRerunRefused},
		{"ineligible", `{"message":"Unable to retry this workflow run"} (HTTP 422)`, CIRerunRefused},
		{"unexplained validation error", `{"message":"Validation Failed"} (HTTP 422)`, CIRerunAmbiguous},
		{"server error", `{"message":"Server Error"} (HTTP 502)`, CIRerunAmbiguous},
		{"network", `dial tcp: connection reset by peer`, CIRerunAmbiguous},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &CLIClient{runner: &stderrRunner{stderr: tc.stderr}}
			err := client.RerunFailedWorkflowJobs(context.Background(), 101)
			if err == nil {
				t.Fatal("mutation error was swallowed")
			}
			if got := ClassifyCIRerunError(err); got != tc.want {
				t.Fatalf("ClassifyCIRerunError(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
	if got := ClassifyCIRerunError(errors.New("anything")); got != CIRerunAmbiguous {
		t.Fatalf("unknown error = %q, want ambiguous", got)
	}
}
