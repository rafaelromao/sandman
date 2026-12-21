package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// podman): whatever reaches it "ran in the container", not on the host.
	fakeRuntimeScript = `#!/bin/sh
printf 'exec\n' >> "$SANDMAN_AC_FAKE_LOG/runtime.calls"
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

// runtimeCalls returns how many times the container runtime was started.
func (f *acProcessFakes) runtimeCalls() int {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.logDir, "runtime.calls"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		f.t.Fatalf("read fake runtime calls: %v", err)
	}
	return strings.Count(string(data), "\n")
}

func (f *acProcessFakes) shellStarted() bool {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.logDir, "sh.started"))
	return err == nil
}

// runSandboxFrom builds a Run's sandbox the way the orchestrator does, from
// one of the production sandbox factories, over a worktree directory that
// exists on disk. It is never started: the Decision oracle only needs to know
// where the Run's agent executed.
func runSandboxFrom(t *testing.T, factory func(repo string) SandboxFactory) sandbox.Sandbox {
	t.Helper()
	// A container sandbox rewrites the worktree's .git pointer by comparing
	// absolute paths, so the repository path must not go through a symlink.
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve repository path: %v", err)
	}
	sb := factory(repo).NewSandbox(repo, filepath.Join(repo, ".sandman", "worktrees"), "42-fix-bug", "main", &fakeContainerForOrchestrator{id: "ctr-42"})
	if err := os.MkdirAll(sb.WorkDir(), 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	pointer := "gitdir: " + filepath.Join(repo, ".git", "worktrees", "42-fix-bug") + "\n"
	if err := os.WriteFile(filepath.Join(sb.WorkDir(), ".git"), []byte(pointer), 0o644); err != nil {
		t.Fatalf("write .git pointer: %v", err)
	}
	return sb
}

// The production sandbox factories, by sandbox mode.
func worktreeModeFactory(string) SandboxFactory { return defaultSandboxFactory{} }

func isolatedContainerFactory(runtime string) func(string) SandboxFactory {
	return func(repo string) SandboxFactory { return ContainerSandboxFactory{Binary: runtime, RepoPath: repo} }
}

func sharedContainerFactory(runtime string) func(string) SandboxFactory {
	return func(repo string) SandboxFactory {
		return SharedContainerSandboxFactory{Binary: runtime, RepoPath: repo}
	}
}

// argvSandbox is a Sandbox double that offers sandbox.ArgvExecutor. It
// records the argument vectors it is asked to run and fails the one that
// holds failArg.
type argvSandbox struct {
	sandbox.Sandbox
	failArg string
	calls   [][]string
	ctxs    []context.Context
}

func (s *argvSandbox) ExecArgv(ctx context.Context, argv []string, stdout, _ io.Writer) error {
	s.calls = append(s.calls, slices.Clone(argv))
	s.ctxs = append(s.ctxs, ctx)
	if s.failArg != "" && slices.Contains(argv, s.failArg) {
		fmt.Fprintln(stdout, "FAIL from the sandbox")
		return errors.New("exit status 1")
	}
	fmt.Fprintln(stdout, "ok from the sandbox")
	return nil
}

func acIssue(bullets ...string) *github.Issue {
	body := "## Acceptance criteria\n\n"
	for _, bullet := range bullets {
		body += "- [ ] " + bullet + "\n"
	}
	return &github.Issue{Number: 42, Body: body}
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

// The oracle hands each bullet to the Run's sandbox as an argument vector,
// in order, and verifies the work item when all of them pass.
func TestDecisionOracle_RunsEachBulletThroughTheSandbox(t *testing.T) {
	sb := &argvSandbox{}

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestX ./internal/x/...", `go test -run 'TestA|TestB' -count=1 ./...`),
		Sandbox: sb,
	})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != OracleVerified {
		t.Fatalf("outcome = %v, want OracleVerified (check %+v)", out, check)
	}
	if check.Details["ran"] != 2 || check.Details["total"] != 2 {
		t.Errorf("details = %+v, want ran=2 total=2", check.Details)
	}
	want := [][]string{
		{"go", "test", "-run", "TestX", "./internal/x/..."},
		{"go", "test", "-run", "TestA|TestB", "-count=1", "./..."},
	}
	if !reflect.DeepEqual(sb.calls, want) {
		t.Errorf("argument vectors sent to the sandbox = %q, want %q", sb.calls, want)
	}
}

// A bullet whose command fails in the sandbox fails the oracle as before: the
// failing bullet and its output are reported, and later bullets do not run.
func TestDecisionOracle_FailingBulletFails(t *testing.T) {
	sb := &argvSandbox{failArg: "TestB"}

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
	if output, _ := check.Details["output"].(string); !strings.Contains(output, "FAIL from the sandbox") {
		t.Errorf("output = %q, want the failing command's output", check.Details["output"])
	}
	if len(sb.calls) != 2 {
		t.Errorf("argument vectors sent to the sandbox = %q, want the first two bullets only", sb.calls)
	}
}

// A VerifyInput without a Context still runs: the oracle falls back to a
// background context, as the runner it replaces did.
func TestDecisionOracle_NilContextRuns(t *testing.T) {
	sb := &argvSandbox{}

	out, _, err := (&DecisionOracle{}).Run(VerifyInput{Issue: acIssue("go test -run TestA ./..."), Sandbox: sb})

	if err != nil || out != OracleVerified {
		t.Fatalf("outcome = %v, err = %v, want OracleVerified", out, err)
	}
	if len(sb.ctxs) != 1 || sb.ctxs[0] == nil {
		t.Errorf("contexts given to the sandbox = %v, want one usable context", sb.ctxs)
	}
}

// A plain `go test -run` bullet runs where the Run's agent ran, for each
// sandbox the orchestrator can build. In worktree mode the `go` program itself
// is started in the Run's worktree, with the bullet's words as its arguments.
// In the container modes the command goes to the container runtime, and
// neither the work item's words nor the agent's test code run on the host. No
// mode starts a shell on the host.
func TestDecisionOracle_RunsWhereTheRunSandboxPutsItsAgent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		factory     func(repo string) SandboxFactory
		inContainer bool
	}{
		{"worktree mode", worktreeModeFactory, false},
		{"isolated container mode", isolatedContainerFactory(fakeRuntimeBinary), true},
		{"shared container mode", sharedContainerFactory(fakeRuntimeBinary), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newACProcessFakes(t)
			sb := runSandboxFrom(t, tc.factory)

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
			if check.Details["ran"] != 1 || check.Details["total"] != 1 {
				t.Errorf("details = %+v, want ran=1 total=1", check.Details)
			}
			if fakes.shellStarted() {
				t.Error("a shell was started on the host to run the acceptance-criteria bullet")
			}
			wantGo, wantRuntime := []acGoCall{{Dir: sb.WorkDir(), Args: []string{"test", "-run", "Test'A b", "./internal/x/..."}}}, 0
			if tc.inContainer {
				wantGo, wantRuntime = nil, 1
			}
			if got := fakes.goCalls(); !reflect.DeepEqual(got, wantGo) {
				t.Errorf("go invocations on the host = %+v, want %+v", got, wantGo)
			}
			if got := fakes.runtimeCalls(); got != wantRuntime {
				t.Errorf("container runtime invocations = %d, want %d", got, wantRuntime)
			}
		})
	}
}

// A failing `go test` gives the same outcome in every sandbox mode: the
// oracle fails with the command's output, and later bullets do not run.
func TestDecisionOracle_FailingGoTestFailsInEverySandboxMode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		factory    func(repo string) SandboxFactory
		wantOutput string
	}{
		{"worktree mode", worktreeModeFactory, "FAIL from fake go"},
		{"shared container mode", sharedContainerFactory(fakeRuntimeBinary), "FAIL from the container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newACProcessFakes(t)
			t.Setenv("SANDMAN_AC_FAKE_GO_FAIL", "TestA")
			t.Setenv("SANDMAN_AC_FAKE_RUNTIME_FAIL", "1")

			out, check, err := (&DecisionOracle{}).Run(VerifyInput{
				Context: t.Context(),
				Issue:   acIssue("go test -run TestA ./internal/a/...", "go test -run TestB ./internal/b/..."),
				Sandbox: runSandboxFrom(t, tc.factory),
			})

			if out != OracleFailed || err == nil {
				t.Fatalf("outcome = %v, err = %v, want OracleFailed with an error (check %+v)", out, err, check)
			}
			if check.Details["ran"] != 1 || check.Details["total"] != 2 || check.Details["failed"] != "go test -run TestA ./internal/a/..." {
				t.Errorf("details = %+v, want ran=1 total=2 and the failing bullet", check.Details)
			}
			if output, _ := check.Details["output"].(string); !strings.Contains(output, tc.wantOutput) {
				t.Errorf("output = %q, want %q", check.Details["output"], tc.wantOutput)
			}
			if got := len(fakes.goCalls()) + fakes.runtimeCalls(); got != 1 {
				t.Errorf("commands started = %d, want 1 (later bullets do not run)", got)
			}
		})
	}
}

// A bullet that needs a shell to mean what it says is never executed, in any
// sandbox mode: no `go`, no shell, nothing sent to the container, and the
// oracle reports that it has no signal.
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
		for mode, factory := range map[string]func(string) SandboxFactory{
			"worktree mode":         worktreeModeFactory,
			"shared container mode": sharedContainerFactory(fakeRuntimeBinary),
		} {
			t.Run(tc.name+" in "+mode, func(t *testing.T) {
				fakes := newACProcessFakes(t)

				out, check, err := (&DecisionOracle{}).Run(VerifyInput{
					Context: t.Context(),
					Issue:   acIssue(tc.bullets...),
					Sandbox: runSandboxFrom(t, factory),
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
				if got := fakes.runtimeCalls(); got != 0 {
					t.Errorf("container runtime invocations = %d, want none", got)
				}
				if fakes.shellStarted() {
					t.Error("a shell was started for a refused bullet")
				}
			})
		}
	}
}

// When the container cannot be reached the bullet fails. The oracle never
// falls back to running it on the host.
func TestDecisionOracle_ContainerModeHasNoHostFallback(t *testing.T) {
	fakes := newACProcessFakes(t)

	out, check, err := (&DecisionOracle{}).Run(VerifyInput{
		Context: t.Context(),
		Issue:   acIssue("go test -run TestA ./internal/a/..."),
		Sandbox: runSandboxFrom(t, sharedContainerFactory("no-such-container-runtime")),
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
}

// plainSandbox is a Sandbox that does not offer sandbox.ArgvExecutor, even
// when it wraps one that does.
type plainSandbox struct{ sandbox.Sandbox }

// The oracle runs a bullet only through a sandbox that can run it where the
// Run's agent ran. With no sandbox, or one without that capability, nothing
// runs anywhere: the worktree path alone is never a place to execute.
func TestDecisionOracle_WithoutAnExecutionPlaceRunsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		sb   func(*testing.T) sandbox.Sandbox
	}{
		{"no sandbox", func(*testing.T) sandbox.Sandbox { return nil }},
		{"sandbox without the capability", func(*testing.T) sandbox.Sandbox { return plainSandbox{} }},
		{"capable sandbox behind a wrapper", func(t *testing.T) sandbox.Sandbox {
			return plainSandbox{Sandbox: runSandboxFrom(t, worktreeModeFactory)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakes := newACProcessFakes(t)

			out, check, err := (&DecisionOracle{}).Run(VerifyInput{
				Context: t.Context(),
				Issue:   acIssue("go test -run TestA ./internal/a/..."),
				Sandbox: tc.sb(t),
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
			if got := fakes.runtimeCalls(); got != 0 {
				t.Errorf("container runtime invocations = %d, want none", got)
			}
			if fakes.shellStarted() {
				t.Error("a shell was started without a known execution place")
			}
		})
	}
}
