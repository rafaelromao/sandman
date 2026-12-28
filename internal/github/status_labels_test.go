package github

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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
	// missing stands for a gh that is not installed.
	missing bool
}

func (r *labelRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	r.calls = append(r.calls, fakeCall{ctx: ctx, name: name, args: append([]string(nil), arg...)})
	idx := len(r.calls) - 1
	if idx >= len(r.results) {
		return exec.CommandContext(ctx, "echo")
	}
	res := r.results[idx]
	if res.missing {
		return exec.CommandContext(ctx, "gh-not-installed")
	}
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

// Only GitHub's own 404 means "nothing to remove". A missing gh binary or any
// other "not found" is a real failure and must reach the error log.
func TestCLIClient_RemoveIssueLabel_SurfacesNotFoundThatIsNotAnHTTP404(t *testing.T) {
	for _, stderr := range []string{
		`exec: "gh": executable file not found in $PATH`,
		"gh: repository not found",
	} {
		t.Run(stderr, func(t *testing.T) {
			runner := &labelRunner{results: []labelResult{{stdout: labelRepoView}, {fail: true, stderr: stderr}}}
			client := &CLIClient{runner: runner}

			if err := client.RemoveIssueLabel(context.Background(), 7, "sandman:needs-attention"); err == nil {
				t.Fatalf("a %q failure was swallowed as if the label were absent", stderr)
			}
		})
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

// gh tells a script about an API error only in its text. These outputs, most of
// them in the forms that gh prints, decide whether GitHub answered 404.
func TestCLIClient_ReadsNotFoundFromGHOutput(t *testing.T) {
	for _, tt := range []struct {
		name         string
		output       string
		wantNotFound bool
	}{
		{name: "message and status", output: "gh: Label does not exist (HTTP 404)", wantNotFound: true},
		{name: "status alone", output: "gh: HTTP 404", wantNotFound: true},
		{name: "status first", output: "HTTP 404: Not Found (https://api.github.com/repos/owner/sandman)", wantNotFound: true},
		{name: "letter case", output: "gh: not found (http 404)", wantNotFound: true},
		{name: "after the response body", output: `{"message":"Not Found","status":"404"}gh: Not Found (HTTP 404)`, wantNotFound: true},
		{name: "with rate limit text", output: "gh: secondary rate limit (HTTP 404)", wantNotFound: true},
		{name: "with outage text", output: "gh: connection reset by peer (HTTP 404)", wantNotFound: true},
		{name: "before another status", output: "HTTP 404 from upstream\ngh: Validation Failed (HTTP 422)", wantNotFound: true},
		{name: "after another status", output: "HTTP 422 from upstream\ngh: Not Found (HTTP 404)", wantNotFound: true},
		{name: "forbidden", output: "gh: Resource not accessible by integration (HTTP 403)"},
		{name: "validation", output: "gh: Validation Failed (HTTP 422)"},
		{name: "server error", output: "gh: Internal Server Error (HTTP 500)"},
		{name: "protocol version", output: "HTTP/2.0 404 Not Found"},
		{name: "status in the body only", output: `{"message":"Not Found","status":"404"}`},
		{name: "no status", output: "gh: repository not found"},
		{name: "missing gh in the output", output: `exec: "gh": executable file not found in $PATH`},
		{name: "no output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// One failed removal and up to three attempts to read a permission.
			failure := labelResult{fail: true, stderr: tt.output}
			client := &CLIClient{runner: &labelRunner{results: []labelResult{{stdout: labelRepoView}, failure, failure, failure, failure}}}

			wantFailure := ": exit status 1"
			if tt.output != "" {
				wantFailure += "\n" + tt.output
			}
			wantRemoveErr, wantPermission, wantPermissionErr := "", "none", ""
			if !tt.wantNotFound {
				wantRemoveErr = "gh api remove issue label: gh api remove issue label" + wantFailure
				wantPermission = ""
				wantPermissionErr = "gh api collaborator permission: gh api collaborator permission" + wantFailure
			}

			if got := errorText(client.RemoveIssueLabel(t.Context(), 7, "sandman:needs-attention")); got != wantRemoveErr {
				t.Errorf("RemoveIssueLabel error = %q, want %q", got, wantRemoveErr)
			}
			permission, err := client.CollaboratorPermission(t.Context(), "alice")
			if got := errorText(err); permission != wantPermission || got != wantPermissionErr {
				t.Errorf("CollaboratorPermission = %q, error %q, want %q, error %q", permission, got, wantPermission, wantPermissionErr)
			}
		})
	}
}

// errorText returns "" for success.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestCLIClient_MissingGHIsNotAnAbsentLabel(t *testing.T) {
	client := &CLIClient{runner: &labelRunner{results: []labelResult{{stdout: labelRepoView}, {missing: true}, {missing: true}}}}

	if err := client.RemoveIssueLabel(t.Context(), 7, "sandman:needs-attention"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("RemoveIssueLabel = %v, want the missing binary", err)
	}
	if err := client.EnsureLabel(t.Context(), ImplementedLabel); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("EnsureLabel = %v, want the missing binary", err)
	}
}

// cancellingRunner ends the caller's context while the label is removed. The
// command still reports what GitHub answered.
type cancellingRunner struct {
	labelRunner
	cancel context.CancelFunc
	output string
}

func (r *cancellingRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	if len(r.calls) == 0 {
		return r.labelRunner.Run(ctx, name, arg...)
	}
	r.cancel()
	return exec.Command("sh", "-c", `printf '%s' "$0" >&2; exit 1`, r.output)
}

func TestCLIClient_RemoveIssueLabel_ReadsTheAnswerOfACancelledCall(t *testing.T) {
	for _, tt := range []struct {
		output      string
		wantRemoved bool
	}{
		{output: "gh: Label does not exist (HTTP 404)", wantRemoved: true},
		{output: "gh: Resource not accessible (HTTP 403)"},
	} {
		t.Run(tt.output, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &CLIClient{runner: &cancellingRunner{
				labelRunner: labelRunner{results: []labelResult{{stdout: labelRepoView}}}, cancel: cancel, output: tt.output,
			}}

			err := client.RemoveIssueLabel(ctx, 7, "sandman:needs-attention")
			if tt.wantRemoved && err != nil {
				t.Errorf("RemoveIssueLabel = %v, want success for an absent label", err)
			}
			if !tt.wantRemoved && !errors.Is(err, context.Canceled) {
				t.Errorf("RemoveIssueLabel = %v, want context.Canceled", err)
			}
		})
	}
}

func TestCLIClient_EnsureLabel_ReadsAlreadyExistsFromGHOutput(t *testing.T) {
	for _, tt := range []struct {
		name       string
		output     string
		wantExists bool
	}{
		{name: "gh label create", output: `label with name "sandman:implemented" already exists; use ` + "`--force`" + ` to update its color and description`, wantExists: true},
		{name: "validation details", output: "HTTP 422: Validation Failed (https://api.github.com/repos/owner/sandman/labels)\nLabel.name already exists", wantExists: true},
		{name: "letter case", output: "Label Already Exists", wantExists: true},
		{name: "error code only", output: `{"errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`},
		{name: "other validation", output: "HTTP 422: Validation Failed (https://api.github.com/repos/owner/sandman/labels)"},
		{name: "not found", output: "HTTP 404: Not Found (https://api.github.com/repos/owner/sandman/labels)"},
		{name: "no output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &CLIClient{runner: &labelRunner{results: []labelResult{{fail: true, stderr: tt.output}}}}

			err := client.EnsureLabel(t.Context(), ImplementedLabel)
			wantErr := ""
			if !tt.wantExists {
				wantErr = "gh label create: gh label create: exit status 1"
				if tt.output != "" {
					wantErr += "\n" + tt.output
				}
			}
			if got := errorText(err); got != wantErr {
				t.Errorf("EnsureLabel error = %q, want %q", got, wantErr)
			}
		})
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

// The label names live in one place. Everything else (the runtime writer,
// `sandman init`) refers to the exported definitions, so no production code can
// drift from them, and nothing reads a label by name: labels are never
// evidence.
func TestStatusLabelNamesAppearOnlyInTheirDefinitions(t *testing.T) {
	root := filepath.Join("..", "..")
	home := filepath.Join(root, "internal", "github", "status_labels.go")
	names := []string{ImplementedLabel.Name, NeedsAttentionLabel.Name}

	var scanned int
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".sandman", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == home {
			return nil
		}
		scanned++
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, name := range names {
			if strings.Contains(string(source), name) {
				t.Errorf("%s names the status label %q: refer to the definition in internal/github/status_labels.go instead", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if scanned < 50 {
		t.Fatalf("scanned only %d production files under %s: the guard is not looking at the repository", scanned, root)
	}
}
