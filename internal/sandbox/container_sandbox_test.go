package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/shellenv"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type fakeWorktreeForContainer struct {
	startCalled            bool
	startOpts              SandboxStart
	startError             error
	stopCalled             bool
	stopError              error
	workDir                string
	writePromptCalled      bool
	writePromptContent     string
	writePromptError       error
	execCalled             bool
	execCommand            string
	execError              error
	process                Process
	restoreHostPathsCalled bool
}

func testContainerSandboxPaths(t *testing.T) (string, string) {
	t.Helper()
	repoPath := t.TempDir()
	worktreePath := filepath.Join(repoPath, ".sandman", "worktrees", "branch")
	return repoPath, worktreePath
}

func (f *fakeWorktreeForContainer) Start(opts SandboxStart) error {
	f.startCalled = true
	f.startOpts = opts
	return f.startError
}

func (f *fakeWorktreeForContainer) Stop() error {
	f.stopCalled = true
	return f.stopError
}

func (f *fakeWorktreeForContainer) WorkDir() string {
	return f.workDir
}

func (f *fakeWorktreeForContainer) RepoPath() string {
	return ""
}

func (f *fakeWorktreeForContainer) WritePrompt(content string) error {
	f.writePromptCalled = true
	f.writePromptContent = content
	return f.writePromptError
}

func (f *fakeWorktreeForContainer) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	f.execCalled = true
	f.execCommand = command
	return f.execError
}

func (f *fakeWorktreeForContainer) ExecInteractive(ctx context.Context, command string) error {
	f.execCalled = true
	f.execCommand = command
	return f.execError
}

func (f *fakeWorktreeForContainer) Process() Process {
	return f.process
}

func (f *fakeWorktreeForContainer) RestoreHostPaths() error {
	f.restoreHostPathsCalled = true
	return nil
}

// Ensure fakeWorktreeForContainer satisfies Sandbox.
var _ Sandbox = (*fakeWorktreeForContainer)(nil)

type fakeContainer struct {
	id         string
	stopCalled bool
	stopError  error
}

func (f *fakeContainer) ID() string {
	return f.id
}

func (f *fakeContainer) Stop() error {
	f.stopCalled = true
	return f.stopError
}

func TestContainerSandbox_Start_DelegatesToWorktree(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Start(SandboxStart{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !wt.startCalled {
		t.Error("expected worktree.Start to be called")
	}
}

func TestRestoreWorktreeGitPaths_RestoresWorktreeAndRegistrationPointers(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepoWithRemote(t, repoDir)
	commitGitFile(t, repoDir, "tracked.txt", "base\n", "base")
	runGit(t, repoDir, "push", "origin", "main")

	branch := "42-fix-bug"
	worktreeBase := filepath.Join(repoDir, ".sandman", "worktrees")
	wt := NewWorktreeSandbox(repoDir, worktreeBase, branch, "main")
	if err := wt.Start(SandboxStart{StrandedReconcile: true}); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	t.Cleanup(func() {
		wt.Stop()
		removeBranch(t, repoDir, branch)
	})

	absRepo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatalf("resolve repo path: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "repo-alias")
	if err := os.Symlink(absRepo, alias); err != nil {
		t.Fatalf("link checkout alias: %v", err)
	}
	gitlinkPath := filepath.Join(wt.WorkDir(), ".git")
	gitlink, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("read worktree gitlink: %v", err)
	}
	hostGitdir := strings.TrimSpace(strings.TrimPrefix(string(gitlink), "gitdir: "))
	registrationGitdirPath := filepath.Join(hostGitdir, "gitdir")
	registrationGitdir, err := os.ReadFile(registrationGitdirPath)
	if err != nil {
		t.Fatalf("read registration gitdir: %v", err)
	}
	if err := os.WriteFile(gitlinkPath, []byte(strings.Replace(string(gitlink), absRepo, "/workspace", 1)), 0o644); err != nil {
		t.Fatalf("write container gitlink: %v", err)
	}
	if err := os.WriteFile(registrationGitdirPath, []byte(strings.Replace(string(registrationGitdir), absRepo, "/workspace", 1)), 0o644); err != nil {
		t.Fatalf("write container registration pointer: %v", err)
	}

	if state, _ := ContinuationWorktreeStatus(repoDir, worktreeBase, branch); state != ContinuationWorktreeMissing {
		t.Fatalf("expected container-only registration to be missing from host, got state %v", state)
	}
	if state, _ := ContinuationWorktreeStatusReadOnly(alias, filepath.Join(".sandman", "worktrees"), branch); state != ContinuationWorktreeReusable {
		t.Fatalf("read-only container-mapped inspection = %v, want reusable", state)
	}
	for _, path := range []string{gitlinkPath, registrationGitdirPath} {
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "/workspace") {
			t.Fatalf("read-only inspection changed %q: %q err=%v", path, data, err)
		}
	}
	if err := RestoreWorktreeGitPaths(alias, wt.WorkDir()); err != nil {
		t.Fatalf("restore host paths: %v", err)
	}

	for _, path := range []string{gitlinkPath, registrationGitdirPath} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read restored path %q: %v", path, err)
		}
		if strings.Contains(string(data), "/workspace") {
			t.Fatalf("expected %q to omit /workspace after restoration, got %q", path, data)
		}
		if !strings.Contains(string(data), absRepo) {
			t.Fatalf("expected %q to contain host repo %q, got %q", path, absRepo, data)
		}
	}
	if state, _ := ContinuationWorktreeStatus(repoDir, worktreeBase, branch); state != ContinuationWorktreeReusable {
		t.Fatalf("expected restored registration to be reusable, got state %v", state)
	}

	gitlinkInfo, err := os.Stat(gitlinkPath)
	if err != nil {
		t.Fatalf("stat restored gitlink: %v", err)
	}
	registrationInfo, err := os.Stat(registrationGitdirPath)
	if err != nil {
		t.Fatalf("stat restored registration pointer: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := RestoreWorktreeGitPaths(alias, wt.WorkDir()); err != nil {
		t.Fatalf("repeat host path restoration: %v", err)
	}
	gitlinkInfoAfter, err := os.Stat(gitlinkPath)
	if err != nil {
		t.Fatalf("stat gitlink after repeated restoration: %v", err)
	}
	registrationInfoAfter, err := os.Stat(registrationGitdirPath)
	if err != nil {
		t.Fatalf("stat registration pointer after repeated restoration: %v", err)
	}
	if !gitlinkInfo.ModTime().Equal(gitlinkInfoAfter.ModTime()) {
		t.Fatalf("expected repeated restoration to leave gitlink unchanged")
	}
	if !registrationInfo.ModTime().Equal(registrationInfoAfter.ModTime()) {
		t.Fatalf("expected repeated restoration to leave registration pointer unchanged")
	}
}

func TestContainerSandbox_Start_ReturnsWorktreeError(t *testing.T) {
	wt := &fakeWorktreeForContainer{startError: errors.New("worktree failed")}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Start(SandboxStart{}); err == nil {
		t.Fatal("expected error when worktree.Start fails")
	}
}

func TestContainerSandbox_Stop_StopsContainerAndWorktree(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Stop(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ctr.stopCalled {
		t.Error("expected container.Stop to be called")
	}
	if !wt.stopCalled {
		t.Error("expected worktree.Stop to be called")
	}
}

func TestContainerSandbox_Stop_ReturnsContainerError(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "abc123", stopError: errors.New("container stop failed")}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Stop(); err == nil {
		t.Fatal("expected error when container.Stop fails")
	}
}

func TestContainerSandbox_WorkDir_DelegatesToWorktree(t *testing.T) {
	wt := &fakeWorktreeForContainer{workDir: "/host/repo/.sandman/worktrees/branch"}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if got := sb.WorkDir(); got != wt.workDir {
		t.Errorf("expected workdir %q, got %q", wt.workDir, got)
	}
}

func TestContainerSandbox_containerWorkDir_UsesWorkspacePrefixForRelativeRepoPath(t *testing.T) {
	repoPath := "."
	repoRoot, err := filepath.Abs(repoPath)
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	worktreePath := filepath.Join(repoRoot, ".sandman", "worktrees", "branch")
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	sb := NewContainerSandbox(wt, &fakeContainer{id: "abc123"}, "docker", repoPath)

	if got := sb.containerWorkDir(); got != "/workspace/.sandman/worktrees/branch" {
		t.Fatalf("expected container workdir /workspace/.sandman/worktrees/branch, got %q", got)
	}
}

func TestContainerSandbox_WritePrompt_DelegatesToWorktree(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.WritePrompt("prompt content"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !wt.writePromptCalled {
		t.Error("expected worktree.WritePrompt to be called")
	}
	if wt.writePromptContent != "prompt content" {
		t.Errorf("expected prompt content %q, got %q", "prompt content", wt.writePromptContent)
	}
}

// containerExecs are the two ways to run an agent in a container.
var containerExecs = map[string]func(context.Context, *ContainerSandbox) error{
	"Exec": func(ctx context.Context, sb *ContainerSandbox) error {
		return sb.Exec(ctx, "echo hello", io.Discard, io.Discard)
	},
	"ExecInteractive": func(ctx context.Context, sb *ContainerSandbox) error {
		return sb.ExecInteractive(ctx, "echo hello")
	},
}

// abortContainerExec runs an agent, aborts it once ready exists, and returns
// the error of the run.
func abortContainerExec(t *testing.T, run func(context.Context, *ContainerSandbox) error, sb *ContainerSandbox, ready string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = run(ctx, sb)
	}()
	// The run must not outlive the test and its directories.
	defer func() {
		cancel()
		<-done
	}()
	waitRuntimeMarker(t, ready)
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the abort did not end the exec")
	}
	return err
}

func TestContainerSandbox_RunsAndKillsThroughItsOwnFunctions(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	for name, run := range containerExecs {
		t.Run(name, func(t *testing.T) {
			var calls []string
			build := func(id string) (sb *ContainerSandbox, ready string) {
				ready = filepath.Join(t.TempDir(), "ready")
				sb = NewContainerSandbox(&fakeWorktreeForContainer{workDir: worktreePath}, &fakeContainer{id: id}, "docker", repoPath)
				sb.execCommand = func(string, ...string) *exec.Cmd {
					calls = append(calls, "exec "+id)
					return exec.Command("sh", "-c", `echo ready > "$1"; exec sleep 30`, "sh", ready)
				}
				sb.killAgent = func(string, string, string) error {
					calls = append(calls, "kill "+id)
					return nil
				}
				return sb, ready
			}
			first, firstReady := build("one")
			second, secondReady := build("two")

			if err := abortContainerExec(t, run, first, firstReady); !errors.Is(err, context.Canceled) {
				t.Fatalf("first err = %v", err)
			}
			if err := abortContainerExec(t, run, second, secondReady); !errors.Is(err, context.Canceled) {
				t.Fatalf("second err = %v", err)
			}

			want := []string{"exec one", "kill one", "exec two", "kill two"}
			if !slices.Equal(calls, want) {
				t.Errorf("calls = %q, want %q", calls, want)
			}
		})
	}
}

// A sandbox that was given no functions, however it was built, runs the
// runtime CLI for the agent and again for the kill.
func TestContainerSandbox_RunsAndKillsThroughTheRuntimeByDefault(t *testing.T) {
	bin := t.TempDir()
	const runtime = `#!/bin/sh
printf '%s ' "$@" | tr '\n' ' ' >> "$SANDMAN_TEST_CALLS"
echo >> "$SANDMAN_TEST_CALLS"
[ "$2" = "-it" ] || exit 0
echo ready > "$SANDMAN_TEST_CALLS.ready"
exec sleep 30
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(runtime), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt, ctr := &fakeWorktreeForContainer{workDir: worktreePath}, &fakeContainer{id: "abc123"}
	for built, sb := range map[string]*ContainerSandbox{
		"own":     NewContainerSandbox(wt, ctr, "docker", repoPath),
		"shared":  NewSharedContainerSandbox(wt, ctr, "docker", repoPath),
		"literal": {worktree: wt, container: ctr, binary: "docker", repoPath: repoPath},
	} {
		for name, run := range containerExecs {
			t.Run(built+"/"+name, func(t *testing.T) {
				log := filepath.Join(t.TempDir(), "calls")
				t.Setenv("SANDMAN_TEST_CALLS", log)
				err := abortContainerExec(t, run, sb, log+".ready")
				var failed *CleanupError
				if !errors.Is(err, context.Canceled) || errors.As(err, &failed) {
					t.Fatalf("err = %v, want only the cancellation", err)
				}

				data, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				calls := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(calls) != 2 || !strings.HasPrefix(calls[0], "exec -it ") || !strings.HasPrefix(calls[1], "exec abc123 sh -c ") {
					t.Fatalf("calls = %q, want the agent exec and the kill", calls)
				}
				recorded := regexp.MustCompile(`echo \$\$ > ('/tmp/sandman-agent-pgid-\w+')`).FindStringSubmatch(calls[0])
				if recorded == nil || !strings.Contains(calls[1], "cat "+recorded[1]) {
					t.Errorf("the kill does not use the process group the agent recorded: %q", calls)
				}
			})
		}
	}
}

func TestContainerSandbox_Exec_RunsContainerExec(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	var captured []string
	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		captured = append([]string{name}, arg...)
		return exec.Command("true")
	}

	if err := sb.Exec(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(captured) == 0 {
		t.Fatal("expected exec command to be built")
	}
	if captured[0] != "docker" {
		t.Errorf("expected binary docker, got %q", captured[0])
	}
	if captured[1] != "exec" {
		t.Errorf("expected subcommand exec, got %q", captured[1])
	}
	if captured[2] != "-it" {
		t.Errorf("expected flag -it, got %q", captured[2])
	}
	if captured[3] != "-w" {
		t.Errorf("expected flag -w, got %q", captured[3])
	}
	if captured[4] != "/workspace/.sandman/worktrees/branch" {
		t.Errorf("expected workdir /workspace/.sandman/worktrees/branch, got %q", captured[4])
	}
	if captured[5] != "abc123" {
		t.Errorf("expected container id abc123, got %q", captured[5])
	}
	if captured[6] != "sh" {
		t.Errorf("expected shell sh, got %q", captured[6])
	}
	if captured[7] != "-c" {
		t.Errorf("expected flag -c, got %q", captured[7])
	}
	if !strings.Contains(captured[8], "echo $$ > '/tmp/sandman-agent-pgid-") {
		t.Errorf("expected script to record its process group, got %q", captured[8])
	}
	if !strings.Contains(captured[8], "SANDMAN_GIT_GUARD_DIR") || !strings.Contains(captured[8], "/workspace/.sandman/agent-bin") {
		t.Errorf("expected script to install the shared-worktree Git guard, got %q", captured[8])
	}
	// The runtime runs the script directly, with the command as an argument,
	// so the script's $$ is the session leader's process group.
	if got := captured[9:]; len(got) != 2 || got[1] != "echo hello" {
		t.Errorf("expected the command as the script argument, got %q", got)
	}
}

func TestContainerSandbox_Exec_ReturnsErrorOnStartFailure(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		return exec.Command("nonexistent-command-that-fails")
	}

	if err := sb.Exec(context.Background(), "echo hello", io.Discard, io.Discard); err == nil {
		t.Fatal("expected error when exec start fails")
	}
}

func TestContainerSandbox_Process_ReturnsNilWhenNoExec(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", "/host/repo")

	if sb.Process() != nil {
		t.Error("expected Process to be nil when no exec has run")
	}
}

func TestSharedContainerSandbox_Start_DelegatesToWorktree(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "shared123"}
	sb := NewSharedContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Start(SandboxStart{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !wt.startCalled {
		t.Error("expected worktree.Start to be called")
	}
}

func TestSharedContainerSandbox_Start_ReturnsWorktreeError(t *testing.T) {
	wt := &fakeWorktreeForContainer{startError: errors.New("worktree failed")}
	ctr := &fakeContainer{id: "shared123"}
	sb := NewSharedContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Start(SandboxStart{}); err == nil {
		t.Fatal("expected error when worktree.Start fails")
	}
}

func TestSharedContainerSandbox_Stop_DoesNotStopContainer(t *testing.T) {
	wt := &fakeWorktreeForContainer{}
	ctr := &fakeContainer{id: "shared123"}
	sb := NewSharedContainerSandbox(wt, ctr, "docker", "/host/repo")

	if err := sb.Stop(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ctr.stopCalled {
		t.Error("expected container.Stop NOT to be called in shared mode")
	}
	if !wt.stopCalled {
		t.Error("expected worktree.Stop to be called")
	}
}

func TestContainerSandbox_ExecInteractive_RunsContainerExec(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	var captured []string
	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		captured = append([]string{name}, arg...)
		return exec.Command("true")
	}

	if err := sb.ExecInteractive(context.Background(), "echo hello"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(captured) == 0 {
		t.Fatal("expected exec command to be built")
	}
	if captured[0] != "docker" {
		t.Errorf("expected binary docker, got %q", captured[0])
	}
	if captured[1] != "exec" {
		t.Errorf("expected subcommand exec, got %q", captured[1])
	}
	if captured[2] != "-it" {
		t.Errorf("expected flag -it, got %q", captured[2])
	}
	if captured[3] != "-w" {
		t.Errorf("expected flag -w, got %q", captured[3])
	}
	if captured[4] != "/workspace/.sandman/worktrees/branch" {
		t.Errorf("expected workdir /workspace/.sandman/worktrees/branch, got %q", captured[4])
	}
	if captured[5] != "abc123" {
		t.Errorf("expected container id abc123, got %q", captured[5])
	}
	if !strings.Contains(captured[8], "SANDMAN_GIT_GUARD_DIR") || !strings.Contains(captured[8], "/workspace/.sandman/agent-bin") {
		t.Errorf("expected interactive script to install the shared-worktree Git guard, got %q", captured[8])
	}
	if got := captured[9:]; len(got) != 2 || got[1] != "echo hello" {
		t.Errorf("expected the command as the script argument, got %q", got)
	}
}

func TestContainerSandbox_ExecInteractive_ReturnsErrorOnStartFailure(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		return exec.Command("nonexistent-command-that-fails")
	}

	if err := sb.ExecInteractive(context.Background(), "echo hello"); err == nil {
		t.Fatal("expected error when exec start fails")
	}
}

func TestSharedContainerSandbox_Exec_RunsContainerExec(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "shared123"}
	sb := NewSharedContainerSandbox(wt, ctr, "docker", repoPath)

	var captured []string
	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		captured = append([]string{name}, arg...)
		return exec.Command("true")
	}

	if err := sb.Exec(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(captured) == 0 {
		t.Fatal("expected exec command to be built")
	}
	if captured[2] != "-it" {
		t.Errorf("expected flag -it, got %q", captured[2])
	}
	if captured[3] != "-w" {
		t.Errorf("expected flag -w, got %q", captured[3])
	}
	if captured[4] != "/workspace/.sandman/worktrees/branch" {
		t.Errorf("expected workdir /workspace/.sandman/worktrees/branch, got %q", captured[4])
	}
	if captured[5] != "shared123" {
		t.Errorf("expected container id shared123, got %q", captured[5])
	}
}

func TestContainerSandbox_Exec_KillAgentCalledOnAbort(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "test-container-123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	readyPath := filepath.Join(t.TempDir(), "child.ready")
	var killCalls []string
	sb.killAgent = func(containerID, binary, _ string) error {
		killCalls = append(killCalls, containerID)
		return nil
	}
	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		// Keep the injected command short-lived. On macOS-CI the process-group
		// SIGKILL can occasionally fail to reach the shell, and a 60 s sleep
		// would blow past the job timeout; this test only asserts that
		// killAgent is called, not that the signal path is fast.
		return exec.Command("sh", "-c", fmt.Sprintf("touch %s && sleep 5", shellenv.Quote(readyPath)))
	}

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- sb.Exec(ctx, "echo hello", io.Discard, io.Discard)
	}()
	// The Exec goroutine must not outlive the test and its directories.
	defer func() { <-doneCh }()

	waitForChildReadyTB(t, readyPath, 2*time.Second)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error from context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(15 * time.Second):
		// 15 s ceiling widens the macOS-CI defensive bump pattern
		// applied in commits df4ecd73 (2s→5s) and aa06f957 (60 s for
		// TestDaemon_RestartRecoversPendingFromDisk). The kernel +
		// container-emulator signal delivery on a CI-loaded macOS runner
		// can stretch past 5 s on the 2026-07-14..16 flake window; the
		// assertion semantic is the exit-error class, not the wall-clock
		// latency.
		t.Fatal("Exec did not unblock after context cancel")
	}

	if len(killCalls) != 1 {
		t.Fatalf("expected killAgent to be called exactly once, got %d calls", len(killCalls))
	}
	if killCalls[0] != "test-container-123" {
		t.Errorf("expected containerID=test-container-123, got %q", killCalls[0])
	}
}

func TestContainerSandbox_Exec_CancelsViaContext(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	readyPath := filepath.Join(t.TempDir(), "child.ready")
	// Start the descendant before readiness, and keep the shell waiting for it.
	// Its PID file also lets teardown kill only this fixture after a regression.
	fixture := exec.Command("sh", "-c", `sleep 60 & child=$!; printf '%s %s' "$$" "$child" > "$1"; wait "$child"`, "sh", readyPath)
	sb.execCommand = func(name string, arg ...string) *exec.Cmd { return fixture }
	sb.killAgent = func(string, string, string) error { return nil }

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- sb.Exec(ctx, "echo hello", io.Discard, io.Discard)
	}()

	// Join Exec, including on readiness or timeout failure.
	defer func() {
		cancel()
		// Interactive execution may return while a descendant still owns the
		// terminal descriptors. Always clean recorded PIDs before joining.
		killCancellationFixture(t, readyPath)
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Error("fixture execution did not finish after forced cleanup")
		}
	}()

	waitRuntimeMarker(t, readyPath)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error from context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(15 * time.Second):
		// Match the neighboring container cancellation test: process-group
		// signal delivery can exceed five seconds on a loaded macOS runner.
		t.Fatal("Exec did not unblock after context cancel")
	}
}

func TestContainerSandbox_ExecInteractive_CancelsViaContext(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "abc123"}
	sb := NewContainerSandbox(wt, ctr, "docker", repoPath)

	sb.killAgent = func(string, string, string) error { return nil }
	readyPath := filepath.Join(t.TempDir(), "child.ready")
	// Start the descendant before readiness, and keep the shell waiting for it.
	// Its PID file also lets teardown kill only this fixture after a regression.
	fixture := exec.Command("sh", "-c", `sleep 60 & child=$!; printf '%s %s' "$$" "$child" > "$1"; wait "$child"`, "sh", readyPath)
	sb.execCommand = func(name string, arg ...string) *exec.Cmd { return fixture }

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- sb.ExecInteractive(ctx, "echo hello")
	}()

	// Join Exec, including on readiness or timeout failure.
	defer func() {
		cancel()
		// Interactive execution may return while a descendant still owns the
		// terminal descriptors. Always clean recorded PIDs before joining.
		killCancellationFixture(t, readyPath)
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Error("fixture execution did not finish after forced cleanup")
		}
	}()

	waitRuntimeMarker(t, readyPath)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error from context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ExecInteractive did not unblock after context cancel — missing Setpgid on container sandbox?")
	}
}

// An abort must kill the agent's whole process group inside the container,
// whichever shell the image provides, and only that agent: several runs share
// one container. The fake runtime starts each exec script as a session leader,
// as `exec -t` does. Its client stands in for the runtime CLI: the host-side
// abort kills the client, which leaves container processes running, so only
// the real container-side kill script can stop an agent.
func TestContainerSandbox_Exec_AbortKillsOnlyItsAgentProcessGroup(t *testing.T) {
	seen := map[string]bool{}
	for _, shell := range [][]string{{"/bin/sh"}, {"/bin/dash"}, {"/bin/bash"}, {"busybox", "sh"}} {
		path, err := exec.LookPath(shell[0])
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		key := strings.Join(append([]string{path}, shell[1:]...), " ")
		if seen[key] {
			continue
		}
		seen[key] = true
		t.Run(filepath.Base(path), func(t *testing.T) { testAbortKillsOnlyItsAgentProcessGroup(t, shell) })
	}
	if len(seen) == 0 {
		t.Skip("no POSIX shell available")
	}
}

func testAbortKillsOnlyItsAgentProcessGroup(t *testing.T, shell []string) {
	repoPath := t.TempDir()
	pgidDir := t.TempDir()
	ctr := &fakeContainer{id: "shared123"}

	killAgent := func(_, _, pgidFile string) error {
		return exec.Command("sh", "-c", killAgentScript(pgidFile)).Run()
	}
	execCommand := func(name string, arg ...string) *exec.Cmd {
		i := slices.Index(arg, "sh")
		if i < 0 {
			t.Errorf("container-side shell missing from exec arguments %q", arg)
			return exec.Command("false")
		}
		script := arg[i+1:]
		leader := exec.Command(shell[0], append(slices.Clone(shell[1:]), script...)...)
		leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := leader.Start(); err != nil {
			t.Errorf("start container-side shell: %v", err)
			return exec.Command("false")
		}
		exited := make(chan struct{})
		go func() {
			_ = leader.Wait()
			close(exited)
		}()
		t.Cleanup(func() {
			select {
			case <-exited:
			default:
				_ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL)
				<-exited
			}
		})
		return exec.Command("sh", "-c", `while kill -0 "$1" 2>/dev/null; do sleep 0.05; done`, "client", strconv.Itoa(leader.Process.Pid))
	}

	type agentExec struct {
		cancel   context.CancelFunc
		finished chan struct{}
		err      error
		childPID int
	}
	var started []*agentExec
	// Join every Exec before its directories are removed.
	defer func() {
		for _, e := range started {
			e.cancel()
			select {
			case <-e.finished:
			case <-time.After(15 * time.Second):
				t.Error("Exec did not return after cancel")
			}
		}
	}()
	start := func(name string) *agentExec {
		t.Helper()
		worktree := filepath.Join(repoPath, ".sandman", "worktrees", name)
		sb := NewSharedContainerSandbox(&fakeWorktreeForContainer{workDir: worktree}, ctr, "podman", repoPath)
		sb.pgidDir, sb.execCommand, sb.killAgent = pgidDir, execCommand, killAgent
		childPIDFile := filepath.Join(pgidDir, name+".child")
		ctx, cancel := context.WithCancel(context.Background())
		e := &agentExec{cancel: cancel, finished: make(chan struct{})}
		started = append(started, e)
		go func() {
			defer close(e.finished)
			e.err = sb.Exec(ctx, "sleep 60 & echo $! > "+shellenv.Quote(childPIDFile)+"; wait", io.Discard, io.Discard)
		}()
		waitRuntimeMarker(t, childPIDFile)
		data, err := os.ReadFile(childPIDFile)
		if err != nil {
			t.Fatal(err)
		}
		if e.childPID, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
			t.Fatalf("parse agent child PID %q: %v", data, err)
		}
		// Kill only this fixture's agent if it survived a failed abort.
		t.Cleanup(func() {
			if testenv.ProcessAlive(e.childPID) {
				_ = syscall.Kill(e.childPID, syscall.SIGKILL)
			}
		})
		return e
	}
	abort := func(e *agentExec) {
		t.Helper()
		e.cancel()
		select {
		case <-e.finished:
		case <-time.After(15 * time.Second):
			t.Fatal("Exec did not return after cancel")
		}
		if !errors.Is(e.err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", e.err)
		}
		var cleanupErr *CleanupError
		if errors.As(e.err, &cleanupErr) {
			t.Errorf("container-side kill failed: %v", e.err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for testenv.ProcessAlive(e.childPID) {
			if time.Now().After(deadline) {
				t.Fatalf("agent child %d survived the abort: the recorded process group missed it", e.childPID)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// b records its process group after a, so a shared record would name b.
	a, b := start("a"), start("b")
	abort(a)
	if !testenv.ProcessAlive(b.childPID) {
		t.Fatal("aborting one run killed another run's agent in the shared container")
	}
	abort(b)
}

func TestContainerSandbox_Exec_KillAgentUsesBinary(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	repoPath, worktreePath := testContainerSandboxPaths(t)
	wt := &fakeWorktreeForContainer{workDir: worktreePath}
	ctr := &fakeContainer{id: "podman-container-456"}
	sb := NewContainerSandbox(wt, ctr, "podman", repoPath)

	readyPath := filepath.Join(t.TempDir(), "child.ready")
	var killCalls []struct {
		containerID string
		binary      string
	}
	sb.killAgent = func(containerID, binary, _ string) error {
		killCalls = append(killCalls, struct {
			containerID string
			binary      string
		}{containerID, binary})
		return nil
	}
	sb.execCommand = func(name string, arg ...string) *exec.Cmd {
		return exec.Command("sh", "-c", fmt.Sprintf("touch %s && sleep 5", shellenv.Quote(readyPath)))
	}

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- sb.Exec(ctx, "echo hello", io.Discard, io.Discard)
	}()
	defer func() { <-doneCh }()

	waitForChildReadyTB(t, readyPath, 2*time.Second)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error from context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Exec did not unblock after context cancel")
	}

	if len(killCalls) != 1 {
		t.Fatalf("expected killAgent to be called exactly once, got %d calls", len(killCalls))
	}
	if killCalls[0].containerID != "podman-container-456" {
		t.Errorf("expected containerID=podman-container-456, got %q", killCalls[0].containerID)
	}
	if killCalls[0].binary != "podman" {
		t.Errorf("expected binary=podman, got %q", killCalls[0].binary)
	}
}

// waitForChildReadyTB polls for a child-process readiness marker
// file; fails the test on timeout. The container-exec tests inject
// an execCommand whose underlying command writes the marker
// before sleeping, so the marker observing the file means the OS
// has actually forked+exec'd the child — the same guarantee the
// previous fixed time.Sleep(200ms) provided, with a deadline
// instead of a wall-clock guess.
func waitForChildReadyTB(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for child readiness marker %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Kill the recorded descendant as well as its group leader: this cleanup also
// works when the behavior under test accidentally kills only the leader.
func killCancellationFixture(t *testing.T, marker string) {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		return // Readiness was never published; context cancellation owns startup.
	}
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 1 {
			t.Errorf("invalid fixture PID %q", field)
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// An abort before the process starts spawns nothing and is reported as such.
func TestExecWithEnv_SpawnsNothingAfterAnAbort(t *testing.T) {
	repoPath, worktreePath := testContainerSandboxPaths(t)
	ctr := &fakeContainer{id: "abc123"}
	container := NewContainerSandbox(&fakeWorktreeForContainer{workDir: worktreePath}, ctr, "docker", repoPath)
	repo := t.TempDir()
	initGitRepoWithRemote(t, repo)
	worktree := NewWorktreeSandbox(repo, filepath.Join(repo, "worktrees"), "abort", "main")
	if err := worktree.Start(SandboxStart{}); err != nil {
		t.Fatal(err)
	}

	for name, launcher := range map[string]EnvExecutor{"container": container, "worktree": worktree} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The abort arrives while the command is being built.
			container.execCommand = func(string, ...string) *exec.Cmd {
				cancel()
				return exec.Command("true")
			}
			if name == "worktree" {
				cancel()
			}
			started := false

			err := launcher.ExecWithEnv(ctx, "true", map[string]string{"DEMO": "x"}, io.Discard, io.Discard, func() { started = true })

			if !errors.Is(err, ErrExecNotStarted) || !errors.Is(err, context.Canceled) || started {
				t.Fatalf("err = %v, started = %t", err, started)
			}
		})
	}
}
