package batch

import (
	"os"
	"path/filepath"
	"reflect"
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
)

func newACProcessFakes(t *testing.T) *acProcessFakes {
	t.Helper()
	binDir, logDir := t.TempDir(), t.TempDir()
	for name, script := range map[string]string{"go": fakeGoScript, "sh": fakeShScript} {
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
