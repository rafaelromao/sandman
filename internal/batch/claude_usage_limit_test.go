package batch

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// Reconstructed terminal record matching the incident's rendered result.
const claudeLongSessionUsageLimitResult = `{"type":"result","subtype":"success","is_error":true,"num_turns":209,"duration_ms":2265000,"total_cost_usd":9.26,"result":"You've hit your session limit · resets 4am (UTC)"}`

func TestUsageLimitAwait_ClaudeResumesTheExactRecordedSession(t *testing.T) {
	testClaudeUsageLimitRecovery(t, false)
}

func TestUsageLimitAwait_ClaudeSchedulesAtProviderReset(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	testClaudeUsageLimitRecovery(t, false, now, now.Add(37*time.Minute))
}

// Claude Code 2.1.337 reports the session limit as the 5-hour limit. This is
// the wording of a Run that spent its ordinary retries instead of waiting.
func TestUsageLimitAwait_ClaudeFiveHourLimitSchedulesAtProviderReset(t *testing.T) {
	now := time.Date(2026, time.December, 9, 0, 13, 25, 0, time.UTC)
	reset := time.Date(2026, time.December, 9, 2, 50, 0, 0, time.UTC)
	testClaudeUsageLimitRecoveryWithMessage(t, "You've hit your 5-hour limit · resets 2:50am (UTC)", false, now, reset)
}

func TestAFKContinuityContract_ClaudeLimitWithHistoricalClosedPR(t *testing.T) {
	testClaudeUsageLimitRecovery(t, true)
}

func testClaudeUsageLimitRecovery(t *testing.T, historicalClosedPR bool, resetTimes ...time.Time) {
	t.Helper()
	testClaudeUsageLimitRecoveryWithMessage(t, "You've hit your session limit", historicalClosedPR, resetTimes...)
}

func testClaudeUsageLimitRecoveryWithMessage(t *testing.T, limitMessage string, historicalClosedPR bool, resetTimes ...time.Time) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	initGitRepo(t, root)

	const branch = "42-claude-limit"
	sb := &claudeUsageLimitSandbox{workDir: filepath.Join(root, "worktree"), failures: 1}
	log := &spyEventLog{}
	var waits []time.Duration
	waitFor := usageLimitPollInterval
	var now time.Time
	if len(resetTimes) == 2 {
		now = resetTimes[0]
		resetAt := resetTimes[1]
		waitFor = resetAt.Sub(now)
		sb.limitStream = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` +
			strconv.FormatInt(resetAt.Unix(), 10) +
			`}}` + "\n" +
			`{"type":"result","subtype":"error","is_error":true,"result":"` + limitMessage + `"}` + "\n"
	}
	client := &reviewWaitSchedulerGitHubClient{fakeGitHubClient: fakeGitHubClient{
		issues: map[int]*github.Issue{42: {Number: 42, Title: "Claude usage limit", State: "closed"}},
		prs:    map[string]*github.PR{branch: {Number: 7, State: "open", Body: "Closes #42", HeadRefName: branch}},
	}}
	if historicalClosedPR {
		sb.limitStream = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"five_hour","utilization":0.99}}` + "\n" +
			`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour"}}` + "\n" +
			claudeLongSessionUsageLimitResult + "\n"
		client.setPR(branch, func(pr *github.PR) {
			pr.State = "closed"
			pr.HeadRefOid = "historical-head"
			pr.UpdatedAt = time.Now().Add(-24 * time.Hour)
		})
	}
	sb.onSuccess = func() {
		client.setPR(branch, func(pr *github.PR) {
			pr.Number = 8 // Recovery publishes a new PR, rather than reopening history.
			pr.HeadRefOid = "current-head"
			pr.State, pr.Merged = "merged", true
		})
	}
	cfg := &config.Config{
		Agent:          "claude",
		DefaultAgent:   "claude",
		Sandbox:        "worktree",
		WorktreeDir:    filepath.Join(root, "worktrees"),
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"claude": config.BuiltInAgentPresets["claude"].Agent("claude")},
	}
	o := NewOrchestrator(client, &retryRenderer{result: "# Task\n\nRetry safely."}, &fakeConfigStore{config: cfg}, log,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&claudeUsageLimitSandboxFactory{sandbox: sb}),
		WithRunnableFactory(&usageLimitRetryRunnableFactory{}),
		WithRunSessionOpts(runSessionOptions{
			currentHead:          func(string) (string, error) { return "current-head", nil },
			releaseAwaitCapacity: true,
			now: func() time.Time {
				if !now.IsZero() {
					return now
				}
				return time.Now()
			},
			awaitWait: func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			},
		}),
	)
	result, err := o.RunBatch(context.Background(), Request{
		Issues:            []int{42},
		Branches:          map[int]string{42: branch},
		Agent:             "claude",
		Model:             "sonnet",
		Retries:           1,
		Parallel:          1,
		RunIdleTimeout:    0,
		RunIdleTimeoutSet: true,
		RunTS:             "260925151914",
		RunShortID:        "claud",
	})
	if result == nil {
		t.Fatalf("run batch result is nil: %v", err)
	}

	if result.Runs[0].Status != "success" {
		t.Fatalf("status = %q, want success after the limit resets", result.Runs[0].Status)
	}
	if len(waits) != 1 || waits[0] != waitFor {
		t.Fatalf("await waits = %v, want one usage-limit wait of %v", waits, waitFor)
	}
	commands := sb.commandsSnapshot()
	if len(commands) != 2 {
		t.Fatalf("commands = %q, want the limited launch and one re-entry", commands)
	}
	if strings.Contains(commands[0], "--resume") || strings.Contains(commands[0], "--continue") {
		t.Fatalf("first command = %q, want a fresh conversation", commands[0])
	}
	for i, command := range commands {
		if !strings.Contains(command, "claude -p --output-format stream-json --verbose") || !strings.Contains(command, "--model 'sonnet'") {
			t.Fatalf("command[%d] = %q, want the claude preset with the requested model", i, command)
		}
	}
	if !strings.Contains(commands[1], " --resume '"+recordedClaudeSession+"' ") || strings.Contains(commands[1], "--continue") {
		t.Fatalf("re-entry command = %q, want the exact recorded session and no --continue", commands[1])
	}
	if got := countEventsByType(log.snapshot(), "run.await"); got != 1 {
		t.Fatalf("run.await events = %d, want 1", got)
	}
	if got := countEventsByType(log.snapshot(), "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	var originalRunID string
	quotaReadySeen := false
	for _, event := range log.snapshot() {
		if event.Type == "run.started" {
			originalRunID = event.RunID
		}
		if originalRunID != "" && event.RunID != originalRunID {
			t.Fatalf("recovery changed RunID from %q to %q", originalRunID, event.RunID)
		}
		if event.Type == "run.finished" && event.Payload["status"] == "failure" {
			t.Fatalf("quota recovery terminal-failed: %#v", event.Payload)
		}
		if event.Type == "run.await" && event.Payload["await_reason"] != "usage-limit" {
			t.Fatalf("run.await payload = %#v, want await_reason usage-limit", event.Payload)
		}
		if event.Type == "run.await" && len(resetTimes) == 2 {
			if got := event.Payload["usage_limit_provider_reset_unix_seconds"]; got != resetTimes[1].Unix() {
				t.Fatalf("run.await provider reset = %#v, want %d", got, resetTimes[1].Unix())
			}
			deadline, ok := event.Payload["usage_limit_deadline_unix_seconds"].(int64)
			if !ok {
				if integer, isInt := event.Payload["usage_limit_deadline_unix_seconds"].(int); isInt {
					deadline, ok = int64(integer), true
				}
			}
			if !ok || deadline != resetTimes[0].Add(usageLimitRetryWindow).Unix() {
				t.Fatalf("usage-limit exhaustion estimate = %#v, want %d", event.Payload["usage_limit_deadline_unix_seconds"], resetTimes[0].Add(usageLimitRetryWindow).Unix())
			}
			if deadline == resetTimes[1].Unix() {
				t.Fatalf("usage-limit exhaustion estimate aliases provider reset: %d", deadline)
			}
		}
		if event.Type == "run.capacity_queued" && len(resetTimes) == 2 && event.Payload["usage_limit_probe"] == true {
			quotaReadySeen = true
			if got := event.Payload["usage_limit_provider_reset_unix_seconds"]; got != resetTimes[1].Unix() {
				t.Fatalf("quota-ready provider reset = %#v, want %d", got, resetTimes[1].Unix())
			}
			if got := event.Payload["usage_limit_waited_seconds"]; got != int(waitFor/time.Second) {
				t.Fatalf("quota-ready completed wait = %#v, want %d seconds", got, int(waitFor/time.Second))
			}
		}
	}
	if len(resetTimes) == 2 && !quotaReadySeen {
		t.Fatal("quota recovery did not persist ready evidence")
	}
}

func TestUsageLimitAwait_ExcludesCustomClaudeCommand(t *testing.T) {
	session := runSession{
		issueNumber: 42,
		agentCfg:    config.Agent{Preset: "claude", Command: "claude -p {{.PromptFile}} | jq ."},
	}
	if session.shouldAwaitUsageLimit(AgentRunResult{UsageLimitReached: true}) {
		t.Fatal("custom claude-preset command unexpectedly entered usage-limit waiting")
	}
	session.agentCfg.Command = config.BuiltInAgentPresets["claude"].Command
	if !session.shouldAwaitUsageLimit(AgentRunResult{UsageLimitReached: true}) {
		t.Fatal("built-in claude command did not enter usage-limit waiting")
	}
}

type claudeUsageLimitSandbox struct {
	workDir     string
	failures    int
	onSuccess   func()
	limitStream string

	mu       sync.Mutex
	attempts int
	commands []string
}

func (s *claudeUsageLimitSandbox) Start(sandbox.SandboxStart) error {
	return os.MkdirAll(filepath.Join(s.workDir, ".sandman"), 0o755)
}

func (s *claudeUsageLimitSandbox) Exec(_ context.Context, command string, stdout, _ io.Writer) error {
	s.mu.Lock()
	s.attempts++
	attempt := s.attempts
	s.commands = append(s.commands, command)
	s.mu.Unlock()
	_, _ = io.WriteString(stdout, `{"type":"system","subtype":"init","session_id":"`+recordedClaudeSession+`"}`+"\n")
	if attempt <= s.failures {
		stream := s.limitStream
		if stream == "" {
			stream = strings.Replace(claudeUsageLimitResult, " · resets 3pm (America/Sao_Paulo)", "", 1) + "\n"
		}
		_, _ = io.WriteString(stdout, stream)
		return errors.New("exit status 1")
	}
	_, _ = io.WriteString(stdout, `{"type":"result","subtype":"success","is_error":false,"result":"done"}`+"\n")
	if s.onSuccess != nil {
		s.onSuccess()
	}
	return nil
}

func (s *claudeUsageLimitSandbox) ExecInteractive(context.Context, string) error { return nil }
func (s *claudeUsageLimitSandbox) Stop() error                                   { return nil }
func (s *claudeUsageLimitSandbox) WorkDir() string                               { return s.workDir }
func (s *claudeUsageLimitSandbox) RepoPath() string                              { return filepath.Dir(s.workDir) }
func (s *claudeUsageLimitSandbox) Process() sandbox.Process                      { return nil }
func (s *claudeUsageLimitSandbox) RestoreHostPaths() error                       { return nil }
func (s *claudeUsageLimitSandbox) WritePrompt(content string) error {
	return os.WriteFile(filepath.Join(s.workDir, ".sandman", "task.md"), []byte(content), 0o644)
}

func (s *claudeUsageLimitSandbox) commandsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

type claudeUsageLimitSandboxFactory struct {
	sandbox *claudeUsageLimitSandbox
}

func (f *claudeUsageLimitSandboxFactory) NewSandbox(string, string, string, string, sandbox.Container) sandbox.Sandbox {
	return f.sandbox
}

var _ sandbox.Sandbox = (*claudeUsageLimitSandbox)(nil)
