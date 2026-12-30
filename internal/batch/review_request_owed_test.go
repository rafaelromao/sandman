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
	"github.com/rafaelromao/sandman/internal/testenv"
)

const wrongReviewNote = "Review command is empty: once CI is green load `sandman-blind-review`."

// owedReviewTask writes a marked Task whose saved step names the wrong review path.
func owedReviewTask(t *testing.T, workDir string) {
	t.Helper()
	rendered, err := (&prompt.Engine{}).RenderMarked(prompt.RenderConfig{}, prompt.IssueData{Number: 42, Title: "Fix"}, testTaskNonce)
	if err != nil {
		t.Fatalf("render marked task: %v", err)
	}
	const registeredStep = "The registered next step is the first unchecked item in the Execution Checklist."
	if !strings.Contains(rendered, registeredStep) {
		t.Fatalf("marked Task does not name the registered next step")
	}
	content := strings.Replace(rendered, registeredStep, wrongReviewNote, 1)
	if err := os.MkdirAll(filepath.Join(workDir, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".sandman", "task.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	recordTestNonce(t, workDir)
}

func TestReviewRequestOwed_ResumeReplacesTheSavedNextStep(t *testing.T) {
	for _, tc := range []struct {
		name         string
		command      string
		reason       string
		wantReplaced bool
	}{
		{"configured command", "/sandman review", "REVIEW_REQUEST_REQUIRED", true},
		{"command changed by a continuation", "@bot review", "REVIEW_REQUEST_REQUIRED", true},
		{"empty command", "", "REVIEW_REQUEST_REQUIRED", false},
		{"another reason", "/sandman review", "MERGE_CONFLICT", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			owedReviewTask(t, workDir)
			s := &runSession{
				deps:        runDeps{github: resolveGitHubRoles(&fakeGitHubClient{}), eventLog: &spyEventLog{}},
				issueNumber: 42,
				baseBranch:  "main",
				opts:        runSessionOptions{awaitResumeMax: 1},
				renderCfg:   prompt.RenderConfig{ReviewCommand: tc.command, ReviewCommandSet: true},
			}
			got, resume, err := s.resumePromptFromGate(context.Background(), &fakeSandbox{workDir: workDir}, "42-fix", "run-1", lifecycleVerdict{
				Action: lifecycleResume,
				Evidence: map[string]any{
					"gate": string(gateReviewRequestRequired), "reason": tc.reason,
					"pull_request": 17, "head_sha": "head-1",
				},
			})
			if err != nil || !resume {
				t.Fatalf("resume prompt: resume=%v err=%v", resume, err)
			}
			if !strings.Contains(got, "- Review command: `"+tc.command+"`") {
				t.Fatalf("runtime context does not carry review command %q:\n%s", tc.command, got)
			}
			if tc.wantReplaced {
				if !strings.Contains(got, prompt.ReviewRequestNextStep) {
					t.Fatalf("owed relaunch lost the review-request step:\n%s", got)
				}
				if !strings.Contains(got, "> "+wrongReviewNote) {
					t.Fatalf("replaced step is not quoted:\n%s", got)
				}
				if strings.Contains(got, "\n"+wrongReviewNote) {
					t.Fatalf("wrong review path survived as a live step:\n%s", got)
				}
				if !strings.Contains(got, "A blind review does not count for this gate") {
					t.Fatalf("owed relaunch lost the review gate directive:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, "\n"+wrongReviewNote) {
				t.Fatalf("saved step was replaced without owed evidence:\n%s", got)
			}
			if strings.Contains(got, prompt.ReviewRequestNextStep) {
				t.Fatalf("unowed relaunch gained the review-request step:\n%s", got)
			}
			if strings.Contains(got, "A blind review does not count for this gate") {
				t.Fatalf("unowed relaunch gained the review gate directive:\n%s", got)
			}
		})
	}
}

func TestReviewRequestOwed_TaskWithoutMarkersKeepsItsStep(t *testing.T) {
	workDir := t.TempDir()
	content := "# Task\n\n## Next Step\n\n" + wrongReviewNote + "\n"
	if err := os.MkdirAll(filepath.Join(workDir, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".sandman", "task.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &runSession{
		deps:        runDeps{github: resolveGitHubRoles(&fakeGitHubClient{}), eventLog: &spyEventLog{}},
		issueNumber: 42,
		baseBranch:  "main",
		opts:        runSessionOptions{awaitResumeMax: 1},
		renderCfg:   prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewCommandSet: true},
	}
	got, resume, err := s.resumePromptFromGate(context.Background(), &fakeSandbox{workDir: workDir}, "42-fix", "run-1", lifecycleVerdict{
		Action: lifecycleResume,
		Evidence: map[string]any{
			"gate": string(gateReviewRequestRequired), "reason": "REVIEW_REQUEST_REQUIRED",
			"pull_request": 17, "head_sha": "head-1",
		},
	})
	if err != nil || !resume {
		t.Fatalf("resume prompt: resume=%v err=%v", resume, err)
	}
	if !strings.Contains(got, "\n"+wrongReviewNote) {
		t.Fatalf("unmarked Task lost its own Next Step:\n%s", got)
	}
	if !strings.Contains(got, "A blind review does not count for this gate") {
		t.Fatalf("owed relaunch lost the review gate directive:\n%s", got)
	}
}

// The attempt ended cleanly, so the relaunch is an ordinary retry rather than a
// resume; its Task has to say what is owed as well.
func TestReviewRequestOwed_OrdinaryRetryReplacesTheSavedNextStep(t *testing.T) {
	root := testenv.MkdirShort(t, "sm-wait-")
	t.Chdir(root)
	worktree := filepath.Join(root, "worktree")
	factory := &incidentReplayFactory{}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, State: "open", Title: "Waiting"}},
		PRs: map[string]*github.PR{gateTestBranch: {
			Number: 17, State: "open", HeadRefName: gateTestBranch, HeadRefOid: "current-sha",
			StatusCheckRollup: "success", ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN",
		}},
	}
	log := &spyEventLog{}
	sbFactory := &retrySandboxFactory{sandbox: &retrySandbox{workDir: worktree}}
	o := newTestOrchestrator(client, &retryRenderer{result: "task"}, nil, log,
		WithErrorLog(io.Discard), WithSandboxFactory(sbFactory), WithRunnableFactory(factory), WithRunSessionOpts(gateTestRunOptions()))
	owedReviewTask(t, worktree)
	o.newRunExecutor(context.Background(), BatchConfig{
		Cfg:      &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}},
		AgentCfg: config.Agent{Command: "true"}, IdentityResolver: noopIdentityResolver(), Retries: 1,
	}, sbFactory, nil).Execute(context.Background(), RowSpec{
		IssueNumber: 42, Branches: map[int]string{42: gateTestBranch}, BaseBranch: "main",
		RenderCfg: prompt.RenderConfig{ReviewCommand: "/sandman review"},
	})
	if factory.created != 2 {
		t.Fatalf("launches=%d, want the attempt plus the owed retry", factory.created)
	}
	if got := countEventsByType(log.snapshot(), "run.retry"); got != 1 {
		t.Fatalf("run.retry events=%d, want 1", got)
	}
	if len(factory.prompts) != 1 {
		t.Fatalf("recorded prompts=%d, want the retry's Task", len(factory.prompts))
	}
	promptText := factory.prompts[0]
	for _, want := range []string{
		prompt.ReviewRequestNextStep,
		"> " + wrongReviewNote,
		"- reason: REVIEW_REQUEST_REQUIRED",
		"A blind review does not count for this gate",
	} {
		if !strings.Contains(promptText, want) {
			t.Fatalf("retry Task lacks %q:\n%s", want, promptText)
		}
	}
	if strings.Contains(promptText, "\n"+wrongReviewNote) {
		t.Fatalf("retry Task kept the wrong review path as a live step:\n%s", promptText)
	}
}
