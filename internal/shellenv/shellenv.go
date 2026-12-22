// Package shellenv prepares environment values and arguments for commands that
// run through `sh -c`.
//
// Forward hands environment values to a command without writing them into it,
// so they do not show up in process listings. Every env-map key is checked
// against POSIX shell-variable naming rules (^[A-Za-z_][A-Za-z0-9_]*$); bad
// keys are surfaced as a typed *InvalidKeyError listing every rejection so
// callers can refuse the whole batch instead of silently dropping dangerous
// entries. Quote renders a command argument that is no secret.
package shellenv

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

var validKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateKey reports whether key is a safe shell environment variable name.
// Allowed: ASCII letters, digits, and underscores, starting with a letter or
// underscore.
func ValidateKey(key string) error {
	if !validKeyPattern.MatchString(key) {
		return &InvalidKeyError{Keys: []string{key}}
	}
	return nil
}

// ValidateKeys checks every key of env and reports all rejected ones in a
// single *InvalidKeyError.
func ValidateKeys(env map[string]string) error {
	var bad []string
	for k := range env {
		if !validKeyPattern.MatchString(k) {
			bad = append(bad, k)
		}
	}
	if len(bad) > 0 {
		return &InvalidKeyError{Keys: bad}
	}
	return nil
}

// helperPrefix starts the name of every variable Forward hands a value over in.
const helperPrefix = "SANDMAN_AGENT_ENV_"

// Forward returns a shell command string that exports every entry in env and
// then runs cmd, without holding any of the values: it reads each one from a
// helper variable. environ holds those helpers as NAME=value entries for the
// environment of the process that runs the command, and only their names may
// appear on a command line. When env is empty, cmd is returned unchanged with
// no helpers. If any key fails validation, Forward returns no command and a
// *InvalidKeyError listing every rejected key.
//
// Helpers are used, instead of setting each entry under its own name, so that
// the export comes last: a login profile, a container image or the shell's own
// startup (PWD, IFS) cannot replace an entry, and an entry such as HOME or
// PATH does not affect the programs that only pass it on. The command removes
// the helpers before cmd runs. A helper that was lost on the way stops the
// shell with an error that names it, so cmd never runs with a silently empty
// value.
func Forward(env map[string]string, cmd string) (command string, environ []string, err error) {
	if len(env) == 0 {
		return cmd, nil, nil
	}
	if err := ValidateKeys(env); err != nil {
		return "", nil, err
	}
	keys := slices.Sorted(maps.Keys(env))
	// A helper must not have the name of an entry, or one would replace the
	// other.
	prefix := helperPrefix
	for slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, prefix) }) {
		prefix += "_"
	}
	var exports, unset strings.Builder
	unset.WriteString("unset")
	for _, k := range keys {
		helper := prefix + k
		exports.WriteString("export " + k + `="${` + helper + `?}"; `)
		unset.WriteString(" " + helper)
		environ = append(environ, helper+"="+env[k])
	}
	return exports.String() + unset.String() + "; " + cmd, environ, nil
}

// Quote always emits value as a single-quoted shell token, using the
// `'\”` idiom to escape embedded single quotes. Use it when constructing
// shell command arguments that must be quoted regardless of the
// value's contents (for example, a branch name interpolated into a
// `git` invocation). For environment values, use Forward.
func Quote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

// InvalidKeyError is returned when one or more env-map keys fail validation.
// Keys lists every rejected key in unspecified order.
type InvalidKeyError struct {
	Keys []string
}

func (e *InvalidKeyError) Error() string {
	return "shellenv: invalid env key(s): " + strings.Join(e.Keys, ", ")
}
