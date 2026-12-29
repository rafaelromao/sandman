package batch

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/prompt"
)

func TestReadTaskContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	taskPath := filepath.Join(dir, "task.md")
	content := `## Stage: plan-approved
## Last Skill: sandman-tdd
## Last Skill Status: complete
## Completed
Initial implementation done.

## Next Step
Continue the work.`
	if err := os.WriteFile(taskPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	raw, exists, err := ReadTaskContent(taskPath)
	if err != nil {
		t.Fatalf("ReadTaskContent: %v", err)
	}
	if !exists {
		t.Fatal("expected task doc to exist")
	}
	if !strings.Contains(raw, "Initial implementation done.") {
		t.Fatalf("expected content to contain task content, got %q", raw)
	}
}

func TestReadTaskContent_MissingFile_DefaultsToDefaultPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	taskPath := filepath.Join(dir, "nonexistent", "task.md")

	content, exists, err := ReadTaskContent(taskPath)
	if err != nil {
		t.Fatalf("ReadTaskContent: %v", err)
	}
	if exists {
		t.Fatal("expected exists=false for missing file")
	}
	if content != EmptyTaskTemplate {
		t.Fatalf("expected EmptyTaskTemplate to mirror DefaultPrompt, got %q", content[:min(80, len(content))])
	}
	if content != prompt.DefaultPrompt() {
		t.Fatalf("expected EmptyTaskTemplate to equal DefaultPrompt, got %q", content[:min(80, len(content))])
	}

	resume := prompt.ContinuationTaskPrompt(content)
	if !strings.Contains(resume, "# Task") {
		t.Fatalf("expected continuation prompt to start with '# Task', got:\n%s", firstLines(resume, 10))
	}
	if !strings.Contains(resume, "## Execution Checklist") {
		t.Fatalf("expected continuation prompt to preserve ## Execution Checklist, got:\n%s", firstLines(resume, 40))
	}
}

func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + "\n... (truncated)"
}

func TestReadTaskContent_ReadError(t *testing.T) {
	// A directory exists but cannot be read as a file.
	content, exists, err := ReadTaskContent(t.TempDir())
	if err == nil {
		t.Fatal("expected error for unreadable path, got nil")
	}
	if content != "" || exists {
		t.Fatalf("content = %q, exists = %t, want neither a Task nor the default one", content, exists)
	}
}

func TestLogRetryMarker_FormatsByRetryIndexOverRetriesBudget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.log")

	if err := logRetryMarker(logPath, 1, 3); err != nil {
		t.Fatalf("logRetryMarker(1, 3): %v", err)
	}
	if err := logRetryMarker(logPath, 2, 3); err != nil {
		t.Fatalf("logRetryMarker(2, 3): %v", err)
	}
	if err := logRetryMarker(logPath, 3, 3); err != nil {
		t.Fatalf("logRetryMarker(3, 3): %v", err)
	}

	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	want := "--- retry 1/3 ---\n--- retry 2/3 ---\n--- retry 3/3 ---\n"
	if string(got) != want {
		t.Fatalf("log content = %q, want %q", string(got), want)
	}
}

// prepareRetries prepares the first retry of an issue Run and of a prompt-only
// Run, which mark it in logPath.
func prepareRetries(t *testing.T, opts runSessionOptions, logPath string) {
	t.Helper()
	session := &runSession{
		deps:        runDeps{github: resolveGitHubRoles(&fakeGitHubClient{}), errorLog: io.Discard},
		opts:        opts,
		issueNumber: 42,
		retries:     3,
	}
	wt := &fakeSandbox{workDir: t.TempDir()}
	previous := AgentRunResult{ContextExhausted: true} // needs no Git reset
	if _, failed := session.prepareIssueAttempt(t.Context(), "42-fix-bug", wt, logPath, 1, previous); failed != nil {
		t.Fatalf("issue attempt failed: %+v", failed)
	}
	if _, failed := session.preparePromptAttempt(t.Context(), "prompt", wt, logPath, 1, previous); failed != nil {
		t.Fatalf("prompt attempt failed: %+v", failed)
	}
}

func TestRunSession_MarksRetriesWithItsOwnWriter(t *testing.T) {
	var first, second []string
	prepareRetries(t, runSessionOptions{logRetryMarker: func(path string, attempt, retries int) error {
		first = append(first, fmt.Sprintf("%s %d/%d", path, attempt, retries))
		return nil
	}}, "first.log")
	prepareRetries(t, runSessionOptions{logRetryMarker: func(path string, attempt, retries int) error {
		second = append(second, fmt.Sprintf("%s %d/%d", path, attempt, retries))
		return nil
	}}, "second.log")

	if want := []string{"first.log 1/3", "first.log 1/3"}; !slices.Equal(first, want) {
		t.Errorf("first writer got %q, want %q", first, want)
	}
	if want := []string{"second.log 1/3", "second.log 1/3"}; !slices.Equal(second, want) {
		t.Errorf("second writer got %q, want %q", second, want)
	}
}

func TestRunSession_MarksRetriesInTheLogByDefault(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "run.log")

	prepareRetries(t, runSessionOptions{}, logPath)

	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("--- retry 1/3 ---\n", 2); string(got) != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}

func TestRunSession_ReadsTheWorktreeHeadByDefault(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	want, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	session := &runSession{}

	if got, err := session.currentGateHeadSnapshot(dir); err != nil || got != strings.TrimSpace(string(want)) {
		t.Errorf("head = %q, %v, want %s", got, err, want)
	}
	if got, err := session.currentGateHeadSnapshot(filepath.Join(dir, "missing")); err == nil {
		t.Errorf("head of a missing worktree = %q, want an error", got)
	}
	// The test binary runs in a repository, which must not answer for a Run
	// that has no worktree.
	if got, err := session.currentGateHeadSnapshot(""); err != nil || got != "" {
		t.Errorf("head without a worktree = %q, %v, want nothing", got, err)
	}
}
