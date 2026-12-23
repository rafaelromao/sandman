package main

import (
	"os"
	"os/exec"
	"regexp"
	"testing"
)

// gitCommand returns a Git command that runs at the repository root. It opens
// the root .gitignore because the go tool does not see what a Git process reads:
// without that, a cached pass would hide a later change to the rules in it.
func gitCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	if _, err := os.ReadFile("../.gitignore"); err != nil {
		t.Fatal(err)
	}
	return exec.Command("git", append([]string{"-C", ".."}, args...)...)
}

// When a rule matches tracked fixtures, git status does not show a new one next
// to them, and the commit silently leaves it out.
func TestGitignoreDoesNotMatchTrackedTestdata(t *testing.T) {
	const fixtures = ":(glob)**/testdata/**"
	tracked, err := gitCommand(t, "ls-files", fixtures).Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(tracked) == 0 {
		t.Fatal("found no tracked testdata files")
	}
	// Read only the repository's rules, not the ones set up on this machine.
	ignored, err := gitCommand(t, "ls-files", "--cached", "--ignored", "--exclude-per-directory=.gitignore", fixtures).Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(ignored) != 0 {
		t.Errorf(".gitignore matches tracked fixtures; narrow the rule to the generated files:\n%s", ignored)
	}
}

func TestGitignoreMatchesPortalPerfBaselines(t *testing.T) {
	// The portal perf tests in internal/cmd write their baselines here.
	const baseline = "testdata/portal_perf_baseline/portal_perf_open_cold_baseline.json"
	// Git prints the deciding rule as "<file>:<line>:<pattern>". The file must be
	// the repository's .gitignore, not an excludes file set up on this machine,
	// and a pattern that starts with "!" means the path is not ignored.
	rule, err := gitCommand(t, "check-ignore", "--verbose", baseline).Output()
	if err != nil || !regexp.MustCompile(`^\.gitignore:\d+:[^!]`).Match(rule) {
		t.Errorf(".gitignore does not ignore the generated %s: rule %q, error %v", baseline, rule, err)
	}
}
