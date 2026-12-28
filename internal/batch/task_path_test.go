package batch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// The agent opens its Task from its worktree, which a container mounts under
// another path, so an absolute path would name a file that it cannot read.
func TestRunBatch_NamesTheTaskOfANewRunRelativeToItsWorktree(t *testing.T) {
	for name, req := range map[string]Request{
		"issue":       {Issues: []int{42}},
		"prompt-only": {PromptConfig: prompt.RenderConfig{PromptFlag: "Do the thing."}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := testenv.MkdirShort(t, "sm-task-path-")
			t.Chdir(dir)
			initGitRepo(t, dir)
			sb := &fakeSandbox{workDir: filepath.Join(dir, "worktree")}
			o := newTestOrchestrator(&fakeGitHubClient{
				Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."}},
				PRs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
			}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
				Agent:          "test-agent",
				Sandbox:        "worktree",
				Git:            config.GitConfig{BaseBranch: "main"},
				AgentProviders: map[string]config.Agent{"test-agent": {Command: "agent {{.PromptFile}}"}},
			}}, &spyEventLog{}, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

			if _, err := o.RunBatch(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if want := "agent .sandman/task.md"; sb.execCommand != want {
				t.Errorf("command = %q, want %q", sb.execCommand, want)
			}
		})
	}
}

// An attempt that continues or retries reads the Task of its own worktree and
// names it to the agent in the same way.
func TestAttemptPreparation_ReadsTheTaskOfItsWorktreeAndNamesItRelatively(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    IssueMode
		attempt int
	}{
		{name: "continue", mode: ModeContinue},
		{name: "retry", attempt: 1},
	} {
		session := &runSession{
			deps:        runDeps{github: resolveGitHubRoles(&fakeGitHubClient{}), errorLog: io.Discard},
			issueNumber: 42,
			retries:     1,
			mode:        tc.mode,
		}
		for kind, prepare := range map[string]func(context.Context, string, sandbox.Sandbox, string, int, AgentRunResult) (prompt.RenderConfig, *AgentRunResult){
			"issue":       session.prepareIssueAttempt,
			"prompt-only": session.preparePromptAttempt,
		} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				worktree := t.TempDir()
				if err := os.Mkdir(filepath.Join(worktree, ".sandman"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(worktree, ".sandman", "task.md"), []byte("# Task\n\nKeep going.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				previous := AgentRunResult{ContextExhausted: true} // needs no Git reset
				got, failed := prepare(t.Context(), "42-fix-bug", &fakeSandbox{workDir: worktree}, filepath.Join(t.TempDir(), "run.log"), tc.attempt, previous)
				if failed != nil {
					t.Fatalf("attempt failed: %+v", failed)
				}
				if got.RenderedPromptFile != ".sandman/task.md" {
					t.Errorf("Task path = %q, want .sandman/task.md", got.RenderedPromptFile)
				}
				if !strings.Contains(got.TaskPrompt, "Keep going.") {
					t.Errorf("prompt lacks the Task of the worktree:\n%s", got.TaskPrompt)
				}
			})
		}
	}
}
