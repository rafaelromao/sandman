package sandbox

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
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
func TestExecWithEnv_KeepsTheValueOffEveryCommandLine(t *testing.T) {
	forEachEnvSandbox(t, func(t *testing.T, newSandbox func(*testing.T) envSandbox) {
		argsFile := recordingShell(t, "")
		sb := newSandbox(t)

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
	})
}

// fakeRuntimeCLI stands in for `docker exec`: it records its arguments and its
// own environment, and starts the program with nothing but the container's
// environment and the variables it was given by name.
const fakeRuntimeCLI = `#!/bin/sh
for a in "$@"; do printf '%s\n' "$a"; done > "$FAKE_RUNTIME_LOG/runtime.args"
/usr/bin/env -0 > "$FAKE_RUNTIME_LOG/runtime.env"
shift 2
names=
while [ "$1" = --env ]; do names="$names $2"; shift 2; done
shift 3
for name in $names; do
  eval "value=\$$name"
  set -- "$name=$value" "$@"
done
exec /usr/bin/env -i PATH="$FAKE_CONTAINER_PATH" HOME=/container/home DEMO_INHERITED=image DEMO_SPACES=image "$@"
`

// fakeRuntimeContainer returns a container sandbox whose runtime is
// fakeRuntimeCLI, and the folder that CLI records into. The container finds
// its programs on the PATH of the moment, recording shell included.
func fakeRuntimeContainer(t *testing.T, newSandbox func(Sandbox, Container, string, string) *ContainerSandbox) (*ContainerSandbox, string) {
	t.Helper()
	logDir, binDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(fakeRuntimeCLI), 0o755); err != nil {
		t.Fatalf("write fake runtime: %v", err)
	}
	t.Setenv("FAKE_RUNTIME_LOG", logDir)
	t.Setenv("FAKE_CONTAINER_PATH", os.Getenv("PATH"))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	wt := argvWorktree(t)
	sb := newSandbox(wt, &fakeContainer{id: "ctr-42"}, "docker", wt.RepoPath())
	sb.pgidDir = t.TempDir()
	return sb, logDir
}

type envSandbox interface {
	Sandbox
	EnvExecutor
}

// envSandboxKinds builds every kind of sandbox an agent can run in.
var envSandboxKinds = map[string]func(*testing.T) envSandbox{
	"worktree": func(t *testing.T) envSandbox { return argvWorktree(t) },
	"container": func(t *testing.T) envSandbox {
		sb, _ := fakeRuntimeContainer(t, NewContainerSandbox)
		return sb
	},
	"shared container": func(t *testing.T) envSandbox {
		sb, _ := fakeRuntimeContainer(t, NewSharedContainerSandbox)
		return sb
	},
}

func forEachEnvSandbox(t *testing.T, run func(t *testing.T, newSandbox func(*testing.T) envSandbox)) {
	for name, newSandbox := range envSandboxKinds {
		t.Run(name, func(t *testing.T) { run(t, newSandbox) })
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
			t.Fatal("an entry of the environment dump is not NAME=value")
		}
		env[name] = value
	}
	return env
}

// assertSameEnv compares the environment a command got from ExecWithEnv with
// the one the export prefix gives it, and with the entries it was asked for.
// Only those entries are invented: a worktree command also inherits the
// environment of whoever runs the tests, so other values are never printed.
func assertSameEnv(t *testing.T, got, prefixed, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %q, want %q", name, got[name], value)
		}
	}
	for name, value := range prefixed {
		if gotValue, ok := got[name]; !ok || gotValue != value {
			t.Errorf("%s (set: %v) does not have the value it has with the export prefix", name, ok)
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
func TestExecWithEnv_GivesTheEnvironmentOfAnExportPrefix(t *testing.T) {
	forEachEnvSandbox(t, testExecWithEnvEnvironment)
}

func testExecWithEnvEnvironment(t *testing.T, newSandbox func(*testing.T) envSandbox) {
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
			sb := newSandbox(t)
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
func TestExecWithEnv_FindsTheCommandOnAConfiguredPath(t *testing.T) {
	forEachEnvSandbox(t, func(t *testing.T, newSandbox func(*testing.T) envSandbox) {
		tools := t.TempDir()
		if err := os.WriteFile(filepath.Join(tools, "demo-agent"), []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := newSandbox(t).ExecWithEnv(t.Context(), "demo-agent", map[string]string{"PATH": tools}, &out, io.Discard, nil); err != nil {
			t.Fatalf("ExecWithEnv: %v", err)
		}
		if out.String() != "ran\n" {
			t.Errorf("output = %q, want the command found on the configured PATH", out.String())
		}
	})
}

// When something on the way drops the environment, the command must not run
// with empty values, and the error must not show them.
func TestExecWithEnv_StopsWhenAValueIsLost(t *testing.T) {
	forEachEnvSandbox(t, func(t *testing.T, newSandbox func(*testing.T) envSandbox) {
		recordingShell(t, `exec /usr/bin/env -i PATH=/usr/bin:/bin /bin/sh "$@"`)

		const value = "invented-token"
		var out, stderr bytes.Buffer
		err := newSandbox(t).ExecWithEnv(t.Context(), "echo ran", map[string]string{"DEMO_TOKEN": value}, &out, &stderr, nil)

		if err == nil || out.Len() != 0 {
			t.Fatalf("err = %v, output = %q, want the command not to run", err, out.String())
		}
		if !strings.Contains(stderr.String(), "DEMO_TOKEN") {
			t.Errorf("stderr = %q, want it to name DEMO_TOKEN", stderr.String())
		}
		if strings.Contains(stderr.String()+err.Error(), value) {
			t.Errorf("the value is shown: err = %v, stderr = %q", err, stderr.String())
		}
	})
}

// Invalid names are refused together, before anything starts.
func TestExecWithEnv_RefusesInvalidNames(t *testing.T) {
	forEachEnvSandbox(t, func(t *testing.T, newSandbox func(*testing.T) envSandbox) {
		argsFile := recordingShell(t, "")
		started := false

		err := newSandbox(t).ExecWithEnv(t.Context(), "true", map[string]string{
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
	})
}

func TestExecWithEnv_ReportsTheStartOnce(t *testing.T) {
	forEachEnvSandbox(t, func(t *testing.T, newSandbox func(*testing.T) envSandbox) {
		starts := 0
		err := newSandbox(t).ExecWithEnv(t.Context(), "true", map[string]string{"DEMO": "x"}, io.Discard, io.Discard, func() { starts++ })
		if err != nil || starts != 1 {
			t.Errorf("err = %v, start callbacks = %d, want one", err, starts)
		}
	})
}

// The runtime gets the names of helpers, never a value or a configured name's
// value under its own name, and the configured HOME and PATH are the agent's:
// the runtime CLI on the host keeps its own.
func TestContainerSandbox_ExecWithEnv_PassesValuesToTheRuntimeByNameOnly(t *testing.T) {
	sb, logDir := fakeRuntimeContainer(t, NewSharedContainerSandbox)
	hostHome, hostPath := os.Getenv("HOME"), os.Getenv("PATH")
	env := map[string]string{"DEMO_TOKEN": "invented-token", "HOME": "/configured/home", "PATH": "/configured/tools"}

	if err := sb.ExecWithEnv(t.Context(), "true", env, io.Discard, io.Discard, nil); err != nil {
		t.Fatalf("ExecWithEnv: %v", err)
	}

	args := argvReadFile(t, filepath.Join(logDir, "runtime.args"))
	for name, value := range env {
		if strings.Contains(args, value) {
			t.Errorf("the runtime arguments show the value of %s: %q", name, args)
		}
		if !strings.Contains(args, "\n--env\nSANDMAN_AGENT_ENV_"+name+"\n") {
			t.Errorf("runtime arguments = %q, want a helper for %s passed by name", args, name)
		}
	}
	cliEnv := parseEnvDump(t, argvReadFile(t, filepath.Join(logDir, "runtime.env")))
	if cliEnv["HOME"] != hostHome || cliEnv["PATH"] != hostPath {
		t.Errorf("the runtime CLI did not keep the host's HOME (kept: %v) and PATH (kept: %v)", cliEnv["HOME"] == hostHome, cliEnv["PATH"] == hostPath)
	}

	if err := sb.Exec(t.Context(), "true", io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if args := argvReadFile(t, filepath.Join(logDir, "runtime.args")); strings.Contains(args, "--env") {
		t.Errorf("runtime arguments without values = %q, want no --env", args)
	}
}

// The same comparison in a real container whose `sh` is a login shell and
// whose profile resets PATH and configured names. The dumps go through the
// mounted repository, because the terminal of `exec -t` rewrites line ends.
func TestContainerSandbox_ExecWithEnv_Integration(t *testing.T) {
	if !podmanAvailable(t) {
		return
	}
	dir := t.TempDir()
	c, err := NewContainerRuntime("podman").Start(t.Context(), DefaultContainerImage, dir, StartOptions{})
	if err != nil {
		t.Fatalf("start container: %v", err)
	}
	defer c.Stop()
	waitForContainer(t, c.ID())
	const loginShell = `
printf 'export PATH="/usr/local/bin:/usr/bin:/bin" DEMO_SPACES=profile DEMO_EMPTY=profile DEMO_PROFILE=profile\n' > /etc/profile
printf '#!/bin/sh\nexec /bin/sh -l "$@"\n' > /usr/local/bin/sh
chmod +x /usr/local/bin/sh`
	if out, err := exec.Command("podman", "exec", c.ID(), "/bin/sh", "-c", loginShell).CombinedOutput(); err != nil {
		t.Fatalf("install the login shell: %v\n%s", err, out)
	}
	sb := NewSharedContainerSandbox(&fakeWorktreeForContainer{workDir: dir}, c, "podman", dir)
	env := awkwardEnv()
	env["DEMO_TOKEN"] = "invented-token"
	// Podman sends arguments and environments as JSON, which holds no bytes
	// outside UTF-8.
	env["DEMO_BYTES"] = "ação"

	dumpTo := func(name string) string { return "/usr/bin/env -0 > /workspace/" + name }
	if err := sb.ExecWithEnv(t.Context(), "cat /proc/[0-9]*/cmdline > /workspace/cmdlines; "+dumpTo("got"), env, io.Discard, io.Discard, nil); err != nil {
		t.Fatalf("ExecWithEnv: %v", err)
	}
	runtimeArgs := strings.Join(sb.cmd.Args, "\n")
	if err := sb.Exec(t.Context(), exportPrefix(env, dumpTo("prefixed")), io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	prefixed := parseEnvDump(t, argvReadFile(t, filepath.Join(dir, "prefixed")))
	if prefixed["DEMO_PROFILE"] != "profile" {
		t.Fatal("the shell in the container did not load the profile")
	}
	assertSameEnv(t, parseEnvDump(t, argvReadFile(t, filepath.Join(dir, "got"))), prefixed, env)
	cmdlines := argvReadFile(t, filepath.Join(dir, "cmdlines"))
	if !strings.Contains(cmdlines, "DEMO_TOKEN") {
		t.Fatalf("command lines in the container = %q, want the one that names DEMO_TOKEN", cmdlines)
	}
	if strings.Contains(cmdlines+runtimeArgs, "invented-token") {
		t.Errorf("a command line shows the value\nin the container: %q\nof the runtime: %q", cmdlines, runtimeArgs)
	}
}

// Every sandbox kind takes environment values. A type that only wraps the
// Sandbox interface does not inherit the capability.
func TestEnvExecutor_IsOfferedByTheSandboxKindsOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		sb   Sandbox
		want bool
	}{
		{"worktree sandbox", NewWorktreeSandbox(t.TempDir(), t.TempDir(), "b", "main"), true},
		{"container sandbox", NewContainerSandbox(&fakeWorktreeForContainer{}, &fakeContainer{id: "c"}, "docker", t.TempDir()), true},
		{"shared container sandbox", NewSharedContainerSandbox(&fakeWorktreeForContainer{}, &fakeContainer{id: "c"}, "docker", t.TempDir()), true},
		{"repository host sandbox", NewRepositoryHostSandbox(t.TempDir(), filepath.Join(t.TempDir(), "prompt.md")), true},
		{"sandbox behind a wrapper", struct{ Sandbox }{NewWorktreeSandbox(t.TempDir(), t.TempDir(), "b", "main")}, false},
		{"test double without the capability", &fakeWorktreeForContainer{}, false},
	} {
		if _, got := tc.sb.(EnvExecutor); got != tc.want {
			t.Errorf("%s offers EnvExecutor = %v, want %v", tc.name, got, tc.want)
		}
	}
}
