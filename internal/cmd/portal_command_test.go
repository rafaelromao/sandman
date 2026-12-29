package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
)

func TestPortal_DefaultPortFlag(t *testing.T) {
	cmd := NewPortalCmd(Dependencies{})
	port, err := cmd.Flags().GetInt("port")
	if err != nil {
		t.Fatalf("get port flag: %v", err)
	}
	if port != 5000 {
		t.Fatalf("expected default port 5000, got %d", port)
	}
}

func TestPortal_FindsRepoRootFromSubdir(t *testing.T) {
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(repoRoot, "nested", "dir")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatal(err)
	}

	found, err := findRepoRoot(subdir)
	if err != nil {
		t.Fatalf("find repo root: %v", err)
	}
	if found != repoRoot {
		t.Fatalf("expected repo root %q, got %q", repoRoot, found)
	}
}

func TestPortalCommand_ServesTheRepositoryUntilCanceled(t *testing.T) {
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".git"), []byte("gitdir: .git/worktrees/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(repoRoot, "nested")
	if err := os.Mkdir(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(subdir)
	t.Setenv("SANDMAN_PORTAL_HOST", "localhost")

	portal := startPortalWith(t, func(ctx context.Context, out io.Writer) error {
		cmd := NewPortalCmd(Dependencies{})
		cmd.SetOut(out)
		cmd.SetArgs([]string{"--port", "0"})
		return cmd.ExecuteContext(ctx)
	})
	if !strings.HasPrefix(portal.url, "http://localhost:") {
		t.Fatalf("Portal address = %q, want the host from SANDMAN_PORTAL_HOST", portal.url)
	}
	var payload struct {
		RepoRoot string `json:"repoRoot"`
	}
	fetchPortalJSON(t, portal.url+"/api/instances", &payload)
	served, err := os.Stat(payload.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(served, want) {
		t.Fatalf("served %s, want the repository that contains the working directory", payload.RepoRoot)
	}
}

func TestPortalCommandUsesInjectedEventLog(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	log := events.NewIncrementalLog(&events.JSONLLogger{Path: filepath.Join(t.TempDir(), "external.jsonl")})
	const runID = "260618113825-abcd-42"
	for _, kind := range []string{events.TypeRunStarted, events.TypeRunFinished} {
		if err := log.Log(events.Event{RunID: runID, Type: kind, Issue: 42, Timestamp: time.Now(), Payload: map[string]any{"status": "success", "branch": "42-test"}}); err != nil {
			t.Fatal(err)
		}
	}
	server := startPortalWith(t, func(ctx context.Context, out io.Writer) error {
		cmd := NewPortalCmd(Dependencies{EventLog: log, RepoRoot: "."})
		cmd.SetOut(out)
		cmd.SetArgs([]string{"--port", "0"})
		return cmd.ExecuteContext(ctx)
	})
	got := portalRunByID(t, fetchPortalRuns(t, server.url), runID)
	if got.Status != "success" {
		t.Fatalf("got %+v, want success", got)
	}
}
