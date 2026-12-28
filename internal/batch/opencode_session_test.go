package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

type opencodeExecResult struct {
	stdout string
	stderr string
	err    error
	// during runs after the output is written, while the attempt is still
	// running.
	during func()
}

type opencodeSequenceSandbox struct {
	fakeSandbox
	results  []opencodeExecResult
	commands []string
	// envs holds the environment values handed over with each command.
	envs []map[string]string
}

func (s *opencodeSequenceSandbox) ExecWithEnv(ctx context.Context, command string, env map[string]string, stdout, stderr io.Writer, _ func()) error {
	s.envs = append(s.envs, env)
	return s.Exec(ctx, command, stdout, stderr)
}

func TestOpenCodeOutput_ModelProgressOnlyReportsPositiveStdoutText(t *testing.T) {
	var out strings.Builder
	stdout := newOpenCodeOutput(&out, nil, false)
	stderr := newOpenCodeOutput(&out, nil, true)
	progress := 0
	stdout.setModelProgress(func() { progress++ })
	stderr.setModelProgress(func() { progress++ })
	stream := strings.Join([]string{
		`{"type":"step_start"}`,
		`{"type":"tool","tool":"bash","state":{"status":"completed"}}`,
		`{"type":"error","error":{"message":"usage limit has been reached"}}`,
		`{"type":"text","part":{"text":"provider recovered"}}`,
	}, "\n") + "\n"
	if _, err := stdout.Write([]byte(stream)); err != nil {
		t.Fatal(err)
	}
	if progress != 1 {
		t.Fatalf("stdout model progress calls = %d, want one", progress)
	}
	if _, err := stderr.Write([]byte(`{"type":"text","part":{"text":"stderr must not recover"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if progress != 1 {
		t.Fatalf("stderr model progress calls = %d, want unchanged", progress)
	}
}

func (s *opencodeSequenceSandbox) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	s.commands = append(s.commands, command)
	result := s.results[0]
	s.results = s.results[1:]
	if result.stdout != "" {
		_, _ = io.WriteString(stdout, result.stdout)
	}
	if result.stderr != "" {
		_, _ = io.WriteString(stderr, result.stderr)
	}
	if result.during != nil {
		result.during()
	}
	return result.err
}

func TestPriorOpenCodeSession_CanonicalInvalidDoesNotUseLegacy(t *testing.T) {
	root := t.TempDir()
	layout := paths.NewLayout(&config.Config{}, root)
	canonical := layout.RunSessionPath("batch-1", "run-1")
	legacy := layout.LegacyRunSessionPath("run-1")
	if err := writeAgentSession(legacy, opencodeSessionKind, "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(canonical), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canonical, []byte(`{"provider":"wrong"}`), 0644); err != nil {
		t.Fatal(err)
	}

	_, found, err := priorAgentSession(layout, "batch-1", "run-1", opencodeSessionKind)
	if err == nil || found {
		t.Fatalf("invalid canonical metadata = found %t, err %v; want no identity and an error", found, err)
	}
}

func TestAgentRun_ReusesMissingSessionWithOneTimeFallback(t *testing.T) {
	root := t.TempDir()
	runFolder := filepath.Join(root, "current")
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results: []opencodeExecResult{
			{stdout: `{"type":"error","sessionID":"old","error":{"message":"Session not found"}}` + "\n", err: errors.New("exact session missing")},
			{stdout: `{"type":"text","sessionID":"new","part":{"text":"resumed"}}` + "\n"},
		},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.reuseSession = true
	run.previousBatchID = "prior-batch"
	run.previousRunID = "prior-run"
	run.batchID = "current-batch"
	run.runID = "current-run"
	run.runFolder = runFolder
	run.env = map[string]string{"TEST_ENV": "test-value"}
	layout := paths.NewLayout(&config.Config{}, root)
	if err := writeAgentSession(layout.RunSessionPath("prior-batch", "prior-run"), opencodeSessionKind, "old"); err != nil {
		t.Fatal(err)
	}

	result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if result.Status != "success" {
		t.Fatalf("status = %q, commands=%q, want success", result.Status, sb.commands)
	}
	if len(sb.commands) != 2 {
		t.Fatalf("commands = %d, want exact attempt plus one fallback", len(sb.commands))
	}
	if !strings.Contains(sb.commands[0], "--session 'old'") {
		t.Errorf("exact command = %q, want session selector", sb.commands[0])
	}
	for i, command := range sb.commands {
		if !reflect.DeepEqual(sb.envs[i], run.env) || strings.Contains(command, "test-value") {
			t.Errorf("command %d = %q with environment %q, want %q outside the command", i, command, sb.envs[i], run.env)
		}
	}
	if strings.Contains(sb.commands[1], "--session") || !strings.Contains(sb.commands[1], "--continue") {
		t.Errorf("fallback command = %q, want only --continue", sb.commands[1])
	}
	data, err := os.ReadFile(filepath.Join(runFolder, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"session_id": "new"`) {
		t.Errorf("current metadata = %s, want fallback identity", data)
	}
}

func TestAgentRun_DoesNotFallbackForUnrelatedOpenCodeFailure(t *testing.T) {
	root := t.TempDir()
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results: []opencodeExecResult{{
			stderr: `{"type":"error","error":{"data":{"message":"Authentication failed"}}}` + "\n",
			err:    errors.New("agent failed"),
		}},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.reuseSession = true
	run.previousBatchID = "prior-batch"
	run.previousRunID = "prior-run"
	run.runFolder = filepath.Join(root, "current")
	if err := writeAgentSession(filepath.Join(root, ".sandman", "batches", "prior-batch", "runs", "prior-run", "session.json"), opencodeSessionKind, "old"); err != nil {
		t.Fatal(err)
	}

	result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if len(sb.commands) != 1 {
		t.Fatalf("commands = %d, want no fallback", len(sb.commands))
	}
}

func TestAgentRun_PersistsSessionObservedBeforeFallbackFailure(t *testing.T) {
	root := t.TempDir()
	runFolder := filepath.Join(root, "current")
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results: []opencodeExecResult{
			{stdout: `{"type":"error","sessionID":"old","error":{"message":"Session not found"}}` + "\n", err: errors.New("exact session missing")},
			{stdout: `{"type":"text","sessionID":"new","part":{"text":"before failure"}}` + "\n", err: errors.New("fallback failed")},
		},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.reuseSession = true
	run.previousBatchID = "prior-batch"
	run.previousRunID = "prior-run"
	run.runFolder = runFolder
	if err := writeAgentSession(filepath.Join(root, ".sandman", "batches", "prior-batch", "runs", "prior-run", "session.json"), opencodeSessionKind, "old"); err != nil {
		t.Fatal(err)
	}

	result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	data, err := os.ReadFile(filepath.Join(runFolder, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"session_id": "new"`) {
		t.Errorf("current metadata = %s, want identity observed before fallback failure", data)
	}
}

func TestAgentRun_PersistsSessionObservedBeforeMissingSessionFailure(t *testing.T) {
	root := t.TempDir()
	runFolder := filepath.Join(root, "current")
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results: []opencodeExecResult{{
			stdout: `{"type":"text","sessionID":"new","part":{"text":"before failure"}}` + "\n",
			err:    errors.New("fallback failed"),
		}},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.reuseSession = true
	run.previousBatchID = "prior-batch"
	run.previousRunID = "prior-run"
	run.runFolder = runFolder

	result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	data, err := os.ReadFile(filepath.Join(runFolder, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"session_id": "new"`) {
		t.Errorf("current metadata = %s, want identity observed before fallback failure", data)
	}
}

func TestAgentRun_PreservesReadableOutputWhenOpenCodeFails(t *testing.T) {
	root := t.TempDir()
	runFolder := filepath.Join(root, "current")
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results: []opencodeExecResult{{
			stdout: `{"type":"text","sessionID":"failed-session","part":{"text":"before failure"}}` + "\n",
			err:    errors.New("agent failed"),
		}},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.runID = "current-run"
	run.batchID = "current-batch"
	run.runFolder = runFolder

	if result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{}); result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	data, err := os.ReadFile(filepath.Join(runFolder, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "before failure") {
		t.Fatalf("run log = %q, want output emitted before failure", data)
	}
}

func TestRunExecutor_ContinuedRowSelectsOpenCodeSession(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	worktree := filepath.Join(root, "worktree")
	if err := os.MkdirAll(filepath.Join(worktree, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}
	seedContinuationTask(t, worktree)
	sb := &fakeSandbox{
		workDir:    worktree,
		execStdout: `{"type":"text","sessionID":"new-session","part":{"text":"continued"}}` + "\n",
	}
	factory := &capturingAgentRunFactory{agentRunCh: make(chan *AgentRun, 1)}
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", State: "closed"}}}
	o := newTestOrchestrator(client, &noopRenderer{}, nil, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithRunnableFactory(factory),
		WithErrorLog(io.Discard),
	)
	layout := paths.NewLayout(&config.Config{}, root)
	if err := writeAgentSession(layout.RunSessionPath("prior-batch", "prior-run"), opencodeSessionKind, "prior-session"); err != nil {
		t.Fatal(err)
	}
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: worktree, Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Preset: "opencode", Command: config.BuiltInAgentPresets["opencode"].Command},
		IdentityResolver: noopIdentityResolver(),
		Retries:          0,
	}
	row := RowSpec{
		IssueNumber:         42,
		Mode:                ModeContinue,
		Branches:            map[int]string{42: "42-fix"},
		PreviousRunIDs:      map[int]string{42: "prior-run"},
		PreviousRunBatchIDs: map[int]string{42: "prior-batch"},
		ReuseSession:        true,
		BaseBranch:          "main",
		BatchID:             "current-batch",
		RunTS:               "260827120000",
		RunShortID:          "abcd",
	}
	result, started := o.newRunExecutor(context.Background(), bc, &fakeSandboxFactory{sandbox: sb}, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("executor result = %+v, started=%v; want started row", result, started)
	}
	run := <-factory.agentRunCh
	if !run.reuseSession || run.previousRunID != "prior-run" || run.previousBatchID != "prior-batch" {
		t.Fatalf("AgentRun reuse state = reuse=%v run=%q batch=%q", run.reuseSession, run.previousRunID, run.previousBatchID)
	}
	if !strings.Contains(sb.execCommand, "--session 'prior-session'") {
		t.Fatalf("executed command = %q, want exact prior session", sb.execCommand)
	}
}

func TestRunExecutor_LifecycleRemediationRelaunchReusesCurrentSession(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	worktree := filepath.Join(root, "worktree")
	if err := os.MkdirAll(filepath.Join(worktree, ".sandman"), 0755); err != nil {
		t.Fatal(err)
	}
	seedContinuationTask(t, worktree)
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: worktree},
		results: []opencodeExecResult{
			{stdout: `{"type":"text","sessionID":"lifecycle-session","part":{"text":"first"}}` + "\n"},
			{stdout: `{"type":"text","sessionID":"lifecycle-session","part":{"text":"second"}}` + "\n"},
		},
	}
	factory := &capturingAgentRunFactory{agentRunCh: make(chan *AgentRun, 2)}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", State: "open"}},
		PRs: map[string]*github.PR{gateTestBranch: {
			Number:           7,
			State:            "open",
			HeadRefOid:       "current-sha",
			HeadRefName:      gateTestBranch,
			MergeStateStatus: "CLEAN",
			// A failed current-head CI check is implementor-owned
			// remediation and authorizes this in-session relaunch; a bare
			// aggregate approval does not (issue #2743).
			StatusCheckRollup: "failure",
			ReviewDecision:    "CHANGES_REQUESTED",
		}},
	}
	runOpts := gateTestRunOptions()
	runOpts.awaitResumeMax = 1
	sandboxFactory := sandboxFactoryFunc(func(string, string, string, string, sandbox.Container) sandbox.Sandbox { return sb })
	log := &spyEventLog{}
	o := newTestOrchestrator(client, &retryRenderer{result: "rendered prompt"}, &fakeConfigStore{config: &config.Config{
		Agent:          "opencode",
		DefaultAgent:   "opencode",
		WorktreeDir:    worktree,
		Sandbox:        "worktree",
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: config.BuiltInAgentPresets["opencode"].Command}},
	}}, log,
		WithSandboxFactory(sandboxFactory),
		WithRunnableFactory(factory),
		WithRunSessionOpts(runOpts),
		WithErrorLog(io.Discard),
	)
	bc := BatchConfig{
		Cfg:              &config.Config{WorktreeDir: worktree, Git: config.GitConfig{BaseBranch: "main"}},
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Preset: "opencode", Command: config.BuiltInAgentPresets["opencode"].Command},
		IdentityResolver: noopIdentityResolver(),
		Retries:          0,
	}
	row := RowSpec{
		IssueNumber: 42,
		Branches:    map[int]string{42: gateTestBranch},
		BaseBranch:  "main",
		BatchID:     "lifecycle-batch",
		RunTS:       "260827120001",
		RunShortID:  "abcd",
	}
	result, started := o.newRunExecutor(context.Background(), bc, sandboxFactory, nil).Execute(context.Background(), row)
	if !started {
		t.Fatalf("lifecycle executor result = %+v, started=%v", result, started)
	}
	first := <-factory.agentRunCh
	var second *AgentRun
	select {
	case second = <-factory.agentRunCh:
	default:
		t.Fatalf("lifecycle remediation did not relaunch: result=%+v events=%+v commands=%v", result, log.snapshot(), sb.commands)
	}
	if first.reuseSession {
		t.Fatal("initial lifecycle launch unexpectedly reused a session")
	}
	if !second.reuseSession {
		t.Fatal("lifecycle relaunch did not opt into session reuse")
	}
	if !strings.Contains(sb.commands[1], "--session 'lifecycle-session'") {
		t.Fatalf("lifecycle relaunch command = %q, want current session", sb.commands[1])
	}
}

func TestOpenCodeOutput_OnlyExactErrorEventTriggersSessionFallback(t *testing.T) {
	var out strings.Builder
	parsed := newOpenCodeOutput(&out, io.Discard, true)
	_, _ = parsed.Write([]byte(" Session not found \n"))
	if parsed.SessionNotFound() {
		t.Fatal("surrounding stderr whitespace must not trigger session fallback")
	}
	_, _ = parsed.Write([]byte(`{"type":"text","part":{"text":"Session not found while explaining"}}` + "\n"))
	if parsed.SessionNotFound() {
		t.Fatal("ordinary text must not trigger session fallback")
	}
	_, _ = parsed.Write([]byte(`{"type":"error","error":{"data":{"message":"Session   not found"}}}` + "\n"))
	if !parsed.SessionNotFound() {
		t.Fatal("normalized exact error event should trigger session fallback")
	}
	if !strings.Contains(out.String(), "Session not found\n") {
		t.Fatalf("normalized error output = %q, want readable normalized message", out.String())
	}
}

func TestOpenCodeOutput_PreservesContextErrorMarker(t *testing.T) {
	var out strings.Builder
	parsed := newOpenCodeOutput(&out, io.Discard, true)
	_, _ = parsed.Write([]byte(`{"type":"error","error":{"message":"prompt is too long"}}` + "\n"))
	if got := out.String(); got != "Error: prompt is too long\n" {
		t.Fatalf("structured error output = %q, want detector-compatible marker", got)
	}
}

func TestOpenCodeOutput_PreservesFirstSessionAcrossStreams(t *testing.T) {
	var out, warning strings.Builder
	capture := &opencodeSessionCapture{}
	stdout := newSharedOpenCodeOutput(&out, &warning, false, capture)
	stderr := newSharedOpenCodeOutput(&out, &warning, true, capture)
	_, _ = stdout.Write([]byte(`{"type":"text","sessionID":"first","part":{"text":"hello"}}` + "\n"))
	_, _ = stderr.Write([]byte(`{"type":"text","sessionID":"second","part":{"text":"warning"}}` + "\n"))
	if got := stderr.SessionID(); got != "first" {
		t.Fatalf("session id = %q, want first observed id", got)
	}
	if !strings.Contains(warning.String(), "conflicting OpenCode session IDs") {
		t.Fatalf("expected conflicting-ID warning, got %q", warning.String())
	}
}

func TestOpenCodeOutput_ParsesMultipleEventsInOneWrite(t *testing.T) {
	var out strings.Builder
	parsed := newOpenCodeOutput(&out, io.Discard, false)
	input := []byte(`{"type":"text","sessionID":"first","part":{"text":"hello"}}` + "\n" +
		`{"type":"text","sessionID":"first","part":{"text":"world"}}` + "\n")
	if _, err := parsed.Write(input); err != nil {
		t.Fatalf("write returned error: %v", err)
	}
	if got := parsed.SessionID(); got != "first" {
		t.Fatalf("session id = %q, want first", got)
	}
	if out.String() != "hello\nworld\n" {
		t.Fatalf("output = %q, want both event texts", out.String())
	}
}

func TestOpenCodeOutput_PreservesMalformedLineAndWarns(t *testing.T) {
	var out, warning strings.Builder
	parsed := newOpenCodeOutput(&out, &warning, false)
	_, _ = parsed.Write([]byte("not-json\n"))
	if out.String() != "not-json\n" {
		t.Fatalf("output = %q, want original malformed line", out.String())
	}
	if !strings.Contains(warning.String(), "malformed OpenCode event") {
		t.Fatalf("warning = %q, want malformed-event diagnostic", warning.String())
	}
}

func TestOpenCodeOutput_SuppressesStructuralEvents(t *testing.T) {
	var out strings.Builder
	parsed := newOpenCodeOutput(&out, io.Discard, false)
	input := []byte(`{"type":"step_start","sessionID":"ses_42","part":{"type":"step-start"}}` + "\n" +
		`{"type":"tool","part":{"tool":"read"}}` + "\n" +
		`{"type":"step_finish","part":{"reason":"tool-calls","type":"step-finish"}}` + "\n" +
		`{"type":"text","part":{"text":"Finished reviewing."}}` + "\n")
	if _, err := parsed.Write(input); err != nil {
		t.Fatalf("write returned error: %v", err)
	}
	if got := out.String(); got != "→ Read\nFinished reviewing.\n" {
		t.Fatalf("output = %q, want only human-readable events", got)
	}
	if got := parsed.SessionID(); got != "ses_42" {
		t.Fatalf("session id = %q, want session from suppressed event", got)
	}
}

func TestOpenCodeOutput_CapturesRerunEvidenceOnlyFromCompletedHelperToolInvocation(t *testing.T) {
	var out strings.Builder
	var parsed outputParser = newOpenCodeOutput(&out, io.Discard, false)
	reporter, ok := parsed.(ciRerunActionReporter)
	if !ok {
		t.Fatal("OpenCode output parser does not expose trusted helper invocation evidence")
	}
	evidence := ciRerunActionEvidence{
		Protocol: "ci-rerun/v1", State: "waiting", Reason: "workflow-still-running",
		Repository: "owner/repo", PullRequest: 17, SourceHeadSHA: "source-head",
		TestedSHA: "tested-merge-sha", Diagnosis: "transient-provider-timeout",
		RunID: "101", JobID: "987654321", JobName: "opencode-canary", ObservedAttempt: 2,
	}
	receipt, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	command := `sh "$HOME/.agents/skills/sandman/implement/ci-rerun-v1.sh" --repository owner/repo --pull-request 17 --head-sha source-head --tested-sha tested-merge-sha --run-id 101 --job-id 987654321 --diagnosis transient-provider-timeout`
	writeEvent := func(event map[string]any) {
		t.Helper()
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parsed.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	writeEvent(map[string]any{"type": "text", "part": map[string]any{"text": string(receipt)}})
	if got := reporter.CIRerunAction(); got != nil {
		t.Fatalf("ordinary model text authorized a helper wait: %+v", got)
	}
	writeEvent(map[string]any{
		"type": "tool_use",
		"part": map[string]any{"tool": "bash", "state": map[string]any{
			"status": "completed", "input": map[string]any{"command": command}, "output": string(receipt),
		}},
	})
	got := reporter.CIRerunAction()
	if got == nil || got.RunID != evidence.RunID || got.JobID != evidence.JobID || got.State != "waiting" {
		t.Fatalf("completed helper invocation evidence = %+v, want %+v", got, evidence)
	}
}

func TestOpenCodeOutput_FormatsUnhandledValidJSON(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "object", input: `{"type":"future_event","detail":"keep me"}` + "\n", want: "{\n  \"detail\": \"keep me\",\n  \"type\": \"future_event\"\n}\n"},
		{name: "array", input: `["future",true]` + "\n", want: "[\n  \"future\",\n  true\n]\n"},
		{name: "scalar", input: `42` + "\n", want: "42\n"},
		{name: "null", input: `null` + "\n", want: "null\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			parsed := newOpenCodeOutput(&out, io.Discard, false)
			if _, err := parsed.Write([]byte(tc.input)); err != nil {
				t.Fatalf("write returned error: %v", err)
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenCodeOutput_PreservesLargeUnhandledJSON(t *testing.T) {
	var out strings.Builder
	parsed := newOpenCodeOutput(&out, io.Discard, false)
	detail := strings.Repeat("x", 2048)
	input := `{"detail":"` + detail + `"}` + "\n"
	if _, err := parsed.Write([]byte(input)); err != nil {
		t.Fatalf("write returned error: %v", err)
	}
	if got := out.String(); !strings.Contains(got, detail) {
		t.Fatalf("output omitted large JSON detail")
	}
}

func TestOpenCodeOutput_RendersToolDetails(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "read with filePath",
			input: `{"type":"tool_use","part":{"tool":"read","state":{"status":"completed","input":{"filePath":"/tmp/foo.txt"}}}}` + "\n",
			want:  "→ Read /tmp/foo.txt\n",
		},
		{
			name:  "read with offset and limit",
			input: `{"type":"tool_use","part":{"tool":"read","state":{"status":"completed","input":{"filePath":"/tmp/foo.txt","offset":20,"limit":10}}}}` + "\n",
			want:  "→ Read /tmp/foo.txt (offset 20, limit 10)\n",
		},
		{
			name:  "grep with pattern and path",
			input: `{"type":"tool_use","part":{"tool":"grep","state":{"status":"completed","input":{"pattern":"hello.*world","path":"/tmp/demo"}}}}` + "\n",
			want:  "✱ Grep \"hello.*world\" in /tmp/demo\n",
		},
		{
			name:  "grep shows the include filter when a path is also present",
			input: `{"type":"tool_use","part":{"tool":"grep","state":{"status":"completed","input":{"pattern":"hello.*world","path":"/tmp/demo","include":"**/*.go"}}}}` + "\n",
			want:  "✱ Grep \"hello.*world\" in /tmp/demo (include **/*.go)\n",
		},
		{
			name:  "glob with pattern",
			input: `{"type":"tool_use","part":{"tool":"glob","state":{"status":"completed","input":{"pattern":"**/*.go","path":"/tmp"}}}}` + "\n",
			want:  "✱ Glob \"**/*.go\" in /tmp\n",
		},
		{
			name:  "bash with command",
			input: `{"type":"tool_use","part":{"tool":"bash","state":{"status":"completed","input":{"command":"ls -la /tmp/foo"}}}}` + "\n",
			want:  "$ ls -la /tmp/foo\n",
		},
		{
			name:  "skill with name",
			input: `{"type":"tool_use","part":{"tool":"skill","state":{"status":"completed","input":{"name":"recall"}}}}` + "\n",
			want:  "→ Skill \"recall\"\n",
		},
		{
			name:  "edit with filePath",
			input: `{"type":"tool_use","part":{"tool":"edit","state":{"status":"completed","input":{"filePath":"/tmp/foo.txt"}}}}` + "\n",
			want:  "→ Edit /tmp/foo.txt\n",
		},
		{
			name:  "apply patch with target",
			input: `{"type":"tool_use","part":{"tool":"apply_patch","state":{"status":"completed","input":{"patchText":"*** Begin Patch\n*** Update File: /tmp/foo.txt\n@@\n-old\n+new\n*** End Patch"}}}}` + "\n",
			want:  "→ Edit /tmp/foo.txt\n",
		},
		{
			name:  "todowrite count",
			input: `{"type":"tool_use","part":{"tool":"todowrite","state":{"status":"completed","input":{"todos":[{"content":"a","status":"pending"}]}}}}` + "\n",
			want:  "→ Task 1 todos (pending: 1)\n",
		},
		{
			name:  "unknown tool input",
			input: `{"type":"tool_use","part":{"tool":"deploy","state":{"status":"completed","input":{"environment":"staging"}}}}` + "\n",
			want:  "deploy {\"environment\":\"staging\"}\n",
		},
		{
			name:  "bash error status",
			input: `{"type":"tool_use","part":{"tool":"read","state":{"status":"error","input":{"filePath":"/etc/hosts"},"error":"The user rejected permission"}}}` + "\n",
			want:  "→ Read /etc/hosts (error: The user rejected permission)\n",
		},
		{
			name:  "pty spawn with command args description and session",
			input: `{"type":"tool_use","part":{"tool":"pty_spawn","state":{"status":"completed","input":{"command":"npm","args":["run","dev"],"description":"Start development server"},"output":{"id":"pty_123"}}}}` + "\n",
			want:  "→ PTY Spawn npm [\"run\",\"dev\"] (Start development server) [pty_123]\n",
		},
		{
			name:  "pty read preserves session output and error",
			input: `{"type":"tool_result","part":{"tool":"pty_read","state":{"status":"error","input":{"id":"pty_123"},"output":"server ready","error":"read failed"}}}` + "\n",
			want:  "→ PTY Read pty_123 output \"server ready\" (error: read failed)\n",
		},
		{
			name:  "pty write preserves input",
			input: `{"type":"tool_use","part":{"tool":"pty_write","state":{"status":"completed","input":{"id":"pty_123","data":"status\n"}}}}` + "\n",
			want:  "→ PTY Write pty_123 \"status\"\n",
		},
		{
			name:  "pty kill preserves session",
			input: `{"type":"tool_use","part":{"tool":"pty_kill","state":{"status":"completed","input":{"id":"pty_123"}}}}` + "\n",
			want:  "→ PTY Kill pty_123\n",
		},
		{
			name:  "pty list has a marker-led label",
			input: `{"type":"tool_use","part":{"tool":"pty_list","state":{"status":"completed","input":{}}}}` + "\n",
			want:  "→ PTY List\n",
		},
		{
			name:  "task uses its description",
			input: `{"type":"tool_use","part":{"tool":"task","state":{"status":"completed","input":{"description":"Review CI standards"}}}}` + "\n",
			want:  "→ Task Review CI standards\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			parsed := newOpenCodeOutput(&out, io.Discard, false)
			if _, err := parsed.Write([]byte(tc.input)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentRun_OpenCodeIgnoresAnotherAgentsSessionIdentity(t *testing.T) {
	root := t.TempDir()
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results:     []opencodeExecResult{{stdout: `{"type":"step_start","sessionID":"new"}` + "\n"}},
	}
	layout := paths.NewLayout(&config.Config{}, root)
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, layout)
	run.preset = "opencode"
	run.reuseSession = true
	run.previousBatchID = "prior-batch"
	run.previousRunID = "prior-run"
	run.batchID = "current-batch"
	run.runID = "current-run"
	run.runFolder = filepath.Join(root, "current-run")
	var warnings bytes.Buffer
	run.sessionWarning = &warnings
	// The preset changed under the same Run: the prior record is Claude's.
	if err := writeAgentSession(layout.RunSessionPath("prior-batch", "prior-run"), claudeSessionKind, "6f1c2a4e-0b7d-4c1a-9a55-2f0e8d3b7c11"); err != nil {
		t.Fatal(err)
	}

	result := run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if len(sb.commands) != 1 || strings.Contains(sb.commands[0], "--session") {
		t.Fatalf("commands = %q, want one launch without another agent's session", sb.commands)
	}
	if !strings.Contains(warnings.String(), `unsupported session protocol "claude-session/v1"`) {
		t.Fatalf("warnings = %q, want the rejected identity reported", warnings.String())
	}
}

// sessionWhileRunning reports the agent session recorded in runDir while the
// attempt is still running, waiting briefly for buffered output to reach the
// parsers.
func sessionWhileRunning(runDir string, got *string) func() {
	return func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if id, ok := ReadAgentSessionID(runDir); ok {
				*got = id
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestAgentRun_OpenCodeRecordsSessionWhileTheAttemptRuns(t *testing.T) {
	root := t.TempDir()
	runFolder := filepath.Join(root, "run")
	var during string
	sb := &opencodeSequenceSandbox{
		fakeSandbox: fakeSandbox{workDir: root},
		results:     []opencodeExecResult{{stdout: `{"type":"step_start","sessionID":"ses_live"}` + "\n", during: sessionWhileRunning(runFolder, &during)}},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42}, "42-fix", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "opencode"
	run.runFolder = runFolder
	run.Run(context.Background(), &spyRenderer{result: "prompt"}, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if during != "ses_live" {
		t.Fatalf("session while running = %q, want ses_live recorded before the agent exits", during)
	}
}
