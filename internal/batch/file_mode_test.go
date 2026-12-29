package batch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func executeInRunFolder(t *testing.T, runFolder string) {
	t.Helper()
	sb := &fakeSandbox{workDir: t.TempDir(), execStdout: "agent output\n"}
	run := NewAgentRun(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", sb)
	run.runFolder = runFolder
	if err := run.Execute(context.Background(), "echo", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestAgentRunExecuteCreatesOwnerOnlyRunLog(t *testing.T) {
	testenv.ClearUmask(t)
	runFolder := filepath.Join(t.TempDir(), "runs", "issue-42")

	executeInRunFolder(t, runFolder)

	testenv.RequireMode(t, runFolder, 0o700)
	testenv.RequireMode(t, filepath.Join(runFolder, "run.log"), 0o600)
}

func TestAgentRunExecuteKeepsModesOfExistingRunLog(t *testing.T) {
	testenv.ClearUmask(t)
	runFolder := t.TempDir()
	logPath := filepath.Join(runFolder, "run.log")
	if err := os.WriteFile(logPath, []byte("earlier attempt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runFolder, 0o755); err != nil {
		t.Fatal(err)
	}

	executeInRunFolder(t, runFolder)

	testenv.RequireMode(t, runFolder, 0o755)
	testenv.RequireMode(t, logPath, 0o644)
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(log); !strings.HasPrefix(got, "earlier attempt\n") || !strings.Contains(got, "agent output") {
		t.Fatalf("run.log = %q, want the earlier attempt followed by the new output", got)
	}
}

func TestLogRetryMarkerCreatesOwnerOnlyRunLog(t *testing.T) {
	testenv.ClearUmask(t)
	logPath := filepath.Join(t.TempDir(), "runs", "issue-42", "run.log")

	if err := logRetryMarker(logPath, 1, 3); err != nil {
		t.Fatal(err)
	}

	testenv.RequireMode(t, filepath.Dir(logPath), 0o700)
	testenv.RequireMode(t, logPath, 0o600)
}

func TestSnapshotOriginalTaskCreatesOwnerOnlyRunFolder(t *testing.T) {
	testenv.ClearUmask(t)
	worktree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(worktree, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".sandman", "task.md"), []byte("task"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFolder := filepath.Join(t.TempDir(), "runs", "issue-42")

	if err := snapshotOriginalTask(worktree, runFolder); err != nil {
		t.Fatal(err)
	}

	testenv.RequireMode(t, runFolder, 0o700)
	testenv.RequireMode(t, filepath.Join(runFolder, "task.md"), 0o600)
}
