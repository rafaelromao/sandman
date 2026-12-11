package github

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// labelRunner is an execRunner whose per-call outcome can carry specific
// stderr text, which the shared fakeRunner cannot: the label calls treat some
// gh failures ("already exists", HTTP 404) as success.
type labelRunner struct {
	calls   []fakeCall
	results []labelResult
}

type labelResult struct {
	stdout string
	stderr string
	fail   bool
}

func (r *labelRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	r.calls = append(r.calls, fakeCall{ctx: ctx, name: name, args: append([]string(nil), arg...)})
	idx := len(r.calls) - 1
	if idx >= len(r.results) {
		return exec.CommandContext(ctx, "echo")
	}
	res := r.results[idx]
	if res.fail {
		return exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$0" >&2; exit 1`, res.stderr)
	}
	return exec.CommandContext(ctx, "echo", res.stdout)
}

const labelRepoView = `{"name":"sandman","owner":{"login":"owner"}}`

func TestStatusLabelDefinitionsAreFixed(t *testing.T) {
	if ImplementedLabel.Name != "sandman:implemented" {
		t.Errorf("implemented label name = %q", ImplementedLabel.Name)
	}
	if NeedsAttentionLabel.Name != "sandman:needs-attention" {
		t.Errorf("needs-attention label name = %q", NeedsAttentionLabel.Name)
	}
	if ImplementedLabel.Description != "Sandman: implementation merged into the base branch; closing is up to your delivery flow." {
		t.Errorf("implemented description = %q", ImplementedLabel.Description)
	}
	if NeedsAttentionLabel.Description != "Sandman stopped and needs a human: failure, blocked or stalled." {
		t.Errorf("needs-attention description = %q", NeedsAttentionLabel.Description)
	}
	if ImplementedLabel.Color == "" || NeedsAttentionLabel.Color == "" || ImplementedLabel.Color == NeedsAttentionLabel.Color {
		t.Errorf("labels need distinct fixed colours, got %q and %q", ImplementedLabel.Color, NeedsAttentionLabel.Color)
	}
	if got := StatusLabels(); !reflect.DeepEqual(got, []StatusLabel{ImplementedLabel, NeedsAttentionLabel}) {
		t.Errorf("StatusLabels() = %v", got)
	}
}

func TestCLIClient_AddIssueLabel(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {stdout: `[]`}}}
	client := &CLIClient{runner: runner}

	if err := client.AddIssueLabel(context.Background(), 7, "sandman:implemented"); err != nil {
		t.Fatalf("AddIssueLabel: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected repo lookup and one add call, got %d calls", len(runner.calls))
	}
	if runner.calls[1].name != "gh" {
		t.Errorf("binary = %q, want gh", runner.calls[1].name)
	}
	want := []string{"api", "-X", "POST", "repos/owner/sandman/issues/7/labels", "-f", "labels[]=sandman:implemented"}
	if !reflect.DeepEqual(runner.calls[1].args, want) {
		t.Fatalf("add args = %v, want %v", runner.calls[1].args, want)
	}
}

func TestCLIClient_AddIssueLabel_SurfacesFailure(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {fail: true, stderr: "gh: Validation Failed (HTTP 422)"}}}
	client := &CLIClient{runner: runner}

	err := client.AddIssueLabel(context.Background(), 7, "sandman:implemented")
	if err == nil {
		t.Fatal("expected the add failure to be returned")
	}
	if !strings.Contains(err.Error(), "422") {
		t.Errorf("error %q lost the gh output", err)
	}
}

func TestCLIClient_RemoveIssueLabel(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {stdout: `[]`}}}
	client := &CLIClient{runner: runner}

	if err := client.RemoveIssueLabel(context.Background(), 7, "sandman:needs-attention"); err != nil {
		t.Fatalf("RemoveIssueLabel: %v", err)
	}
	want := []string{"api", "-X", "DELETE", "repos/owner/sandman/issues/7/labels/sandman:needs-attention"}
	if len(runner.calls) != 2 || !reflect.DeepEqual(runner.calls[1].args, want) {
		t.Fatalf("remove calls = %+v, want args %v", runner.calls, want)
	}
}

func TestCLIClient_RemoveIssueLabel_IsIdempotentWhenLabelIsMissing(t *testing.T) {
	// GitHub answers 404 both when the issue does not carry the label and
	// when the repository has never created it.
	runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {fail: true, stderr: "gh: Label does not exist (HTTP 404)"}}}
	client := &CLIClient{runner: runner}

	if err := client.RemoveIssueLabel(context.Background(), 7, "sandman:needs-attention"); err != nil {
		t.Fatalf("removing an absent label must succeed, got %v", err)
	}
}

func TestCLIClient_RemoveIssueLabel_SurfacesOtherFailures(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {fail: true, stderr: "gh: Resource not accessible by integration (HTTP 403)"}}}
	client := &CLIClient{runner: runner}

	if err := client.RemoveIssueLabel(context.Background(), 7, "sandman:needs-attention"); err == nil {
		t.Fatal("expected a non-404 failure to be returned")
	}
}

func TestCLIClient_EnsureLabel(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{stdout: "created"}}}
	client := &CLIClient{runner: runner}

	if err := client.EnsureLabel(context.Background(), ImplementedLabel); err != nil {
		t.Fatalf("EnsureLabel: %v", err)
	}
	want := []string{"label", "create", ImplementedLabel.Name, "--color", ImplementedLabel.Color, "--description", ImplementedLabel.Description}
	if len(runner.calls) != 1 || runner.calls[0].name != "gh" || !reflect.DeepEqual(runner.calls[0].args, want) {
		t.Fatalf("ensure calls = %+v, want gh %v", runner.calls, want)
	}
	for _, arg := range runner.calls[0].args {
		if arg == "--force" {
			t.Fatal("ensure must never --force: it would overwrite an operator's edits to the label")
		}
	}
}

func TestCLIClient_EnsureLabel_IsIdempotentWhenLabelExists(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{fail: true, stderr: `label with name "sandman:implemented" already exists; use ` + "`--force`" + ` to update its color and description`}}}
	client := &CLIClient{runner: runner}

	if err := client.EnsureLabel(context.Background(), ImplementedLabel); err != nil {
		t.Fatalf("ensuring an existing label must succeed, got %v", err)
	}
}

func TestCLIClient_EnsureLabel_SurfacesOtherFailures(t *testing.T) {
	runner := &labelRunner{results: []labelResult{{fail: true, stderr: "gh: HTTP 403: Resource not accessible"}}}
	client := &CLIClient{runner: runner}

	if err := client.EnsureLabel(context.Background(), NeedsAttentionLabel); err == nil {
		t.Fatal("expected a non-conflict failure to be returned")
	}
}

func TestCLIClient_LabelCallsRejectInvalidInputWithoutCallingGH(t *testing.T) {
	runner := &labelRunner{}
	client := &CLIClient{runner: runner}
	ctx := context.Background()

	if err := client.AddIssueLabel(ctx, 0, "sandman:implemented"); err == nil {
		t.Error("AddIssueLabel accepted issue 0")
	}
	if err := client.AddIssueLabel(ctx, 7, "  "); err == nil {
		t.Error("AddIssueLabel accepted a blank label")
	}
	if err := client.RemoveIssueLabel(ctx, -1, "sandman:implemented"); err == nil {
		t.Error("RemoveIssueLabel accepted a negative issue")
	}
	if err := client.RemoveIssueLabel(ctx, 7, ""); err == nil {
		t.Error("RemoveIssueLabel accepted an empty label")
	}
	if err := client.EnsureLabel(ctx, StatusLabel{}); err == nil {
		t.Error("EnsureLabel accepted an empty label definition")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("invalid input reached gh: %+v", runner.calls)
	}
}

func TestCLIClient_LabelCallsHonourContextCancellation(t *testing.T) {
	client := &CLIClient{runner: &blockingFakeRunner{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := client.EnsureLabel(ctx, ImplementedLabel)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureLabel on a cancelled context = %v, want context.Canceled", err)
	}
}
