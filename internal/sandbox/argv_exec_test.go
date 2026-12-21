package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// argvFakes owns the PATH of an ExecArgv test, so the test can tell which
// programs were started on the host. `prog` records how it was started, `sh`
// leaves a marker if anything starts a shell by name, and `docker` stands in
// for the container runtime. Tests that use it change the process environment
// and must not run in parallel.
type argvFakes struct {
	t      *testing.T
	logDir string
}

const (
	argvFakeProg = `#!/bin/sh
{ printf '%s' "$PWD"; for a in "$@"; do printf '\037%s' "$a"; done; printf '\n'; } >> "$SANDMAN_ARGV_FAKE_LOG/prog.calls"
printf '%s\n%s\n' "$PATH" "$SANDMAN_GIT_GUARD_DIR" > "$SANDMAN_ARGV_FAKE_LOG/prog.env"
if [ -n "$SANDMAN_ARGV_FAKE_FAIL" ]; then
  printf 'FAIL from prog\n'
  exit 3
fi
printf 'ok from prog\n'
`
	argvFakeShell = `#!/bin/sh
: > "$SANDMAN_ARGV_FAKE_LOG/sh.started"
`
	// argvFakeRuntime records its arguments and what the worktree's .git
	// pointer held while the command "ran in the container".
	argvFakeRuntime = `#!/bin/sh
{ for a in "$@"; do printf '%s\037' "$a"; done; printf '\n'; } >> "$SANDMAN_ARGV_FAKE_LOG/runtime.calls"
while IFS= read -r line; do printf '%s\n' "$line"; done < "$SANDMAN_ARGV_FAKE_GITFILE" > "$SANDMAN_ARGV_FAKE_LOG/runtime.gitfile"
if [ -n "$SANDMAN_ARGV_FAKE_FAIL" ]; then
  printf 'FAIL from the container\n'
  exit 3
fi
printf 'ok from the container\n'
`
)

func newArgvFakes(t *testing.T) *argvFakes {
	t.Helper()
	binDir, logDir := t.TempDir(), t.TempDir()
	for name, script := range map[string]string{"prog": argvFakeProg, "sh": argvFakeShell, "docker": argvFakeRuntime} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", binDir)
	t.Setenv("SANDMAN_ARGV_FAKE_LOG", logDir)
	return &argvFakes{t: t, logDir: logDir}
}

// read returns the lines of one of the fakes' records, or nil when the fake
// never ran.
func (f *argvFakes) read(name string) []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.logDir, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read %s: %v", name, err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (f *argvFakes) shellStarted() bool {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.logDir, "sh.started"))
	return err == nil
}

// argvWorktree returns a WorktreeSandbox whose worktree directory exists on
// disk. It is never started: ExecArgv only needs the directory.
func argvWorktree(t *testing.T) *WorktreeSandbox {
	t.Helper()
	// The container .git pointer is rewritten by comparing absolute paths, so
	// the repository path must not go through a symlink.
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve repository path: %v", err)
	}
	s := NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-argv", "main")
	if err := os.MkdirAll(s.WorkDir(), 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	return s
}

// argvContainer returns a ContainerSandbox over argvWorktree, reached through
// runtime, with the worktree's host-addressed .git pointer and its path.
func argvContainer(t *testing.T, runtime string) (sb *ContainerSandbox, gitFile, hostPointer string) {
	t.Helper()
	wt := argvWorktree(t)
	gitFile = filepath.Join(wt.WorkDir(), ".git")
	hostPointer = "gitdir: " + filepath.Join(wt.RepoPath(), ".git", "worktrees", "42-argv") + "\n"
	if err := os.WriteFile(gitFile, []byte(hostPointer), 0o644); err != nil {
		t.Fatalf("write .git pointer: %v", err)
	}
	t.Setenv("SANDMAN_ARGV_FAKE_GITFILE", gitFile)
	return NewSharedContainerSandbox(wt, &fakeContainer{id: "ctr-42"}, runtime, wt.RepoPath()), gitFile, hostPointer
}

func argvReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// argvShellWords returns the words a real shell reads command as.
func argvShellWords(t *testing.T, command string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "set -- "+command+"\nprintf '%s\\037' \"$@\"")
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh could not read %q: %v", command, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x1f"), "\x1f")
}

// awkwardArgv holds arguments a shell would change if it ever read them.
var awkwardArgv = []string{"prog", "a b", "it's", "$HOME", "x;y", "`id`", "*"}

func TestWorktreeSandboxExecArgv_StartsTheProgramItself(t *testing.T) {
	fakes := newArgvFakes(t)
	s := argvWorktree(t)

	var out bytes.Buffer
	if err := s.ExecArgv(t.Context(), awkwardArgv, &out, &out); err != nil {
		t.Fatalf("ExecArgv: %v (output %q)", err, out.String())
	}

	want := strings.Join(append([]string{s.WorkDir()}, awkwardArgv[1:]...), "\x1f")
	if got := fakes.read("prog.calls"); !reflect.DeepEqual(got, []string{want}) {
		t.Errorf("program invocations = %q, want one in the worktree with the arguments as given: %q", got, want)
	}
	if fakes.shellStarted() {
		t.Error("a shell was started to run the argument vector")
	}
	if !strings.Contains(out.String(), "ok from prog") {
		t.Errorf("output = %q, want the program's output", out.String())
	}
}

// The program runs behind the agent Git guard, like everything else that
// executes in the worktree.
func TestWorktreeSandboxExecArgv_KeepsTheGitGuardFirstOnPath(t *testing.T) {
	fakes := newArgvFakes(t)
	s := argvWorktree(t)

	if err := s.ExecArgv(t.Context(), []string{"prog"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("ExecArgv: %v", err)
	}

	guardDir := filepath.Join(s.RepoPath(), ".sandman", "agent-bin")
	env := fakes.read("prog.env")
	if len(env) != 2 || !strings.HasPrefix(env[0], guardDir+string(os.PathListSeparator)) || env[1] != guardDir {
		t.Errorf("program environment (PATH, SANDMAN_GIT_GUARD_DIR) = %q, want the Git guard %q first on PATH", env, guardDir)
	}
	if _, err := os.Stat(filepath.Join(guardDir, "git")); err != nil {
		t.Errorf("Git guard not installed: %v", err)
	}
}

func TestWorktreeSandboxExecArgv_NonZeroExitIsAnError(t *testing.T) {
	newArgvFakes(t)
	t.Setenv("SANDMAN_ARGV_FAKE_FAIL", "1")
	s := argvWorktree(t)

	var out bytes.Buffer
	err := s.ExecArgv(t.Context(), []string{"prog"}, &out, &out)

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("err = %v, want the program's exit status 3", err)
	}
	if errors.Is(err, ErrExecNotStarted) {
		t.Errorf("err = %v, want a started program", err)
	}
	if !strings.Contains(out.String(), "FAIL from prog") {
		t.Errorf("output = %q, want the program's output", out.String())
	}
}

func TestWorktreeSandboxExecArgv_StartsNothingWithoutAPlaceOrAProgram(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		s    func(*testing.T) *WorktreeSandbox
		ctx  context.Context
		argv []string
	}{
		{"nil sandbox", func(*testing.T) *WorktreeSandbox { return nil }, context.Background(), []string{"prog"}},
		{"no worktree directory", func(t *testing.T) *WorktreeSandbox { return NewWorktreeSandbox(t.TempDir(), "", "", "main") }, context.Background(), []string{"prog"}},
		{"worktree directory missing on disk", func(t *testing.T) *WorktreeSandbox {
			return NewWorktreeSandbox(t.TempDir(), t.TempDir(), "missing", "main")
		}, context.Background(), []string{"prog"}},
		{"empty argument vector", argvWorktree, context.Background(), nil},
		{"program not found", argvWorktree, context.Background(), []string{"no-such-program"}},
		{"context already cancelled", argvWorktree, cancelled, []string{"prog"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newArgvFakes(t)

			err := tc.s(t).ExecArgv(tc.ctx, tc.argv, &bytes.Buffer{}, &bytes.Buffer{})

			if !errors.Is(err, ErrExecNotStarted) {
				t.Errorf("err = %v, want ErrExecNotStarted", err)
			}
			if got := fakes.read("prog.calls"); got != nil {
				t.Errorf("program invocations = %q, want none", got)
			}
			if fakes.shellStarted() {
				t.Error("a shell was started")
			}
		})
	}
}

// Cancelling kills the program's whole process group. A child left behind
// would hold the output pipe open and block the call until it exits.
func TestWorktreeSandboxExecArgv_CancellationKillsTheProcessGroup(t *testing.T) {
	s := argvWorktree(t)
	script := filepath.Join(t.TempDir(), "spawner")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 300 &\nwait\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	var out bytes.Buffer
	err := s.ExecArgv(ctx, []string{script}, &out, &out)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's deadline error", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("ExecArgv returned after %v, want it to return once the group is killed", elapsed)
	}
}

// The container's exec seam hands a command string to a shell inside the
// container. Every argument is quoted, so that shell reads back exactly the
// argument vector, and nothing runs on the host.
func TestContainerSandboxExecArgv_RunsInTheContainer(t *testing.T) {
	fakes := newArgvFakes(t)
	sb, gitFile, hostPointer := argvContainer(t, "docker")

	var out bytes.Buffer
	if err := sb.ExecArgv(t.Context(), awkwardArgv, &out, &out); err != nil {
		t.Fatalf("ExecArgv: %v (output %q)", err, out.String())
	}

	if got := fakes.read("prog.calls"); got != nil {
		t.Errorf("host program invocations = %q, want none", got)
	}
	if fakes.shellStarted() {
		t.Error("a host shell was started")
	}
	calls := fakes.read("runtime.calls")
	if len(calls) != 1 {
		t.Fatalf("container runtime invocations = %q, want exactly one", calls)
	}
	args := strings.Split(strings.TrimSuffix(calls[0], "\x1f"), "\x1f")
	if args[0] != "exec" || !slices.Contains(args, "ctr-42") {
		t.Errorf("runtime arguments = %q, want an exec into container ctr-42", args)
	}
	if i := slices.Index(args, "-w"); i < 0 || args[i+1] != "/workspace/.sandman/worktrees/42-argv" {
		t.Errorf("runtime arguments = %q, want the container's worktree path as working directory", args)
	}
	const wantCommand = `'prog' 'a b' 'it'"'"'s' '$HOME' 'x;y' '` + "`id`" + `' '*'`
	command := args[len(args)-1]
	if command != wantCommand {
		t.Errorf("command sent to the container = %s, want %s", command, wantCommand)
	}
	if got := argvShellWords(t, command); !reflect.DeepEqual(got, awkwardArgv) {
		t.Errorf("the container's shell reads the command as %q, want %q", got, awkwardArgv)
	}
	if got := fakes.read("runtime.gitfile"); len(got) != 1 || !strings.HasPrefix(got[0], "gitdir: /workspace/") {
		t.Errorf(".git pointer during the command = %q, want it addressed inside the container", got)
	}
	if got := argvReadFile(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the command = %q, want host paths restored (%q)", got, hostPointer)
	}
	if !strings.Contains(out.String(), "ok from the container") {
		t.Errorf("output = %q, want the container's output", out.String())
	}
}

func TestContainerSandboxExecArgv_NonZeroExitIsAnErrorAndRestoresHostPaths(t *testing.T) {
	newArgvFakes(t)
	t.Setenv("SANDMAN_ARGV_FAKE_FAIL", "1")
	sb, gitFile, hostPointer := argvContainer(t, "docker")

	var out bytes.Buffer
	err := sb.ExecArgv(t.Context(), []string{"prog"}, &out, &out)

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("err = %v, want the container command's exit status 3", err)
	}
	if !strings.Contains(out.String(), "FAIL from the container") {
		t.Errorf("output = %q, want the container's output", out.String())
	}
	if got := argvReadFile(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the command = %q, want host paths restored (%q)", got, hostPointer)
	}
}

// When the container cannot be reached nothing runs: there is no fallback to
// the host, and the worktree is left on host paths.
func TestContainerSandboxExecArgv_HasNoHostFallback(t *testing.T) {
	fakes := newArgvFakes(t)
	sb, gitFile, hostPointer := argvContainer(t, "no-such-container-runtime")

	err := sb.ExecArgv(t.Context(), []string{"prog"}, &bytes.Buffer{}, &bytes.Buffer{})

	if !errors.Is(err, ErrExecNotStarted) {
		t.Errorf("err = %v, want ErrExecNotStarted", err)
	}
	if got := fakes.read("prog.calls"); got != nil {
		t.Errorf("host program invocations = %q, want none", got)
	}
	if fakes.shellStarted() {
		t.Error("a host shell was started")
	}
	if got := argvReadFile(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the failed exec = %q, want host paths restored (%q)", got, hostPointer)
	}
}

func TestContainerSandboxExecArgv_StartsNothingWithoutAContainerOrAProgram(t *testing.T) {
	t.Run("nil sandbox", func(t *testing.T) {
		var sb *ContainerSandbox
		if err := sb.ExecArgv(context.Background(), []string{"prog"}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrExecNotStarted) {
			t.Errorf("err = %v, want ErrExecNotStarted", err)
		}
	})
	t.Run("empty argument vector", func(t *testing.T) {
		fakes := newArgvFakes(t)
		sb, gitFile, hostPointer := argvContainer(t, "docker")
		if err := sb.ExecArgv(context.Background(), nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrExecNotStarted) {
			t.Errorf("err = %v, want ErrExecNotStarted", err)
		}
		if got := fakes.read("runtime.calls"); got != nil {
			t.Errorf("container runtime invocations = %q, want none", got)
		}
		if got := argvReadFile(t, gitFile); got != hostPointer {
			t.Errorf(".git pointer = %q, want it untouched (%q)", got, hostPointer)
		}
	})
}

// Every sandbox kind runs an argument vector where its agent runs. A type
// that only wraps the Sandbox interface does not inherit the capability, so a
// caller that finds none runs nothing instead of guessing a place.
func TestArgvExecutor_IsOfferedByTheSandboxKindsOnly(t *testing.T) {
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
		if _, got := tc.sb.(ArgvExecutor); got != tc.want {
			t.Errorf("%s offers ArgvExecutor = %v, want %v", tc.name, got, tc.want)
		}
	}
}
