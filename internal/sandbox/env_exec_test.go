package sandbox

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/shellenv"
)

// recordingShell puts an `sh` first on PATH that appends its arguments to the
// returned file, runs profile the way a login shell reads /etc/profile, and
// then becomes the real shell. The sandboxes start every shell by name, so
// the file holds the arguments of each one.
func recordingShell(t *testing.T, profile string) string {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "sh.args")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\"; done >> " + shellenv.Quote(argsFile) + "\n" +
		profile + "\n" +
		"exec /bin/sh \"$@\"\n"
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("create shell dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "sh"), []byte(script), 0o755); err != nil {
		t.Fatalf("write recording shell: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

// An environment value reaches the command, and no process on the way to it
// carries the value as an argument.
func TestWorktreeSandbox_ExecWithEnv_KeepsTheValueOffEveryCommandLine(t *testing.T) {
	argsFile := recordingShell(t, "")
	sb := argvWorktree(t)

	const value = "invented-token"
	var out bytes.Buffer
	err := sb.ExecWithEnv(t.Context(), `printf '%s' "$DEMO_TOKEN"`, map[string]string{"DEMO_TOKEN": value}, &out, io.Discard, nil)
	if err != nil {
		t.Fatalf("ExecWithEnv: %v", err)
	}

	if out.String() != value {
		t.Errorf("the command sees DEMO_TOKEN = %q, want %q", out.String(), value)
	}
	args := argvReadFile(t, argsFile)
	if !strings.Contains(args, "DEMO_TOKEN") {
		t.Fatalf("recorded shell arguments = %q, want the command that names DEMO_TOKEN", args)
	}
	if strings.Contains(args, value) {
		t.Errorf("a shell was started with the value as an argument: %q", args)
	}
}

// awkwardEnv holds invented values that are easy to damage on the way.
func awkwardEnv() map[string]string {
	return map[string]string{
		"DEMO_SPACES":   "  two  words  ",
		"DEMO_QUOTES":   `it's "quoted" and \ escaped \n`,
		"DEMO_SHELL":    "$HOME `id` $(id) ${X?} ; & | > * ? [a] ~ {a,b} # !",
		"DEMO_NEWLINES": "\nfirst\n\nlast\n\n",
		"DEMO_CONTROL":  "a\x01b\x7fc\td\re",
		"DEMO_BYTES":    "a\xffb\xfe ação",
		"DEMO_EQUALS":   "=a=b=",
		"DEMO_EMPTY":    "",
		"PATH":          "/configured tools:/usr/bin:/bin",
		"HOME":          "/configured/home",
		"PWD":           "/configured/pwd",
		"IFS":           "xy",
		"LC_ALL":        "C",
	}
}

// exportPrefix writes env into a command, which is what an agent launch did
// before its values were kept off command lines.
func exportPrefix(env map[string]string, command string) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(env)) {
		b.WriteString("export " + name + "=" + shellenv.Quote(env[name]) + "; ")
	}
	return b.String() + command
}

// parseEnvDump reads the output of `env -0`.
func parseEnvDump(t *testing.T, dump string) map[string]string {
	t.Helper()
	env := map[string]string{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(dump, "\x00"), "\x00") {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("environment dump holds %q, want NAME=value entries", entry)
		}
		env[name] = value
	}
	return env
}

// assertSameEnv compares the environment a command got from ExecWithEnv with
// the one the export prefix gives it, and with the entries it was asked for.
func assertSameEnv(t *testing.T, got, prefixed, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %q, want %q", name, got[name], value)
		}
	}
	for name, value := range prefixed {
		if gotValue, ok := got[name]; !ok || gotValue != value {
			t.Errorf("%s = %q (set: %v), want %q as with the export prefix", name, gotValue, ok, value)
		}
	}
	for name := range got {
		if _, ok := prefixed[name]; !ok {
			t.Errorf("%s is set, but not with the export prefix", name)
		}
	}
}

// The command gets exactly the environment that writing the values into it
// gives, whatever the values hold and whatever the shells set themselves.
func TestWorktreeSandbox_ExecWithEnv_GivesTheEnvironmentOfAnExportPrefix(t *testing.T) {
	for name, tc := range map[string]struct {
		profile string
		env     map[string]string
	}{
		"awkward values": {env: awkwardEnv()},
		"login profile that sets the same names": {
			// The PATH keeps this shell first, so the inner shell loads the
			// profile too.
			profile: `export PATH="${0%/*}:/usr/bin:/bin" DEMO_SPACES=profile DEMO_EMPTY=profile DEMO_INHERITED=profile`,
			env:     awkwardEnv(),
		},
		"names that look like the helpers": {env: map[string]string{
			"TOKEN":                                   "one",
			"SANDMAN_AGENT_ENV_TOKEN":                 "two",
			"SANDMAN_AGENT_ENV__TOKEN":                "three",
			"SANDMAN_AGENT_ENV_":                      "four",
			"SANDMAN_AGENT_ENV_SANDMAN_AGENT_ENV_TOK": "five",
		}},
		"no values": {},
	} {
		t.Run(name, func(t *testing.T) {
			recordingShell(t, tc.profile)
			t.Setenv("DEMO_INHERITED", "inherited")
			t.Setenv("DEMO_SPACES", "inherited")
			sb := argvWorktree(t)
			const dump = "/usr/bin/env -0"

			var got, prefixed bytes.Buffer
			if err := sb.ExecWithEnv(t.Context(), dump, tc.env, &got, io.Discard, nil); err != nil {
				t.Fatalf("ExecWithEnv: %v", err)
			}
			if err := sb.Exec(t.Context(), exportPrefix(tc.env, dump), &prefixed, io.Discard); err != nil {
				t.Fatalf("Exec: %v", err)
			}

			assertSameEnv(t, parseEnvDump(t, got.String()), parseEnvDump(t, prefixed.String()), tc.env)
		})
	}
}

// A worktree reached through a symbolic link keeps that path as its PWD.
func TestWorktreeSandbox_ExecWithEnv_KeepsTheWorktreePathAsPWD(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(argvWorktree(t).RepoPath(), link); err != nil {
		t.Fatal(err)
	}
	sb := NewWorktreeSandbox(link, filepath.Join(link, ".sandman", "worktrees"), "42-argv", "main")

	var out bytes.Buffer
	if err := sb.ExecWithEnv(t.Context(), "/usr/bin/env -0", map[string]string{"DEMO": "x"}, &out, io.Discard, nil); err != nil {
		t.Fatalf("ExecWithEnv: %v", err)
	}
	if got := parseEnvDump(t, out.String())["PWD"]; got != sb.WorkDir() {
		t.Errorf("PWD = %q, want the worktree path %q", got, sb.WorkDir())
	}
}

// A configured PATH finds the command, and only the command: the shells that
// lead to it are found on the inherited PATH.
func TestWorktreeSandbox_ExecWithEnv_FindsTheCommandOnAConfiguredPath(t *testing.T) {
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "demo-agent"), []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := argvWorktree(t).ExecWithEnv(t.Context(), "demo-agent", map[string]string{"PATH": tools}, &out, io.Discard, nil); err != nil {
		t.Fatalf("ExecWithEnv: %v", err)
	}
	if out.String() != "ran\n" {
		t.Errorf("output = %q, want the command found on the configured PATH", out.String())
	}
}

// When something on the way drops the environment, the command must not run
// with empty values, and the error must not show them.
func TestWorktreeSandbox_ExecWithEnv_StopsWhenAValueIsLost(t *testing.T) {
	recordingShell(t, `exec /usr/bin/env -i PATH=/usr/bin:/bin /bin/sh "$@"`)

	const value = "invented-token"
	var out, stderr bytes.Buffer
	err := argvWorktree(t).ExecWithEnv(t.Context(), "echo ran", map[string]string{"DEMO_TOKEN": value}, &out, &stderr, nil)

	if err == nil || out.Len() != 0 {
		t.Fatalf("err = %v, output = %q, want the command not to run", err, out.String())
	}
	if !strings.Contains(stderr.String(), "DEMO_TOKEN") {
		t.Errorf("stderr = %q, want it to name DEMO_TOKEN", stderr.String())
	}
	if strings.Contains(stderr.String()+err.Error(), value) {
		t.Errorf("the value is shown: err = %v, stderr = %q", err, stderr.String())
	}
}

// Invalid names are refused together, before anything starts.
func TestWorktreeSandbox_ExecWithEnv_RefusesInvalidNames(t *testing.T) {
	argsFile := recordingShell(t, "")
	started := false

	err := argvWorktree(t).ExecWithEnv(t.Context(), "true", map[string]string{
		"GOOD": "invented-token", "1BAD": "invented-token", "ALSO; BAD": "invented-token",
	}, io.Discard, io.Discard, func() { started = true })

	var invalid *shellenv.InvalidKeyError
	if !errors.Is(err, ErrExecNotStarted) || !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want ErrExecNotStarted with a *shellenv.InvalidKeyError", err)
	}
	slices.Sort(invalid.Keys)
	if want := []string{"1BAD", "ALSO; BAD"}; !slices.Equal(invalid.Keys, want) {
		t.Errorf("rejected names = %q, want %q", invalid.Keys, want)
	}
	if strings.Contains(err.Error(), "invented-token") {
		t.Errorf("the error shows a value: %v", err)
	}
	if _, statErr := os.Stat(argsFile); started || !os.IsNotExist(statErr) {
		t.Errorf("a process was started (callback: %v, stat: %v)", started, statErr)
	}
}

func TestWorktreeSandbox_ExecWithEnv_ReportsTheStartOnce(t *testing.T) {
	starts := 0
	err := argvWorktree(t).ExecWithEnv(t.Context(), "true", map[string]string{"DEMO": "x"}, io.Discard, io.Discard, func() { starts++ })
	if err != nil || starts != 1 {
		t.Errorf("err = %v, start callbacks = %d, want one", err, starts)
	}
}
