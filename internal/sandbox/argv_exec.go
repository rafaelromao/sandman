package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/rafaelromao/sandman/internal/shellenv"
)

// ArgvExecutor is an optional capability of a Sandbox: it runs one program,
// given as an argument vector, where the sandbox's agent runs. Sandman uses it
// for commands whose words come from outside, such as a work item, so no part
// of the vector is ever read by a shell on the host.
//
// A caller holding a Sandbox without this capability must run nothing. It
// must not fall back to the host: only the sandbox knows where its agent ran.
type ArgvExecutor interface {
	// ExecArgv starts argv[0] with the remaining arguments in the sandbox's
	// working directory, behind the agent Git guard, and waits for it. A
	// non-zero exit is an error. The error wraps ErrExecNotStarted when
	// nothing was started. Cancelling ctx kills the program and its children.
	//
	// It is for commands Sandman runs once the agent has finished: when it
	// returns, the sandbox is on host-visible paths (see RestoreHostPaths).
	ExecArgv(ctx context.Context, argv []string, stdout, stderr io.Writer) error
}

var (
	_ ArgvExecutor = (*WorktreeSandbox)(nil)
	_ ArgvExecutor = (*ContainerSandbox)(nil)
)

// ExecArgv starts the program itself, never a shell, in the worktree.
func (s *WorktreeSandbox) ExecArgv(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
	if s == nil || s.workDir == "" {
		return fmt.Errorf("%w: the sandbox has no worktree", ErrExecNotStarted)
	}
	if len(argv) == 0 {
		return fmt.Errorf("%w: no program to run", ErrExecNotStarted)
	}
	guardDir, err := s.AgentGitGuardPath()
	if err != nil {
		return fmt.Errorf("%w: prepare agent Git guard: %w", ErrExecNotStarted, err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = s.workDir
	// Environ, unlike os.Environ, carries the PWD of cmd.Dir.
	cmd.Env = append(cmd.Environ(),
		"SANDMAN_GIT_GUARD_DIR="+guardDir,
		"PATH="+guardDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Nothing is spawned for a caller that has already given up.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrExecNotStarted, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: %w", ErrExecNotStarted, err)
	}
	if err, _ := waitCmd(ctx, cmd, newProcessWrapper(cmd), nil); err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	return nil
}

// ExecArgv runs the program inside the container, through Exec. Exec hands a
// command string to a shell in the container, so every argument is quoted:
// that shell reads back exactly argv.
func (s *ContainerSandbox) ExecArgv(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
	if s == nil {
		return fmt.Errorf("%w: the sandbox has no container", ErrExecNotStarted)
	}
	if len(argv) == 0 {
		return fmt.Errorf("%w: no program to run", ErrExecNotStarted)
	}
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellenv.Quote(arg)
	}
	execErr := s.Exec(ctx, strings.Join(quoted, " "), stdout, stderr)
	return errors.Join(execErr, s.RestoreHostPaths())
}
