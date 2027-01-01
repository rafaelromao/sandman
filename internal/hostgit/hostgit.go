// Package hostgit builds the git commands Sandman itself runs on the host.
//
// In container sandbox modes the agent can write the repository's Git
// configuration (.git/config and each worktree's config.worktree), so a
// command Sandman runs later must not execute what that configuration names
// as a hook or an fsmonitor. Every host-side git command goes through Command
// or CommandContext; a guard test rejects any other construction.
//
// Git can disable a hook defined in configuration only by its name. hostgit
// reads the names just before a command, from the configuration of the
// repository and worktree the command runs in. They are the wrong ones for a
// Git process the command starts somewhere else, or after it has switched
// branches or written files, which can bring in other configuration. So
// hostgit builds only the commands in forms, with the options that keep them
// from starting such a process. Git has no option for a few of them;
// SECURITY.md states that limitation.
package hostgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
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
//   - submodule.recurse=false and fetch.recurseSubmodules=false: no command
//     recurses into a submodule, whose own configuration the agent can write
//     under .git/modules.
//   - diff.submodule=short: a diff shows a changed submodule by its commits'
//     names. The other formats read those commits, which starts a diff, or a
//     fetch of a missing commit, inside the submodule.
var hardening = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "gc.worktreePruneExpire=never",
	"-c", "submodule.recurse=false",
	"-c", "fetch.recurseSubmodules=false",
	"-c", "diff.submodule=short",
}

// form is a command Sandman runs on the host, given by its leading arguments.
type form struct {
	args []string
	// config is placed before args, after hardening.
	config []string
	// options are placed right after args. With config they stop what the
	// command would otherwise start in a submodule, in another worktree, or
	// after changing the checkout. A later option can override them, so a
	// guard test rejects the ones that do.
	options []string
	// startsNoHook reports whether the command, given the arguments after
	// args, only reads what needs no hook and no missing object, so its hook
	// names need no lookup. That keeps most of Sandman's commands to one Git
	// process. Nil means it can start a hook.
	startsNoHook func(rest []string) bool
	// refuse returns why the command must not run in the worktree a command in
	// dir works in, after the -C options in directories. It covers what no
	// option prevents. Nil means nothing stops the command.
	refuse func(ctx context.Context, dir string, directories []string) error
}

// forms lists every command Sandman runs on the host. Before adding one, show
// that it starts no Git process inside a submodule, in another worktree, or
// after it has switched branches or written files, whatever the configuration
// says and whichever files another command left in the Git directory.
// TestFormsStartNoGitProcessInASubmodule covers the first and the last.
//
//   - checkout: its report of local changes checks each populated submodule
//     by starting `git status` inside it, whatever submodule.recurse says.
//     Its report on the branch's upstream reads that commit, which can start
//     a fetch once HEAD is on the branch. -q drops both.
//   - diff and status make the same check. With --ignore-submodules=dirty, a
//     submodule checked out at another commit than the recorded one still
//     shows as changed; changes inside it do not. A submodule.<name>.ignore or
//     diff.ignoreSubmodules setting does not override the option.
//   - merge: after writing the files it starts maintenance, and its summary
//     reads their old contents, which can start a fetch. An autostash starts
//     `git status` inside each populated submodule. branch.<name>.mergeOptions
//     overrides merge.stat and merge.autoStash, but not these options. An
//     autostash that is already there is applied whatever the options say, so
//     the form is refused then.
//   - merge-tree --write-tree reads revisions and writes objects without
//     checking out files, updating the index or recursing into submodules.
//   - rm: without -f it starts `git status` inside each matching submodule.
//     The caller checks what -f no longer does.
//   - worktree add: it checks the branch out in the new worktree, whose
//     configuration can define hooks this repository's does not: an include's
//     condition can hold there, and Git copies config.worktree there, where a
//     relative include names another file. With --no-checkout it starts
//     nothing there. The caller runs the reset form in the new worktree.
//   - worktree remove: without --force it starts `git status` in the worktree.
var forms = []form{
	{args: []string{"branch"}},
	{args: []string{"checkout", "--detach"}, options: []string{"-q"}},
	{args: []string{"checkout", "-f"}, options: []string{"-q"}},
	{args: []string{"config"}, startsNoHook: always},
	{args: []string{"diff"}, options: []string{"--ignore-submodules=dirty"}},
	{args: []string{"fetch"}},
	{args: []string{"merge", "--ff-only"}, config: []string{"-c", "maintenance.auto=false"}, options: []string{"--no-stat", "--no-autostash"}, refuse: mergeAutostash},
	{args: []string{"merge-base", "--is-ancestor"}},
	{args: []string{"merge-tree", "--write-tree"}},
	{args: []string{"remote", "get-url"}, startsNoHook: always},
	{args: []string{"reset", "--hard", "--no-recurse-submodules"}},
	{args: []string{"rev-parse"}, startsNoHook: namesNoObject},
	{args: []string{"rm", "--cached"}, options: []string{"-f"}},
	{args: []string{"status", "--porcelain"}, options: []string{"--ignore-submodules=dirty"}},
	{args: []string{"symbolic-ref", "--quiet"}, startsNoHook: namesOneRef},
	{args: []string{"update-ref", "-d"}},
	{args: []string{"worktree", "add"}, options: []string{"--no-checkout"}},
	{args: []string{"worktree", "list", "--porcelain"}, startsNoHook: always},
	{args: []string{"worktree", "remove", "--force"}},
}

func always([]string) bool { return true }

// ErrMergeAutostash is the error of a fast-forward in a worktree that has a
// merge autostash, which an interrupted merge can leave behind.
var ErrMergeAutostash = errors.New("a merge autostash is left in this checkout; finish the merge, or run `git merge --quit` there to move the autostash to the stash list")

// mergeAutostash returns ErrMergeAutostash when the worktree has a merge
// autostash. Reading one ref starts no other Git process.
func mergeAutostash(ctx context.Context, dir string, directories []string) error {
	_, err := lookUp(ctx, dir, directories, "rev-parse", "--verify", "--quiet", "MERGE_AUTOSTASH")
	switch {
	case err == nil:
		return ErrMergeAutostash
	case errors.Is(err, errNotFound):
		return nil
	default:
		return fmt.Errorf("hostgit: look for a merge autostash: %w", err)
	}
}

// namesNoObject reports whether rev-parse only prints paths or resolves refs.
// Any other name, such as <ref>^{commit}, makes Git read an object. In a
// partial clone, which an agent can turn any repository into, Git fetches a
// missing object by starting `git fetch`, and that runs hooks.
func namesNoObject(rest []string) bool {
	for _, arg := range rest {
		isRef := arg == "HEAD" || strings.HasPrefix(arg, "refs/")
		if (!isRef && !strings.HasPrefix(arg, "-")) || strings.ContainsAny(arg, "^~:@") {
			return false
		}
	}
	return true
}

// namesOneRef reports whether symbolic-ref reads the ref it names. With a
// second name it writes the ref.
func namesOneRef(rest []string) bool {
	names := 0
	for _, arg := range rest {
		if !strings.HasPrefix(arg, "-") {
			names++
		}
	}
	return names == 1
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
// hook.<event>.enabled=false (Git 2.55 and later) disables all hooks of an
// event, but not once an agent sets hook.<event>.command. Command therefore
// reads the hook names configured for dir when it is called
// and disables each one with hook.<name>.enabled=false.
//
// The command it returns fails to start when args match none of the forms,
// when the form refuses the worktree, or when the hook names cannot be read.
func Command(dir string, args ...string) *exec.Cmd {
	full, err := commandArgs(context.Background(), dir, args)
	return finish(exec.Command("git", full...), dir, err)
}

// CommandContext is Command with exec.CommandContext's cancellation.
func CommandContext(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full, err := commandArgs(ctx, dir, args)
	return finish(exec.CommandContext(ctx, "git", full...), dir, err)
}

func finish(cmd *exec.Cmd, dir string, err error) *exec.Cmd {
	cmd.Dir = dir
	if err != nil && cmd.Err == nil {
		cmd.Err = err
	}
	if slices.ContainsFunc(cmd.Args, func(arg string) bool { return strings.HasPrefix(arg, "--config-env=") }) {
		cmd.Env = append(cmd.Environ(), hookDisabledEnv+"=false")
	}
	return cmd
}

// commandArgs returns the arguments of the hardened command.
func commandArgs(ctx context.Context, dir string, args []string) ([]string, error) {
	i := 0
	for ; i+1 < len(args) && args[i] == "-C"; i += 2 {
	}
	directories, command := args[:i], args[i:]
	at := slices.IndexFunc(forms, func(f form) bool {
		return len(command) >= len(f.args) && slices.Equal(command[:len(f.args)], f.args)
	})
	if at < 0 {
		return slices.Concat(hardening, args), fmt.Errorf("hostgit: `git %s` is not a command Sandman is known to run safely on the host; see forms in internal/hostgit", strings.Join(command, " "))
	}
	f := forms[at]
	rest := command[len(f.args):]
	var names []string
	var err error
	if f.startsNoHook == nil || !f.startsNoHook(rest) {
		names, err = configuredHookNames(ctx, dir, directories)
	}
	if err == nil && f.refuse != nil {
		err = f.refuse(ctx, dir, directories)
	}
	out := slices.Clone(hardening)
	for _, name := range names {
		out = append(out, "--config-env=hook."+name+".enabled="+hookDisabledEnv)
	}
	return slices.Concat(out, f.config, directories, f.args, f.options, rest), err
}

// configuredHookNames returns the names of the hooks defined in the
// configuration a command in dir reads, after the -C options in directories.
// Git itself reads it, so it follows the same includes as the command.
func configuredHookNames(ctx context.Context, dir string, directories []string) ([]string, error) {
	out, err := lookUp(ctx, dir, directories, "config", "-z", "--name-only", "--get-regexp", `^hook\..*\.(command|event)$`)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("hostgit: read the names of the configured hooks: %w", err)
	}
	var names []string
	for _, key := range strings.FieldsFunc(out, func(r rune) bool { return r == 0 }) {
		name := strings.TrimPrefix(key, "hook.")
		name = name[:strings.LastIndexByte(name, '.')]
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

var errNotFound = errors.New("not found")

// lookUp runs a Git command that only reads, where a command in dir runs after
// the -C options in directories, and returns its output. Exit status 1 is how
// Git reports that there is no such key or ref; lookUp returns errNotFound.
func lookUp(ctx context.Context, dir string, directories []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(hardening, directories, args)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", errNotFound
	}
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return string(out), nil
}
