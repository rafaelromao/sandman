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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
//     recurses into a submodule, where Git would start a process that reads
//     the submodule's own configuration, which the agent can write under
//     .git/modules. A --recurse-submodules flag would override them, so a
//     guard test rejects one in production code. Git also starts such a
//     process to check a submodule for uncommitted changes, whatever these
//     settings say; submoduleCheckOptions stops that.
var hardening = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "gc.worktreePruneExpire=never",
	"-c", "submodule.recurse=false",
	"-c", "fetch.recurseSubmodules=false",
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
// and disables each one with hook.<name>.enabled=false. When it cannot tell
// which file an include names, it cannot know the hooks defined there, so the
// command it returns fails to start with that error.
func Command(dir string, args ...string) *exec.Cmd {
	names, err := configuredHookNames(context.Background(), dir, args)
	cmd := exec.Command("git", hardenedArgs(names, args)...)
	return finish(cmd, dir, err)
}

// CommandContext is Command with exec.CommandContext's cancellation.
func CommandContext(ctx context.Context, dir string, args ...string) *exec.Cmd {
	names, err := configuredHookNames(ctx, dir, args)
	cmd := exec.CommandContext(ctx, "git", hardenedArgs(names, args)...)
	return finish(cmd, dir, err)
}

func finish(cmd *exec.Cmd, dir string, lookupErr error) *exec.Cmd {
	cmd.Dir = dir
	if lookupErr != nil && cmd.Err == nil {
		cmd.Err = lookupErr
	}
	for _, arg := range cmd.Args {
		if strings.HasPrefix(arg, "--config-env=") {
			cmd.Env = append(cmd.Environ(), hookDisabledEnv+"=false")
			break
		}
	}
	return cmd
}

// submoduleCheckOptions holds the option placed right after each subcommand
// that would otherwise check every populated submodule for uncommitted
// changes. Git makes that check by starting `git status` inside the
// submodule, whatever submodule.recurse says. That process reads the
// submodule's own configuration, which the agent can write in .git/modules or
// in an embedded repository it records in the index, and runs the hooks
// configured there, whose names hostgit never reads.
//
//   - status and the diff family: --ignore-submodules=dirty. A submodule
//     checked out at another commit than the recorded one still shows as
//     changed; changes inside it no longer do. A submodule.<name>.ignore or
//     diff.ignoreSubmodules setting does not override the option.
//   - checkout and switch: -q, because only their report of local changes
//     makes the check.
//
// A later --ignore-submodules or --no-quiet would override these, so a guard
// test rejects one in production code.
var submoduleCheckOptions = map[string]string{
	"status":     "--ignore-submodules=dirty",
	"diff":       "--ignore-submodules=dirty",
	"diff-index": "--ignore-submodules=dirty",
	"diff-files": "--ignore-submodules=dirty",
	"checkout":   "-q",
	"switch":     "-q",
}

func hardenedArgs(hookNames, args []string) []string {
	out := make([]string, 0, len(hardening)+len(hookNames)+len(args)+1)
	out = append(out, hardening...)
	for _, name := range hookNames {
		out = append(out, "--config-env=hook."+name+".enabled="+hookDisabledEnv)
	}
	i := 0
	for ; i+1 < len(args) && args[i] == "-C"; i += 2 {
	}
	if i < len(args) {
		if option, ok := submoduleCheckOptions[args[i]]; ok {
			out = append(out, args[:i+1]...)
			out = append(out, option)
			return append(out, args[i+1:]...)
		}
	}
	return append(out, args...)
}

// lookupKeys matches the keys that define a hook and the include directives.
const lookupKeys = `^(hook\..*\.(command|event)|include\.path|includeif\..*\.path)$`

// maxIncludeDepth is Git's own limit on nested includes.
const maxIncludeDepth = 10

// configuredHookNames returns the names of the hooks defined in the
// configuration the command can read: dir plus any leading -C options of
// args. It returns none for a subcommand that starts no hook, when no hook is
// defined, or when the configuration cannot be read, in which case the
// command itself reports the failure.
//
// Git reads an include file only where its condition holds, and a Git process
// the command starts can run where it holds while dir does not, such as the
// new linked worktree of `worktree add`. So the names also come from every
// file the repository's own configuration includes, whatever its condition.
// An include in the operator's global or system configuration is followed
// only as Git follows it.
func configuredHookNames(ctx context.Context, dir string, args []string) ([]string, error) {
	prefix := append([]string(nil), hardening...)
	i := 0
	for ; i+1 < len(args) && args[i] == "-C"; i += 2 {
		prefix = append(prefix, args[i], args[i+1])
	}
	if startsNoHook(args[i:]) {
		return nil, nil
	}
	lookup := &hookLookup{
		ctx:      ctx,
		dir:      dir,
		prefix:   prefix,
		seen:     map[string]bool{},
		reached:  map[string]int{},
		files:    map[string][]include{},
		expanded: map[string]string{},
	}
	lookup.follow(lookup.read(""), 1)
	return lookup.names, lookup.err
}

// hookLookup collects hook names across a command's configuration files.
type hookLookup struct {
	ctx      context.Context
	dir      string
	prefix   []string // hardening plus the command's leading -C options
	names    []string
	seen     map[string]bool
	reached  map[string]int       // the shallowest depth each include target was followed at
	files    map[string][]include // the include directives each target declares
	expanded map[string]string    // Git's expansion of each ~ and %(prefix)/ path
	base     string               // the directory relative origins are resolved against, once known
	baseErr  error
	err      error
}

// include is an include directive: the path of the file that declares it, as
// Git names that file (empty when it is not a file), and the path it names.
type include struct {
	declaring string
	path      string
}

// read records the hook names in file, or in the command's configuration when
// file is empty, and returns the include directives to follow. From the
// command's configuration these are the ones in the repository's own files;
// from a file, all of them.
func (l *hookLookup) read(file string) []include {
	query := append(append([]string(nil), l.prefix...), "config", "-z", "--show-scope", "--show-origin")
	if file != "" {
		query = append(query, "--file", file)
	}
	query = append(query, "--get-regexp", lookupKeys)
	cmd := exec.CommandContext(l.ctx, "git", query...)
	cmd.Dir = l.dir
	// A missing or unreadable file exits 1 with no entries; Git skips such an
	// include too.
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	// Each entry is scope NUL origin NUL key LF value NUL.
	fields := strings.Split(string(out), "\x00")
	var includes []include
	for j := 0; j+2 < len(fields); j += 3 {
		scope, origin := fields[j], fields[j+1]
		key, value, _ := strings.Cut(fields[j+2], "\n")
		if name, ok := hookName(key); ok {
			if !l.seen[name] {
				l.seen[name] = true
				l.names = append(l.names, name)
			}
			continue
		}
		switch {
		case file != "":
			includes = append(includes, include{declaring: file, path: value})
		case scope == "local" || scope == "worktree":
			declaring, isFile := strings.CutPrefix(origin, "file:")
			if !isFile {
				declaring = ""
			}
			includes = append(includes, include{declaring: declaring, path: value})
		}
	}
	return includes
}

// follow reads each include target down to Git's depth limit. A target first
// reached deep is followed again when reached at a shallower depth, where
// Git can follow more of what it includes.
func (l *hookLookup) follow(includes []include, depth int) {
	if depth > maxIncludeDepth {
		return
	}
	for _, inc := range includes {
		if l.err != nil {
			return
		}
		target, err := l.resolve(inc)
		if err != nil {
			l.err = err
			return
		}
		if target == "" {
			continue
		}
		if at, ok := l.reached[target]; ok && at <= depth {
			continue
		}
		l.reached[target] = depth
		nested, ok := l.files[target]
		if !ok {
			nested = l.read(target)
			l.files[target] = nested
		}
		l.follow(nested, depth+1)
	}
}

// resolve returns the path Git opens for an include directive, spelled as Git
// builds it in handle_path_include and absolute. Git never cleans that path:
// the system follows each symbolic link before a "..", so a cleaned path can
// name another file. Git expands %(prefix)/, ~ and ~user, takes any other
// path literally, :(optional) included, and appends a relative path to the
// declaring file's directory.
//
// It returns "" for a path Git cannot open, because Git cannot expand it or
// a relative path comes from no file. Git then refuses the configuration or
// skips the include, and reads no hook from it. It returns an error only when
// it cannot tell which file a relative path names.
func (l *hookLookup) resolve(inc include) (string, error) {
	path := inc.path
	if strings.HasPrefix(path, "~") || strings.HasPrefix(path, "%(prefix)/") {
		path = l.expand(path)
	}
	if path == "" {
		return "", nil
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	declaring := inc.declaring
	if declaring == "" {
		return "", nil
	}
	if !filepath.IsAbs(declaring) {
		base, err := l.originBase()
		if err != nil {
			return "", fmt.Errorf("hostgit: cannot tell which file the include %q in %s names, so the hooks it may define cannot be disabled: %w", inc.path, declaring, err)
		}
		declaring = base + "/" + declaring
	}
	return declaring[:strings.LastIndexAny(declaring, "/"+string(filepath.Separator))+1] + path, nil
}

// expand returns Git's own expansion of a path that starts with ~ or
// %(prefix)/, so the home directory and Git's installation prefix are the
// ones Git uses. It returns "" when Git cannot expand it.
func (l *hookLookup) expand(path string) string {
	if expanded, ok := l.expanded[path]; ok {
		return expanded
	}
	cmd := exec.CommandContext(l.ctx, "git", "config", "-z", "--file", os.DevNull, "--type=path", "--default", path, "--get", "sandman.include")
	cmd.Dir = l.dir
	out, err := cmd.Output()
	expanded := ""
	if err == nil {
		expanded = strings.TrimSuffix(string(out), "\x00")
	}
	l.expanded[path] = expanded
	return expanded
}

// originBase returns the absolute directory a relative origin is relative to:
// where Git runs once it has found the repository, the working tree's top
// level or else the Git directory. Like the include paths, it is not cleaned.
func (l *hookLookup) originBase() (string, error) {
	if l.base == "" && l.baseErr == nil {
		l.base, l.baseErr = l.findOriginBase()
	}
	return l.base, l.baseErr
}

func (l *hookLookup) findOriginBase() (string, error) {
	effective := l.dir
	if !filepath.IsAbs(effective) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		effective = joinDir(wd, effective)
	}
	for j := len(hardening); j+1 < len(l.prefix); j += 2 {
		effective = joinDir(effective, l.prefix[j+1])
	}
	query := append(append([]string(nil), l.prefix...), "rev-parse", "--is-inside-work-tree", "--show-cdup", "--absolute-git-dir")
	cmd := exec.CommandContext(l.ctx, "git", query...)
	cmd.Dir = l.dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(out), "\n")
	switch {
	case len(lines) > 1 && lines[0] == "true":
		return effective + "/" + lines[1], nil
	case len(lines) > 1 && lines[0] == "false" && filepath.IsAbs(lines[1]):
		return lines[1], nil
	}
	return "", fmt.Errorf("unexpected git rev-parse output %q", out)
}

// joinDir returns the directory `cd next` reaches from dir, without cleaning
// it. Git leaves the directory unchanged for an empty -C.
func joinDir(dir, next string) string {
	switch {
	case next == "":
		return dir
	case filepath.IsAbs(next):
		return next
	}
	return dir + "/" + next
}

// hookName returns the hook a hook.<name>.command or hook.<name>.event key
// defines.
func hookName(key string) (string, bool) {
	name, ok := strings.CutPrefix(key, "hook.")
	if !ok {
		return "", false
	}
	if trimmed, ok := strings.CutSuffix(name, ".command"); ok {
		return trimmed, true
	}
	if trimmed, ok := strings.CutSuffix(name, ".event"); ok {
		return trimmed, true
	}
	return "", false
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
