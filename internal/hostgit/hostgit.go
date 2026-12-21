// Package hostgit builds the git commands Sandman itself runs on the host.
//
// In container sandbox modes the agent can write the repository's Git
// configuration (.git/config and each worktree's config.worktree), so a
// command Sandman runs later must not execute what that configuration names
// as a hook or an fsmonitor. Every host-side git command goes through Command
// or CommandContext; a guard test rejects any other construction.
package hostgit

import (
	"context"
	"os/exec"
)

// hardening is placed before the subcommand of every host git command.
// Command-line configuration overrides every configuration file, and Git
// passes it on to the Git processes it starts, such as an automatic gc.
//
//   - core.hooksPath=/dev/null: Git finds no hook, wherever the repository's
//     configuration points.
//   - core.fsmonitor= (empty): no fsmonitor runs. Git 2.36 and later read the
//     empty value as false; earlier versions treat it as unset.
//   - gc.worktreePruneExpire=never: an automatic gc started by a host fetch
//     never prunes worktree registrations, the protection the agent Git guard
//     gives agent commands.
var hardening = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "gc.worktreePruneExpire=never",
}

// Command returns `git <hardening> <args...>` to run in dir. An empty dir
// keeps the current directory.
func Command(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", hardenedArgs(args)...)
	cmd.Dir = dir
	return cmd
}

// CommandContext is Command with exec.CommandContext's cancellation.
func CommandContext(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", hardenedArgs(args)...)
	cmd.Dir = dir
	return cmd
}

func hardenedArgs(args []string) []string {
	return append(append(make([]string, 0, len(hardening)+len(args)), hardening...), args...)
}
