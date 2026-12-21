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
	"strings"
)

// hardening is placed before the subcommand of every host git command.
// Command-line configuration overrides every configuration file, and Git
// passes it on to the Git processes it starts, such as an automatic gc.
//
//   - core.hooksPath=/dev/null: Git finds no hook file, wherever the
//     repository's configuration points.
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

// hookDisabledEnv names the environment variable that holds "false" for the
// --config-env options that disable configured hooks. --config-env splits at
// the last '=', so it expresses any hook name, including one with '=' that a
// -c option would misread.
const hookDisabledEnv = "SANDMAN_HOSTGIT_HOOK_ENABLED"

// Command returns `git <hardening> <args...>` to run in dir. An empty dir
// keeps the current directory.
//
// Git 2.54 also runs hooks defined in configuration (hook.<name>.command),
// which core.hooksPath does not cover and which Git can disable only by name.
// Command therefore reads the hook names configured for dir when it is called
// and disables each one with hook.<name>.enabled=false.
func Command(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", hardenedArgs(configuredHookNames(context.Background(), dir, args), args)...)
	return finish(cmd, dir)
}

// CommandContext is Command with exec.CommandContext's cancellation.
func CommandContext(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", hardenedArgs(configuredHookNames(ctx, dir, args), args)...)
	return finish(cmd, dir)
}

func finish(cmd *exec.Cmd, dir string) *exec.Cmd {
	cmd.Dir = dir
	for _, arg := range cmd.Args {
		if strings.HasPrefix(arg, "--config-env=") {
			cmd.Env = append(cmd.Environ(), hookDisabledEnv+"=false")
			break
		}
	}
	return cmd
}

func hardenedArgs(hookNames, args []string) []string {
	out := make([]string, 0, len(hardening)+len(hookNames)+len(args))
	out = append(out, hardening...)
	for _, name := range hookNames {
		out = append(out, "--config-env=hook."+name+".enabled="+hookDisabledEnv)
	}
	return append(out, args...)
}

// configuredHookNames returns the names of the hooks defined in the
// configuration the command will read: dir plus any leading -C options of
// args. It returns none for a subcommand that starts no hook, when no hook is
// defined, or when the configuration cannot be read, in which case the
// command itself reports the failure.
func configuredHookNames(ctx context.Context, dir string, args []string) []string {
	query := append([]string(nil), hardening...)
	i := 0
	for ; i+1 < len(args) && args[i] == "-C"; i += 2 {
		query = append(query, args[i], args[i+1])
	}
	if startsNoHook(args[i:]) {
		return nil
	}
	query = append(query, "config", "-z", "--name-only", "--get-regexp", `^hook\..*\.(command|event)$`)
	cmd := exec.CommandContext(ctx, "git", query...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	for _, key := range strings.Split(string(out), "\x00") {
		name, ok := strings.CutPrefix(key, "hook.")
		if !ok {
			continue
		}
		if trimmed, ok := strings.CutSuffix(name, ".command"); ok {
			name = trimmed
		} else if trimmed, ok := strings.CutSuffix(name, ".event"); ok {
			name = trimmed
		} else {
			continue
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// startsNoHook reports whether a subcommand only reads, so Git starts no hook
// for it. These are most of Sandman's host commands, and skipping the lookup
// keeps each of them to one Git process.
func startsNoHook(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "rev-parse", "merge-base", "config":
		return true
	case "worktree":
		return len(args) > 1 && args[1] == "list"
	case "remote":
		return len(args) > 1 && args[1] == "get-url"
	}
	return false
}
