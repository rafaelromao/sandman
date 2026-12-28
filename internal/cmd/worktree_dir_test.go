package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// worktreeDirs maps a configured worktree_dir to the directory the commands
// use. The default stays relative to the working directory, like a configured
// relative path.
var worktreeDirs = map[string]string{
	"":             ".sandman/worktrees",
	"  ":           ".sandman/worktrees",
	"custom/trees": "custom/trees",
}

// continueRun runs `sandman run --continue` in a repository whose last Run
// used the branch 42-fix-bug.
func continueRun(t *testing.T, worktreeDir string, issue int, withWorktree bool) (batch.Request, string, error) {
	t.Helper()
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	deps.RepoRoot = root
	if withWorktree {
		worktree := addRegisteredContinuationWorktree(t, root, worktreeDirs[worktreeDir], "42-fix-bug")
		if err := os.Mkdir(filepath.Join(worktree, ".sandman"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(worktree, ".sandman", "task.md"), []byte("# Task\n\nKeep going.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", WorktreeDir: worktreeDir,
		AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}
	deps.EventLog = &fakeEventLog{events: []events.Event{{Type: "run.started", RunID: testRunID42Prev, Issue: issue,
		Payload: map[string]any{"agent": "opencode", "branch": "42-fix-bug", "base_branch": "main", "prompt_source_type": "prompt"}}}}
	deps.GitHubClient = &fakeGitHubClient{issues: map[int]*github.Issue{42: {Number: 42, State: "open"}}}

	var output bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	args := []string{"--continue", "42"}
	if issue == 0 {
		args = []string{"--continue", "--run-id", "next-run"}
	}
	cmd.SetArgs(args)
	err = cmd.Execute()
	return spy.req, output.String(), err
}

func TestRun_ContinueReadsTheTaskBelowTheWorktreeDir(t *testing.T) {
	for worktreeDir := range worktreeDirs {
		for name, issue := range map[string]int{"issue": 42, "prompt-only": 0} {
			t.Run(name+" "+worktreeDir, func(t *testing.T) {
				req, output, err := continueRun(t, worktreeDir, issue, true)
				if err != nil {
					t.Fatal(err)
				}
				task := req.TaskPrompts[42]
				if issue == 0 {
					task = req.PromptConfig.TaskPrompt
				}
				if !strings.Contains(task, "Keep going.") || strings.Contains(output, "no task found") {
					t.Errorf("the preserved Task was not read: prompt %q, output %q", task, output)
				}
			})
		}
	}
}

func TestRun_ContinueNamesTheMissingWorktreeBelowTheWorktreeDir(t *testing.T) {
	for worktreeDir, used := range worktreeDirs {
		for name, issue := range map[string]int{"issue": 42, "prompt-only": 0} {
			t.Run(name+" "+worktreeDir, func(t *testing.T) {
				_, _, err := continueRun(t, worktreeDir, issue, false)
				if want := `worktree "` + used + `/42-fix-bug" is missing`; err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %s", err, want)
				}
			})
		}
	}
}

func TestClean_FindsWorktreesBelowTheDefaultDirOfARelativeRepoRoot(t *testing.T) {
	for _, worktreeDir := range []string{"", "  "} {
		parent := t.TempDir()
		batchDir := filepath.Join(parent, "repo", ".sandman", "batches", "batch")
		worktree := filepath.Join(parent, "repo", ".sandman", "worktrees", "42-fix-bug")
		if err := os.MkdirAll(worktree, 0o755); err != nil {
			t.Fatal(err)
		}
		writeRunManifest(t, batchDir, batchindex.RunManifest{
			RunID: "batch", BatchID: "batch", Branch: "42-fix-bug", WorktreePath: worktree,
			Kind: batchindex.KindIssue, Status: batchindex.RunManifestStatusSuccess,
		})
		writeBatchIndex(t, filepath.Join(parent, "repo"), []batchindex.Batch{{
			ID: "batch", Path: batchDir, Kind: batchindex.KindIssue, Status: batchindex.StatusArchived, CreatedAt: time.Now(),
		}})
		t.Chdir(parent)
		git := &fakeGitRunner{}
		cmd := NewCleanCmd(Dependencies{
			ConfigStore: &fakeStore{config: &config.Config{WorktreeDir: worktreeDir}},
			EventLog:    &fakeEventLog{},
			GitRunner:   git,
			RepoRoot:    "repo",
			TempCleaner: &fakeTempCleaner{},
		})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--archived"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if len(git.removeWorktreeCalls) != 1 || git.removeWorktreeCalls[0] != worktree {
			t.Errorf("worktree_dir %q: removed worktrees %v, want %s", worktreeDir, git.removeWorktreeCalls, worktree)
		}
	}
}
