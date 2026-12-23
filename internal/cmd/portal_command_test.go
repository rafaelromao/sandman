package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, in := io.Pipe()
	cmd := NewPortalCmd(Dependencies{})
	cmd.SetOut(in)
	cmd.SetArgs([]string{"--port", "0"})
	done := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		_ = in.CloseWithError(io.EOF)
		done <- err
	}()

	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("read the address line: %v", err)
	}
	match := regexp.MustCompile(`^Portal listening on (http://localhost:\d+)\n$`).FindStringSubmatch(line)
	if match == nil {
		t.Fatalf("address line = %q, want the host from SANDMAN_PORTAL_HOST", line)
	}
	resp, err := http.Get(match[1] + "/api/instances")
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		RepoRoot string `json:"repoRoot"`
	}
	err = json.NewDecoder(resp.Body).Decode(&payload)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/instances = %d, %v", resp.StatusCode, err)
	}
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

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("command stopped with %v, want a clean exit", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("command did not stop")
	}
}
