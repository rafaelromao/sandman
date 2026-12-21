package batch

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// acProcessFakes owns the PATH of a Decision oracle test, so the test can tell
// which programs the oracle started on the host. The fake `go` records one
// line per invocation; the fake `sh` leaves a marker if anything starts a
// shell by name. Tests that use it change the process environment and must
// not run in parallel.
type acProcessFakes struct {
	t      *testing.T
	logDir string
}

const (
	fakeGoScript = `#!/bin/sh
{ printf '%s' "$PWD"; for a in "$@"; do printf '\037%s' "$a"; done; printf '\n'; } >> "$SANDMAN_AC_FAKE_LOG/go.calls"
for a in "$@"; do
  if [ "$a" = "$SANDMAN_AC_FAKE_GO_FAIL" ]; then
    printf 'FAIL from fake go\n'
    exit 1
  fi
done
printf 'ok from fake go\n'
`
	fakeShScript = `#!/bin/sh
: > "$SANDMAN_AC_FAKE_LOG/sh.started"
`
	// fakeRuntimeScript stands in for the container runtime (docker or
	// podman). It records its arguments and what the worktree's .git pointer
	// held while the command "ran in the container".
	fakeRuntimeScript = `#!/bin/sh
{ for a in "$@"; do printf '%s\037' "$a"; done; printf '\n'; } >> "$SANDMAN_AC_FAKE_LOG/runtime.calls"
if [ -n "$SANDMAN_AC_FAKE_GITFILE" ]; then
  while IFS= read -r line; do printf '%s\n' "$line"; done < "$SANDMAN_AC_FAKE_GITFILE" > "$SANDMAN_AC_FAKE_LOG/runtime.gitfile"
fi
if [ -n "$SANDMAN_AC_FAKE_RUNTIME_FAIL" ]; then
  printf 'FAIL from the container\n'
  exit 1
fi
printf 'ok from the container\n'
`
)

// fakeRuntimeBinary is the container runtime name the container-mode tests
// give their sandbox; newACProcessFakes puts a recording stand-in for it on
// PATH.
const fakeRuntimeBinary = "docker"

func newACProcessFakes(t *testing.T) *acProcessFakes {
	t.Helper()
	binDir, logDir := t.TempDir(), t.TempDir()
	for name, script := range map[string]string{"go": fakeGoScript, "sh": fakeShScript, fakeRuntimeBinary: fakeRuntimeScript} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", binDir)
	t.Setenv("SANDMAN_AC_FAKE_LOG", logDir)
	return &acProcessFakes{t: t, logDir: logDir}
}

// acGoCall is one invocation of the fake `go`.
type acGoCall struct {
	Dir  string
	Args []string
}

func (f *acProcessFakes) goCalls() []acGoCall {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.logDir, "go.calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read fake go calls: %v", err)
	}
	var calls []acGoCall
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		fields := strings.Split(line, "\x1f")
		calls = append(calls, acGoCall{Dir: fields[0], Args: fields[1:]})
	}
	return calls
}

// runtimeCalls returns the argument list of every container runtime
// invocation.
func (f *acProcessFakes) runtimeCalls() [][]string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.logDir, "runtime.calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read fake runtime calls: %v", err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		calls = append(calls, strings.Split(strings.TrimSuffix(line, "\x1f"), "\x1f"))
	}
	return calls
}

// gitPointerInContainer returns what the worktree's .git pointer held while
// the container runtime ran.
func (f *acProcessFakes) gitPointerInContainer() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.logDir, "runtime.gitfile"))
	if err != nil {
		f.t.Fatalf("read the .git pointer seen by the fake runtime: %v", err)
	}
	return string(data)
}

func (f *acProcessFakes) shellStarted() bool {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.logDir, "sh.started"))
	return err == nil
}

// worktreeSandboxAt returns a WorktreeSandbox whose worktree directory exists
// on disk. It is never started: the Decision oracle only needs to know where
// the Run's agent executed.
func worktreeSandboxAt(t *testing.T) *sandbox.WorktreeSandbox {
	t.Helper()
	repo := t.TempDir()
	sb := sandbox.NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := os.MkdirAll(sb.WorkDir(), 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	return sb
}

func acIssue(bullets ...string) *github.Issue {
	body := "## Acceptance criteria\n\n"
	for _, bullet := range bullets {
		body += "- [ ] " + bullet + "\n"
	}
	return &github.Issue{Number: 42, Body: body}
}

// A plain `go test -run` bullet in worktree mode starts the `go` program
// itself, with the bullet's words as its arguments, in the Run's worktree.
// No shell is involved.
func TestDecisionOracle_WorktreeModeRunsGoDirectly(t *testing.T) {
	fakes := newACProcessFakes(t)
	sb := worktreeSandboxAt(t)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestX ./internal/x/..."),
		Sandbox: sb,
	})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != OracleVerified {
		t.Fatalf("outcome = %v, want OracleVerified (check %+v)", out, check)
	}
	if check.Details["ran"] != 1 || check.Details["total"] != 1 {
		t.Errorf("details = %+v, want ran=1 total=1", check.Details)
	}
	want := []acGoCall{{Dir: sb.WorkDir(), Args: []string{"test", "-run", "TestX", "./internal/x/..."}}}
	if got := fakes.goCalls(); !reflect.DeepEqual(got, want) {
		t.Errorf("go invocations = %+v, want %+v", got, want)
	}
	if fakes.shellStarted() {
		t.Error("a shell was started to run the acceptance-criteria bullet")
	}
}

// A bullet whose `go test` exits non-zero fails the oracle as before: the
// failing bullet and its output are reported, and later bullets do not run.
func TestDecisionOracle_WorktreeModeFailingBulletFails(t *testing.T) {
	fakes := newACProcessFakes(t)
	t.Setenv("SANDMAN_AC_FAKE_GO_FAIL", "TestB")
	sb := worktreeSandboxAt(t)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue: acIssue(
			"go test -run TestA ./internal/a/...",
			"go test -run TestB ./internal/b/...",
			"go test -run TestC ./internal/c/...",
		),
		Sandbox: sb,
	})

	if out != OracleFailed {
		t.Fatalf("outcome = %v, want OracleFailed (check %+v)", out, check)
	}
	if err == nil || !strings.Contains(err.Error(), "go test -run TestB ./internal/b/...") {
		t.Errorf("err = %v, want an error naming the failing bullet", err)
	}
	if check.Details["ran"] != 2 || check.Details["total"] != 3 || check.Details["failed"] != "go test -run TestB ./internal/b/..." {
		t.Errorf("details = %+v, want ran=2 total=3 and the failing bullet", check.Details)
	}
	if output, _ := check.Details["output"].(string); !strings.Contains(output, "FAIL from fake go") {
		t.Errorf("output = %q, want the failing command's output", check.Details["output"])
	}
	want := []acGoCall{
		{Dir: sb.WorkDir(), Args: []string{"test", "-run", "TestA", "./internal/a/..."}},
		{Dir: sb.WorkDir(), Args: []string{"test", "-run", "TestB", "./internal/b/..."}},
	}
	if got := fakes.goCalls(); !reflect.DeepEqual(got, want) {
		t.Errorf("go invocations = %+v, want %+v", got, want)
	}
	if fakes.shellStarted() {
		t.Error("a shell was started to run the acceptance-criteria bullets")
	}
}

// A bullet that needs a shell to mean what it says is never executed: no
// `go`, no shell, and the oracle reports that it has no signal.
func TestDecisionOracle_ShellSyntaxNeverExecutes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bullets []string
		refused string
	}{
		{"pipe", []string{"go test -run TestA ./... | tee out.log"}, "go test -run TestA ./... | tee out.log"},
		{"and-list", []string{"go test -run TestA ./... && touch pwned"}, "go test -run TestA ./... && touch pwned"},
		{"redirection", []string{"go test -run TestA ./... > /tmp/out"}, "go test -run TestA ./... > /tmp/out"},
		{"command substitution", []string{"go test -run $(touch pwned) ./..."}, "go test -run $(touch pwned) ./..."},
		{"second command", []string{"go test -run TestA ./...; touch pwned"}, "go test -run TestA ./...; touch pwned"},
		{"program flag", []string{"go test -run TestA -exec /bin/sh ./..."}, "go test -run TestA -exec /bin/sh ./..."},
		{
			"accepted bullet before a refused one",
			[]string{"go test -run TestA ./internal/a/...", "go test -run TestB ./... | tee out.log"},
			"go test -run TestB ./... | tee out.log",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newACProcessFakes(t)

			out, check, err := (&DecisionOracle{}).Run(VerifyInput{
				Context: t.Context(),
				Issue:   acIssue(tc.bullets...),
				Sandbox: worktreeSandboxAt(t),
			})

			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out != OracleNoSignal {
				t.Errorf("outcome = %v, want OracleNoSignal", out)
			}
			if check.Details["reason"] != "unsupported-ac-line" || check.Details["line"] != tc.refused {
				t.Errorf("details = %+v, want reason unsupported-ac-line for %q", check.Details, tc.refused)
			}
			if refusal, _ := check.Details["error"].(string); refusal == "" {
				t.Errorf("details = %+v, want the refusal in error", check.Details)
			}
			if got := fakes.goCalls(); len(got) != 0 {
				t.Errorf("go invocations = %+v, want none", got)
			}
			if fakes.shellStarted() {
				t.Error("a shell was started for a refused bullet")
			}
		})
	}
}

// containerSandboxAt returns a ContainerSandbox over a worktree that exists on
// disk, with a host-addressed .git pointer, and the pointer's path and content.
// The sandbox borrows its container, as in shared container mode, and reaches
// it through runtime.
func containerSandboxAt(t *testing.T, runtime string) (sb *sandbox.ContainerSandbox, gitFile, hostPointer string) {
	t.Helper()
	// The .git pointer is rewritten and restored by comparing absolute paths,
	// so the repository path must not go through a symlink.
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve repository path: %v", err)
	}
	wt := sandbox.NewWorktreeSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-fix-bug", "main")
	if err := os.MkdirAll(wt.WorkDir(), 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	gitFile = filepath.Join(wt.WorkDir(), ".git")
	hostPointer = "gitdir: " + filepath.Join(repo, ".git", "worktrees", "42-fix-bug") + "\n"
	if err := os.WriteFile(gitFile, []byte(hostPointer), 0o644); err != nil {
		t.Fatalf("write .git pointer: %v", err)
	}
	t.Setenv("SANDMAN_AC_FAKE_GITFILE", gitFile)
	return sandbox.NewSharedContainerSandbox(wt, &fakeContainerForOrchestrator{id: "ctr-42"}, runtime, repo), gitFile, hostPointer
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// shellWords returns the words a real shell reads command as.
func shellWords(t *testing.T, command string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "set -- "+command+"\nprintf '%s\\037' \"$@\"")
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh could not read %q: %v", command, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x1f"), "\x1f")
}

// In container mode an accepted bullet runs inside the Run's container,
// through the sandbox's exec seam. Nothing from the work item, and no test
// code written by the agent, runs on the host.
func TestDecisionOracle_ContainerModeRunsInTheContainer(t *testing.T) {
	fakes := newACProcessFakes(t)
	sb, gitFile, hostPointer := containerSandboxAt(t, fakeRuntimeBinary)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue(`go test -run "Test'A b" ./internal/x/...`),
		Sandbox: sb,
	})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != OracleVerified {
		t.Fatalf("outcome = %v, want OracleVerified (check %+v)", out, check)
	}
	if got := fakes.goCalls(); len(got) != 0 {
		t.Errorf("host go invocations = %+v, want none in container mode", got)
	}
	if fakes.shellStarted() {
		t.Error("a host shell was started in container mode")
	}

	calls := fakes.runtimeCalls()
	if len(calls) != 1 {
		t.Fatalf("container runtime invocations = %q, want exactly one", calls)
	}
	args := calls[0]
	if args[0] != "exec" || !slices.Contains(args, "ctr-42") {
		t.Errorf("runtime arguments = %q, want an exec into container ctr-42", args)
	}
	if i := slices.Index(args, "-w"); i < 0 || args[i+1] != "/workspace/.sandman/worktrees/42-fix-bug" {
		t.Errorf("runtime arguments = %q, want the container's worktree path as working directory", args)
	}
	const wantCommand = `'go' 'test' '-run' 'Test'"'"'A b' './internal/x/...'`
	command := args[len(args)-1]
	if command != wantCommand {
		t.Errorf("command sent to the container = %s, want %s", command, wantCommand)
	}
	wantWords := []string{"go", "test", "-run", "Test'A b", "./internal/x/..."}
	if got := shellWords(t, command); !reflect.DeepEqual(got, wantWords) {
		t.Errorf("the container's shell reads the command as %q, want %q", got, wantWords)
	}

	if got := fakes.gitPointerInContainer(); !strings.HasPrefix(got, "gitdir: /workspace/") {
		t.Errorf(".git pointer during the command = %q, want it addressed inside the container", got)
	}
	if got := readFileString(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the command = %q, want host paths restored (%q)", got, hostPointer)
	}
}

// A bullet that fails inside the container fails the oracle, with the
// container's output, and the worktree is left on host paths.
func TestDecisionOracle_ContainerModeFailingBulletFails(t *testing.T) {
	fakes := newACProcessFakes(t)
	t.Setenv("SANDMAN_AC_FAKE_RUNTIME_FAIL", "1")
	sb, gitFile, hostPointer := containerSandboxAt(t, fakeRuntimeBinary)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestA ./internal/a/...", "go test -run TestB ./internal/b/..."),
		Sandbox: sb,
	})

	if out != OracleFailed || err == nil {
		t.Fatalf("outcome = %v, err = %v, want OracleFailed with an error (check %+v)", out, err, check)
	}
	if check.Details["ran"] != 1 || check.Details["total"] != 2 || check.Details["failed"] != "go test -run TestA ./internal/a/..." {
		t.Errorf("details = %+v, want ran=1 total=2 and the failing bullet", check.Details)
	}
	if output, _ := check.Details["output"].(string); !strings.Contains(output, "FAIL from the container") {
		t.Errorf("output = %q, want the container's output", check.Details["output"])
	}
	if got := len(fakes.runtimeCalls()); got != 1 {
		t.Errorf("container runtime invocations = %d, want 1 (later bullets do not run)", got)
	}
	if got := fakes.goCalls(); len(got) != 0 {
		t.Errorf("host go invocations = %+v, want none in container mode", got)
	}
	if got := readFileString(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the command = %q, want host paths restored (%q)", got, hostPointer)
	}
}

// A refused bullet does not reach the container either.
func TestDecisionOracle_ContainerModeRefusedBulletNeverReachesTheContainer(t *testing.T) {
	fakes := newACProcessFakes(t)
	sb, _, _ := containerSandboxAt(t, fakeRuntimeBinary)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestA ./internal/a/...", "go test -run TestB ./... && touch pwned"),
		Sandbox: sb,
	})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != OracleNoSignal || check.Details["reason"] != "unsupported-ac-line" {
		t.Errorf("outcome = %v, details = %+v, want OracleNoSignal for an unsupported line", out, check.Details)
	}
	if got := fakes.runtimeCalls(); len(got) != 0 {
		t.Errorf("container runtime invocations = %q, want none", got)
	}
	if got := fakes.goCalls(); len(got) != 0 {
		t.Errorf("host go invocations = %+v, want none", got)
	}
}

// When the container cannot be reached the bullet fails. The oracle never
// falls back to running it on the host.
func TestDecisionOracle_ContainerModeHasNoHostFallback(t *testing.T) {
	fakes := newACProcessFakes(t)
	sb, gitFile, hostPointer := containerSandboxAt(t, "no-such-container-runtime")

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestA ./internal/a/..."),
		Sandbox: sb,
	})

	if out != OracleFailed || !errors.Is(err, sandbox.ErrExecNotStarted) {
		t.Fatalf("outcome = %v, err = %v, want OracleFailed because the exec did not start (check %+v)", out, err, check)
	}
	if got := fakes.goCalls(); len(got) != 0 {
		t.Errorf("host go invocations = %+v, want none: there is no host fallback", got)
	}
	if fakes.shellStarted() {
		t.Error("a host shell was started in container mode")
	}
	if got := readFileString(t, gitFile); got != hostPointer {
		t.Errorf(".git pointer after the failed exec = %q, want host paths restored (%q)", got, hostPointer)
	}
}

// unknownSandbox is a sandbox kind the Decision oracle has no rule for.
type unknownSandbox struct{ sandbox.Sandbox }

// The oracle runs a bullet only where it knows the Run's agent ran. With no
// sandbox, or one it cannot place, nothing runs anywhere.
func TestDecisionOracle_UnknownExecutionPlaceRunsNothing(t *testing.T) {
	var nilWorktree *sandbox.WorktreeSandbox
	var nilContainer *sandbox.ContainerSandbox
	for _, tc := range []struct {
		name string
		sb   sandbox.Sandbox
	}{
		{"no sandbox", nil},
		{"nil worktree sandbox", nilWorktree},
		{"nil container sandbox", nilContainer},
		{"unknown sandbox kind", unknownSandbox{}},
		{"sandbox wrapped by another type", unknownSandbox{Sandbox: sandbox.NewWorktreeSandbox(t.TempDir(), t.TempDir(), "42-fix-bug", "main")}},
		{"worktree sandbox without a worktree directory", sandbox.NewWorktreeSandbox(t.TempDir(), "", "", "main")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newACProcessFakes(t)

			out, check, err := (&DecisionOracle{}).Run(VerifyInput{
				Context: t.Context(),
				Issue:   acIssue("go test -run TestA ./internal/a/..."),
				Sandbox: tc.sb,
				WorkDir: t.TempDir(),
			})

			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out != OracleNoSignal || check.Details["reason"] != "no-execution-place" {
				t.Errorf("outcome = %v, details = %+v, want OracleNoSignal with reason no-execution-place", out, check.Details)
			}
			if got := fakes.goCalls(); len(got) != 0 {
				t.Errorf("go invocations = %+v, want none", got)
			}
			if got := fakes.runtimeCalls(); len(got) != 0 {
				t.Errorf("container runtime invocations = %q, want none", got)
			}
			if fakes.shellStarted() {
				t.Error("a shell was started without a known execution place")
			}
		})
	}
}

// A VerifyInput without a Context still runs: the oracle falls back to a
// background context, as the runner it replaces did.
func TestDecisionOracle_NilContextRuns(t *testing.T) {
	t.Run("worktree mode", func(t *testing.T) {
		fakes := newACProcessFakes(t)
		out, _, err := (&DecisionOracle{}).Run(VerifyInput{Issue: acIssue("go test -run TestA ./..."), Sandbox: worktreeSandboxAt(t)})
		if err != nil || out != OracleVerified {
			t.Fatalf("outcome = %v, err = %v, want OracleVerified", out, err)
		}
		if got := len(fakes.goCalls()); got != 1 {
			t.Errorf("go invocations = %d, want 1", got)
		}
	})
	t.Run("container mode", func(t *testing.T) {
		fakes := newACProcessFakes(t)
		sb, _, _ := containerSandboxAt(t, fakeRuntimeBinary)
		out, _, err := (&DecisionOracle{}).Run(VerifyInput{Issue: acIssue("go test -run TestA ./..."), Sandbox: sb})
		if err != nil || out != OracleVerified {
			t.Fatalf("outcome = %v, err = %v, want OracleVerified", out, err)
		}
		if got := len(fakes.runtimeCalls()); got != 1 {
			t.Errorf("container runtime invocations = %d, want 1", got)
		}
	})
}
