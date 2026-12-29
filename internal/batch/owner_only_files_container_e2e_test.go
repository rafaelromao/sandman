//go:build e2e

package batch

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// existingWorktree is the host side of the container sandbox: a working
// directory that already exists.
type existingWorktree struct {
	sandbox.Sandbox
	dir string
}

func (w existingWorktree) WorkDir() string { return w.dir }

// A run's container mounts the repository and is mapped to the user that runs
// Sandman, so it still reads the event log, the run log and the archived run
// log, which are owner-only. No agent or model runs here.
func TestContainerReadsOwnerOnlyRunFiles(t *testing.T) {
	if err := exec.Command("podman", "version").Run(); err != nil {
		t.Skip("podman not available")
	}
	testenv.ClearUmask(t)
	repo := t.TempDir()
	sandmanDir := filepath.Join(repo, ".sandman")
	workDir := filepath.Join(sandmanDir, "worktrees", "42-fix-bug")
	for _, dir := range []string{filepath.Join(repo, ".git"), workDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	startOpts, err := buildStartOptions(config.Agent{}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	// Only the user mapping is taken over, which keeps the developer's own
	// configuration out of the test container.
	container, err := sandbox.NewContainerRuntime("podman").Start(t.Context(), "alpine", repo, sandbox.StartOptions{UserID: startOpts.UserID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Stop(); err != nil {
			t.Errorf("stop container: %v", err)
		}
	})
	box := sandbox.NewContainerSandbox(existingWorktree{dir: workDir}, container, "podman", repo)

	eventsPath := filepath.Join(sandmanDir, "events.jsonl")
	eventLog := &events.JSONLLogger{Path: eventsPath}
	if err := eventLog.Log(events.Event{Type: "run.finished", RunID: "row", Timestamp: time.Now(), Payload: map[string]any{"status": "success"}}); err != nil {
		t.Fatal(err)
	}
	batchDir := filepath.Join(sandmanDir, "batches", "batch")
	if err := daemon.WriteRunManifest(batchDir, "row", batchindex.RunManifest{RunID: "row", BatchID: "batch"}); err != nil {
		t.Fatal(err)
	}
	run := NewAgentRun(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", box)
	run.runFolder = filepath.Join(batchDir, "runs", "row")

	// The host writes the run log from what the container prints: first the
	// event log, then the proof that the run log itself was readable.
	for _, command := range []string{
		`grep -F run.finished /workspace/.sandman/events.jsonl`,
		`grep -qF run.finished /workspace/.sandman/batches/batch/runs/row/run.log && echo run-log-was-read`,
	} {
		var out bytes.Buffer
		if err := run.Execute(t.Context(), command, &out, &out); err != nil {
			t.Fatalf("%s in the container: %v\n%s", command, err, out.String())
		}
	}
	testenv.RequireMode(t, eventsPath, 0o600)
	testenv.RequireMode(t, filepath.Join(run.runFolder, "run.log"), 0o600)

	if _, err := daemon.ArchiveRow(repo, &batchindex.Batch{ID: "batch", Path: batchDir}, "row", eventLog); err != nil {
		t.Fatal(err)
	}
	testenv.RequireMode(t, filepath.Join(sandmanDir, "archive"), 0o700)
	var archived bytes.Buffer
	if err := box.Exec(t.Context(), `cat /workspace/.sandman/archive/batch/runs/row/run.log`, &archived, &archived); err != nil {
		t.Fatalf("read the archived run log in the container: %v\n%s", err, archived.String())
	}
	if !strings.Contains(archived.String(), "run-log-was-read") {
		t.Fatalf("archived run log read in the container = %q, want the output of the run", archived.String())
	}
}
