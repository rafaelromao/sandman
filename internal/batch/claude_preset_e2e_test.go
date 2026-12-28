//go:build e2e

package batch

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// TestRunBatch_ClaudePresetWorktreeEndToEnd runs the built-in claude preset
// command through a real git worktree and a real shell against a fake
// `claude` binary on PATH. The first launch stops at a subscription usage
// limit; the run waits for quota recovery and reuses the limited conversation
// without spending an ordinary retry.
func TestRunBatch_ClaudePresetWorktreeEndToEnd(t *testing.T) {
	if !testenv.E2EGateAllowed(testenv.E2EScenarioBatch) {
		t.Skip("set SANDMAN_E2E_GATES=batch (or all) to run the claude preset e2e")
	}

	dir := testenv.MkdirShort(t, "sm-claude-preset-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0o755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	fakeBin := filepath.Join(dir, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatalf("create fake bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "gh"), []byte("#!/bin/sh\nprintf '%s\\n' '[]'\n"), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}
	stateDir := filepath.Join(dir, "claude-state")
	writeFakeClaudeCLI(t, filepath.Join(fakeBin, "claude"), stateDir)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	const issueNumber = 42
	branch := BranchName(issueNumber, "Claude usage limit e2e", "main")
	client := &claudeQuotaGitHubClient{contextRolloverGitHubClient: &contextRolloverGitHubClient{
		fakeGitHubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{issueNumber: {
			Number: issueNumber,
			Title:  "Claude usage limit e2e",
			Body:   "Resume the same conversation after the limit resets.",
			State:  "closed",
		}}},
		stateDir: stateDir,
		branch:   branch,
	}}
	agent := config.BuiltInAgentPresets["claude"].Agent("claude")
	agent.Env["DEMO_TOKEN"] = "invented-token"
	store := &fakeConfigStore{config: &config.Config{
		DefaultAgent:     "claude",
		Agent:            "claude",
		Sandbox:          "worktree",
		WorktreeDir:      ".sandman/worktrees",
		CleanupWorktrees: func() *bool { value := false; return &value }(),
		Git:              config.GitConfig{BaseBranch: "main"},
		AgentProviders:   map[string]config.Agent{"claude": agent},
	}}
	eventLog := &events.JSONLLogger{Path: filepath.Join(dir, ".sandman", "events.jsonl")}
	var waits []time.Duration
	var errorLog bytes.Buffer
	o := newTestOrchestrator(client, &retryRenderer{result: "# Task\n\nReply with SMOKE_OK.\nKeep it short."}, store, eventLog,
		WithErrorLog(&errorLog),
		WithRunSessionOpts(runSessionOptions{
			releaseAwaitCapacity: true,
			awaitWait: func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			},
		}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := o.RunBatch(ctx, Request{Issues: []int{issueNumber}, Retries: 1, Model: "sonnet"})
	if err != nil {
		logged, _ := eventLog.Read()
		t.Fatalf("RunBatch: %v\nevents=%+v\nerror log:\n%s", err, logged, errorLog.String())
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "success" {
		logged, _ := eventLog.Read()
		t.Fatalf("result = %+v, want one successful run\nevents=%+v\nerror log:\n%s", result, logged, errorLog.String())
	}
	if !reflect.DeepEqual(waits, []time.Duration{usageLimitPollInterval}) {
		t.Fatalf("await waits = %v, want one ten-minute quota recovery poll", waits)
	}

	logged, err := eventLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	runID := ""
	awaits := 0
	retries := 0
	for _, event := range logged {
		switch event.Type {
		case "run.started":
			if runID == "" {
				runID = event.RunID
			}
		case "run.await":
			awaits++
		case "run.retry":
			retries++
		}
	}
	if runID == "" || awaits != 1 || retries != 0 {
		t.Fatalf("run id %q, awaits %d, retries %d; events=%+v", runID, awaits, retries, logged)
	}

	worktree, err := filepath.EvalSymlinks(filepath.Join(dir, ".sandman", "worktrees", branch))
	if err != nil {
		t.Fatalf("resolve worktree: %v", err)
	}
	prompt := readFakeClaudeFile(t, stateDir, "launch-1.stdin")
	if task := readFakeClaudeFile(t, stateDir, "launch-1.task"); prompt != task {
		t.Fatalf("first launch stdin holds %d bytes, want the %d bytes of the Task", len(prompt), len(task))
	}
	wantFirst := []string{"-p", "--output-format", "stream-json", "--verbose", "--name", "Sandman " + runID + ": ", "--model", "sonnet"}
	if got := readFakeClaudeArgs(t, stateDir, 1); !reflect.DeepEqual(got, wantFirst) {
		t.Fatalf("first launch argv:\n got %q\nwant %q", got, wantFirst)
	}
	if !strings.Contains(prompt, "Reply with SMOKE_OK.\nKeep it short.") {
		t.Fatalf("prompt on stdin = %q, want the rendered Task", prompt)
	}
	if second, task := readFakeClaudeFile(t, stateDir, "launch-2.stdin"), readFakeClaudeFile(t, stateDir, "launch-2.task"); second != task {
		t.Fatalf("quota continuation stdin holds %d bytes, want the %d bytes of the Task", len(second), len(task))
	}
	wantSecond := []string{"-p", "--output-format", "stream-json", "--verbose", "--resume", "6f1c2a4e-0b7d-4c1a-9a55-2f0e8d3b7c11", "--name", "Sandman " + runID + ": ", "--model", "sonnet"}
	if got := readFakeClaudeArgs(t, stateDir, 2); !reflect.DeepEqual(got, wantSecond) {
		t.Fatalf("quota continuation argv:\n got %q\nwant %q", got, wantSecond)
	}
	for launch := 1; launch <= 2; launch++ {
		env := readFakeClaudeFile(t, stateDir, "launch-"+string(rune('0'+launch))+".env")
		for _, want := range []string{"IS_SANDBOX=1\n", "DISABLE_AUTOUPDATER=1\n", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\n", "DEMO_TOKEN=invented-token\n", "PWD=" + worktree + "\n"} {
			if !strings.Contains(env, want) {
				t.Fatalf("launch %d environment = %q, want %q", launch, env, want)
			}
		}
	}

	runLogs, err := filepath.Glob(filepath.Join(dir, ".sandman", "batches", "*", "runs", runID, "run.log"))
	if err != nil || len(runLogs) != 1 {
		t.Fatalf("run.log glob = %v, %v; want one run log", runLogs, err)
	}
	runLog, err := os.ReadFile(runLogs[0])
	if err != nil {
		t.Fatalf("read run.log: %v", err)
	}
	for _, want := range []string{"Error: You've hit your session limit · resets 3pm", "Result: success"} {
		if !strings.Contains(string(runLog), want) {
			t.Fatalf("run.log = %q, want rendered %q", runLog, want)
		}
	}
	if recorded, err := os.ReadFile(eventLog.Path); err != nil || strings.Contains(string(recorded)+string(runLog)+errorLog.String(), "invented-token") {
		t.Fatalf("a configured environment value is in the event log, the run log or the error log (read error: %v)", err)
	}
	if strings.Contains(string(runLog), `"type":"result"`) {
		t.Fatalf("run.log = %q, want rendered records instead of raw stream-json", runLog)
	}
	if id, ok := ReadAgentSessionID(filepath.Dir(runLogs[0])); !ok || id != "6f1c2a4e-0b7d-4c1a-9a55-2f0e8d3b7c11" {
		t.Fatalf("agent session = %q, %v; want the Claude session in Run details", id, ok)
	}
	if committed := runGit(t, worktree, "show", "HEAD:claude-resumed.txt"); strings.TrimSpace(committed) != "claude resumed" {
		t.Fatalf("retry work = %q, want the committed retry result", committed)
	}
}

type claudeQuotaGitHubClient struct{ *contextRolloverGitHubClient }

func (c *claudeQuotaGitHubClient) FindPRByBranch(ctx context.Context, branch string) (*github.PR, error) {
	pr, err := c.contextRolloverGitHubClient.FindPRByBranch(ctx, branch)
	if err == nil && pr != nil && !pr.Merged {
		pr.State = "open"
		head, _ := os.ReadFile(filepath.Join(c.stateDir, "head"))
		pr.HeadRefOid = strings.TrimSpace(string(head))
	}
	return pr, err
}

func writeFakeClaudeCLI(t *testing.T, path, stateDir string) {
	t.Helper()
	script := strings.ReplaceAll(`#!/bin/sh
set -eu
state_dir=__STATE_DIR__
mkdir -p "$state_dir"
n=$(( $(cat "$state_dir/count" 2>/dev/null || echo 0) + 1 ))
printf '%s\n' "$n" > "$state_dir/count"
for arg in "$@"; do printf '%s\0' "$arg"; done > "$state_dir/launch-$n.args"
printf 'IS_SANDBOX=%s\nDISABLE_AUTOUPDATER=%s\nCLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=%s\nDEMO_TOKEN=%s\nPWD=%s\n' \
  "${IS_SANDBOX:-}" "${DISABLE_AUTOUPDATER:-}" "${CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC:-}" "${DEMO_TOKEN:-}" "$(pwd -P)" > "$state_dir/launch-$n.env"
cp .sandman/task.md "$state_dir/launch-$n.task"
cat > "$state_dir/launch-$n.stdin"
printf '%s\n' '{"type":"system","subtype":"init","session_id":"6f1c2a4e-0b7d-4c1a-9a55-2f0e8d3b7c11"}'
if [ "$n" = 1 ]; then
  git rev-parse HEAD > "$state_dir/head"
  printf '%s\n' '{"type":"result","subtype":"success","is_error":true,"result":"You'"'"'ve hit your session limit · resets 3pm"}'
  exit 1
fi
printf 'claude resumed\n' > claude-resumed.txt
git add claude-resumed.txt
git commit -m 'claude checkpoint' >/dev/null
git rev-parse HEAD > "$state_dir/head"
touch "$state_dir/succeeded"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done"}'
`, "__STATE_DIR__", shellQuoteForTest(stateDir))
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
}

func readFakeClaudeArgs(t *testing.T, stateDir string, launch int) []string {
	t.Helper()
	data := readFakeClaudeFile(t, stateDir, "launch-"+string(rune('0'+launch))+".args")
	return strings.Split(strings.TrimSuffix(data, "\x00"), "\x00")
}

func readFakeClaudeFile(t *testing.T, stateDir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, name))
	if err != nil {
		t.Fatalf("read fake claude %s: %v", name, err)
	}
	return string(data)
}
