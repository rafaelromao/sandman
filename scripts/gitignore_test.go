package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %q: %v", args, err)
	}
	return string(output)
}

// ignoredFiles lists the files that a .gitignore in the repository at dir
// matches. It does not read the ignore rules set up on this machine.
func ignoredFiles(t *testing.T, dir string, selection ...string) string {
	t.Helper()
	return gitOutput(t, dir, append([]string{"ls-files", "--ignored", "--exclude-per-directory=.gitignore"}, selection...)...)
}

// readRootGitignore opens the file from the test because the go tool does not
// see what a Git process reads: without that, a cached pass would hide a later
// change to the rules in it.
func readRootGitignore(t *testing.T) []byte {
	t.Helper()
	rules, err := os.ReadFile("../.gitignore")
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

// When a rule matches tracked fixtures, git status does not show a new one next
// to them, and the commit silently leaves it out.
func TestGitignoreDoesNotMatchTrackedTestdata(t *testing.T) {
	readRootGitignore(t)
	const fixtures = ":(glob)**/testdata/**"
	if gitOutput(t, "..", "ls-files", fixtures) == "" {
		t.Fatal("found no tracked testdata files")
	}
	if ignored := ignoredFiles(t, "..", "--cached", fixtures); ignored != "" {
		t.Errorf(".gitignore matches tracked fixtures; narrow the rule to the generated files:\n%s", ignored)
	}
}

func TestGitignoreMatchesPortalPerfBaselines(t *testing.T) {
	// The portal perf tests in internal/portal write their baselines here.
	const baseline = "testdata/portal_perf_baseline/portal_perf_open_cold_baseline.json"
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), readRootGitignore(t), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(baseline)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, baseline), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutput(t, repo, "init")
	if ignored := ignoredFiles(t, repo, "--others"); ignored != baseline+"\n" {
		t.Errorf("ignored files = %q, want the generated baseline %q", ignored, baseline)
	}
}
