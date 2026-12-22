package sandbox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

// ContainerSandbox provides isolation via a container and a git worktree.
// In isolated mode each sandbox owns its container; in shared mode the container
// lifecycle is managed by the caller.
type ContainerSandbox struct {
	worktree       Sandbox
	container      Container
	binary         string
	repoPath       string
	ownsContainer  bool
	cmd            *exec.Cmd
	processWrapper *processWrapper
	// pgidDir is where agent execs record their process groups inside the
	// container; empty means /tmp. Tests point it at a host directory.
	pgidDir string
}

// ExecCommandFn is the function-variable seam for the *exec.Cmd factory used
// by ContainerSandbox.Exec and ContainerSandbox.ExecInteractive. The default
// delegates to exec.Command; tests may substitute a stub that returns a real
// long-running *exec.Cmd (e.g. `sleep 60`) so the production waitCmd path can
// be exercised end-to-end without a real container runtime. The pattern
// mirrors the unexported reconcileStrandedFn seam in worktree.go (ADR-0027),
// but is exported so cross-package tests (e.g. the orchestrator abort tests
// in package batch) can drive the waitCmd path. Save and restore around the
// test:
//
//	prev := sandbox.ExecCommandFn
//	defer func() { sandbox.ExecCommandFn = prev }()
//	sandbox.ExecCommandFn = func(name string, arg ...string) *exec.Cmd { ... }
var ExecCommandFn = exec.Command

// KillAgentFn is the function-variable seam for the container-side kill signal
// sent when an exec is aborted via context cancellation. The default runs
// killAgentScript inside the container via `<binary> exec <id> sh -c`, which
// SIGKILLs the process group the aborted exec recorded in pgidFile. The binary
// parameter is the container runtime (docker or podman). Tests may substitute
// a stub to verify the call is made with the expected container ID. Save and
// restore around the test:
//
//	prev := sandbox.KillAgentFn
//	defer func() { sandbox.KillAgentFn = prev }()
//	sandbox.KillAgentFn = func(containerID, binary, pgidFile string) error { ... }
var KillAgentFn = func(containerID, binary, pgidFile string) error {
	cmd := exec.Command(binary, "exec", containerID, "sh", "-c", killAgentScript(pgidFile))
	return cmd.Run()
}

// killAgentScript SIGKILLs the process group recorded in pgidFile and removes
// the file. It fails when no group was recorded or the group is gone.
func killAgentScript(pgidFile string) string {
	file := shellenv.Quote(pgidFile)
	return "pgid=$(cat " + file + " 2>/dev/null); rm -f " + file + "; [ -n \"$pgid\" ] && kill -KILL -\"$pgid\""
}

// NewContainerSandbox creates a ContainerSandbox that owns the given container.
func NewContainerSandbox(worktree Sandbox, container Container, binary, repoPath string) *ContainerSandbox {
	return &ContainerSandbox{
		worktree:      worktree,
		container:     container,
		binary:        binary,
		repoPath:      repoPath,
		ownsContainer: true,
	}
}

// NewSharedContainerSandbox creates a SharedContainerSandbox that borrows the given container.
func NewSharedContainerSandbox(worktree Sandbox, container Container, binary, repoPath string) *ContainerSandbox {
	return &ContainerSandbox{
		worktree:      worktree,
		container:     container,
		binary:        binary,
		repoPath:      repoPath,
		ownsContainer: false,
	}
}

// Start initializes the underlying worktree with the given options, then
// rewrites paths so git commands issued inside the container resolve
// correctly. The 4 pre-Start Set* forwarding methods that used to live
// here are gone — opts travels through Start directly to the worktree.
func (s *ContainerSandbox) Start(opts SandboxStart) error {
	if err := s.worktree.Start(opts); err != nil {
		return err
	}
	return s.rewriteGitPaths()
}

func (s *ContainerSandbox) containerWorkDir() string {
	wd := s.worktree.WorkDir()
	absRepo, err := filepath.Abs(s.repoPath)
	if err != nil {
		return wd
	}
	rel, err := filepath.Rel(absRepo, wd)
	if err != nil || rel == "" || strings.HasPrefix(rel, "..") {
		return wd
	}
	return filepath.Join(ContainerWorkspaceMount, rel)
}

// rewriteGitPaths rewrites the worktree's .git pointer so paths resolve
// inside the container (/workspace/...) instead of the host checkout.
func (s *ContainerSandbox) rewriteGitPaths() error {
	absRepo, err := filepath.Abs(s.repoPath)
	if err != nil {
		return nil
	}

	// Rewrite the worktree .git pointer so git resolves inside the container.
	gitFile := filepath.Join(s.worktree.WorkDir(), ".git")
	if data, readErr := os.ReadFile(gitFile); readErr == nil {
		updated := strings.Replace(string(data), absRepo, "/workspace", 1)
		if werr := atomicfs.WriteAtomic(gitFile, []byte(updated), 0644); werr != nil {
			return werr
		}
	}

	return nil
}

// RestoreHostPaths puts host-visible worktree metadata back after container use.
func (s *ContainerSandbox) RestoreHostPaths() error {
	return RestoreWorktreeGitPaths(s.repoPath, s.worktree.WorkDir())
}

// RestoreWorktreeGitPaths rewrites a preserved worktree's .git pointer back to host paths.
func RestoreWorktreeGitPaths(repoPath, worktreePath string) error {
	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		return nil
	}

	absRepo = resolveBase(absRepo)

	gitFile := filepath.Join(worktreePath, ".git")
	data, err := os.ReadFile(gitFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	updated := strings.Replace(string(data), "/workspace", absRepo, 1)
	content := strings.TrimSpace(updated)
	const prefix = "gitdir: "
	if strings.HasPrefix(content, prefix) {
		registrationDir := strings.TrimSpace(strings.TrimPrefix(content, prefix))
		if !filepath.IsAbs(registrationDir) {
			registrationDir = filepath.Join(worktreePath, registrationDir)
		}
		registrationGitdir := filepath.Join(registrationDir, "gitdir")
		registrationData, readErr := os.ReadFile(registrationGitdir)
		if readErr == nil {
			restoredRegistration := strings.Replace(string(registrationData), "/workspace", absRepo, 1)
			if restoredRegistration != string(registrationData) {
				if err := atomicfs.WriteAtomic(registrationGitdir, []byte(restoredRegistration), 0644); err != nil {
					return err
				}
			}
		} else if !os.IsNotExist(readErr) {
			return readErr
		}
	}
	if updated == string(data) {
		return nil
	}
	return atomicfs.WriteAtomic(gitFile, []byte(updated), 0644)
}

// newAgentPGIDFile names the process-group file for one agent exec. Several
// runs share a container, so each exec records its own group; an abort must
// never signal a sibling run.
func (s *ContainerSandbox) newAgentPGIDFile() string {
	dir := s.pgidDir
	if dir == "" {
		dir = "/tmp"
	}
	return path.Join(dir, "sandman-agent-pgid-"+rand.Text())
}

// agentExecArgs builds the runtime arguments that run command as the agent.
// `exec -t` starts the script as a session leader, so its $$ is the process
// group every agent process inherits. The runtime must run it directly:
// nested in another `sh -c`, dash and busybox fork it, and the child's $$
// names no group, so an abort would leave the agent running.
//
// environ holds NAME=value entries of the runtime CLI's own environment. Only
// their names become arguments (`--env NAME`): the CLI resolves the values.
func (s *ContainerSandbox) agentExecArgs(pgidFile, guardDir, command string, environ []string) []string {
	script := "echo $$ > " + shellenv.Quote(pgidFile) + "; " + guardedAgentShellCommand(guardDir)
	args := []string{"exec", "-it"}
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		args = append(args, "--env", name)
	}
	return append(args, "-w", s.containerWorkDir(), s.container.ID(), "sh", "-c", script, "_", command)
}

// Exec runs a command inside the container, writing stdout and stderr to the given writers.
func (s *ContainerSandbox) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	return s.ExecWithStart(ctx, command, stdout, stderr, func() {})
}

// ExecWithStart notifies the caller once the local launcher has spawned.
func (s *ContainerSandbox) ExecWithStart(ctx context.Context, command string, stdout, stderr io.Writer, started func()) error {
	return s.ExecWithEnv(ctx, command, nil, stdout, stderr, started)
}

// ExecWithEnv runs command inside the container with env; see EnvExecutor.
func (s *ContainerSandbox) ExecWithEnv(ctx context.Context, command string, env map[string]string, stdout, stderr io.Writer, started func()) error {
	// Gate checks may restore host-visible worktree paths between retries.
	// Reapply container paths before every command so a later agent attempt
	// still resolves the worktree's .git pointer inside the container.
	if err := s.rewriteGitPaths(); err != nil {
		return fmt.Errorf("%w: rewrite git paths before exec: %w", ErrExecNotStarted, err)
	}
	guardDir, err := s.AgentGitGuardPath()
	if err != nil {
		return fmt.Errorf("%w: prepare agent Git guard: %w", ErrExecNotStarted, err)
	}
	command, environ, err := shellenv.Forward(env, command)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrExecNotStarted, err)
	}
	pgidFile := s.newAgentPGIDFile()
	cmd := ExecCommandFn(s.binary, s.agentExecArgs(pgidFile, guardDir, command, environ)...)
	cmd.Env = append(cmd.Environ(), environ...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Nothing is spawned for a caller that has already given up.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrExecNotStarted, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: %w", ErrExecNotStarted, err)
	}
	s.cmd = cmd
	s.processWrapper = newProcessWrapper(cmd)
	if started != nil {
		started()
	}

	// Capture KillAgentFn by value to avoid a race with test teardown that
	// restores the global after the test function returns but while the
	// Exec goroutine is still running onAbort.
	killAgent := KillAgentFn
	onAbort := func() error {
		return killAgent(s.container.ID(), s.binary, pgidFile)
	}

	if contextErr, cleanupErr := waitCmd(ctx, cmd, s.processWrapper, onAbort); contextErr != nil {
		if cleanupErr != nil {
			return fmt.Errorf("container exec: %w", &CleanupError{Err: contextErr, CleanupFail: cleanupErr})
		}
		return fmt.Errorf("container exec: %w", contextErr)
	}
	return nil
}

// ExecInteractive runs a command inside the container attached to the user's terminal.
func (s *ContainerSandbox) ExecInteractive(ctx context.Context, command string) error {
	if err := s.rewriteGitPaths(); err != nil {
		return fmt.Errorf("rewrite git paths before interactive exec: %w", err)
	}
	guardDir, err := s.AgentGitGuardPath()
	if err != nil {
		return fmt.Errorf("prepare agent Git guard: %w", err)
	}
	pgidFile := s.newAgentPGIDFile()
	cmd := ExecCommandFn(s.binary, s.agentExecArgs(pgidFile, guardDir, command, nil)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("exec start: %w", err)
	}
	s.cmd = cmd
	s.processWrapper = newProcessWrapper(cmd)

	// Capture KillAgentFn by value to avoid a race with test teardown that
	// restores the global after the test function returns but while the
	// Exec goroutine is still running onAbort.
	killAgent := KillAgentFn
	onAbort := func() error {
		return killAgent(s.container.ID(), s.binary, pgidFile)
	}

	if contextErr, cleanupErr := waitCmd(ctx, cmd, s.processWrapper, onAbort); contextErr != nil {
		if cleanupErr != nil {
			return fmt.Errorf("container exec: %w", &CleanupError{Err: contextErr, CleanupFail: cleanupErr})
		}
		return fmt.Errorf("container exec: %w", contextErr)
	}
	return nil
}

// Stop tears down the worktree and, in isolated mode, the container.
func (s *ContainerSandbox) Stop() error {
	restoreErr := s.RestoreHostPaths()
	if s.ownsContainer {
		return errors.Join(restoreErr, s.container.Stop(), s.worktree.Stop())
	}
	return errors.Join(restoreErr, s.worktree.Stop())
}

// WorkDir returns the working directory path of the sandbox.
func (s *ContainerSandbox) WorkDir() string {
	return s.worktree.WorkDir()
}

// RepoPath returns the parent repository path that owns this sandbox.
func (s *ContainerSandbox) RepoPath() string {
	return s.repoPath
}

// WritePrompt writes the prompt content to the sandbox.
func (s *ContainerSandbox) WritePrompt(content string) error {
	return s.worktree.WritePrompt(content)
}

// Process returns the running OS process, or nil if no process is active.
func (s *ContainerSandbox) Process() Process {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	if s.processWrapper == nil {
		s.processWrapper = newProcessWrapper(s.cmd)
	}
	return s.processWrapper
}

// Ensure ContainerSandbox implements Sandbox.
var _ Sandbox = (*ContainerSandbox)(nil)
