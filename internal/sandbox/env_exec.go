package sandbox

import (
	"context"
	"io"
)

// EnvExecutor is an optional capability of a Sandbox: it runs a command with
// environment values that must not show up on any command line, such as the
// values an operator configured for the agent.
//
// A caller holding a Sandbox without this capability must not run the command
// with the values written into it.
type EnvExecutor interface {
	// ExecWithEnv runs command like Sandbox.Exec, with every entry of env
	// exported to it. The entries are set last: they win over the inherited
	// environment, over what a container image or a login profile sets, and
	// over the PATH the sandbox prepares, so a caller that configures PATH
	// puts the agent Git guard in front of it (see AgentGitGuardProvider).
	//
	// Values reach the command through process environments, and a container
	// runtime by name only. started, when not nil, is called once the local
	// launcher has spawned. An error that wraps ErrExecNotStarted means
	// nothing was started; for an invalid name it also holds the
	// *shellenv.InvalidKeyError. No error contains a value.
	ExecWithEnv(ctx context.Context, command string, env map[string]string, stdout, stderr io.Writer, started func()) error
}

var (
	_ EnvExecutor = (*WorktreeSandbox)(nil)
	_ EnvExecutor = (*ContainerSandbox)(nil)
)
