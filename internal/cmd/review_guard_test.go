package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/socketpath"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestRequireReviewDaemon_BypassesWhenReviewCommandHasNoSandmanSubstring(t *testing.T) {
	dir := t.TempDir()
	if err := requireReviewDaemon("/oc review", dir); err != nil {
		t.Fatalf("expected nil for /oc review, got: %v", err)
	}
}

func TestRequireReviewDaemon_BypassesForCustomReviewCommand(t *testing.T) {
	dir := t.TempDir()
	if err := requireReviewDaemon("/custom-review", dir); err != nil {
		t.Fatalf("expected nil for /custom-review, got: %v", err)
	}
}

func TestRequireReviewDaemon_FailsWhenSandmanSubstringAndSocketMissing(t *testing.T) {
	dir := t.TempDir()
	err := requireReviewDaemon("/sandman review", dir)
	if err == nil {
		t.Fatal("expected error when /sandman review set and no socket")
	}
	if err.Error() != reviewGuardMessage {
		t.Errorf("unexpected error message\nwant:\n%s\ngot:\n%s", reviewGuardMessage, err.Error())
	}
}

func TestRequireReviewDaemon_FailsWhenSocketIsStaleFile(t *testing.T) {
	dir := t.TempDir()
	sandmanDir := filepath.Join(dir, ".sandman")
	reviewsDir := filepath.Join(sandmanDir, "reviews")
	if err := os.MkdirAll(reviewsDir, 0755); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(reviewsDir, "review.sock")
	if err := os.WriteFile(stalePath, []byte("not a socket"), 0644); err != nil {
		t.Fatal(err)
	}
	err := requireReviewDaemon("/sandman review", sandmanDir)
	if err == nil {
		t.Fatal("expected error when socket file is stale (no listener)")
	}
	if !strings.Contains(err.Error(), "sandman review daemon is not running") {
		t.Errorf("expected guard message, got: %v", err)
	}
}

func TestRequireReviewDaemon_PassesWhenLiveSocketExists(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-rguard-")
	sandmanDir := filepath.Join(dir, ".sandman")
	reviewsDir := filepath.Join(sandmanDir, "reviews")
	if err := os.MkdirAll(reviewsDir, 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(reviewsDir, "review.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	if err := requireReviewDaemon("/sandman review", sandmanDir); err != nil {
		t.Fatalf("expected nil for live socket, got: %v", err)
	}
}

// runGuardDeps returns Dependencies for run-guard tests, with a
// chdir into a temp dir that does NOT have a .sandman/review.sock.
// The provided cfg is the config the test wants the command to load.
func runGuardDeps(t testing.TB, runner batch.Runner, cfg *config.Config) Dependencies {
	t.Helper()
	if strings.TrimSpace(cfg.Git.BaseBranch) == "" {
		// These tests exercise the review-daemon guard, not repository-default
		// discovery, so pin their expected Base explicitly.
		cfg.Git.BaseBranch = "main"
	}
	dir, err := os.MkdirTemp("/tmp", "sm-guard-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return Dependencies{
		BatchRunner:  runner,
		ConfigStore:  &fakeStore{config: cfg},
		EventLog:     &fakeEventLog{},
		GitHubClient: &fakeGitHubClient{},
	}
}

func TestRun_GuardFiresWhenReviewCommandContainsSandmanAndNoSocket(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	cfg := &config.Config{Agent: "opencode", ReviewCommand: "/sandman review"}
	deps := runGuardDeps(t, spy, cfg)

	var buf bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"42"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error from review guard, got nil")
	}
	if err.Error() != reviewGuardMessage {
		t.Errorf("unexpected error message\nwant:\n%s\ngot:\n%s", reviewGuardMessage, err.Error())
	}
	if spy.called {
		t.Errorf("expected batch runner NOT to be called, but it was")
	}
}

func TestRun_GuardBypassedWhenReviewCommandHasNoSandmanSubstring(t *testing.T) {
	spy := &spyBatchRunner{result: &batch.Result{}}
	cfg := &config.Config{Agent: "opencode", ReviewCommand: "/oc review"}
	deps := runGuardDeps(t, spy, cfg)

	var buf bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"42"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !spy.called {
		t.Errorf("expected batch runner to be called")
	}
}

func TestResolveReviewDaemonDialTimeout_DefaultWhenEnvUnset(t *testing.T) {
	t.Setenv("SANDMAN_REVIEW_DIAL_TIMEOUT", "")
	got := resolveReviewDaemonDialTimeout()
	want := 200 * time.Millisecond
	if got != want {
		t.Fatalf("default dial timeout\nwant: %s\ngot:  %s", want, got)
	}
}

func TestResolveReviewDaemonDialTimeout_OverrideWhenEnvSet(t *testing.T) {
	t.Setenv("SANDMAN_REVIEW_DIAL_TIMEOUT", "750ms")
	got := resolveReviewDaemonDialTimeout()
	want := 750 * time.Millisecond
	if got != want {
		t.Fatalf("env override dial timeout\nwant: %s\ngot:  %s", want, got)
	}
}

func TestResolveReviewDaemonDialTimeout_OverrideTrimsWhitespace(t *testing.T) {
	t.Setenv("SANDMAN_REVIEW_DIAL_TIMEOUT", "  2s\n")
	got := resolveReviewDaemonDialTimeout()
	want := 2 * time.Second
	if got != want {
		t.Fatalf("trimmed env override dial timeout\nwant: %s\ngot:  %s", want, got)
	}
}

func TestResolveReviewDaemonDialTimeout_InvalidValueFallsBackToDefault(t *testing.T) {
	t.Setenv("SANDMAN_REVIEW_DIAL_TIMEOUT", "not-a-duration")
	got := resolveReviewDaemonDialTimeout()
	want := 200 * time.Millisecond
	if got != want {
		t.Fatalf("invalid value should fall back to default\nwant: %s\ngot:  %s", want, got)
	}
}

// longSandmanDirIn returns a path under baseDir whose joined
// `.sandman/reviews/review.sock` logical path exceeds the host
// sun_path limit (104) so the resolver maps it to a short /tmp
// filesystem path on every platform. The reviews directory is
// created.
func longSandmanDirIn(t *testing.T, baseDir string) string {
	t.Helper()
	root := baseDir
	for {
		sandmanDir := filepath.Join(root, ".sandman")
		logical := filepath.Join(sandmanDir, "reviews", "review.sock")
		if len(logical) > socketpath.SunPathLimit && socketpath.Path(logical) != logical {
			if err := os.MkdirAll(filepath.Join(sandmanDir, "reviews"), 0o755); err != nil {
				t.Fatalf("mkdir long reviews dir: %v", err)
			}
			return sandmanDir
		}
		root = filepath.Join(root, "long-prefix-segment")
	}
}

func TestRequireReviewDaemon_PassesWhenLongPathLiveSocketExists(t *testing.T) {
	repoRoot := testenv.MkdirShort(t, "sm-rguard-")
	sandmanDir := longSandmanDirIn(t, repoRoot)
	reviewsDir := filepath.Join(sandmanDir, "reviews")

	ctl := daemon.NewControlSocketWithName(reviewsDir, "review.sock", daemon.NewBroadcaster())
	if err := ctl.Start(); err != nil {
		t.Fatalf("Start review control socket: %v", err)
	}
	defer ctl.Stop()

	if err := requireReviewDaemon("/sandman review", sandmanDir); err != nil {
		t.Fatalf("expected nil for live long-path review socket, got: %v", err)
	}
}

func TestRequireReviewDaemon_FailsWhenLongPathSocketMissing(t *testing.T) {
	repoRoot := testenv.MkdirShort(t, "sm-rguard-")
	sandmanDir := longSandmanDirIn(t, repoRoot)

	err := requireReviewDaemon("/sandman review", sandmanDir)
	if err == nil {
		t.Fatal("expected error when long-path repo has no live review socket")
	}
	if !strings.Contains(err.Error(), "sandman review daemon is not running") {
		t.Errorf("expected guard message, got: %v", err)
	}
}

// olderReleaseAddress is where releases without per-user socket directories
// bound a long logical path.
func olderReleaseAddress(logical string) string {
	hash := sha256.Sum256([]byte(logical))
	return "/tmp/sandman-" + hex.EncodeToString(hash[:12]) + ".sock"
}

func TestRequireReviewDaemon_AcceptsDaemonOfAnOlderReleaseOnLongPath(t *testing.T) {
	sandmanDir := longSandmanDirIn(t, testenv.MkdirShort(t, "sm-rguard-"))
	listener, err := net.Listen("unix", olderReleaseAddress(ReviewSocketPath(sandmanDir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	if err := requireReviewDaemon("/sandman review", sandmanDir); err != nil {
		t.Fatalf("the guard missed a live daemon of an older release: %v", err)
	}
}
