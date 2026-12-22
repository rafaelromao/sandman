package batch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

type fakeProcess struct {
	mu            sync.Mutex
	sigTermCalled bool
	killCalled    bool
	killed        chan struct{}
}

func makeFakeProcess() *fakeProcess {
	return &fakeProcess{killed: make(chan struct{})}
}

func (p *fakeProcess) Signal(sig os.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sig == syscall.SIGTERM {
		p.sigTermCalled = true
	}
	return nil
}

func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	p.killCalled = true
	killed := p.killed
	p.mu.Unlock()
	if killed != nil {
		select {
		case <-killed:
		default:
			close(killed)
		}
	}
	return nil
}

func (p *fakeProcess) WaitDone() <-chan struct{} {
	if p.killed == nil {
		p.killed = make(chan struct{})
	}
	return p.killed
}

// sigTermObserved returns true if Signal(SIGTERM) has been called. Safe
// to read concurrently with Signal/Kill.
func (p *fakeProcess) sigTermObserved() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sigTermCalled
}

// killObserved returns true if Kill has been called. Safe to read
// concurrently with Signal/Kill.
func (p *fakeProcess) killObserved() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killCalled
}

type fakeSandbox struct {
	mu sync.Mutex

	startCalled        bool
	startErr           error
	startOpts          sandbox.SandboxStart
	writePromptCalled  bool
	writePromptContent string
	writePromptError   error

	execCalled             bool
	execInteractiveCalled  bool
	execCommand            string
	execEnv                map[string]string
	execError              error
	execStdout             string
	execStderr             string
	execFunc               func(context.Context, string, io.Writer, io.Writer) error
	process                *fakeProcess
	stopCalled             bool
	stopError              error
	stopFunc               func() error
	workDir                string
	repoPath               string
	restoreHostPathsCalled bool
	restoreHostPathsFunc   func() error
}

func (f *fakeSandbox) Start(opts sandbox.SandboxStart) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalled = true
	f.startOpts = opts
	return f.startErr
}
func (f *fakeSandbox) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	f.mu.Lock()
	f.execCalled = true
	f.execCommand = command
	stdoutStr := f.execStdout
	stderrStr := f.execStderr
	execErr := f.execError
	execFunc := f.execFunc
	f.mu.Unlock()
	if execFunc != nil {
		return execFunc(ctx, command, stdout, stderr)
	}
	if stdout != nil && stdoutStr != "" {
		stdout.Write([]byte(stdoutStr))
	}
	if stderr != nil && stderrStr != "" {
		stderr.Write([]byte(stderrStr))
	}
	return execErr
}

// envFakeSandbox is a fakeSandbox that takes environment values and records
// the last ones in execEnv. The method is not on fakeSandbox itself: doubles
// that embed it and override Exec would lose their override.
type envFakeSandbox struct {
	*fakeSandbox
}

func (s envFakeSandbox) ExecWithEnv(ctx context.Context, command string, env map[string]string, stdout, stderr io.Writer, _ func()) error {
	s.mu.Lock()
	s.execEnv = env
	s.mu.Unlock()
	return s.Exec(ctx, command, stdout, stderr)
}

func TestAgentRun_ClaudeWiresQuotaSignalsThroughRawParser(t *testing.T) {
	root := t.TempDir()
	progressSeen := make(chan struct{})
	limitSeen := make(chan struct{})
	allowPositive := make(chan struct{})
	releaseLimit := make(chan struct{})
	releaseDone := make(chan struct{})
	var progressCalls, limitCalls int

	sb := &fakeSandbox{
		workDir: filepath.Join(root, "worktree"),
		execFunc: func(_ context.Context, _ string, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, `{"type":"assistant","error":"rate_limit","message":{"content":[{"type":"text","text":"You've hit your session limit"}]}}`+"\n")
			<-allowPositive
			_, _ = io.WriteString(stdout, `{"type":"assistant","message":{"content":[{"type":"text","text":"provider recovered"}]}}`+"\n")
			<-releaseLimit
			_, _ = io.WriteString(stdout, claudeUsageLimitResult+"\n")
			<-releaseDone
			return errors.New("exit status 1")
		},
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Claude quota"}, "42-claude", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = "claude"
	agent := config.BuiltInAgentPresets["claude"].Agent("claude")
	run.setQuotaSignals(func() {
		progressCalls++
		progressSeen <- struct{}{}
	}, func() {
		limitCalls++
		limitSeen <- struct{}{}
	})

	done := make(chan AgentRunResult, 1)
	go func() {
		done <- run.Run(context.Background(), &spyRenderer{result: "task"}, agent.Command, prompt.RenderConfig{})
	}()
	select {
	case <-progressSeen:
		t.Fatal("error-marked assistant output reopened quota admission")
	case <-time.After(100 * time.Millisecond):
	}
	close(allowPositive)
	select {
	case <-progressSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("model progress callback was not delivered before execution returned")
	}
	if progressCalls != 1 {
		t.Fatalf("model progress callbacks = %d, want 1", progressCalls)
	}
	close(releaseLimit)
	select {
	case <-limitSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("usage-limit callback was not delivered from the raw Claude result")
	}
	if limitCalls != 1 {
		t.Fatalf("usage-limit callbacks = %d, want 1", limitCalls)
	}
	close(releaseDone)
	result := <-done
	if !result.UsageLimitReached {
		t.Fatalf("result did not retain usage-limit classification: %+v", result)
	}
}
func (f *fakeSandbox) ExecInteractive(ctx context.Context, command string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execInteractiveCalled = true
	f.execCommand = command
	return f.execError
}
func (f *fakeSandbox) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalled = true
	if f.stopFunc != nil {
		return f.stopFunc()
	}
	return f.stopError
}
func (f *fakeSandbox) WorkDir() string { return f.workDir }
func (f *fakeSandbox) RepoPath() string {
	if f.repoPath != "" {
		return f.repoPath
	}
	if f.workDir == "" {
		return ""
	}
	return filepath.Dir(f.workDir)
}
func (f *fakeSandbox) WritePrompt(content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writePromptCalled = true
	f.writePromptContent = content
	return f.writePromptError
}
func (f *fakeSandbox) Process() sandbox.Process {
	if f.process == nil {
		return makeFakeProcess()
	}
	return f.process
}
func (f *fakeSandbox) RestoreHostPaths() error {
	f.mu.Lock()
	f.restoreHostPathsCalled = true
	restore := f.restoreHostPathsFunc
	f.mu.Unlock()
	if restore != nil {
		return restore()
	}
	return nil
}

// Ensure fakeSandbox satisfies sandbox.Sandbox.
var _ sandbox.Sandbox = (*fakeSandbox)(nil)

type spyRenderer struct {
	called bool
	cfg    prompt.RenderConfig
	data   prompt.IssueData
	result string
	err    error
}

func (s *spyRenderer) Render(cfg prompt.RenderConfig, data prompt.IssueData) (string, error) {
	s.called = true
	s.cfg = cfg
	s.data = data
	return s.result, s.err
}

func (s *spyRenderer) RenderReview(cfg prompt.RenderConfig, data prompt.PRData) (string, error) {
	return "", nil
}

func TestAgentRun_Prepare_PopulatesBranchFields(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.baseBranch = "main"

	if err := run.Prepare(spy, prompt.RenderConfig{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if spy.data.SourceBranch != "42-fix-bug" {
		t.Errorf("expected SourceBranch '42-fix-bug', got %q", spy.data.SourceBranch)
	}
	if spy.data.BaseBranch != "main" {
		t.Errorf("expected BaseBranch 'main', got %q", spy.data.BaseBranch)
	}
}

func TestAgentRun_Prepare_RendersAndWritesPrompt(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "rendered prompt"}
	renderCfg := prompt.RenderConfig{PromptFile: ".sandman/prompt.md"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Prepare(spy, renderCfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !spy.called {
		t.Fatal("expected renderer to be called")
	}
	if spy.data.Number != 42 {
		t.Errorf("expected issue number 42, got %d", spy.data.Number)
	}
	if spy.data.Title != "Fix bug" {
		t.Errorf("expected title 'Fix bug', got %q", spy.data.Title)
	}
	if spy.data.Body != "Users cannot log in." {
		t.Errorf("expected body 'Users cannot log in.', got %q", spy.data.Body)
	}
	if spy.cfg.PromptFile != ".sandman/prompt.md" {
		t.Errorf("expected PromptFile in render config, got %q", spy.cfg.PromptFile)
	}

	if !sb.writePromptCalled {
		t.Fatal("expected WritePrompt to be called")
	}
	if !strings.Contains(sb.writePromptContent, "rendered prompt") || !strings.Contains(sb.writePromptContent, "Delegated review response timeout: `1800` seconds") {
		t.Errorf("expected rendered prompt and current review timeout, got %q", sb.writePromptContent)
	}
}

func TestAgentRun_Prepare_AddsManagedCIOwnershipToCustomTemplate(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "# Custom task\n\nKeep this custom checkpoint.\n"}
	run := NewAgentRun(issue, "42-fix-bug", sb)

	if err := run.Prepare(spy, prompt.RenderConfig{}); err != nil {
		t.Fatalf("prepare custom managed task: %v", err)
	}
	if !strings.Contains(sb.writePromptContent, "Keep this custom checkpoint.") {
		t.Fatalf("managed composition lost custom task content:\n%s", sb.writePromptContent)
	}
	if !strings.Contains(sb.writePromptContent, "A failed required check on the current pull request head remains implementation work you own.") {
		t.Fatalf("managed custom task omitted failed-CI ownership guidance:\n%s", sb.writePromptContent)
	}
}

func TestAgentRun_Prepare_AddsManagedHandoffContextOnce(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "# Custom task\n\nKeep this custom checkpoint.\n"}
	run := NewAgentRun(issue, "42-fix-bug", sb)

	if err := run.Prepare(spy, prompt.RenderConfig{}); err != nil {
		t.Fatalf("prepare custom managed task: %v", err)
	}
	got := sb.writePromptContent
	if strings.Count(got, "## Sandman Managed Handoff Context") != 1 || !strings.Contains(got, "You own local verification and publication; the Sandman runtime owns observation of external CI and review.") {
		t.Fatalf("fresh managed task omitted the handoff boundary:\n%s", got)
	}
	if again := prompt.EnsureManagedTaskContext(got); again != got {
		t.Fatalf("handoff composition is not idempotent over the written task:\n%s", again)
	}
}

func TestAgentRun_Run_TaskPromptCarriesManagedHandoffContext(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	run := NewAgentRun(issue, "42-fix-bug", sb)

	res := run.Run(context.Background(), &spyRenderer{}, "true", prompt.RenderConfig{TaskPrompt: "continuation body\n\n## Checkpoint\n\nCI was running at 10:56.\n"})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "task.md"))
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	text := string(data)
	if strings.Count(text, "## Sandman Managed Handoff Context") != 1 || !strings.Contains(text, "CI was running at 10:56.") {
		t.Fatalf("task prompt path lost the handoff boundary or the saved checkpoint:\n%s", text)
	}
}

func TestAgentRun_ReviewerTasksDoNotCarryManagedHandoffContext(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Review change"}
	sb := &fakeSandbox{}
	run := NewAgentRun(issue, "42-review", sb)
	run.review = true
	if err := run.Prepare(&spyRenderer{result: "# Reviewer task\n"}, prompt.RenderConfig{}); err != nil {
		t.Fatalf("prepare reviewer task: %v", err)
	}
	if strings.Contains(sb.writePromptContent, "Sandman Managed Handoff Context") {
		t.Fatalf("implementation handoff guidance leaked into the reviewer prompt:\n%s", sb.writePromptContent)
	}

	dir := t.TempDir()
	reviewSandbox := &fakeSandbox{workDir: dir}
	reviewRun := NewAgentRun(issue, "42-review", reviewSandbox)
	reviewRun.review = true
	if res := reviewRun.Run(context.Background(), &spyRenderer{}, "true", prompt.RenderConfig{TaskPrompt: "review task body"}); res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "task.md"))
	if err != nil {
		t.Fatalf("read review task: %v", err)
	}
	if string(data) != "review task body" {
		t.Fatalf("review task was changed by managed implementation guidance: %q", data)
	}
}

func TestAgentRun_PrepareDoesNotAddImplementationCIOwnershipToReviewer(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Review change"}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "# Reviewer task\n\nReview the change.\n"}
	run := NewAgentRun(issue, "42-review", sb)
	run.review = true

	if err := run.Prepare(spy, prompt.RenderConfig{}); err != nil {
		t.Fatalf("prepare reviewer task: %v", err)
	}
	if strings.Contains(sb.writePromptContent, "Sandman Failed CI Remediation Context") || strings.Contains(sb.writePromptContent, "implementation work you own") {
		t.Fatalf("implementation repair authority leaked into reviewer prompt:\n%s", sb.writePromptContent)
	}
}

func TestAgentRun_Prepare_RenderError(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{}
	spy := &spyRenderer{err: errors.New("render failed")}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Prepare(spy, prompt.RenderConfig{}); err == nil {
		t.Fatal("expected error when render fails")
	}
}

func TestAgentRun_Prepare_WritePromptError(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{writePromptError: errors.New("write failed")}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Prepare(spy, prompt.RenderConfig{}); err == nil {
		t.Fatal("expected error when WritePrompt fails")
	}
}

func TestAgentRun_Execute_RunsCommand(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !sb.execCalled {
		t.Fatal("expected Exec to be called")
	}
	if sb.execCommand != "echo hello" {
		t.Errorf("expected command 'echo hello', got %q", sb.execCommand)
	}
}

func TestAgentRun_Run_IncludesModelFlagForBuiltInPreset(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.preset = "opencode"
	run.model = "gpt-4.1"

	res := run.Run(context.Background(), spy, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}

	want := `opencode run --format json --model 'gpt-4.1' < ".sandman/task.md"`
	if sb.execCommand != want {
		t.Errorf("expected command %q, got %q", want, sb.execCommand)
	}
}

func TestAgentRun_RunCapturesOpenCodeSessionAndReadableJSONOutput(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{
		workDir: dir,
		execStdout: `{"type":"step_start","sessionID":"ses_42","part":{"type":"step-start"}}` + "\n" +
			`{"type":"text","sessionID":"ses_42","part":{"text":"hello"}}` + "\n",
	}
	spy := &spyRenderer{result: "rendered prompt"}
	run := NewAgentRunWithLayout(issue, "42-fix-bug", sb, paths.NewLayout(&config.Config{}, dir))
	run.preset = "opencode"
	run.runID = "run-42"
	run.batchID = "batch-42"
	run.runFolder = filepath.Join(dir, "runs", "run-42")
	var portalOutput bytes.Buffer
	run.outputWriter = &portalOutput

	res := run.Run(context.Background(), spy, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	if !strings.Contains(sb.execCommand, "--format json") {
		t.Fatalf("expected structured OpenCode output, got %q", sb.execCommand)
	}
	if strings.Contains(sb.execCommand, "--session") || strings.Contains(sb.execCommand, "--continue") {
		t.Fatalf("fresh launch unexpectedly selected a prior session: %q", sb.execCommand)
	}
	logData, err := os.ReadFile(filepath.Join(run.runFolder, "run.log"))
	if err != nil {
		t.Fatalf("read run log: %v", err)
	}
	if !strings.Contains(string(logData), "hello") {
		t.Fatalf("expected readable text event in run log, got %q", logData)
	}
	if strings.Contains(string(logData), `"type":"step_start"`) {
		t.Fatalf("run log contains structural event: %q", logData)
	}
	if strings.Contains(portalOutput.String(), `"type":"step_start"`) || !strings.Contains(portalOutput.String(), "hello") {
		t.Fatalf("portal output = %q, want readable text without structural event", portalOutput.String())
	}
	identity, err := os.ReadFile(filepath.Join(run.runFolder, "session.json"))
	if err != nil {
		t.Fatalf("read session metadata: %v", err)
	}
	if !strings.Contains(string(identity), `"session_id": "ses_42"`) {
		t.Fatalf("expected captured session identity, got %q", identity)
	}
}

func TestAgentRun_RunQuotesOpaqueVariantAsOneArgument(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.preset = "opencode"
	run.variant = "provider/foo; echo hacked 'x' $()"

	res := run.Run(context.Background(), spy, config.BuiltInAgentPresets["opencode"].Command, prompt.RenderConfig{})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	want := `opencode run --format json --model ` + shellenv.Quote(config.DefaultModel+"#"+run.variant) + ` < ".sandman/task.md"`
	if sb.execCommand != want {
		t.Errorf("expected command %q, got %q", want, sb.execCommand)
	}
}

func TestAgentRun_RunDoesNotInjectVariantIntoCustomCommand(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.preset = "opencode"
	run.variant = "provider/foo"
	command := `opencode run {{.VariantFlag}} "$(cat {{.PromptFile}})"`
	if res := run.Run(context.Background(), spy, command, prompt.RenderConfig{}); res.Status != "success" {
		t.Fatalf("expected success")
	}
	want := `opencode run  "$(cat .sandman/task.md)"`
	if sb.execCommand != want {
		t.Errorf("expected custom command %q, got %q", want, sb.execCommand)
	}
}

func TestAgentRun_Run_DoesNotInjectModelFlagForCustomCommand(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.preset = "opencode"
	run.model = "gpt-4.1"

	command := `opencode run "$(cat {{.PromptFile}})"`
	res := run.Run(context.Background(), spy, command, prompt.RenderConfig{})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}

	want := `opencode run "$(cat .sandman/task.md)"`
	if sb.execCommand != want {
		t.Errorf("expected command %q, got %q", want, sb.execCommand)
	}
}

func TestAgentRun_Execute_Failure(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execError: errors.New("agent failed")}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Execute(context.Background(), "exit 1", io.Discard, io.Discard); err == nil {
		t.Fatal("expected error when exec fails")
	}
}

func TestAgentRun_Execute_PrefixesOutput(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execStdout: "hello world\n"}
	var outBuf bytes.Buffer

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.runID = "issue-42"
	if err := run.Execute(context.Background(), "echo hello", &outBuf, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	output := outBuf.String()
	if !strings.Contains(output, "[issue-42]") {
		t.Errorf("expected output to contain runID prefix, got %q", output)
	}
	if !strings.Contains(output, "hello world") {
		t.Errorf("expected output to contain agent text, got %q", output)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "[issue-42]") {
			t.Errorf("expected every line to start with [issue-42], got %q", line)
		}
	}
}

func TestAgentRun_Execute_WritesLogFile(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execStdout: "hello world\n", execStderr: "error line\n"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.runID = "issue-42"
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logPath := filepath.Join(dir, "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected log file to exist: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "hello world") {
		t.Errorf("expected log to contain stdout, got %q", content)
	}
	if !strings.Contains(content, "error line") {
		t.Errorf("expected log to contain stderr, got %q", content)
	}
	if !strings.Contains(content, "[issue-42]") {
		t.Errorf("expected log to be prefixed, got %q", content)
	}
}

func TestAgentRun_Execute_UsesRunFolderLog_IgnoresCWD(t *testing.T) {
	repo := t.TempDir()
	workDir := t.TempDir()
	other := t.TempDir()
	t.Chdir(other)

	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: workDir, execStdout: "hello world\n"}

	run := NewAgentRunWithLayout(issue, "42-fix-bug", sb, paths.NewLayout(&config.Config{}, repo))
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantPath := filepath.Join(workDir, "run.log")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected log file at %s: %v", wantPath, err)
	}
	oldLogPath := filepath.Join(other, ".sandman", "logs", "42.log")
	if _, err := os.Stat(oldLogPath); !os.IsNotExist(err) {
		t.Errorf("did not expect log file at old path %s", oldLogPath)
	}
}

func TestAgentRun_Execute_PromptOnlyUsesConstantRunLog(t *testing.T) {
	workDir := t.TempDir()
	sb := &fakeSandbox{workDir: workDir, execStdout: "hello world\n"}

	run := NewAgentRunWithLayout(nil, "42 foo", sb, paths.NewLayout(&config.Config{}, workDir))
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantPath := filepath.Join(workDir, "run.log")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected run.log at %s: %v", wantPath, err)
	}
}

func TestAgentRun_Execute_PromptOnlyEmptyBranchUsesConstantRunLog(t *testing.T) {
	workDir := t.TempDir()
	sb := &fakeSandbox{workDir: workDir, execStdout: "hello world\n"}

	run := NewAgentRunWithLayout(nil, "", sb, paths.NewLayout(&config.Config{}, workDir))
	run.runID = "prompt-run-123"
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantPath := filepath.Join(workDir, "run.log")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected run.log at %s: %v", wantPath, err)
	}
}

func TestAgentRun_Run_Success(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}
	renderCfg := prompt.RenderConfig{}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "echo hello", renderCfg)

	if res.Status != "success" {
		t.Errorf("expected status success, got %s", res.Status)
	}
	if res.IssueNumber != 42 {
		t.Errorf("expected issue 42, got %d", res.IssueNumber)
	}
	if !spy.called {
		t.Fatal("expected renderer to be called")
	}
	if !sb.execCalled {
		t.Fatal("expected Exec to be called")
	}
}

func TestAgentRun_Run_PrepareFailure(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{err: errors.New("render failed")}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "echo hello", prompt.RenderConfig{})

	if res.Status != "failure" {
		t.Errorf("expected status failure, got %s", res.Status)
	}
	if sb.execCalled {
		t.Error("expected Exec not to be called when Prepare fails")
	}
}

func TestAgentRun_Run_ExecuteFailure(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execError: errors.New("agent failed")}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "exit 1", prompt.RenderConfig{})

	if res.Status != "failure" {
		t.Errorf("expected status failure, got %s", res.Status)
	}
}

func TestAgentRun_Run_RecognizesOpenCodeUsageLimitOnlyOnFailedDirectOutput(t *testing.T) {
	tests := []struct {
		name        string
		preset      string
		stderr      string
		execErr     error
		wantReached bool
	}{
		{
			name:        "direct OpenCode failure",
			preset:      "opencode",
			stderr:      "Error: The usage limit has been reached\n",
			execErr:     errors.New("agent failed"),
			wantReached: true,
		},
		{
			name:        "successful exit",
			preset:      "opencode",
			stderr:      "Error: The usage limit has been reached\n",
			wantReached: false,
		},
		{
			name:        "nested forwarded error",
			preset:      "opencode",
			stderr:      "[run-42] 12:00:00 Error: The usage limit has been reached\n",
			execErr:     errors.New("agent failed"),
			wantReached: false,
		},
		{
			name:        "other preset",
			preset:      "custom",
			stderr:      "Error: The usage limit has been reached\n",
			execErr:     errors.New("agent failed"),
			wantReached: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sb := &fakeSandbox{workDir: t.TempDir(), execStderr: tt.stderr, execError: tt.execErr}
			run := NewAgentRun(&github.Issue{Number: 42, Title: "Usage limit"}, "42-usage-limit", sb)
			run.preset = tt.preset
			var output bytes.Buffer
			run.outputWriter = &output
			result := run.Run(context.Background(), &spyRenderer{result: "task"}, "opencode run {{.PromptFile}}", prompt.RenderConfig{})
			if result.UsageLimitReached != tt.wantReached {
				t.Fatalf("UsageLimitReached = %v, want %v (result=%+v)", result.UsageLimitReached, tt.wantReached, result)
			}
			if tt.wantReached {
				if !strings.Contains(output.String(), "The usage limit has been reached") {
					t.Fatalf("output = %q, want provider error", output.String())
				}
				log, err := os.ReadFile(filepath.Join(sb.workDir, "run.log"))
				if err != nil {
					t.Fatalf("read run log: %v", err)
				}
				if !strings.Contains(string(log), "The usage limit has been reached") {
					t.Fatalf("run log = %q, want provider error", log)
				}
			}
		})
	}
}

func TestAgentRun_Execute_WritesToOutputWriter(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execStdout: "hello world\n"}
	var buf bytes.Buffer

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.runID = "issue-42"
	run.outputWriter = &buf
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "hello world") {
		t.Errorf("expected output writer to contain agent output, got %q", output)
	}

	if !strings.Contains(output, "[issue-42]") {
		t.Errorf("expected output writer to contain prefixed output, got %q", output)
	}
}

func TestAgentRun_Run_UsesExecEvenWhenInteractiveRequested(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "echo hello", prompt.RenderConfig{})

	if res.Status != "success" {
		t.Errorf("expected status success, got %s", res.Status)
	}
	if !sb.execCalled {
		t.Fatal("expected Exec to be called")
	}
	if sb.execCommand != "echo hello" {
		t.Errorf("expected command 'echo hello', got %q", sb.execCommand)
	}
	if sb.execInteractiveCalled {
		t.Fatal("expected ExecInteractive not to be called")
	}
}

func TestAgentRun_Run_InjectsPromptFileIntoCommandTemplate(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: "/tmp/worktrees/fix-bug"}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "opencode --prompt-file {{.PromptFile}}", prompt.RenderConfig{
		PromptFile: ".sandman/prompt.md",
	})

	if res.Status != "success" {
		t.Errorf("expected status success, got %s", res.Status)
	}
	if sb.execCommand != "opencode --prompt-file .sandman/task.md" {
		t.Errorf("expected rendered command with prompt file, got %q", sb.execCommand)
	}
}

func TestAgentRun_Run_PassesEnvAndPromptFileThroughFullChain(t *testing.T) {
	issue := &github.Issue{Number: 7, Title: "Fix auth", Body: "OAuth is broken."}
	sb := envFakeSandbox{&fakeSandbox{workDir: "/tmp/worktrees/fix-auth"}}
	spy := &spyRenderer{result: "rendered prompt for auth fix"}

	run := NewAgentRun(issue, "7-fix-auth", sb)
	run.baseBranch = "main"
	run.env = map[string]string{"API_KEY": "invented-key", "MODEL": "gpt-4"}

	res := run.Run(context.Background(), spy, "opencode run {{.PromptFile}}", prompt.RenderConfig{
		PromptFile: ".sandman/prompt.md",
	})

	if res.Status != "success" {
		t.Errorf("expected status success, got %s", res.Status)
	}

	if !spy.called {
		t.Fatal("expected renderer to be called")
	}
	if spy.data.Number != 7 {
		t.Errorf("expected issue number 7, got %d", spy.data.Number)
	}
	if spy.data.Title != "Fix auth" {
		t.Errorf("expected title 'Fix auth', got %q", spy.data.Title)
	}
	if spy.data.Body != "OAuth is broken." {
		t.Errorf("expected body 'OAuth is broken.', got %q", spy.data.Body)
	}
	if spy.data.SourceBranch != "7-fix-auth" {
		t.Errorf("expected SourceBranch '7-fix-auth', got %q", spy.data.SourceBranch)
	}
	if spy.data.BaseBranch != "main" {
		t.Errorf("expected BaseBranch 'main', got %q", spy.data.BaseBranch)
	}

	if !sb.writePromptCalled {
		t.Fatal("expected WritePrompt to be called")
	}
	if !strings.Contains(sb.writePromptContent, "rendered prompt for auth fix") || !strings.Contains(sb.writePromptContent, "Delegated review response timeout: `1800` seconds") {
		t.Errorf("expected rendered prompt and current review timeout, got %q", sb.writePromptContent)
	}

	if !sb.execCalled {
		t.Fatal("expected Exec to be called")
	}
	if want := "opencode run .sandman/task.md"; sb.execCommand != want {
		t.Errorf("exec command = %q, want %q without the environment", sb.execCommand, want)
	}
	if !maps.Equal(sb.execEnv, run.env) {
		t.Errorf("environment = %q, want %q", sb.execEnv, run.env)
	}
}

type gitGuardProviderTestSandbox struct {
	envFakeSandbox
	guardPath string
	guardErr  error
}

func (s *gitGuardProviderTestSandbox) AgentGitGuardPath() (string, error) {
	return s.guardPath, s.guardErr
}

func TestAgentRun_Run_KeepsGitGuardAheadOfConfiguredPath(t *testing.T) {
	sb := &gitGuardProviderTestSandbox{
		envFakeSandbox: envFakeSandbox{&fakeSandbox{workDir: t.TempDir()}},
		guardPath:      "/workspace/.sandman/agent-bin",
	}
	run := NewAgentRun(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", sb)
	run.env = map[string]string{"PATH": "/custom/tools"}

	run.Run(context.Background(), &spyRenderer{result: "prompt"}, "opencode run", prompt.RenderConfig{})

	if want := "/workspace/.sandman/agent-bin:/custom/tools"; sb.execEnv["PATH"] != want {
		t.Errorf("PATH = %q, want the guard ahead of configured tools: %q", sb.execEnv["PATH"], want)
	}
	if want := "export SANDMAN_GIT_GUARD_DIR='/workspace/.sandman/agent-bin'; opencode run"; sb.execCommand != want {
		t.Errorf("command = %q, want the guard directory exported to agent children: %q", sb.execCommand, want)
	}
	if run.env["PATH"] != "/custom/tools" {
		t.Errorf("the configured environment was changed: %q", run.env)
	}
}

// A real shell sees the configured values in both sandbox modes, and
// configuration cannot take the Git guard away.
func TestAgentRun_Run_AgentSeesConfiguredEnvironmentBehindTheGitGuard(t *testing.T) {
	for name, wrap := range map[string]func(t *testing.T, worktree sandbox.Sandbox, repo string) sandbox.Sandbox{
		"worktree": func(_ *testing.T, worktree sandbox.Sandbox, _ string) sandbox.Sandbox { return worktree },
		"container": func(t *testing.T, worktree sandbox.Sandbox, repo string) sandbox.Sandbox {
			// This runtime runs the launch command, its last argument, here.
			runtime := filepath.Join(t.TempDir(), "docker")
			if err := os.WriteFile(runtime, []byte("#!/bin/sh\nfor command; do :; done\nexec /bin/sh -c \"$command\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			return sandbox.NewContainerSandbox(worktree, &fakeContainerForOrchestrator{id: "ctr-42"}, runtime, repo)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			worktree := sandbox.NewWorktreeSandbox(repo, filepath.Join(repo, "worktrees"), "42-env", "main")
			if err := os.MkdirAll(worktree.WorkDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			sb := wrap(t, worktree, repo)
			guardDir, err := sb.(sandbox.AgentGitGuardProvider).AgentGitGuardPath()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DEMO_VALUE", "inherited")
			run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Env"}, "42-env", sb, paths.NewLayout(&config.Config{}, repo))
			run.env = map[string]string{
				"DEMO_VALUE":            "it's\n\"configured\"",
				"PATH":                  "/configured tools:/usr/bin:/bin",
				"SANDMAN_GIT_GUARD_DIR": "/configured/guard",
			}
			seenFile := filepath.Join(t.TempDir(), "seen")

			res := run.Run(context.Background(), &spyRenderer{result: "prompt"},
				`printf '%s\n' "$DEMO_VALUE" "$PATH" "$SANDMAN_GIT_GUARD_DIR" > `+shellenv.Quote(seenFile), prompt.RenderConfig{})

			if res.Status != "success" {
				t.Fatalf("status = %q, want success", res.Status)
			}
			seen, err := os.ReadFile(seenFile)
			if err != nil {
				t.Fatal(err)
			}
			want := "it's\n\"configured\"\n" + guardDir + ":/configured tools:/usr/bin:/bin\n" + guardDir + "\n"
			if string(seen) != want {
				t.Errorf("the agent sees\n%s\nwant\n%s", seen, want)
			}
		})
	}
}

// Without a way to hand the values over, the launch is refused: they must not
// end up on a command line.
func TestAgentRun_Run_RefusesASandboxThatTakesNoEnvironment(t *testing.T) {
	sb := &fakeSandbox{workDir: t.TempDir()}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", sb, paths.NewLayout(&config.Config{}, t.TempDir()))
	run.env = map[string]string{"DEMO_TOKEN": "invented-token"}

	res := run.Run(context.Background(), &spyRenderer{result: "prompt"}, "opencode run", prompt.RenderConfig{})

	if res.Status != "failure" || sb.execCalled || run.launcherStarted {
		t.Errorf("status = %q, command run = %v, launcher started = %v, want a refused launch", res.Status, sb.execCalled, run.launcherStarted)
	}
}

func TestAgentRun_Run_TemplateErrorCausesFailure(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: t.TempDir()}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "opencode {{.Unknown}}", prompt.RenderConfig{})

	if res.Status != "failure" {
		t.Errorf("expected status failure, got %s", res.Status)
	}
	if sb.execCalled {
		t.Error("expected Exec not to be called when template rendering fails")
	}
}

func TestAgentRun_Prepare_PassesRenderConfigToRenderer(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug", Body: "Users cannot log in."}
	sb := &fakeSandbox{}
	spy := &spyRenderer{result: "rendered prompt"}
	renderCfg := prompt.RenderConfig{
		PromptFlag: "custom inline template",
		PromptArgs: map[string]string{"FOO": "bar"},
	}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	if err := run.Prepare(spy, renderCfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if spy.cfg.PromptFlag != "custom inline template" {
		t.Errorf("expected PromptFlag 'custom inline template', got %q", spy.cfg.PromptFlag)
	}
	if spy.cfg.PromptArgs["FOO"] != "bar" {
		t.Errorf("expected PromptArgs FOO=bar, got %q", spy.cfg.PromptArgs["FOO"])
	}
}

func TestAgentRun_Run_WritesRawTaskPrompt(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "opencode run {{.PromptFile}}", prompt.RenderConfig{TaskPrompt: "finish {{ISSUE_NUMBER}}"})

	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	if spy.called {
		t.Fatal("expected renderer not to be called for continue prompt")
	}
	if sb.writePromptCalled {
		t.Fatal("expected WritePrompt not to be called for continue prompt")
	}
	promptPath := filepath.Join(dir, ".sandman", "task.md")
	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("expected continue prompt file: %v", err)
	}
	if !strings.Contains(string(data), "finish {{ISSUE_NUMBER}}") {
		t.Fatalf("expected continue prompt body, got %q", string(data))
	}
	if !strings.Contains(string(data), "Delegated review response timeout: `1800` seconds") {
		t.Fatalf("expected default review timeout context, got %q", string(data))
	}
	if sb.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected continue prompt file in command, got %q", sb.execCommand)
	}
}

func TestAgentRun_Run_AppendsReviewTimeoutContextToCustomTaskPrompt(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	run := NewAgentRun(issue, "42-fix-bug", sb)

	res := run.Run(context.Background(), &spyRenderer{}, "true", prompt.RenderConfig{
		TaskPrompt:    "custom task body",
		ReviewTimeout: 600,
	})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}

	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "task.md"))
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "custom task body") || !strings.Contains(text, "Delegated review response timeout: `600` seconds") {
		t.Fatalf("task lost authored content or current timeout:\n%s", text)
	}
}

func TestAgentRun_Run_DoesNotAppendImplementorTimeoutToReviewTask(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Review bug"}
	sb := &fakeSandbox{workDir: dir}
	run := NewAgentRun(issue, "42-review-bug", sb)
	run.review = true

	res := run.Run(context.Background(), &spyRenderer{}, "true", prompt.RenderConfig{
		TaskPrompt:    "review task body",
		ReviewTimeout: 600,
	})
	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}

	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "task.md"))
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if got := string(data); got != "review task body" {
		t.Fatalf("review task was changed by implementor timeout context: %q", got)
	}
}

func TestAgentRun_Result(t *testing.T) {
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{}

	run := NewAgentRun(issue, "42-fix-bug", sb)

	res := run.Result()
	if res.IssueNumber != 42 {
		t.Errorf("expected issue 42, got %d", res.IssueNumber)
	}
	if res.Branch != "42-fix-bug" {
		t.Errorf("expected branch 42-fix-bug, got %s", res.Branch)
	}
	if res.Status != "success" {
		t.Errorf("expected status success, got %s", res.Status)
	}
}

func TestAgentRun_Run_EmptyEnvLeavesCommandUnchanged(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	res := run.Run(context.Background(), spy, "opencode run {{.PromptFile}}", prompt.RenderConfig{})

	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	if sb.execCommand != "opencode run .sandman/task.md" {
		t.Errorf("expected unchanged command, got %q", sb.execCommand)
	}
}

func TestAgentRun_OpenCodeColdClaudeModel(t *testing.T) {
	sb := envFakeSandbox{&fakeSandbox{workDir: t.TempDir()}}
	run := NewAgentRun(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", sb)
	run.preset = "opencode"
	run.model = "claude-agent/claude-haiku-4-5-20251001#high"
	shared := map[string]string{"OPENCODE_CONFIG_CONTENT": `{"small_model":"claude-agent/haiku"}`}
	run.env = shared
	run.Run(context.Background(), &spyRenderer{result: "prompt"}, `opencode run {{.ModelFlag}}`, prompt.RenderConfig{})
	if got, want := sb.execEnv["OPENCODE_CONFIG_CONTENT"], `{"providers":{"claude-agent":{"models":{"claude-haiku-4-5-20251001":{}}}},"small_model":"claude-agent/haiku"}`; got != want {
		t.Fatalf("cold OpenCode launch lacks the requested model: %s", got)
	}
	if strings.Contains(shared["OPENCODE_CONFIG_CONTENT"], "providers") {
		t.Fatal("model declaration leaked into shared agent environment")
	}
}

func TestAgentRun_Run_OpenCodeExportsConfiguredEnvironmentUnfiltered(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := envFakeSandbox{&fakeSandbox{workDir: dir}}
	spy := &spyRenderer{result: "rendered prompt"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.preset = "opencode"
	run.env = map[string]string{
		"OPENCODE_PERMISSION": `{"external_directory":"allow"}`,
	}

	res := run.Run(context.Background(), spy, `opencode run {{.PromptFile}}`, prompt.RenderConfig{})

	if res.Status != "success" {
		t.Fatalf("expected success, got %s", res.Status)
	}
	if !maps.Equal(sb.execEnv, run.env) || sb.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("environment = %q, command = %q, want the configured environment and no permission flags", sb.execEnv, sb.execCommand)
	}
}

func TestAgentRun_Run_InvalidEnvKeyFails(t *testing.T) {
	root := t.TempDir()
	// The names are checked before the guard, whose lookup writes to disk.
	sb := &gitGuardProviderTestSandbox{
		envFakeSandbox: envFakeSandbox{&fakeSandbox{workDir: filepath.Join(root, "worktree")}},
		guardErr:       errors.New("the guard was prepared before the names were checked"),
	}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Fix bug"}, "42-fix-bug", sb, paths.NewLayout(&config.Config{}, root))
	run.runFolder = filepath.Join(root, "run")
	run.env = map[string]string{
		"FOO; rm -rf /": "invented-token",
		"1BAD":          "invented-token",
		"GOOD":          "invented-token",
	}

	_, _, err := run.launchEnv("opencode run")
	invalid, ok := err.(*shellenv.InvalidKeyError)
	if !ok || len(invalid.Keys) != 2 || strings.Contains(err.Error(), "invented-token") {
		t.Errorf("launchEnv error = %#v, want a *shellenv.InvalidKeyError naming both keys and no value", err)
	}

	res := run.Run(context.Background(), &spyRenderer{}, "opencode run {{.PromptFile}}", prompt.RenderConfig{TaskPrompt: "continue"})

	if res.Status != "failure" {
		t.Errorf("expected failure for invalid env key, got %s", res.Status)
	}
	if sb.execCalled {
		t.Error("expected Exec not to be called when env validation fails")
	}
	for _, path := range []string{filepath.Join(run.runFolder, "run.log"), filepath.Join(sb.workDir, ".sandman", "task.md")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was written before the names were checked (stat: %v)", path, err)
		}
	}
}

func TestAgentRun_Execute_LogFilePrefixed(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execStdout: "hello world\nsecond line\n", execStderr: "warn line\n"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.runID = "issue-42"
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logPath := filepath.Join(dir, "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected log file to exist: %v", err)
	}

	content := string(data)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		expectedPrefix := "[issue-42]"
		if !strings.HasPrefix(line, expectedPrefix) {
			t.Errorf("expected line to start with %q, got %q", expectedPrefix, line)
		}
	}
}

func TestAgentRun_Execute_LogFilePrefixed_PromptOnly(t *testing.T) {
	dir := t.TempDir()
	sb := &fakeSandbox{workDir: dir, execStdout: "hello world\nsecond line\n", execStderr: "warn line\n"}

	run := NewAgentRunWithLayout(nil, "prompt-test", sb, paths.NewLayout(&config.Config{}, dir))
	run.runID = "prompt-test"
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logPath := filepath.Join(dir, "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected log file to exist: %v", err)
	}

	content := string(data)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		expectedPrefix := "[prompt-test]"
		if !strings.HasPrefix(line, expectedPrefix) {
			t.Errorf("expected line to start with %q, got %q", expectedPrefix, line)
		}
	}
}

func TestAgentRun_Execute_LogFilePrefixed_FlushesPartialLine(t *testing.T) {
	dir := t.TempDir()
	issue := &github.Issue{Number: 42, Title: "Fix bug"}
	sb := &fakeSandbox{workDir: dir, execStdout: "complete line\npartial line"}

	run := NewAgentRun(issue, "42-fix-bug", sb)
	run.runID = "issue-42"
	if err := run.Execute(context.Background(), "echo hello", io.Discard, io.Discard); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logPath := filepath.Join(dir, "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected log file to exist: %v", err)
	}

	content := string(data)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		expectedPrefix := "[issue-42]"
		if !strings.HasPrefix(line, expectedPrefix) {
			t.Errorf("expected line to start with %q, got %q", expectedPrefix, line)
		}
	}
	if !strings.Contains(content, "partial line") {
		t.Errorf("expected log to contain partial line, got %q", content)
	}
}
