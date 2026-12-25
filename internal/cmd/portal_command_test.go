package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
