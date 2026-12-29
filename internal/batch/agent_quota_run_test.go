package batch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func newQuotaFileAgentRun(t *testing.T, quotaPath string, results ...opencodeExecResult) (*AgentRun, *opencodeSequenceSandbox) {
	t.Helper()
	root := t.TempDir()
	agent := config.BuiltInAgentPresets["claude"].Agent("claude")
	sb := &opencodeSequenceSandbox{fakeSandbox: fakeSandbox{workDir: filepath.Join(root, "worktree")}, results: results}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Claude"}, "42-claude", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = agent.Preset
	run.env = agent.Env
	run.runID = "run-1"
	run.batchID = "batch-1"
	run.runFolder = filepath.Join(root, "run")
	run.outputWriter = &bytes.Buffer{}
	run.quotaVocabulary = func() (agentquota.Vocabulary, error) { return agentquota.Load(quotaPath) }
	return run, sb
}

// Every launch reads the phrase file, so an edit made while a batch runs
// changes the next launch's classification without a restart.
func TestAgentRunReadsThePhraseFileOnEveryLaunch(t *testing.T) {
	quotaPath := filepath.Join(t.TempDir(), ".sandman", "agent-quota.md")
	limited := opencodeExecResult{
		stdout: `{"type":"result","subtype":"success","is_error":true,"result":"Provider credits exhausted for today"}` + "\n",
		err:    errors.New("exit status 1"),
	}
	run, _ := newQuotaFileAgentRun(t, quotaPath, limited, limited)

	first := run.Run(context.Background(), &spyRenderer{result: "task"}, config.BuiltInAgentPresets["claude"].Command, prompt.RenderConfig{})
	if first.UsageLimitReached {
		t.Fatal("first launch recognised a phrase the shipped default does not list")
	}
	if data, err := os.ReadFile(quotaPath); err != nil || string(data) != agentquota.DefaultMarkdown() {
		t.Fatalf("first launch did not materialize the shipped default: %v", err)
	}

	if err := os.WriteFile(quotaPath, []byte(agentquota.DefaultMarkdown()+"- provider credits exhausted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := run.Run(context.Background(), &spyRenderer{result: "task"}, config.BuiltInAgentPresets["claude"].Command, prompt.RenderConfig{})
	if !second.UsageLimitReached {
		t.Fatal("second launch ignored a phrase added to the file between launches")
	}
}

// A batch reads the repository's phrase file for its launches: an invalid
// file stops the implementation Run before any agent starts, with the file's
// error and remedy, and spends no ordinary retry.
func TestRunBatch_InvalidPhraseFileStopsTheRunWithoutRetry(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-quota-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	quotaPath := filepath.Join(dir, ".sandman", "agent-quota.md")
	if err := os.MkdirAll(filepath.Dir(quotaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaPath, []byte("# no phrases left\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := &fakeSandbox{workDir: filepath.Join(dir, "worktree")}
	log := &spyEventLog{}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: &config.Config{
			Agent:          "claude",
			Sandbox:        "worktree",
			Retries:        2,
			WorktreeDir:    filepath.Join(dir, "worktrees"),
			Git:            config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"claude": config.BuiltInAgentPresets["claude"].Agent("claude")},
		}},
		log,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Retries: 2, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID})

	if sb.execCalled {
		t.Fatalf("agent launched with an invalid phrase file: %q", sb.execCommand)
	}
	for _, event := range log.snapshot() {
		if event.Type == "run.retry" || event.Type == "run.await" {
			t.Fatalf("unexpected %s event: %#v", event.Type, event.Payload)
		}
		if event.Type != "run.finished" {
			continue
		}
		if event.Payload["status"] != "failure" || event.Payload["reason"] != "AGENT_QUOTA_PHRASES" {
			t.Fatalf("terminal = %#v, want failure AGENT_QUOTA_PHRASES", event.Payload)
		}
		message, _ := event.Payload["error"].(string)
		action, _ := event.Payload["next_action"].(string)
		if !strings.Contains(message, "agent-quota.md") || !strings.Contains(message, "no phrases") {
			t.Fatalf("error = %q, want the phrase file's validation error", message)
		}
		if !strings.Contains(action, ".sandman/agent-quota.md") || !strings.Contains(action, "--continue") {
			t.Fatalf("next_action = %q, want the file remedy and the continuation", action)
		}
		return
	}
	t.Fatalf("no terminal failure event in %#v", log.snapshot())
}

// Review and quota-probe launches are prompt-only Runs; they classify with
// the repository's phrase file too, which the review daemon relies on.
func TestRunBatch_PromptOnlyLaunchClassifiesWithTheRepositoryPhraseFile(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-quota-review-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	quotaPath := filepath.Join(dir, ".sandman", "agent-quota.md")
	if err := os.MkdirAll(filepath.Dir(quotaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaPath, []byte("- reviewer credits exhausted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := &fakeSandbox{
		execStdout: `{"type":"result","subtype":"success","is_error":true,"result":"Reviewer credits exhausted for today"}` + "\n",
		execError:  errors.New("exit status 1"),
	}
	o := newTestOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent: "claude", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees",
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"claude": config.BuiltInAgentPresets["claude"].Agent("claude")},
	}}, &spyEventLog{}, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

	result, _ := o.RunBatch(context.Background(), Request{
		Agent: "claude", PromptConfig: prompt.RenderConfig{PromptFlag: "quota-probe"}, PortalHidden: true,
		RunTS: orchTestRunTS, RunShortID: orchTestRunShortID,
	})

	if !sb.execCalled {
		t.Fatal("prompt-only launch did not start the agent")
	}
	if result == nil || len(result.Runs) != 1 || !result.Runs[0].UsageLimitReached {
		t.Fatalf("result = %+v, want the repository phrase to classify the usage limit", result)
	}
}

// An invalid phrase file refuses the launch before the agent starts and
// carries the file's actionable error.
func TestAgentRunRefusesToLaunchWithAnInvalidPhraseFile(t *testing.T) {
	quotaPath := filepath.Join(t.TempDir(), "agent-quota.md")
	if err := os.WriteFile(quotaPath, []byte("- usage limit\n- USAGE LIMIT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run, sb := newQuotaFileAgentRun(t, quotaPath, opencodeExecResult{stdout: `{"type":"result","is_error":false,"result":"ok"}` + "\n"})

	result := run.Run(context.Background(), &spyRenderer{result: "task"}, config.BuiltInAgentPresets["claude"].Command, prompt.RenderConfig{})

	if len(sb.commands) != 0 {
		t.Fatalf("agent launched with an invalid phrase file: %q", sb.commands)
	}
	if result.Status != "failure" || !errors.Is(result.OperationalError, ErrAgentQuotaVocabulary) {
		t.Fatalf("result = %q / %v, want failure wrapping ErrAgentQuotaVocabulary", result.Status, result.OperationalError)
	}
	for _, want := range []string{quotaPath + ":2:", "duplicate phrase"} {
		if !strings.Contains(result.OperationalError.Error(), want) {
			t.Fatalf("error %q does not contain %q", result.OperationalError, want)
		}
	}
}
