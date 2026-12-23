package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/shellenv"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// Test fixtures for issue-driven run IDs. The new runid.NewRunID output
// depends on the (ts, shortid) pair, so tests inject the values into
// Request.RunTS / RunShortID and compute the expected RunID via the
// same runid helper — that way the assertions stay correct even if
// runid's exact format drifts in the future.
const (
	orchTestRunTS      = "260618113825"
	orchTestRunShortID = "abcd"
)

// runIDFor returns the new-shape RunID for issue n. Used both for
// fixture setup and assertion comparison.
func runIDFor(n int) string {
	return runid.NewRunID(runid.KindIssue, fmt.Sprintf("%d", n), orchTestRunTS, orchTestRunShortID)
}

func TestMain(m *testing.M) {
	branchExists = func(string, string) bool { return false }
	branchValidationEnabled = false
	os.Exit(m.Run())
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	remoteDir := t.TempDir()
	cmd := exec.Command("git", "init", "--bare")
	cmd.Dir = remoteDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.email", "test@test.com"},
		{"git", "config", "user.name", "Test"},
		{"git", "checkout", "-b", "main"},
		{"git", "commit", "--allow-empty", "-m", "init"},
	}
	for _, cmd := range cmds {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	addRemote := exec.Command("git", "remote", "add", "origin", remoteDir)
	addRemote.Dir = dir
	if out, err := addRemote.CombinedOutput(); err != nil {
		t.Fatalf("add remote: %v: %s", err, out)
	}
	push := exec.Command("git", "push", "-u", "origin", "main")
	push.Dir = dir
	if out, err := push.CombinedOutput(); err != nil {
		t.Fatalf("push main: %v: %s", err, out)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

type fakeConfigStore struct {
	config *config.Config
	err    error
}

func (f *fakeConfigStore) Load() (*config.Config, error) {
	return f.config, f.err
}

func (f *fakeConfigStore) Save(cfg *config.Config) error {
	return nil
}

type noopRenderer struct{}

func (n *noopRenderer) Render(cfg prompt.RenderConfig, data prompt.IssueData) (string, error) {
	return "", nil
}

func (n *noopRenderer) RenderReview(cfg prompt.RenderConfig, data prompt.PRData) (string, error) {
	return "", nil
}

type spyPromptRenderer struct {
	called bool
	cfg    prompt.RenderConfig
	data   prompt.IssueData
	result string
	err    error
}

func (s *spyPromptRenderer) Render(cfg prompt.RenderConfig, data prompt.IssueData) (string, error) {
	s.called = true
	s.cfg = cfg
	s.data = data
	return s.result, s.err
}

func (s *spyPromptRenderer) RenderReview(cfg prompt.RenderConfig, data prompt.PRData) (string, error) {
	return "", nil
}

type retryRenderer struct {
	renderCalls int
	result      string
	err         error
}

func (r *retryRenderer) Render(cfg prompt.RenderConfig, data prompt.IssueData) (string, error) {
	r.renderCalls++
	return r.result, r.err
}

func (r *retryRenderer) RenderReview(cfg prompt.RenderConfig, data prompt.PRData) (string, error) {
	return "", nil
}

type fakeGitHubClient struct {
	Issues                 map[int]*github.Issue
	fetchRelease           map[int]<-chan struct{}
	PRs                    map[string]*github.PR
	IssueErr               error
	FindPRErr              error
	OnFindPRByBranch       func()
	SearchResult           []github.Issue
	SearchErr              error
	SearchCalls            []string
	IssueComments          map[int][]github.IssueComment
	ListIssueCommentsCalls []int
	SubIssues              map[int][]int
	ListSubIssuesCalls     []int
	SubIssuesErr           error
	EditPRBodyCalls        int
	ClosePRCalls           []int
	closePRErr             error
	closePRErrByNumber     map[int]error
	findPRSequence         map[string][]*github.PR
	findPRSeqIdx           map[string]int
	findPRVerifyErr        error
	verifyAfterClose       bool
	// Permissions is each review author's repository permission. An author
	// it does not name has write access, like the reviewer accounts the
	// fixtures post as.
	Permissions map[string]string
	// PermissionErr fails every permission lookup, like a GitHub outage.
	PermissionErr error
}

func (f *fakeGitHubClient) FetchIssue(ctx context.Context, number int) (*github.Issue, error) {
	if f.IssueErr != nil {
		return nil, f.IssueErr
	}
	if release := f.fetchRelease[number]; release != nil {
		<-release
	}
	return f.Issues[number], nil
}

func (f *fakeGitHubClient) FetchIssueDependencies(ctx context.Context, number int) ([]int, error) {
	if f.IssueErr != nil {
		return nil, f.IssueErr
	}
	if issue := f.Issues[number]; issue != nil {
		return issue.BlockedBy, nil
	}
	return nil, nil
}

func (f *fakeGitHubClient) FetchPR(ctx context.Context, number int) (*github.PR, error) {
	return &github.PR{Number: number, State: "open"}, nil
}

func (f *fakeGitHubClient) SearchIssues(ctx context.Context, query string) ([]github.Issue, error) {
	f.SearchCalls = append(f.SearchCalls, query)
	if f.SearchErr != nil {
		return nil, f.SearchErr
	}
	if f.SearchResult != nil {
		return f.SearchResult, nil
	}
	return nil, nil
}

func (f *fakeGitHubClient) FindPRByBranch(ctx context.Context, branch string) (*github.PR, error) {
	if f.OnFindPRByBranch != nil {
		f.OnFindPRByBranch()
	}
	if f.findPRSequence != nil {
		if seq, ok := f.findPRSequence[branch]; ok {
			idx := f.findPRSeqIdx[branch]
			if idx < len(seq) {
				if f.findPRSeqIdx == nil {
					f.findPRSeqIdx = map[string]int{}
				}
				f.findPRSeqIdx[branch] = idx + 1
				return mainBaseForLegacyMergedFixture(seq[idx]), nil
			}
		}
	}
	if len(f.ClosePRCalls) > 0 && f.verifyAfterClose && f.findPRVerifyErr != nil {
		return nil, f.findPRVerifyErr
	}
	if f.FindPRErr != nil {
		return nil, f.FindPRErr
	}
	if f.PRs != nil {
		if pr, ok := f.PRs[branch]; ok {
			if pr == nil {
				return nil, nil
			}
			if pr.Merged && strings.TrimSpace(pr.Body) == "" {
				copy := *pr
				refs := make([]string, 0, len(f.Issues))
				for number := range f.Issues {
					refs = append(refs, fmt.Sprintf("#%d", number))
				}
				copy.Body = "Closes " + strings.Join(refs, ", ")
				return mainBaseForLegacyMergedFixture(&copy), nil
			}
			return mainBaseForLegacyMergedFixture(pr), nil
		}
		return nil, nil
	}
	if f.IssueErr != nil {
		return nil, f.IssueErr
	}
	for _, issue := range f.Issues {
		if BranchName(issue.Number, issue.Title, "") == branch {
			return &github.PR{Number: issue.Number, State: "closed", Merged: false, HeadRefName: branch}, nil
		}
	}
	return nil, nil
}

// mainBaseForLegacyMergedFixture keeps older tests that predate PR.BaseRefName
// explicit on the standard test Base branch. Only a literally empty base is
// filled in: tests for alternate bases use an explicit branch, and tests for an
// unreadable base use a whitespace-only value, which is passed through as is.
func mainBaseForLegacyMergedFixture(pr *github.PR) *github.PR {
	if pr == nil {
		return nil
	}
	copy := *pr
	if (copy.Merged || strings.EqualFold(strings.TrimSpace(copy.State), "merged")) && copy.BaseRefName == "" {
		copy.BaseRefName = "main"
	}
	return &copy
}

func (f *fakeGitHubClient) ListOpenPRs(ctx context.Context) ([]github.PR, error) {
	return nil, nil
}

func (f *fakeGitHubClient) ListPRComments(ctx context.Context, number int) ([]github.PRComment, error) {
	return nil, nil
}

func (f *fakeGitHubClient) CollaboratorPermission(_ context.Context, login string) (string, error) {
	if f.PermissionErr != nil {
		return "", f.PermissionErr
	}
	if permission, ok := f.Permissions[login]; ok {
		return permission, nil
	}
	return "write", nil
}

func (f *fakeGitHubClient) AuthenticatedLogin(ctx context.Context) (string, error) {
	return "sandman", nil
}

func (f *fakeGitHubClient) ListIssueComments(ctx context.Context, number int) ([]github.IssueComment, error) {
	f.ListIssueCommentsCalls = append(f.ListIssueCommentsCalls, number)
	if f.IssueComments == nil {
		return nil, nil
	}
	return f.IssueComments[number], nil
}

func (f *fakeGitHubClient) ListSubIssues(ctx context.Context, parent int) ([]int, error) {
	f.ListSubIssuesCalls = append(f.ListSubIssuesCalls, parent)
	if f.SubIssuesErr != nil {
		return nil, f.SubIssuesErr
	}
	if f.SubIssues == nil {
		return []int{}, nil
	}
	return f.SubIssues[parent], nil
}

func (f *fakeGitHubClient) RepoName(ctx context.Context) (string, error) {
	return "owner/repo", nil
}

func (f *fakeGitHubClient) EditComment(ctx context.Context, commentID, body string) error {
	return nil
}

func (f *fakeGitHubClient) EditPRBody(ctx context.Context, prNumber int, body string) error {
	f.EditPRBodyCalls++
	return nil
}

func (f *fakeGitHubClient) AddCommentReaction(ctx context.Context, commentID, content string) (string, error) {
	return "", nil
}

func (f *fakeGitHubClient) AddIssueReaction(ctx context.Context, issueNumber int, content string) (string, error) {
	return "", nil
}

func (f *fakeGitHubClient) RemoveCommentReaction(ctx context.Context, commentID, reactionID string) error {
	return nil
}

func (f *fakeGitHubClient) RemoveIssueReaction(ctx context.Context, issueNumber int, reactionID string) error {
	return nil
}

func (f *fakeGitHubClient) ClosePR(ctx context.Context, prNumber int) error {
	f.ClosePRCalls = append(f.ClosePRCalls, prNumber)
	if f.closePRErr != nil {
		return f.closePRErr
	}
	if err := f.closePRErrByNumber[prNumber]; err != nil {
		return err
	}
	if f.findPRVerifyErr != nil {
		f.verifyAfterClose = true
	}
	if f.PRs != nil {
		for branch, pr := range f.PRs {
			if pr.Number == prNumber {
				f.PRs[branch] = &github.PR{Number: prNumber, State: "closed", HeadRefName: branch}
			}
		}
	}
	if f.findPRSequence != nil {
		for _, seq := range f.findPRSequence {
			if len(seq) > 0 && seq[0] != nil && seq[0].Number == prNumber {
				// Mark that close was called, so next Find will return closed
				f.verifyAfterClose = true
			}
		}
	}
	return nil
}

// mergedPR is a pull request merged into main that closes the issue its branch
// name starts with.
func mergedPR(branch, sha string) *github.PR {
	issue, _, _ := strings.Cut(branch, "-")
	return &github.PR{Number: 1, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #" + issue}
}

func mergedPRForBase(branch, sha, base string) *github.PR {
	pr := mergedPR(branch, sha)
	pr.BaseRefName = base
	return pr
}

type fakeRunnable struct {
	result      AgentRunResult
	delay       time.Duration
	activeCount *int
	maxActive   *int
	mu          *sync.Mutex
	configs     *[]prompt.RenderConfig
}

func (f *fakeRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if f.mu != nil {
		f.mu.Lock()
		*f.activeCount++
		if *f.activeCount > *f.maxActive {
			*f.maxActive = *f.activeCount
		}
		f.mu.Unlock()
	}

	if f.delay > 0 {
		time.Sleep(f.delay)
	}

	if f.mu != nil {
		f.mu.Lock()
		*f.activeCount--
		if f.configs != nil {
			*f.configs = append(*f.configs, renderCfg)
		}
		f.mu.Unlock()
	}
	return f.result
}

type fakeRunnableFactory struct {
	created []Runnable
	results []AgentRunResult
	delays  []time.Duration
	active  int
	max     int
	mu      sync.Mutex
	configs []prompt.RenderConfig
}

func (f *fakeRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	f.mu.Lock()
	idx := len(f.created)
	res := f.results[idx]
	delay := time.Duration(0)
	if idx < len(f.delays) {
		delay = f.delays[idx]
	}
	r := &fakeRunnable{result: res, delay: delay, activeCount: &f.active, maxActive: &f.max, mu: &f.mu, configs: &f.configs}
	f.created = append(f.created, r)
	f.mu.Unlock()
	return r
}

type byIssueRunnableFactory struct {
	results map[int]AgentRunResult
}

func (f *byIssueRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	res, ok := f.results[issue.Number]
	if !ok {
		res = AgentRunResult{IssueNumber: issue.Number, Status: "failure"}
	}
	return &fakeRunnable{result: res}
}

type fakeSandboxFactory struct {
	sandbox *fakeSandbox
}

func (f *fakeSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	return envFakeSandbox{f.sandbox}
}

type sandboxFactoryFunc func(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox

func (f sandboxFactoryFunc) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	return f(repoPath, worktreeBase, branch, sourceBranch, container)
}

type retrySandbox struct {
	startCalled            bool
	startOpts              sandbox.SandboxStart
	writePromptCount       int
	execCount              int
	execCommand            string
	execErrors             []error
	workDir                string
	repoPath               string
	restoreHostPathsCalled bool
}

func (s *retrySandbox) Start(opts sandbox.SandboxStart) error {
	s.startCalled = true
	s.startOpts = opts
	return nil
}

func (s *retrySandbox) Exec(ctx context.Context, command string, stdout, stderr io.Writer) error {
	s.execCount++
	s.execCommand = command
	if s.execCount <= len(s.execErrors) {
		if err := s.execErrors[s.execCount-1]; err != nil {
			return err
		}
	}
	return nil
}

func (s *retrySandbox) ExecInteractive(ctx context.Context, command string) error { return nil }
func (s *retrySandbox) Stop() error                                               { return nil }
func (s *retrySandbox) WorkDir() string                                           { return s.workDir }
func (s *retrySandbox) RepoPath() string                                          { return s.repoPath }
func (s *retrySandbox) WritePrompt(content string) error {
	s.writePromptCount++
	return nil
}
func (s *retrySandbox) Process() sandbox.Process { return nil }
func (s *retrySandbox) RestoreHostPaths() error {
	s.restoreHostPathsCalled = true
	return nil
}

// Ensure retrySandbox satisfies sandbox.Sandbox.
var _ sandbox.Sandbox = (*retrySandbox)(nil)

type retrySandboxFactory struct {
	sandbox *retrySandbox
}

func (f *retrySandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	return f.sandbox
}

type syncTrackingSandboxFactory struct {
	mu         sync.Mutex
	synced     bool
	beforeSync bool
}

func (f *syncTrackingSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.synced {
		f.beforeSync = true
	}
	return &fakeSandbox{}
}

type baseBranchSyncTracker struct {
	mu          sync.Mutex
	syncCalls   int
	startCalls  int
	beforeStart bool
	branches    []string
}

type syncAwareSandboxFactory struct {
	tracker *baseBranchSyncTracker
}

func (f *syncAwareSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	f.tracker.mu.Lock()
	f.tracker.branches = append(f.tracker.branches, sourceBranch)
	f.tracker.mu.Unlock()
	return &syncAwareSandbox{fakeSandbox: &fakeSandbox{}, tracker: f.tracker}
}

type syncAwareSandbox struct {
	*fakeSandbox
	tracker *baseBranchSyncTracker
}

func (s *syncAwareSandbox) Start(opts sandbox.SandboxStart) error {
	s.tracker.mu.Lock()
	s.tracker.startCalls++
	if s.tracker.syncCalls < s.tracker.startCalls {
		s.tracker.beforeStart = true
	}
	s.tracker.mu.Unlock()
	return s.fakeSandbox.Start(opts)
}

type freshSandboxFactory struct{}

func (f *freshSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	return &fakeSandbox{}
}

type spyEventLog struct {
	mu        sync.Mutex
	events    []events.Event
	readCalls int
	err       error
}

func (s *spyEventLog) Log(e events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
	return s.err
}

func (s *spyEventLog) Read() ([]events.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readCalls++
	out := make([]events.Event, len(s.events))
	copy(out, s.events)
	return out, nil
}

// snapshot returns a copy of the events slice taken under the lock.
// Tests use this for concurrent reads so the race detector does not
// flag direct `spyLog.events` access from the main goroutine while
// the orchestrator's run goroutines call Log() concurrently.
func (s *spyEventLog) snapshot() []events.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]events.Event, len(s.events))
	copy(out, s.events)
	return out
}

type threadSafeSpyEventLog struct {
	mu     sync.Mutex
	events []events.Event
}

func (s *threadSafeSpyEventLog) Log(e events.Event) error {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
	return nil
}

func (s *threadSafeSpyEventLog) Read() ([]events.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]events.Event, len(s.events))
	copy(out, s.events)
	return out, nil
}

func (s *threadSafeSpyEventLog) Snapshot() []events.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]events.Event, len(s.events))
	copy(out, s.events)
	return out
}

type blockingRunnable struct {
	delayAfterCancel time.Duration
	running          chan struct{}
	once             sync.Once
}

func (b *blockingRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if b.running != nil {
		b.once.Do(func() { close(b.running) })
	}
	<-ctx.Done()
	time.Sleep(b.delayAfterCancel)
	return AgentRunResult{IssueNumber: 42, Status: "failure"}
}

type blockingRunnableFactory struct {
	runnable *blockingRunnable
}

func (f *blockingRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return f.runnable
}

type controlledRunnable struct {
	result   AgentRunResult
	started  chan struct{}
	finished chan struct{}
	release  <-chan struct{}
	once     sync.Once
}

func (r *controlledRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if r.finished != nil {
		defer close(r.finished)
	}
	if r.started != nil {
		r.once.Do(func() { close(r.started) })
	}
	if r.release != nil {
		<-r.release
	}
	return r.result
}

type controlledRunnableFactory struct {
	mu        sync.Mutex
	created   []int
	runnables map[int]Runnable
}

func (f *controlledRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	f.mu.Lock()
	issueNumber := 0
	if issue != nil {
		issueNumber = issue.Number
	}
	f.created = append(f.created, issueNumber)
	r := f.runnables[issueNumber]
	f.mu.Unlock()
	if r == nil {
		return &fakeRunnable{result: AgentRunResult{IssueNumber: issueNumber, Status: "failure"}}
	}
	return r
}

type promptOnlyRunnableFactory struct {
	hook func(issue *github.Issue, branch string) AgentRunResult
}

func (f *promptOnlyRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &fakeRunnable{result: f.hook(issue, branch)}
}

type continuationFlowState struct {
	mu       sync.Mutex
	prompts  []string
	contexts []string
	step     int
	writes   int
}

func (s *continuationFlowState) recordPrompt(promptText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts = append(s.prompts, promptText)
}

func (s *continuationFlowState) nextContext() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.step >= len(s.contexts) {
		return ""
	}
	context := s.contexts[s.step]
	s.step++
	return context
}

type continuationFlowRunnable struct {
	state *continuationFlowState
	sb    sandbox.Sandbox
}

func (r *continuationFlowRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if renderCfg.TaskPrompt != "" {
		promptPath := filepath.Join(r.sb.WorkDir(), ".sandman", "task.md")
		if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err == nil {
			_ = os.WriteFile(promptPath, []byte(renderCfg.TaskPrompt), 0644)
		}
		r.state.recordPrompt(renderCfg.TaskPrompt)
	}
	contextPath := filepath.Join(r.sb.WorkDir(), ".sandman", "task.md")
	if content := r.state.nextContext(); content != "" {
		r.state.writes++
		if err := os.MkdirAll(filepath.Dir(contextPath), 0755); err == nil {
			_ = os.WriteFile(contextPath, []byte(content), 0644)
		}
	}
	return AgentRunResult{IssueNumber: 42, Status: "success", Branch: "42-fix-bug", WorktreePath: r.sb.WorkDir()}
}

type continuationFlowRunnableFactory struct {
	state *continuationFlowState
}

func (f *continuationFlowRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &continuationFlowRunnable{state: f.state, sb: sb}
}

func waitForSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(1 * time.Second):
		t.Fatal(message)
	}
}

func assertNoSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
		t.Fatal(message)
	case <-time.After(50 * time.Millisecond):
	}
}

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestReadTailLines_MoreThanN(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.log")
	content := "line1\nline2\nline3\nline4\nline5\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readTailLines(path, 3)
	want := []string{"line3", "line4", "line5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReadTailLines_EmptyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.log")
	if err := os.WriteFile(path, []byte(""), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readTailLines(path, 3)
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

func TestReadTailLines_FewerThanN(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "few.log")
	content := "only1\nonly2\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readTailLines(path, 3)
	want := []string{"only1", "only2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReadTailLines_NonexistentFile(t *testing.T) {
	t.Parallel()
	got := readTailLines("/nonexistent/path.log", 3)
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

func TestReadTailLines_TrailingNewline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "trailing.log")
	content := "line1\nline2\nline3\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readTailLines(path, 3)
	want := []string{"line1", "line2", "line3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReadRetryLogLines_FiltersMarkersBeforeTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "retry.log")
	content := "line1\n--- retry 1/3 ---\nline2\nline3\n--- retry 2/3 ---\nline4\nline5\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := readRetryLogLines(path, 3)
	want := []string{"line3", "line4", "line5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReadRetryLogLines_ReturnsAvailableNonMarkerLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "retry.log")
	content := "line1\n--- retry 1/3 ---\nline2\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := readRetryLogLines(path, 3)
	want := []string{"line1", "line2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReadRetryLogLines_MarkerOnlyLogReturnsEmptySlice(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "retry.log")
	if err := os.WriteFile(path, []byte("--- retry 1/3 ---\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := readRetryLogLines(path, 3)
	if got == nil {
		t.Fatal("got nil, want non-nil empty slice")
	}
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

func TestReadRetryLogLines_NoMarkerUsesLastThreeLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "retry.log")
	content := "line1\nline2\nline3\nline4\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := readRetryLogLines(path, 3)
	want := []string{"line2", "line3", "line4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestBatchIDForIssue_PublicBatchIdShape pins the public BatchId contract
// for issue batches (issue #1917):
//
//   - single issue (n=1): "<ts>-<sid>-<num>" (no +N suffix)
//   - two issues    (n=2): "<ts>-<sid>-<firstIssue>+1"
//   - nine issues   (n=9): "<ts>-<sid>-<firstIssue>+8"
//
// The public BatchId is what the portal Batch label, Details tab, batch
// folder basename, batch.json.batchId, run.json.BatchID, and event payload
// batch_id all must agree on.
func TestBatchIDForIssue_PublicBatchIdShape(t *testing.T) {
	t.Parallel()
	const ts, sid = "260618113825", "abcd"
	tests := []struct {
		name        string
		firstIssue  int
		n           int
		wantBatchID string
	}{
		{name: "single issue omits +N", firstIssue: 42, n: 1, wantBatchID: "260618113825-abcd-42"},
		{name: "two issues uses +1", firstIssue: 42, n: 2, wantBatchID: "260618113825-abcd-42+1"},
		{name: "nine issues uses +8", firstIssue: 42, n: 9, wantBatchID: "260618113825-abcd-42+8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BatchIDForIssue(tt.firstIssue, tt.n, ts, sid)
			if got != tt.wantBatchID {
				t.Errorf("BatchIDForIssue(%d, %d, %q, %q) = %q, want %q",
					tt.firstIssue, tt.n, ts, sid, got, tt.wantBatchID)
			}
		})
	}
}

// TestIssueBatchIDForRequest_UsesPublicBatchIdShape pins that
// issueBatchIDForRequest, the source of the event payload batch_id and
// run.json.BatchID for fresh issue batches, returns the public BatchId
// shape (no +1 for single, +<additionalCount> for multi).
func TestIssueBatchIDForRequest_UsesPublicBatchIdShape(t *testing.T) {
	t.Parallel()
	const ts, sid = "260618113825", "abcd"
	tests := []struct {
		name      string
		issues    []int
		wantBatch string
	}{
		{name: "single issue", issues: []int{42}, wantBatch: "260618113825-abcd-42"},
		{name: "two issues", issues: []int{42, 43}, wantBatch: "260618113825-abcd-42+1"},
		{name: "nine issues", issues: []int{42, 43, 44, 45, 46, 47, 48, 49, 50}, wantBatch: "260618113825-abcd-42+8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := Request{Issues: tt.issues, RunTS: ts, RunShortID: sid}
			got := issueBatchIDForRequest(req)
			if got != tt.wantBatch {
				t.Errorf("issueBatchIDForRequest(%v) = %q, want %q", tt.issues, got, tt.wantBatch)
			}
		})
	}
}

func TestResolveRetries(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Retries: 3}

	if got := resolveRetries(Request{Retries: -1}, cfg); got != 3 {
		t.Fatalf("resolveRetries fallback = %d, want 3", got)
	}
	if got := resolveRetries(Request{Retries: 0}, cfg); got != 0 {
		t.Fatalf("resolveRetries override = %d, want 0", got)
	}
	if got := resolveRetries(Request{Retries: 5}, cfg); got != 5 {
		t.Fatalf("resolveRetries explicit = %d, want 5", got)
	}
}

func TestParseLogForCompletion_UsesLastTodosSection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "42.log")
	content := "--- retry 1/3 ---\n# Todos\n- [✓] done\n\n# Notes\nignored\n\n--- retry 2/3 ---\n# Todos\n- [ ] still open\n"
	if err := os.WriteFile(logPath, []byte(content), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if parseLogForCompletion(logPath) {
		t.Fatal("expected incomplete last Todos section to return false")
	}
}

func TestParseLogForCompletion_ReturnsTrueForCheckedTodos(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "42.log")
	content := "--- retry 1/3 ---\npreamble\n# Todos\n- [✓] done\n- [✓] done too\n"
	if err := os.WriteFile(logPath, []byte(content), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if !parseLogForCompletion(logPath) {
		t.Fatal("expected checked Todos section to return true")
	}
}

func TestParseLogForCompletion_ReturnsFalseWithoutTodos(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "42.log")
	if err := os.WriteFile(logPath, []byte("no todos here\n"), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if parseLogForCompletion(logPath) {
		t.Fatal("expected missing Todos section to return false")
	}
}

func TestParseLogForCompletion_IgnoresEarlierRetrySections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "42.log")
	content := "--- retry 1/3 ---\n# Todos\n- [✓] old done\n--- retry 2/3 ---\n# Todos\n- [ ] current open\n"
	if err := os.WriteFile(logPath, []byte(content), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if parseLogForCompletion(logPath) {
		t.Fatal("expected current retry section to control completion")
	}
}

func TestParseLogForCompletion_AcceptsGFMCheckboxSyntax(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "42.log")
	content := "--- retry 1/3 ---\n# Todos\n- [x] done\n- [X] done too\n"
	if err := os.WriteFile(logPath, []byte(content), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if !parseLogForCompletion(logPath) {
		t.Fatal("expected GFM checkbox syntax to return true")
	}
}

func TestCheckPRMergedAtHead(t *testing.T) {
	t.Parallel()
	client := &fakeGitHubClient{PRs: map[string]*github.PR{
		"open":     {Number: 1, State: "open", Merged: false, HeadRefName: "open", HeadRefOid: "open-sha"},
		"merged":   {Number: 2, State: "open", Merged: true, HeadRefName: "merged", HeadRefOid: "merged-sha", BaseRefName: "main"},
		"closed":   {Number: 3, State: "closed", Merged: false, HeadRefName: "closed", HeadRefOid: "closed-sha"},
		"explicit": {Number: 4, State: "merged", Merged: false, HeadRefName: "explicit", HeadRefOid: "explicit-sha", BaseRefName: "main"},
	}}

	if merged := checkPRMerged(context.Background(), nil, ""); merged {
		t.Fatal("expected nil client to report unmerged")
	}

	if merged, err := checkPRMergedAtHead(context.Background(), client, "open", "open-sha"); err != nil || merged {
		t.Fatalf("expected open PR to be false, got merged=%v err=%v", merged, err)
	}
	if merged, err := checkPRMergedAtHead(context.Background(), client, "merged", "merged-sha"); err != nil || !merged {
		t.Fatalf("expected merged PR to be true, got merged=%v err=%v", merged, err)
	}
	if merged, err := checkPRMergedAtHead(context.Background(), client, "merged", "stale-sha"); err != nil || merged {
		t.Fatalf("expected stale merged PR to be false, got merged=%v err=%v", merged, err)
	}
	if merged, err := checkPRMergedAtHead(context.Background(), client, "closed", "closed-sha"); err != nil || merged {
		t.Fatalf("expected closed-unmerged PR to be false, got merged=%v err=%v", merged, err)
	}
	if merged, err := checkPRMergedAtHead(context.Background(), client, "explicit", "explicit-sha"); err != nil || !merged {
		t.Fatalf("expected merged state to be true, got merged=%v err=%v", merged, err)
	}
}

func TestRunSingle_RetryLifecycleEndsWhenMergeWorkIsExhausted(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &retrySandbox{
		workDir:    filepath.Join(workDir, "worktree"),
		execErrors: []error{errors.New("exit 1"), nil},
	}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	branch := "42-fix-bug"
	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha", MergeStateStatus: "CLEAN"}
	var resetCalls []struct{ worktreePath, branch, baseBranch string }
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}, PRs: map[string]*github.PR{branch: pr}},
		renderer:     renderer,
		errorLog:     io.Discard,
		layout:       paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls = append(resetCalls, struct{ worktreePath, branch, baseBranch string }{sb.WorkDir(), branch, baseBranch})
			if len(resetCalls) == 1 {
				pr.Merged = true
				pr.BaseRefName, pr.Body = "main", "Closes #42"
			}
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 2, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want a terminal failure after lifecycle-owned merge work is exhausted", result.Status)
	}
	if result.RetriesTotal != 2 {
		t.Fatalf("RetriesTotal = %d, want 2", result.RetriesTotal)
	}
	if renderer.renderCalls != 1 {
		t.Fatalf("render calls = %d, want 1 (task prompt bypasses renderer)", renderer.renderCalls)
	}
	if rtSandbox.execCount < 2 {
		t.Fatalf("exec calls = %d, want at least 2 across retry/resume handling", rtSandbox.execCount)
	}
	if rtSandbox.writePromptCount != 1 {
		t.Fatalf("prompt writes = %d, want 1 (task prompt bypasses sandbox WritePrompt)", rtSandbox.writePromptCount)
	}
	if len(resetCalls) != 0 {
		t.Fatalf("reset calls = %d, want 0", len(resetCalls))
	}
	logPath := filepath.Join(workDir, ".sandman", "batches", "-", "runs", "--42", "run.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if strings.Contains(string(data), "--- run 1/3 ---") {
		t.Fatalf("did not expect run marker in log, got:\n%s", data)
	}
	if !strings.Contains(string(data), "--- retry 1/2 ---") {
		t.Fatalf("expected retry marker in log, got:\n%s", data)
	}
}

func TestRunSingle_ClosedPRTerminalizesBeforeRetry(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree"), execErrors: []error{errors.New("exit 1")}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	// The PR closes during this Run (after its admission); a closure the Run
	// cannot place is not terminal evidence (issue #2940).
	pr := &github.PR{Number: 17, State: "closed", Merged: false, HeadRefName: branch, ClosedAt: time.Now().Add(time.Hour)}
	var resetCalls int
	o := &Orchestrator{
		eventLog:     &spyEventLog{},
		githubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}, PRs: map[string]*github.PR{branch: pr}},
		renderer:     renderer,
		errorLog:     io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			pr.Merged = true
			pr.BaseRefName, pr.Body = "main", "Closes #42"
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure", result.Status)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0 for a terminal closed-unmerged PR", resetCalls)
	}
}

func TestRunSingle_RetryLookupErrorAwaitsAndPreservesBranch(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &retrySandbox{workDir: filepath.Join(workDir, "worktree"), execErrors: []error{errors.New("exit 1")}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}, FindPRErr: errors.New("lookup failed")},
		renderer:     renderer,
		errorLog:     io.Discard,
		layout:       paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, _ := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: "42-fix-bug"}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if result.Status != "await" {
		t.Fatalf("status = %q, want await while GitHub lookup is unavailable", result.Status)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0 (branch should be preserved on lookup error)", resetCalls)
	}
}

func TestRunSingle_RetryUsesContinuationContextWithoutOpenPR(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	contextPath := filepath.Join(worktreePath, ".sandman", "task.md")
	if err := os.WriteFile(contextPath, []byte("## Source Prompt: .sandman/task.md\n## Last Skill: sandman-pr-review\n## Last Skill Status: complete\n## Completed\nKeep going.\n"), 0644); err != nil {
		t.Fatalf("write context: %v", err)
	}

	pr := &github.PR{Number: 42, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha", MergeStateStatus: "CLEAN"}
	// Flip Merged only on the post-attempt check after the retry has run
	// (third FindPRByBranch call), so the pre-retry guard on the second call
	// does not short-circuit the retry before the continuation prompt is
	// rendered.
	var findPRCalls int
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 3 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer: renderer,
		errorLog: io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if renderer.renderCalls != 1 {
		t.Fatalf("render calls = %d, want 1", renderer.renderCalls)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0", resetCalls)
	}
	if rtSandbox.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected continue prompt command, got %q", rtSandbox.execCommand)
	}
	taskPromptPath := filepath.Join(worktreePath, ".sandman", "task.md")
	data, err := os.ReadFile(taskPromptPath)
	if err != nil {
		t.Fatalf("read continue prompt: %v", err)
	}
	if !strings.Contains(string(data), "Keep going.") {
		t.Fatalf("expected verbatim task body content in retry prompt, got: %q", string(data))
	}
	if strings.Contains(string(data), "## Prior Context") {
		t.Fatalf("retry prompt must not rewrite the original task.md, got: %q", string(data))
	}
	if !strings.Contains(string(data), "## Source Prompt: .sandman/task.md") {
		t.Fatalf("retry prompt must preserve the original task.md header, got: %q", string(data))
	}
	if !strings.Contains(string(data), "## Source Prompt: .sandman/task.md") {
		t.Fatalf("expected Source Prompt in retry prompt, got: %q", string(data))
	}
	if !strings.Contains(string(data), "## Last Skill: sandman-pr-review") {
		t.Fatalf("expected Last Skill in retry prompt, got: %q", string(data))
	}
	if !strings.Contains(string(data), "## Last Skill Status: complete") {
		t.Fatalf("expected Last Skill Status in retry prompt, got: %q", string(data))
	}
	if strings.Contains(string(data), "## Update Task Context") {
		t.Fatalf("retry prompt must not rewrite the original task.md with the new scaffold, got: %q", string(data))
	}
}

// When a retry happens with an open PR and task.md is missing, the agent
// receives the EmptyTaskTemplate (no branch reset) so the open PR is
// preserved and the agent continues working on it without prior context.
func TestRunSingle_RetryWithOpenPRFallsBackToEmptyTaskTemplate(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "issue-386/smart-completion-detection-phase-aware-retry"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch}
	// Flip Merged only after the retry has run (fifth FindPRByBranch call).
	// The closing-reference guard now performs an immediate observation, so
	// the pre-retry guard does not short-circuit the
	// retry before the empty task template is rendered.
	var findPRCalls int
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 5 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer: renderer,
		errorLog: io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if renderer.renderCalls != 1 {
		t.Fatalf("render calls = %d, want 1", renderer.renderCalls)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0", resetCalls)
	}
	if rtSandbox.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected continue prompt command, got %q", rtSandbox.execCommand)
	}
	taskPromptPath := filepath.Join(worktreePath, ".sandman", "task.md")
	data, err := os.ReadFile(taskPromptPath)
	if err != nil {
		t.Fatalf("read continue prompt: %v", err)
	}
	if !strings.Contains(string(data), "# Task") {
		t.Fatalf("expected default task template (missing-task fallback), got %q", string(data))
	}
	if !strings.Contains(string(data), "## Execution Checklist") {
		t.Fatalf("expected default task template to include ## Execution Checklist, got %q", string(data))
	}
}

func TestRunSingle_WaitsForExternalGateAfterCleanExit(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs: map[string]*github.PR{branch: {Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha",
				// Running CI is the actively resolving operation this
				// external-gate wait is pinned to (issue #2743).
				StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
		runSessionOpts:  runSessionOptions{currentHead: func(string) (string, error) { return "current-sha", nil }},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "await" {
		t.Fatalf("status = %q, want await while external gate is pending", result.Status)
	}
	if len(resultFactory.created) != 1 {
		t.Fatalf("created runnables = %d, want 1 while external gate is pending", len(resultFactory.created))
	}
	events, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events (run.started + run.await), got %d: %v", len(events), events)
	}
	if events[0].Type != "run.started" {
		t.Fatalf("expected first event run.started, got %q", events[0].Type)
	}
	if events[1].Type != "run.await" {
		t.Fatalf("expected terminal event run.await, got %q", events[1].Type)
	}
	if awaitFlag, _ := events[1].Payload["await"].(bool); !awaitFlag {
		t.Fatalf("expected await flag true, got %v", events[1].Payload["await"])
	}
	if _, ok := events[1].Payload["blocker"]; ok {
		t.Fatalf("await payload carries blocker: %#v", events[1].Payload)
	}
}

func TestRunSingle_MergedPRSuccessRegardlessOfAgentExitCode(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "failure", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "open", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
		runSessionOpts:  runSessionOptions{currentHead: func(string) (string, error) { return "current-sha", nil }},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success (PR merged overrides agent non-zero exit)", result.Status)
	}
}

func TestRunSingle_UnmergedPROpenGateIsNotAgentFailure(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs: map[string]*github.PR{branch: {Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha",
				// Running CI is the actively resolving operation this
				// external-gate wait is pinned to (issue #2743).
				StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
		runSessionOpts: runSessionOptions{
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "await" {
		t.Fatalf("status = %q, want await (pending external gate must not be agent failure)", result.Status)
	}
}

func TestRunSingle_ModeContinueUnmergedPROpenGateIsBlocked(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &taskWritingRunnableFactory{
		taskPath:    filepath.Join(worktreePath, ".sandman", "task.md"),
		taskContent: "## Status: already resolved",
		result:      AgentRunResult{IssueNumber: 42, Status: "success", Branch: branch},
	}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs: map[string]*github.PR{branch: {
				Number:            17,
				State:             "open",
				HeadRefName:       branch,
				HeadRefOid:        "current-sha",
				StatusCheckRollup: "pending",
				ReviewDecision:    "REVIEW_REQUIRED",
				MergeStateStatus:  "BLOCKED",
			}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
		runSessionOpts: runSessionOptions{
			currentHead: func(string) (string, error) { return "current-sha", nil },
		},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, true, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "await" {
		t.Fatalf("status = %q, want await (continuation must preserve lifecycle state)", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1", result.RetriesTotal)
	}
	logs, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if got := countEventsByType(logs, "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	if got := countEventsByType(logs, "run.finished"); got != 0 {
		t.Fatalf("run.finished events = %d, want 0 for non-terminal continuation state", got)
	}
}

func TestRunSingle_ModeContinueMergedPRIsSuccess(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	sb := &fakeSandbox{workDir: worktreePath}
	sbFactory := &fakeSandboxFactory{sandbox: sb}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "closed", Merged: true, HeadRefName: branch, Body: "Closes #42", BaseRefName: "main"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, true, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success (ModeContinue with merged PR should be success)", result.Status)
	}
	if !sb.stopCalled {
		t.Fatal("expected entry-resumed successful run to auto-clean its worktree")
	}
	logs, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil || finished.Payload["worktree_state"] != "cleaned" {
		t.Fatalf("run.finished worktree_state = %v, want cleaned", finished)
	}
}

func TestRunSingle_PreservesStartedWorktreeForBlockedRun(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(worktreePath, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	sb := &fakeSandbox{workDir: worktreePath}
	sbFactory := &fakeSandboxFactory{sandbox: sb}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
			7:  {Number: 7, Title: "Open blocker", State: "open"},
		}},
		renderer:        &noopRenderer{},
		sandboxFactory:  sbFactory,
		errorLog:        io.Discard,
		runnableFactory: &fakeRunnableFactory{results: []AgentRunResult{{Status: "success", Branch: branch}}},
	}
	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", []int{7}, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if started || result.Status != "blocked" {
		t.Fatalf("result = (%q, started=%v), want blocked and not started", result.Status, started)
	}
	if sb.stopCalled {
		t.Fatal("blocked run must preserve its started worktree")
	}
	if _, err := os.Stat(worktreePath); err != nil {
		t.Fatalf("blocked worktree was removed: %v", err)
	}
}

func TestRunSingle_PreparationAbortPreservesExistingWorktree(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(worktreePath, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	sb := &fakeSandbox{workDir: worktreePath}
	sbFactory := &fakeSandboxFactory{sandbox: sb}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
			7:  {Number: 7, Title: "Open blocker", State: "open"},
		}},
		renderer:        &noopRenderer{},
		sandboxFactory:  sbFactory,
		errorLog:        io.Discard,
		runnableFactory: &fakeRunnableFactory{results: []AgentRunResult{{Status: "success", Branch: branch}}},
	}
	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, started := o.runSingle(ctx, ctx, 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", []int{7}, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if started || result.Status != "aborted" {
		t.Fatalf("result = (%q, started=%v), want aborted and not started", result.Status, started)
	}
	if sb.startCalled || sb.stopCalled {
		t.Fatal("preparation abort must not start or stop the existing worktree")
	}
	if _, err := os.Stat(worktreePath); err != nil {
		t.Fatalf("preserved worktree was removed: %v", err)
	}
}

func TestRunSingle_PreservesStartedWorktreeWhenManifestWriteFails(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(worktreePath, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	batchPath := filepath.Join(workDir, "batches-file")
	if err := os.WriteFile(batchPath, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create manifest failure sentinel: %v", err)
	}
	sb := &fakeSandbox{workDir: worktreePath}
	sbFactory := &fakeSandboxFactory{sandbox: sb}
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	layout := paths.NewLayout(&config.Config{}, workDir)
	layout.BatchesDir = batchPath
	o := &Orchestrator{
		githubClient:    client,
		renderer:        &noopRenderer{},
		sandboxFactory:  sbFactory,
		errorLog:        io.Discard,
		runnableFactory: &fakeRunnableFactory{results: []AgentRunResult{{Status: "success", Branch: branch}}},
		layout:          layout,
		runSessionOpts: runSessionOptions{
			baseBranchSync: func(string, string) error { return nil },
		},
	}
	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if started || result.Status != "failure" {
		t.Fatalf("result = (%q, started=%v), want failure and not started", result.Status, started)
	}
	if sb.stopCalled {
		t.Fatal("manifest-write failure must preserve its started worktree")
	}
	if _, err := os.Stat(worktreePath); err != nil {
		t.Fatalf("manifest-failure worktree was removed: %v", err)
	}
}

func TestRunPromptOnly_PreservesStartedWorktreeWhenManifestWriteFails(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(worktreePath, 0o755); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	batchPath := filepath.Join(workDir, "batches-file")
	if err := os.WriteFile(batchPath, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create manifest failure sentinel: %v", err)
	}
	sb := &fakeSandbox{workDir: worktreePath}
	sbFactory := &fakeSandboxFactory{sandbox: sb}
	layout := paths.NewLayout(&config.Config{}, workDir)
	layout.BatchesDir = batchPath
	o := NewOrchestrator(
		&fakeGitHubClient{IssueErr: errors.New("prompt-only must not fetch issues")},
		&noopRenderer{},
		&fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", Git: config.GitConfig{BaseBranch: "main"}}},
		nil,
		WithSandboxFactory(sbFactory),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(*github.Issue, string) AgentRunResult {
			return AgentRunResult{Status: "success"}
		}}),
	)
	coord := newBatchCoordinator(nil)
	_, _ = o.runPromptOnly(context.Background(), &config.Config{Git: config.GitConfig{BaseBranch: "main"}}, "test-agent", config.Agent{Command: "true"}, noopIdentityResolver(), sbFactory, nil, Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "manifest failure"},
		RunID:        "prompt-manifest-failure",
	}, "main", 0, 0, 0, 0, "worktree", 0, false, 0, false, false, false, coord, layout)
	if sb.stopCalled {
		t.Fatal("prompt-only manifest failure must preserve its started worktree")
	}
	if _, err := os.Stat(worktreePath); err != nil {
		t.Fatalf("prompt-only manifest-failure worktree was removed: %v", err)
	}
}

func TestRunSingle_ModeContinueRequestedChangesIsActionableWithoutRetry(t *testing.T) {
	workDir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	seedContinuationTask(t, worktreePath)
	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &taskWritingRunnableFactory{
		taskPath:    filepath.Join(worktreePath, ".sandman", "task.md"),
		taskContent: "## Status: already resolved",
		result:      AgentRunResult{IssueNumber: 42, Status: "success", Branch: branch},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs: map[string]*github.PR{branch: {
				Number:            17,
				State:             "open",
				HeadRefName:       branch,
				StatusCheckRollup: "success",
				ReviewDecision:    "CHANGES_REQUESTED",
				MergeStateStatus:  "CLEAN",
			}},
		},
		&retryRenderer{result: "rendered prompt"},
		nil,
		spyLog,
		WithErrorLog(io.Discard),
		WithSandboxFactory(sbFactory),
		WithRunnableFactory(resultFactory),
		WithRunSessionOpts(gateTestRunOptions()),
	)

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	bc := BatchConfig{
		Cfg:              cfg,
		AgentName:        "opencode",
		AgentCfg:         config.Agent{Command: "echo hi"},
		IdentityResolver: noopIdentityResolver(),
		Retries:          0,
	}
	result, started := o.newRunExecutor(context.Background(), bc, sbFactory, nil).Execute(context.Background(), RowSpec{
		IssueNumber:    42,
		Mode:           ModeContinue,
		Branches:       map[int]string{42: branch},
		PreviousRunIDs: map[int]string{42: "prior-run"},
		BaseBranch:     "main",
	})
	// Issue #2743: a stale changes-requested gate with no actionable
	// evidence and no confirmed request has no active resolver. Entry
	// launches the agent once so it can perform the owned next step, and
	// the post-agent decision fails instead of waiting.
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (idle gate must not wait)", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1", result.RetriesTotal)
	}
	logs, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if got := countEventsByType(logs, "run.retry"); got != 0 {
		t.Fatalf("run.retry events = %d, want 0", got)
	}
	if got := countEventsByType(logs, "run.await"); got != 0 {
		t.Fatalf("run.await events = %d, want 0", got)
	}
	finished := findEvent(logs, "run.finished")
	if finished == nil || finished.Payload["reason"] != idleGateReason {
		t.Fatalf("finished reason = %v, want %q", finished, idleGateReason)
	}
}

func TestRunSingle_RetryWithMergedPRIncrementsRetriesTotal(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	sbFactory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "open", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  sbFactory,
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, sbFactory, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1", result.RetriesTotal)
	}
}

func TestRunSingle_RetryWithMergedPRKeepsRetryCount(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "failure", Branch: branch},
		{IssueNumber: 42, Status: "success", Branch: branch},
	}}
	spyLog := &spyEventLog{}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 17, State: "open", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}},
		eventLog:        spyLog,
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1 (PR merged on first attempt)", result.RetriesTotal)
	}
}

// When the agent fails on attempt 0 but the PR is merged before the retry,
// the pre-retry guard must detect the merge, skip the agent launch, branch
// reset, and prompt render, and return a success result.
func TestRunSingle_PreRetryGuardShortCircuitsOnMergedPR(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")

	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch}
	var findPRCalls int
	resultFactory := &fakeRunnableFactory{results: []AgentRunResult{
		{IssueNumber: 42, Status: "failure", Branch: branch},
	}}
	renderer := &retryRenderer{result: "rendered prompt"}
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 2 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer:        renderer,
		sandboxFactory:  &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}},
		errorLog:        io.Discard,
		runnableFactory: resultFactory,
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}, nil, false, "main", nil, 0, 0, 2, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success (pre-retry guard should short-circuit on merged PR)", result.Status)
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("retries total = %d, want 1 (agent ran once; guard short-circuited the retry)", result.RetriesTotal)
	}
	if len(resultFactory.created) != 1 {
		t.Fatalf("agent launches = %d, want 1 (pre-retry guard must not launch the agent on attempt 1)", len(resultFactory.created))
	}
	if resetCalls != 0 {
		t.Fatalf("retry reset calls = %d, want 0 (pre-retry guard must not reset the branch)", resetCalls)
	}
}

func TestRunSingle_PreRetryGuardFailsOnMergedWrongBaseWithoutRelaunch(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	pr := &github.PR{
		Number: 17, State: "open", Body: "Closes #42", HeadRefName: branch, BaseRefName: "release",
	}
	var findPRCalls int
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "failure", Branch: branch}}}
	eventLog := &events.JSONLLogger{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 2 {
					pr.Merged = true
					pr.State = "merged"
				}
			},
		},
		eventLog:        eventLog,
		renderer:        &retryRenderer{result: "rendered prompt"},
		sandboxFactory:  &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}},
		errorLog:        io.Discard,
		runnableFactory: factory,
		runSessionOpts:  runSessionOptions{retryReset: func(context.Context, sandbox.Sandbox, string, string) error { return nil }},
	}

	cfg := &config.Config{WorktreeDir: "worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}, nil, false, "main", nil, 0, 0, 2, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want terminal failure", result.Status)
	}
	if len(factory.created) != 1 {
		t.Fatalf("agent launches = %d, want one initial attempt and no retry", len(factory.created))
	}
	rows, err := eventLog.Read()
	if err != nil {
		t.Fatal(err)
	}
	finished := findEvent(rows, "run.finished")
	if finished == nil || finished.Payload["status"] != "failure" {
		t.Fatalf("run.finished = %+v, want terminal failure", finished)
	}
	completion, ok := finished.Payload["completion"].(map[string]any)
	if !ok || completion["reason"] != "merged-pr-base-mismatch" || completion["actual_base"] != "release" || completion["expected_base"] != "main" {
		t.Fatalf("completion diagnostic = %#v, want merged-pr-base-mismatch from release to main", finished.Payload["completion"])
	}
}

func TestRunSingle_RetryWithoutVerifiedMergeEndsWhenMergeWorkIsExhausted(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "issue-386/smart-completion-detection-phase-aware-retry"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	pr := &github.PR{Number: 17, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha", StatusCheckRollup: "success", ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN"}
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		renderer: renderer,
		errorLog: io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			pr.Merged = true
			pr.BaseRefName, pr.Body = "main", "Closes #42"
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want a terminal failure when merge work is exhausted without a verified closing reference", result.Status)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0 after lifecycle terminalization", resetCalls)
	}
	if rtSandbox.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected task.md to be used, got %q", rtSandbox.execCommand)
	}
	// Verify the task prompt is the empty template (no task doc existed)
	promptPath := filepath.Join(worktreePath, ".sandman", "task.md")
	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read task.md: %v", err)
	}
	if !strings.Contains(string(data), "# Task") {
		t.Fatalf("expected default task template (missing-task fallback), got %q", string(data))
	}
	if !strings.Contains(string(data), "## Execution Checklist") {
		t.Fatalf("expected default task template to include ## Execution Checklist, got %q", string(data))
	}
}

func TestHasExactTaskStatus(t *testing.T) {
	tests := []struct {
		name        string
		taskContent string
		status      string
		want        bool
	}{
		{name: "exact line", taskContent: "preamble\n## Status: already resolved\npostamble", status: "## Status: already resolved", want: true},
		{name: "different wording", taskContent: "## Status: already implemented", status: "## Status: already resolved", want: false},
		{name: "extra text", taskContent: "## Status: already resolved and done", status: "## Status: already resolved", want: false},
		{name: "missing hashes", taskContent: "Status: already resolved", status: "## Status: already resolved", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasExactTaskStatus(tc.taskContent, tc.status); got != tc.want {
				t.Fatalf("hasExactTaskStatus() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunSingle_RetryUsesStageAwarePrompt(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	contextPath := filepath.Join(worktreePath, ".sandman", "task.md")
	if err := os.WriteFile(contextPath, []byte("## Stage: plan-approved\n## Source Prompt: .sandman/task.md\n## Last Skill: sandman-tdd\n## Last Skill Status: complete\n\n## Completed\nInitial implementation done.\n"), 0644); err != nil {
		t.Fatalf("write context: %v", err)
	}

	pr := &github.PR{Number: 42, State: "closed", Merged: false, HeadRefName: branch}
	var findPRCalls int
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 2 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer: renderer,
		errorLog: io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if renderer.renderCalls != 1 {
		t.Fatalf("render calls = %d, want 1", renderer.renderCalls)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0", resetCalls)
	}
	if rtSandbox.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected continue prompt command, got %q", rtSandbox.execCommand)
	}
	taskPromptPath := filepath.Join(worktreePath, ".sandman", "task.md")
	data, err := os.ReadFile(taskPromptPath)
	if err != nil {
		t.Fatalf("read continue prompt: %v", err)
	}
	if !strings.Contains(string(data), "## Stage: plan-approved") {
		t.Fatalf("expected stage line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Source Prompt: .sandman/task.md") {
		t.Fatalf("expected source prompt line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Last Skill: sandman-tdd") {
		t.Fatalf("expected last skill line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Last Skill Status: complete") {
		t.Fatalf("expected last skill status line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "Initial implementation done.") {
		t.Fatalf("expected verbatim context content, got:\n%s", data)
	}
}

func TestRunSingle_RetryUsesPRReviewTaskPrompt(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	contextPath := filepath.Join(worktreePath, ".sandman", "task.md")
	if err := os.WriteFile(contextPath, []byte("## Stage: pr-review-finished\n## Source Prompt: .sandman/task.md\n## Last Skill: sandman-pr-review\n## Last Skill Status: complete\n\n## Completed\nReview done.\n"), 0644); err != nil {
		t.Fatalf("write context: %v", err)
	}

	pr := &github.PR{Number: 42, State: "closed", Merged: false, HeadRefName: branch}
	var findPRCalls int
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	renderer := &retryRenderer{result: "rendered prompt"}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	var resetCalls int
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 2 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer: renderer,
		errorLog: io.Discard,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			resetCalls++
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	if renderer.renderCalls != 1 {
		t.Fatalf("render calls = %d, want 1", renderer.renderCalls)
	}
	if resetCalls != 0 {
		t.Fatalf("reset calls = %d, want 0", resetCalls)
	}
	if rtSandbox.execCommand != "opencode run .sandman/task.md" {
		t.Fatalf("expected continue prompt command, got %q", rtSandbox.execCommand)
	}
	taskPromptPath := filepath.Join(worktreePath, ".sandman", "task.md")
	data, err := os.ReadFile(taskPromptPath)
	if err != nil {
		t.Fatalf("read continue prompt: %v", err)
	}
	if !strings.Contains(string(data), "## Stage: pr-review-finished") {
		t.Fatalf("expected stage line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Source Prompt: .sandman/task.md") {
		t.Fatalf("expected source prompt line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Last Skill: sandman-pr-review") {
		t.Fatalf("expected last skill line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "## Last Skill Status: complete") {
		t.Fatalf("expected last skill status line preserved verbatim, got:\n%s", data)
	}
	if !strings.Contains(string(data), "Review done.") {
		t.Fatalf("expected verbatim context content, got:\n%s", data)
	}
}

func TestRunSingle_LogsRetryCounters(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	// The PR closes during this Run; an unplaced closure is not terminal.
	pr := &github.PR{Number: 42, State: "closed", Merged: false, HeadRefName: branch, ClosedAt: time.Now().Add(time.Hour)}
	// Flip Merged only on the post-attempt check after both attempts have
	// run (fifth FindPRByBranch call). The closing-reference guard now
	// performs an immediate observation, so the pre-retry guard does not
	// short-circuit the retry before the second attempt logs its counter.
	var findPRCalls int
	rtSandbox := &retrySandbox{workDir: worktreePath, execErrors: []error{errors.New("exit 1"), nil}}
	log := &spyEventLog{}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
			OnFindPRByBranch: func() {
				findPRCalls++
				if findPRCalls >= 5 {
					pr.Merged = true
					pr.BaseRefName, pr.Body = "main", "Closes #42"
				}
			},
		},
		renderer: &retryRenderer{result: "rendered prompt"},
		errorLog: io.Discard,
		eventLog: log,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.RetriesTotal != 1 {
		t.Fatalf("RetriesTotal = %d, want 1", result.RetriesTotal)
	}
	if len(log.events) == 0 {
		t.Fatal("expected events")
	}
	finished := log.events[len(log.events)-1]
	if got := finished.Payload["retries_total"]; got != 1 {
		t.Fatalf("retries_total = %#v, want 1", got)
	}
	if got := finished.Payload["retries_done"]; got != 0 {
		t.Fatalf("retries_done = %#v, want 0", got)
	}
}

func TestRunSingle_LogsIssueTitleOnRunStarted(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	worktreePath := filepath.Join(workDir, "worktree")
	if err := os.MkdirAll(filepath.Join(worktreePath, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	rtSandbox := &retrySandbox{workDir: worktreePath}
	log := &spyEventLog{}
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
		},
		renderer: &retryRenderer{result: "rendered prompt"},
		errorLog: io.Discard,
		eventLog: log,
		sandboxFactory: &retrySandboxFactory{
			sandbox: rtSandbox,
		},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &retrySandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected run to start")
	}
	if result.Status != "success" {
		t.Fatalf("status = %q, want success", result.Status)
	}
	for _, event := range log.events {
		if event.Type != "run.started" {
			continue
		}
		if got := event.Payload["issue_title"]; got != "Fix bug" {
			t.Fatalf("issue_title = %#v, want %q", got, "Fix bug")
		}
		return
	}
	t.Fatal("expected run.started event")
}

func TestRunSingle_ContinuesWhenRetryMarkerWriteFails(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	branch := "42-fix-bug"
	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree"), execStdout: "hello from agent\n"}
	var markerPath string
	var markerCalls int
	oldMarkerFn := logRetryMarkerFn
	logRetryMarkerFn = func(path string, attempt, maxRetries int) error {
		markerPath = path
		markerCalls++
		return errors.New("marker write failed")
	}
	t.Cleanup(func() { logRetryMarkerFn = oldMarkerFn })
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			// Unmerged PR so the pre-retry guard on attempt > 0
			// does NOT short-circuit the run to success, and the
			// orchestrator actually executes attempt 1 (the first
			// retry) and calls logRetryMarkerFn on that path.
			PRs: map[string]*github.PR{
				branch: {Number: 17, State: "open", Merged: false, HeadRefName: branch},
			},
		},
		renderer: &spyPromptRenderer{result: "rendered prompt"},
		errorLog: io.Discard,
		layout:   paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &fakeSandboxFactory{
			sandbox: rtSandbox,
		},
		runnableFactory: &fakeRunnableFactory{results: []AgentRunResult{
			{IssueNumber: 42, Status: "failure", Branch: branch},
			{IssueNumber: 42, Status: "success", Branch: branch},
		}},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	_, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "opencode run {{.PromptFile}}"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: rtSandbox}, nil, false, "main", nil, 0, 0, 1, 0, "", 0, false, 0, false, false, false, "260622105532", "68cb")
	if !started {
		t.Fatal("expected run to start")
	}
	if markerCalls != 1 {
		t.Fatalf("logRetryMarkerFn was called %d times, want 1 (the retry on attempt 1)", markerCalls)
	}
	wantLogPath := filepath.Join(workDir, ".sandman", "batches", "260622105532-68cb", "runs", "260622105532-68cb-42", "run.log")
	if markerPath != wantLogPath {
		t.Fatalf("marker path = %q, want %q (retry-marker write failure must not abort the run; the run reaches the end of the loop regardless)", markerPath, wantLogPath)
	}
}

func TestRunPromptOnlySingle_ContinuesWhenRetryMarkerWriteFails(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}
	var markerPath string
	oldMarkerFn := logRetryMarkerFn
	logRetryMarkerFn = func(path string, attempt, maxRetries int) error {
		markerPath = path
		return errors.New("marker write failed")
	}
	t.Cleanup(func() { logRetryMarkerFn = oldMarkerFn })
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		layout:         paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
		runnableFactory: &promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "failure", Branch: branch, WorktreePath: rtSandbox.WorkDir()}
		}},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runPromptOnlySingle(context.Background(), cfg, "opencode", config.Agent{Command: "echo hi"}, noopIdentityResolver(), "prompt-only", prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: rtSandbox}, nil, ModeFresh, "main", 0, 0, 1, "", 0, false, 0, false, false, false, false, 0, "", "prompt-run-marker-fail", nil, 0, "", "", "")
	if !started {
		t.Fatal("expected prompt-only run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (retry-marker write failure must not abort the run; the run's status must still come from the agent's result)", result.Status)
	}
	wantLogPath := filepath.Join(workDir, ".sandman", "batches", "prompt-run-marker-fail", "runs", "prompt-run-marker-fail", "run.log")
	if markerPath != wantLogPath {
		t.Fatalf("marker path = %q, want %q", markerPath, wantLogPath)
	}
}

func TestRunPromptOnlySingle_LogsRetryMarkerInWorktreePath(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}
	var markerPath string
	oldMarkerFn := logRetryMarkerFn
	logRetryMarkerFn = func(path string, attempt, maxRetries int) error {
		markerPath = path
		return nil
	}
	t.Cleanup(func() { logRetryMarkerFn = oldMarkerFn })
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		layout:         paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
		runnableFactory: &promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "failure", Branch: branch, WorktreePath: rtSandbox.WorkDir()}
		}},
		runSessionOpts: runSessionOptions{retryReset: func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
			return nil
		}},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runPromptOnlySingle(context.Background(), cfg, "opencode", config.Agent{Command: "echo hi"}, noopIdentityResolver(), "prompt-only", prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: rtSandbox}, nil, ModeFresh, "main", 0, 0, 1, "", 0, false, 0, false, false, false, false, 0, "", "prompt-run-123", nil, 0, "", "", "")
	if !started {
		t.Fatal("expected prompt-only run to start")
	}
	if result.Status != "failure" {
		t.Fatalf("status = %q, want failure (first attempt fails, no retry budget to recover)", result.Status)
	}
	wantLogPath := filepath.Join(workDir, ".sandman", "batches", "prompt-run-123", "runs", "prompt-run-123", "run.log")
	if markerPath != wantLogPath {
		t.Fatalf("marker path = %q, want %q", markerPath, wantLogPath)
	}
}

func TestRunPromptOnlySingle_PrefixesOutputWithRunID(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree"), execStdout: "hello from agent\n"}
	var output bytes.Buffer

	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runPromptOnlySingle(context.Background(), cfg, "opencode", config.Agent{Command: "echo hi"}, noopIdentityResolver(), "review-17-1", prompt.RenderConfig{}, &output, &fakeSandboxFactory{sandbox: rtSandbox}, nil, ModeFresh, "main", 0, 0, 0, "", 0, false, 0, false, false, false, true, 17, "check tests", "PR17", nil, 0, "", "", "")
	if !started {
		t.Fatal("expected prompt-only review run to start")
	}
	if result.RunID != "PR17" {
		t.Fatalf("expected RunID PR17, got %q", result.RunID)
	}
	got := output.String()
	if !strings.Contains(got, "[PR17]") {
		t.Fatalf("expected output prefix [PR17], got %q", got)
	}
	if strings.Contains(got, "[prompt-only]") {
		t.Fatalf("expected output not to use prompt-only prefix, got %q", got)
	}
}

func TestRunPromptOnlySingle_ReviewOmitsImplementationVariant(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}
	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
	}
	cfg := &config.Config{
		Variant:     "implementation/provider",
		WorktreeDir: "worktree",
		Git:         config.GitConfig{BaseBranch: "main"},
	}
	_, started := o.runPromptOnlySingle(context.Background(), cfg, "opencode", config.Agent{Preset: "opencode"}, noopIdentityResolver(), "review-17-1", prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: rtSandbox}, nil, ModeFresh, "main", 0, 0, 0, "", 0, false, 0, false, false, false, true, 17, "check tests", "PR17", nil, 0, "", "", "")
	if !started {
		t.Fatal("expected prompt-only review run to start")
	}
	if strings.Contains(rtSandbox.execCommand, "--variant") {
		t.Fatalf("review command unexpectedly included implementation variant: %q", rtSandbox.execCommand)
	}
}

// TestRunPromptOnlySingle_ReviewRunIDIsCanonical pins the regression
// gate for issue #1946: the orchestrator's executePromptOnly path
// must NOT mangle a review per-row RunID that flows through it. The
// review daemon launch paths populate both BatchTS and
// BatchShortID on the batch.Request, which triggered the prompt-only
// override inside runPromptOnlySingle and emitted a divergent
// `…-prompt-…-<full_review_runid>` instead of the canonical
// `<ts>-<sid>-PR<n>` / `<ts>-<sid>-<linkedIssue>-PR<n>` shape. The
// daemon-launched review path (review/daemon.go) already avoids
// setting those fields; this test makes sure the orchestrator does
// not regress when both paths go through runPromptOnlySingle.
//
// The test calls runPromptOnlySingle directly with the same
// parameter shape that a cmd/daemon review pass-through would use
// (runID == the canonical review RunID, batchTS/BatchShortID empty
// to model the cmd/daemon review call sites after the fix) and
// asserts the resulting run.json path uses the canonical RunID —
// so any future change that re-pops the BatchTS/BatchShortID
// fields on the review request is caught here.
func TestRunPromptOnlySingle_ReviewRunIDIsCanonical(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree"), execStdout: "hello from agent\n"}

	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		layout:         paths.NewLayout(&config.Config{}, workDir),
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
		runnableFactory: &promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: rtSandbox.WorkDir()}
		}},
	}

	const (
		ts       = "260625120000"
		sid      = "abcd"
		prNumber = 17
		// Canonical orphan review per-row RunID (no linked issue),
		// per ADR-0030 §Per-row RunID templates.
		rowID = "260625120000-abcd-PR17"
	)

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	// batchTS / batchShortID passed as empty strings to model the
	// cmd/review.go and internal/review/daemon.go review call sites
	// (neither sets those fields, to avoid the prompt-only override).
	result, started := o.runPromptOnlySingle(
		context.Background(), cfg, "opencode", config.Agent{Command: "echo hi"},
		noopIdentityResolver(), "review-17-1",
		prompt.RenderConfig{}, nil, &fakeSandboxFactory{sandbox: rtSandbox}, nil,
		ModeFresh, "main", 0, 0, 0, "",
		0, false, 0, false, false, false,
		true, prNumber, "check tests", rowID, // review=true, runID=rowID (canonical review shape)
		nil, 0, "", "", // batchTS, batchShortID both empty
		"",
	)
	if !started {
		t.Fatal("expected review run to start")
	}
	if result.RunID != rowID {
		t.Errorf("result.RunID = %q, want %q (canonical review RunID must round-trip through orchestrator)", result.RunID, rowID)
	}

	// The on-disk manifest path must use the canonical rowID as both
	// the batch folder basename and the per-row folder segment.
	manifestPath := filepath.Join(workDir, ".sandman", "batches", rowID, "runs", rowID, "run.json")
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("expected run.json at canonical review path %q, got %v", manifestPath, err)
	}
	// And the divergent `…-prompt-…-<full_review_runid>` shape must
	// NOT exist anywhere under the batches dir.
	batchesDir := filepath.Join(workDir, ".sandman", "batches")
	entries, _ := os.ReadDir(batchesDir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "-prompt-") {
			t.Errorf("orchestrator emitted divergent prompt-only override at %q; review RunIDs must not be rewritten to …-prompt-…-%s", filepath.Join(batchesDir, e.Name()), rowID)
		}
	}
}

func TestRunPromptOnlySingle_PrefixesOutputPromptOnlyWhenNotReview(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	rtSandbox := &fakeSandbox{workDir: filepath.Join(workDir, "worktree"), execStdout: "hello from agent\n"}
	var output bytes.Buffer

	o := &Orchestrator{
		renderer:       &noopRenderer{},
		errorLog:       io.Discard,
		sandboxFactory: &fakeSandboxFactory{sandbox: rtSandbox},
	}

	cfg := &config.Config{WorktreeDir: "worktree", Git: config.GitConfig{BaseBranch: "main"}}
	result, started := o.runPromptOnlySingle(context.Background(), cfg, "opencode", config.Agent{Command: "echo hi"}, noopIdentityResolver(), "prompt-only-123", prompt.RenderConfig{}, &output, &fakeSandboxFactory{sandbox: rtSandbox}, nil, ModeFresh, "main", 0, 0, 0, "", 0, false, 0, false, false, false, false, 0, "", "run-123", nil, 0, "", "", "")
	if !started {
		t.Fatal("expected prompt-only run to start")
	}
	if result.RunID != "run-123" {
		t.Fatalf("expected RunID run-123, got %q", result.RunID)
	}
	got := output.String()
	if !strings.Contains(got, "[run-123]") {
		t.Fatalf("expected output prefix [run-123], got %q", got)
	}
}

func TestBatchStartGate_HonoursEffectiveParallel(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "Issue 1"},
			2: {Number: 2, Title: "Issue 2"},
			3: {Number: 3, Title: "Issue 3"},
			4: {Number: 4, Title: "Issue 4"},
		},
		PRs: map[string]*github.PR{
			"1-issue-1": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-issue-1", BaseRefName: "main", Body: "Closes #1"},
			"2-issue-2": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-issue-2", BaseRefName: "main", Body: "Closes #2"},
			"3-issue-3": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-issue-3", BaseRefName: "main", Body: "Closes #3"},
			"4-issue-4": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-issue-4", BaseRefName: "main", Body: "Closes #4"},
		},
	}
	factory := &fakeSandboxFactory{sandbox: &fakeSandbox{}}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
		},
		delays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:          "test-agent",
		Sandbox:        "container",
		WorktreeDir:    ".sandman/worktrees",
		MaxContainers:  2,
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(runnables),
	)

	_, err := o.RunBatch(context.Background(), Request{
		Issues:            []int{1, 2, 3, 4},
		ContainerCapacity: 2,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if runnables.max != 4 {
		t.Fatalf("expected max 4 concurrent runs, got %d", runnables.max)
	}
}

func TestRunBatch_SendsSIGTERMOnCancel(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	blockRunnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: make(chan struct{})}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(ctx, Request{Issues: []int{42}})
	}()

	waitForSignal(t, blockRunnable.running, "expected runnable to start before cancel")
	cancel()
	waitForSignal(t, done, "expected RunBatch to return after cancel")

	if !proc.sigTermObserved() {
		t.Error("expected SIGTERM to be sent to process")
	}
}

func TestRunBatch_LogsAbortedEventOnCancel(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	blockRunnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: make(chan struct{})}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(ctx, Request{Issues: []int{42}})
	}()

	waitForSignal(t, blockRunnable.running, "expected runnable to start before cancel")
	cancel()
	waitForSignal(t, done, "expected RunBatch to return after cancel")

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	if spyLog.events[1].Type != "run.aborted" {
		t.Fatalf("expected aborted terminal event, got %q", spyLog.events[1].Type)
	}
	if status, _ := spyLog.events[1].Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
	if run := events.ProjectRunStates(spyLog.events); len(run) != 1 || run[0].IsActive() {
		t.Fatalf("expected aborted run to project as terminal, got %#v", run)
	}
}

func TestRunBatch_ReturnsAbortedStatusOnCancel(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	running := make(chan struct{})
	blockRunnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: running}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-running:
			cancel()
		case <-ctx.Done():
		}
	}()

	result, err := o.RunBatch(ctx, Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected interrupted batch to return error")
	}
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("expected error to wrap batch.ErrAborted, got %v", err)
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "aborted" {
		t.Fatalf("expected aborted batch result to report aborted, got %#v", result)
	}
}

func TestRunBatch_PreservesSuccessfulRunWhenContextCancelsLate(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	fastSuccess := &fakeRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, delay: 100 * time.Millisecond}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}, delays: []time.Duration{100 * time.Millisecond}}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	result, err := o.RunBatch(ctx, Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("expected successful batch result, got error: %v", err)
	}
	if errors.Is(err, ErrAborted) {
		t.Fatalf("expected successful batch to not wrap batch.ErrAborted, got %v", err)
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "success" {
		t.Fatalf("expected successful run to stay success, got %#v", result)
	}
	_ = fastSuccess
}

func TestRunBatch_LogsAbortedEventOnPromptOnlyCancel(t *testing.T) {
	client := &fakeGitHubClient{}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	running := make(chan struct{})
	blockRunnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: running}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-running:
			cancel()
		case <-ctx.Done():
		}
	}()

	_, _ = o.RunBatch(ctx, Request{PromptConfig: prompt.RenderConfig{PromptFlag: "return only ok"}})

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	if spyLog.events[1].Type != "run.aborted" {
		t.Fatalf("expected aborted terminal event, got %q", spyLog.events[1].Type)
	}
	if status, _ := spyLog.events[1].Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
}

func TestRunBatch_ReturnsAbortedStatusOnPromptOnlyCancel(t *testing.T) {
	client := &fakeGitHubClient{}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	started := make(chan struct{})
	release := make(chan struct{})
	signalSent := make(chan struct{})

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{0: &controlledRunnable{result: AgentRunResult{Status: "failure"}, started: started, release: release}}}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		waitForSignal(t, started, "expected prompt-only run to start")
		cancel()
		go func() {
			for !proc.sigTermObserved() {
				time.Sleep(5 * time.Millisecond)
			}
			close(signalSent)
		}()
		waitForSignal(t, signalSent, "expected SIGTERM to be sent to prompt-only process")
		close(release)
	}()

	result, err := o.RunBatch(ctx, Request{PromptConfig: prompt.RenderConfig{PromptFlag: "return only ok"}})
	if err == nil {
		t.Fatal("expected interrupted prompt-only batch to return error")
	}
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("expected error to wrap batch.ErrAborted, got %v", err)
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "aborted" {
		t.Fatalf("expected aborted prompt-only batch result to report aborted, got %#v", result)
	}
}

func TestRunBatch_PromptOnlyFailurePreservesUsageLimitResult(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	o := NewOrchestrator(
		&fakeGitHubClient{},
		&noopRenderer{},
		&fakeConfigStore{config: &config.Config{
			Agent:       "test-agent",
			Sandbox:     "worktree",
			WorktreeDir: filepath.Join(dir, "worktrees"),
			Git:         config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "true"},
			},
		}},
		nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(dir, "worktree")}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(*github.Issue, string) AgentRunResult {
			return AgentRunResult{Status: "failure", UsageLimitReached: true}
		}}),
	)

	result, err := o.RunBatch(context.Background(), Request{PromptConfig: prompt.RenderConfig{PromptFlag: "Return only OK."}})
	if err == nil || !strings.Contains(err.Error(), "prompt-only run failed") {
		t.Fatalf("error = %v, want prompt-only failure", err)
	}
	if result == nil || len(result.Runs) != 1 || !result.Runs[0].UsageLimitReached {
		t.Fatalf("usage-limit result must accompany prompt-only failure, got %#v", result)
	}
}

func TestRunBatch_PromptOnlyCommandSocketRejectsAbort(t *testing.T) {
	for _, review := range []bool{false, true} {
		review := review
		name := "prompt-only"
		if review {
			name = "review"
		}
		t.Run(name, func(t *testing.T) {
			workDir := testenv.MkdirShort(t, "sm-orch-")
			t.Chdir(workDir)
			initGitRepo(t, workDir)

			cfg := &config.Config{
				Agent:       "test-agent",
				Sandbox:     "worktree",
				WorktreeDir: filepath.Join(workDir, "worktrees"),
				Git:         config.GitConfig{BaseBranch: "main"},
				AgentProviders: map[string]config.Agent{
					"test-agent": {Command: "true"},
				},
			}
			started := make(chan struct{})
			release := make(chan struct{})
			runnable := &controlledRunnable{
				result:  AgentRunResult{Status: "success", Review: review},
				started: started,
				release: release,
			}
			sb := &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}
			o := NewOrchestrator(
				&fakeGitHubClient{},
				&noopRenderer{},
				&fakeConfigStore{config: cfg},
				nil,
				WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
				WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{0: runnable}}),
			)

			runID := "socket-" + name
			done := make(chan struct{})
			go func() {
				_, _ = o.RunBatch(context.Background(), Request{
					PromptConfig: prompt.RenderConfig{PromptFlag: "return only ok"},
					Review:       review,
					PRNumber:     42,
					RunID:        runID,
				})
				close(done)
			}()
			waitForSignal(t, started, "expected prompt-only run to start")

			var sockPath string
			deadline := time.Now().Add(2 * time.Second)
			for {
				matches, err := filepath.Glob(filepath.Join(workDir, ".sandman", "batches", "*", "runs", "*", "run.sock"))
				if err != nil {
					t.Fatalf("find command socket: %v", err)
				}
				if len(matches) == 1 {
					sockPath = matches[0]
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("command socket %q did not appear", sockPath)
				}
				time.Sleep(5 * time.Millisecond)
			}

			conn, err := net.Dial("unix", sockPath)
			if err != nil {
				t.Fatalf("dial command socket: %v", err)
			}
			if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				conn.Close()
				t.Fatalf("set command socket deadline: %v", err)
			}
			if err := json.NewEncoder(conn).Encode(daemon.CommandRequest{Action: "abort", Issue: 0}); err != nil {
				conn.Close()
				t.Fatalf("encode abort request: %v", err)
			}
			var resp daemon.CommandResponse
			if err := json.NewDecoder(conn).Decode(&resp); err != nil {
				conn.Close()
				t.Fatalf("decode abort response: %v", err)
			}
			conn.Close()
			if resp.Status != "error" || resp.Message != "abort_failed" {
				t.Fatalf("abort response = %+v, want abort_failed", resp)
			}

			close(release)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("prompt-only run did not finish")
			}
		})
	}
}

func TestRunBatch_PreservesWorktreeOnInterrupt(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	running := make(chan struct{})
	blockRunnable := &blockingRunnable{delayAfterCancel: 100 * time.Millisecond, running: running}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-running:
			cancel()
		case <-ctx.Done():
		}
	}()

	_, _ = o.RunBatch(ctx, Request{Issues: []int{42}})

	if sb.stopCalled {
		t.Error("expected Stop not to be called on interrupted run")
	}
}

func TestRunBatch_PreservesWorktreeOnSuccess(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": {Number: 42, State: "closed", Merged: true, HeadRefName: "42-fix-bug", BaseRefName: "main", Body: "Closes #42"}},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	worktreePath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Errorf("expected worktree to be cleaned on success, got: %v", err)
	}
}

func TestRunBatch_DoesNotCallStopOnSuccess(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	sb := &fakeSandbox{}
	factory := &fakeSandboxFactory{sandbox: sb}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !sb.stopCalled {
		t.Error("expected Stop to be called on successful run (auto-clean)")
	}
}

func TestRunBatch_LeavesWorktreeOnSuccess(t *testing.T) {
	branch := "42-fix-bug"
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}

	sb := &fakeSandbox{}
	factory := &fakeSandboxFactory{sandbox: sb}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !sb.stopCalled {
		t.Error("expected Stop to be called on successful run (auto-clean)")
	}
}

func TestRunBatch_ModelPrecedenceAndDefaultBehavior(t *testing.T) {
	tests := []struct {
		name     string
		agent    string
		cfgModel string
		reqModel string
		wantCmd  string
	}{
		{
			name:     "request overrides config",
			agent:    "opencode",
			cfgModel: "config-model",
			reqModel: "request-model",
			wantCmd:  `opencode run --format json --title 'Sandman ` + runIDFor(42),
		},
		{
			name:     "config model is used",
			agent:    "opencode",
			cfgModel: "config-model",
			wantCmd:  `opencode run --format json --title 'Sandman ` + runIDFor(42),
		},
		{
			name:    "default behavior leaves model out",
			agent:   "opencode",
			wantCmd: `opencode run --format json --title 'Sandman ` + runIDFor(42),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeGitHubClient{
				Issues: map[int]*github.Issue{
					42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
				},
				PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
			}
			sb := &fakeSandbox{}
			o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
				Agent:       tt.agent,
				Sandbox:     "worktree",
				WorktreeDir: ".sandman/worktrees",
				Git:         config.GitConfig{BaseBranch: "main"},
				AgentProviders: map[string]config.Agent{
					"opencode": {Preset: "opencode", Model: tt.cfgModel},
				},
			}}, nil,
				WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
			)

			_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Model: tt.reqModel, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(sb.execCommand, tt.wantCmd) {
				t.Errorf("expected command containing %q, got %q", tt.wantCmd, sb.execCommand)
			}
			if tt.agent == "opencode" {
				if !strings.Contains(sb.execCommand, `--title 'Sandman `+runIDFor(42)) {
					t.Errorf("expected --title flag in command, got %q", sb.execCommand)
				}
				if strings.Contains(sb.execCommand, `--title ''`) {
					t.Errorf("expected non-empty --title, got %q", sb.execCommand)
				}
			}
		})
	}
}

func TestRunBatch_UsesVariantInCommandAndImplementationEvent(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."}},
		PRs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	sb := &fakeSandbox{}
	log := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "opencode",
		Variant:     "configured/provider",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Preset: "opencode"},
		},
	}}, log, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: orchTestRunTS, RunShortID: orchTestRunShortID}); err != nil {
		t.Fatalf("unexpected configured variant run error: %v", err)
	}
	if !strings.Contains(sb.execCommand, `--model '`+config.DefaultModel+`#configured/provider'`) {
		t.Fatalf("expected configured variant in the model selector, got %q", sb.execCommand)
	}

	var started events.Event
	for _, event := range log.snapshot() {
		if event.Type == "run.started" {
			started = event
			break
		}
	}
	if got, ok := started.Payload["variant"].(string); !ok || got != "configured/provider" {
		t.Fatalf("start payload variant = %#v, want configured/provider", started.Payload["variant"])
	}
}

func TestRunBatch_ExplicitEmptyVariantOmitsCommandFlagAndEventPayload(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."}},
		PRs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	sb := &fakeSandbox{}
	log := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "opencode",
		Variant:     "configured/provider",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Preset: "opencode"},
		},
	}}, log, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

	if _, err := o.RunBatch(context.Background(), Request{
		Issues:     []int{42},
		VariantSet: true,
		RunTS:      orchTestRunTS,
		RunShortID: orchTestRunShortID,
	}); err != nil {
		t.Fatalf("unexpected explicit empty variant run error: %v", err)
	}
	if strings.Contains(sb.execCommand, "configured/provider") {
		t.Fatalf("explicit empty variant reached the command: %q", sb.execCommand)
	}

	for _, event := range log.snapshot() {
		if event.Type == "run.started" {
			if _, exists := event.Payload["variant"]; exists {
				t.Fatalf("explicit empty variant appeared in start payload: %#v", event.Payload)
			}
			return
		}
	}
	t.Fatal("expected run.started event")
}

func TestRunBatch_ReviewVariantReachesCommandAndStartEvent(t *testing.T) {
	sb := &fakeSandbox{}
	log := &spyEventLog{}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:         "opencode",
		DefaultModel:  "opencode/foo",
		ReviewVariant: "provider/foo bar; echo unsafe",
		Sandbox:       "worktree",
		WorktreeDir:   ".sandman/worktrees",
		Git:           config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Preset: "opencode"},
		},
	}}, log, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

	if _, err := o.RunBatch(context.Background(), Request{
		Agent:    "opencode",
		Model:    "opencode/foo",
		Review:   true,
		PRNumber: 42,
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "review prompt",
			Branch:     "review-branch",
		},
		RunID:      "review-run",
		RunTS:      orchTestRunTS,
		RunShortID: orchTestRunShortID,
	}); err != nil {
		t.Fatalf("review batch: %v", err)
	}
	if !strings.Contains(sb.execCommand, `--model 'opencode/foo#provider/foo bar; echo unsafe'`) {
		t.Fatalf("review command missing safely quoted variant: %q", sb.execCommand)
	}
	for _, event := range log.snapshot() {
		if event.Type == "run.started" {
			if got := event.Payload["variant"]; got != "provider/foo bar; echo unsafe" {
				t.Fatalf("start payload variant = %#v", got)
			}
			return
		}
	}
	t.Fatal("expected review run.started event")
}

func TestRunBatch_EmptyReviewVariantOmitsCommandFlagAndEventPayload(t *testing.T) {
	sb := &fakeSandbox{}
	log := &spyEventLog{}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:         "opencode",
		DefaultModel:  "opencode/foo",
		ReviewVariant: "configured/provider",
		Sandbox:       "worktree",
		WorktreeDir:   ".sandman/worktrees",
		Git:           config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Preset: "opencode"},
		},
	}}, log, WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}))

	if _, err := o.RunBatch(context.Background(), Request{
		Agent:      "opencode",
		Model:      "opencode/foo",
		VariantSet: true,
		Review:     true,
		PRNumber:   42,
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "review prompt",
			Branch:     "review-branch",
		},
		RunID:      "review-run",
		RunTS:      orchTestRunTS,
		RunShortID: orchTestRunShortID,
	}); err != nil {
		t.Fatalf("review batch: %v", err)
	}
	if strings.Contains(sb.execCommand, "configured/provider") {
		t.Fatalf("empty review variant reached the command: %q", sb.execCommand)
	}
	for _, event := range log.snapshot() {
		if event.Type == "run.started" {
			if _, exists := event.Payload["variant"]; exists {
				t.Fatalf("empty review variant appeared in start payload: %#v", event.Payload)
			}
			return
		}
	}
	t.Fatal("expected review run.started event")
}

func TestRunBatch_SendsSIGKILLAfterTimeout(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	running := make(chan struct{})
	blockRunnable := &blockingRunnable{delayAfterCancel: 300 * time.Millisecond, running: running}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
		WithRunSessionOpts(runSessionOptions{killTimeout: 100 * time.Millisecond}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-running:
			cancel()
		case <-ctx.Done():
		}
	}()

	_, _ = o.RunBatch(ctx, Request{Issues: []int{42}})

	if !proc.killObserved() {
		t.Error("expected SIGKILL to be sent to process after timeout")
	}
}

func TestRunBatch_FetchesSingleIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].IssueNumber != 42 {
		t.Errorf("expected issue 42, got %d", result.Runs[0].IssueNumber)
	}
}

func TestRunBatch_FetchesMultipleIssues(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
		},
		PRs: map[string]*github.PR{
			"1-a": mergedPR("1-a", ""),
			"2-b": mergedPR("2-b", ""),
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}
}

func TestRunBatch_AbortsUpfrontWhenAnyBranchExists(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(450, "Middle issue", "")
	runGit(t, dir, "checkout", "-b", branch)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			441: {Number: 441, Title: "First issue"},
			450: {Number: 450, Title: "Middle issue"},
			452: {Number: 452, Title: "Third issue"},
		},
		PRs: map[string]*github.PR{
			BranchName(441, "First issue", ""):  mergedPR(BranchName(441, "First issue", ""), "current-sha"),
			BranchName(450, "Middle issue", ""): mergedPR(BranchName(450, "Middle issue", ""), "current-sha"),
			BranchName(452, "Third issue", ""):  mergedPR(BranchName(452, "Third issue", ""), "current-sha"),
		},
	}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			441: &controlledRunnable{result: AgentRunResult{IssueNumber: 441, Status: "success"}, started: make(chan struct{}), release: make(chan struct{})},
			450: &controlledRunnable{result: AgentRunResult{IssueNumber: 450, Status: "success"}, started: make(chan struct{}), release: make(chan struct{})},
			452: &controlledRunnable{result: AgentRunResult{IssueNumber: 452, Status: "success"}, started: make(chan struct{}), release: make(chan struct{})},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(factory),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{441, 450, 452}})
	if err == nil {
		t.Fatal("expected branch conflict error")
	}
	want := fmt.Sprintf("#450 (%s)", branch)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("expected error to contain %q, got %q", want, err.Error())
	}
	if !strings.Contains(err.Error(), `git branch -D <branch>`) {
		t.Fatalf("expected delete hint in error, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "#450: no prior run — use --override") {
		t.Fatalf("expected #450 per-issue override guidance, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "or use --override to restart from scratch or --continue to resume") {
		t.Fatalf("error should not contain the old global phrase, got %q", err.Error())
	}
	if len(factory.created) != 0 {
		t.Fatalf("expected no runnables created, got %d", len(factory.created))
	}
	for issue, runnable := range factory.runnables {
		cr := runnable.(*controlledRunnable)
		assertNoSignal(t, cr.started, fmt.Sprintf("expected runnable %d to stay idle", issue))
	}
}

func TestRunBatch_ContainerModeFailsBeforeAgentWhenDockerfileMissing(t *testing.T) {
	if _, err := sandbox.ResolveRuntime("podman"); err != nil {
		t.Skip("container runtime unavailable")
	}
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	if _, err := os.Stat(filepath.Join(dir, ".sandman", "Dockerfile")); err == nil {
		t.Fatalf("precondition: expected .sandman/Dockerfile to be absent, found it")
	}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	factory := &controlledRunnableFactory{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "podman", RequireDockerfile: true})
	if err == nil {
		t.Fatal("expected preflight error when .sandman/Dockerfile is missing")
	}
	if !strings.Contains(err.Error(), ".sandman/Dockerfile not found") {
		t.Fatalf("expected error to mention missing Dockerfile, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "Summary:") {
		t.Fatalf("expected no summary output before agent run, got %q", err.Error())
	}
	if len(factory.created) != 0 {
		t.Fatalf("expected no runnable created when preflight fails, got %d (issues=%v)", len(factory.created), factory.created)
	}
}

func TestValidateBatchBranches_RecommendsCorrectFlagPerIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branchWithPriorRun := BranchName(500, "Has prior run", "")
	branchWithoutPriorRun := BranchName(600, "No prior run", "")
	runGit(t, dir, "checkout", "-b", branchWithPriorRun)
	runGit(t, dir, "checkout", "main")
	runGit(t, dir, "checkout", "-b", branchWithoutPriorRun)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			500: {Number: 500, Title: "Has prior run"},
			600: {Number: 600, Title: "No prior run"},
		},
		PRs: map[string]*github.PR{
			branchWithPriorRun:    mergedPR(branchWithPriorRun, "current-sha"),
			branchWithoutPriorRun: mergedPR(branchWithoutPriorRun, "current-sha"),
		},
	}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			500: &controlledRunnable{result: AgentRunResult{IssueNumber: 500, Status: "success"}, started: make(chan struct{}), release: make(chan struct{})},
			600: &controlledRunnable{result: AgentRunResult{IssueNumber: 600, Status: "success"}, started: make(chan struct{}), release: make(chan struct{})},
		},
	}
	spyLog := &spyEventLog{
		events: []events.Event{
			{Type: "run.started", RunID: runIDFor(500), Issue: 500, IssueRef: issueRef(500)},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(factory),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{500, 600}})
	if err == nil {
		t.Fatal("expected branch conflict error")
	}

	withPrior := fmt.Sprintf("#500 (%s)", branchWithPriorRun)
	withoutPrior := fmt.Sprintf("#600 (%s)", branchWithoutPriorRun)
	if !strings.Contains(err.Error(), withPrior) {
		t.Fatalf("expected error to contain %q, got %q", withPrior, err.Error())
	}
	if !strings.Contains(err.Error(), withoutPrior) {
		t.Fatalf("expected error to contain %q, got %q", withoutPrior, err.Error())
	}
	if !strings.Contains(err.Error(), "#500: prior run exists — use --continue") {
		t.Fatalf("expected #500 to recommend --continue, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "#600: no prior run — use --override") {
		t.Fatalf("expected #600 to recommend --override, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "git branch -D <branch>") {
		t.Fatalf("expected delete hint in error, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "or use --override to restart from scratch or --continue to resume") {
		t.Fatalf("error should not contain the old global phrase, got %q", err.Error())
	}
	if len(factory.created) != 0 {
		t.Fatalf("expected no runnables created, got %d", len(factory.created))
	}
	for issue, runnable := range factory.runnables {
		cr := runnable.(*controlledRunnable)
		assertNoSignal(t, cr.started, fmt.Sprintf("expected runnable %d to stay idle", issue))
	}
}

func TestRunBatch_AllowsBatchWhenNoBranchExists(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			441: {Number: 441, Title: "First issue"},
			450: {Number: 450, Title: "Middle issue"},
			452: {Number: 452, Title: "Third issue"},
		},
		PRs: map[string]*github.PR{
			BranchName(441, "First issue", ""):  mergedPR(BranchName(441, "First issue", ""), ""),
			BranchName(450, "Middle issue", ""): mergedPR(BranchName(450, "Middle issue", ""), ""),
			BranchName(452, "Third issue", ""):  mergedPR(BranchName(452, "Third issue", ""), ""),
		},
	}
	started := map[int]chan struct{}{
		441: make(chan struct{}),
		450: make(chan struct{}),
		452: make(chan struct{}),
	}
	release := map[int]chan struct{}{
		441: make(chan struct{}),
		450: make(chan struct{}),
		452: make(chan struct{}),
	}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			441: &controlledRunnable{result: AgentRunResult{IssueNumber: 441, Status: "success"}, started: started[441], release: release[441]},
			450: &controlledRunnable{result: AgentRunResult{IssueNumber: 450, Status: "success"}, started: started[450], release: release[450]},
			452: &controlledRunnable{result: AgentRunResult{IssueNumber: 452, Status: "success"}, started: started[452], release: release[452]},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(factory),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})

	done := make(chan struct {
		result *Result
		err    error
	}, 1)
	go func() {
		result, err := o.RunBatch(context.Background(), Request{Issues: []int{441, 450, 452}})
		done <- struct {
			result *Result
			err    error
		}{result: result, err: err}
	}()

	for _, issue := range []int{441, 450, 452} {
		waitForSignal(t, started[issue], fmt.Sprintf("expected runnable %d to start", issue))
	}
	for _, issue := range []int{441, 450, 452} {
		close(release[issue])
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("unexpected error: %v", res.err)
	}
	if len(factory.created) != 3 {
		t.Fatalf("expected 3 runnables created, got %d", len(factory.created))
	}
	if len(res.result.Runs) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(res.result.Runs))
	}
}

func TestRunBatch_OverrideClearsExistingBranchesAndProceeds(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(450, "Middle issue", "")
	runGit(t, dir, "checkout", "-b", branch)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			441: {Number: 441, Title: "First issue"},
			450: {Number: 450, Title: "Middle issue"},
			452: {Number: 452, Title: "Third issue"},
		},
		PRs: map[string]*github.PR{
			BranchName(441, "First issue", ""):  mergedPR(BranchName(441, "First issue", ""), "current-sha"),
			BranchName(450, "Middle issue", ""): mergedPR(BranchName(450, "Middle issue", ""), "current-sha"),
			BranchName(452, "Third issue", ""):  mergedPR(BranchName(452, "Third issue", ""), "current-sha"),
		},
	}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 441, Status: "success"}, {IssueNumber: 450, Status: "success"}, {IssueNumber: 452, Status: "success"}}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{441, 450, 452}, Mode: map[int]IssueMode{441: ModeOverride, 450: ModeOverride, 452: ModeOverride}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Runs) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(result.Runs))
	}
	if len(factory.created) != 3 {
		t.Fatalf("expected 3 runnables created, got %d", len(factory.created))
	}
	if branchOut := strings.TrimSpace(runGit(t, dir, "branch", "--list", branch)); branchOut == "" {
		t.Fatalf("expected branch %s to be recreated", branch)
	}
	if _, err := os.Stat(filepath.Join(dir, ".sandman", "worktrees", branch)); !os.IsNotExist(err) {
		t.Fatalf("expected worktree for %s to be auto-cleaned on success, still exists: %v", branch, err)
	}
}

func TestCloseOpenPRForBranch_SuccessClosesOpenPR(t *testing.T) {
	client := &fakeGitHubClient{
		findPRSequence: map[string][]*github.PR{
			"42-fix": {{Number: 10, State: "open", HeadRefName: "42-fix"}, nil},
		},
	}
	if err := closeOpenPRForBranch(context.Background(), "42-fix", client); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if len(client.ClosePRCalls) != 1 || client.ClosePRCalls[0] != 10 {
		t.Fatalf("expected ClosePR called with 10, got %v", client.ClosePRCalls)
	}
}

func TestCloseOpenPRForBranch_NoPRIsNoop(t *testing.T) {
	client := &fakeGitHubClient{
		PRs: map[string]*github.PR{},
	}
	if err := closeOpenPRForBranch(context.Background(), "42-fix", client); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if len(client.ClosePRCalls) != 0 {
		t.Fatalf("expected no ClosePR calls, got %v", client.ClosePRCalls)
	}
}

func TestCloseOpenPRForBranch_ClosedPRIsNoop(t *testing.T) {
	client := &fakeGitHubClient{
		PRs: map[string]*github.PR{"42-fix": {Number: 10, State: "closed", HeadRefName: "42-fix"}},
	}
	if err := closeOpenPRForBranch(context.Background(), "42-fix", client); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if len(client.ClosePRCalls) != 0 {
		t.Fatalf("expected no ClosePR calls, got %v", client.ClosePRCalls)
	}
}

func TestCloseOpenPRForBranch_CloseError(t *testing.T) {
	client := &fakeGitHubClient{
		findPRSequence: map[string][]*github.PR{
			"42-fix": {{Number: 10, State: "open", HeadRefName: "42-fix"}},
		},
		closePRErr: errors.New("gh pr close failed"),
	}
	if err := closeOpenPRForBranch(context.Background(), "42-fix", client); err == nil {
		t.Fatal("expected error")
	}
}

func TestCloseOpenPRForBranch_StillOpenAfterClose(t *testing.T) {
	client := &fakeGitHubClient{
		findPRSequence: map[string][]*github.PR{
			"42-fix": {{Number: 10, State: "open", HeadRefName: "42-fix"}, {Number: 10, State: "open", HeadRefName: "42-fix"}},
		},
	}
	err := closeOpenPRForBranch(context.Background(), "42-fix", client)
	if err == nil {
		t.Fatal("expected error for still open")
	}
	if !strings.Contains(err.Error(), "still open") {
		t.Fatalf("expected still open error, got %v", err)
	}
}

func TestCloseOpenPRForBranch_VerifyError(t *testing.T) {
	client2 := &fakeGitHubClient{
		PRs:              map[string]*github.PR{"42-fix": {Number: 10, State: "open", HeadRefName: "42-fix"}},
		verifyAfterClose: true,
		findPRVerifyErr:  errors.New("network error"),
	}
	err := closeOpenPRForBranch(context.Background(), "42-fix", client2)
	if err == nil {
		t.Fatal("expected error for verify fetch failure")
	}
}

func TestRunBatch_OverrideClosesOpenPRBeforeCleanup(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	runGit(t, dir, "checkout", "-b", branch)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{branch: mergedPR(branch, "current-sha")},
		findPRSequence: map[string][]*github.PR{
			branch: {{Number: 100, State: "open", HeadRefName: branch}, nil},
		},
	}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}}
	var logBuf bytes.Buffer
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithErrorLog(&logBuf),
	)
	oldBranchExists := branchExists
	branchExists = sandbox.BranchExists
	t.Cleanup(func() { branchExists = oldBranchExists })
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: ModeOverride}})
	t.Logf("logBuf: %q", logBuf.String())
	t.Logf("result: %+v err: %v", result, err)
	if result != nil {
		for i, r := range result.Runs {
			t.Logf("run %d: %+v", i, r)
		}
	}
	if err != nil {
		t.Fatalf("expected success, got %v: runs=%+v", err, result)
	}
	if len(client.ClosePRCalls) != 1 || client.ClosePRCalls[0] != 100 {
		t.Fatalf("expected ClosePR 100, got %v", client.ClosePRCalls)
	}
	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].Status != "success" {
		t.Fatalf("expected success status, got %q", result.Runs[0].Status)
	}
}

func TestRunBatch_OverrideFailedClosePreventsDeletion(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	firstBranch := BranchName(42, "Fix bug", "")
	secondBranch := firstBranch + "-old"
	runGit(t, dir, "checkout", "-b", firstBranch)
	runGit(t, dir, "checkout", "main")
	runGit(t, dir, "checkout", "-b", secondBranch)
	runGit(t, dir, "checkout", "main")
	firstWTPath := filepath.Join(dir, ".sandman", "worktrees", firstBranch)
	secondWTPath := filepath.Join(dir, ".sandman", "worktrees", secondBranch)
	runGit(t, dir, "worktree", "add", firstWTPath, firstBranch)
	runGit(t, dir, "worktree", "add", secondWTPath, secondBranch)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		findPRSequence: map[string][]*github.PR{
			firstBranch:  {{Number: 100, State: "open", HeadRefName: firstBranch}, nil},
			secondBranch: {{Number: 101, State: "open", HeadRefName: secondBranch}},
		},
		closePRErrByNumber: map[int]error{101: errors.New("gh pr close: permission denied")},
	}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}}
	var logBuf bytes.Buffer
	eventLog := &spyEventLog{events: []events.Event{{Type: "prior", Issue: 42, Payload: map[string]any{"branch": firstBranch}}}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, eventLog,
		WithRunnableFactory(factory),
		WithErrorLog(&logBuf),
	)
	oldBranchExists := branchExists
	branchExists = sandbox.BranchExists
	t.Cleanup(func() { branchExists = oldBranchExists })

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Branches: map[int]string{42: secondBranch}, Mode: map[int]IssueMode{42: ModeOverride}})
	if err == nil {
		t.Fatal("expected error when close fails")
	}
	if !strings.Contains(err.Error(), "failed to close") {
		t.Fatalf("expected close error, got %v", err)
	}
	for _, wtPath := range []string{firstWTPath, secondWTPath} {
		if _, err := os.Stat(wtPath); err != nil {
			t.Fatalf("expected worktree preserved at %s, got %v", wtPath, err)
		}
	}
	for _, branch := range []string{firstBranch, secondBranch} {
		if out := strings.TrimSpace(runGit(t, dir, "branch", "--list", branch)); out == "" {
			t.Fatalf("expected branch %s preserved, got empty list", branch)
		}
	}
	if !strings.Contains(logBuf.String(), "worktree and branch preserved") {
		t.Fatalf("expected log to mention preserved, got %q", logBuf.String())
	}
	if got := eventLog.snapshot(); len(got) != 1 || got[0].Type != "prior" {
		t.Fatalf("expected failed override to preserve event log, got %#v", got)
	}
}

func TestRunBatch_OverrideStillOpenPreventsDeletion(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	runGit(t, dir, "checkout", "-b", branch)
	runGit(t, dir, "checkout", "main")
	wtPath := filepath.Join(dir, ".sandman", "worktrees", branch)
	runGit(t, dir, "worktree", "add", filepath.Join(".sandman", "worktrees", branch), branch)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		findPRSequence: map[string][]*github.PR{
			branch: {{Number: 100, State: "open", HeadRefName: branch}, {Number: 100, State: "open", HeadRefName: branch}},
		},
	}
	factory := &fakeRunnableFactory{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)
	oldBranchExists := branchExists
	branchExists = sandbox.BranchExists
	t.Cleanup(func() { branchExists = oldBranchExists })

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: ModeOverride}})
	if err == nil {
		t.Fatal("expected error when still open")
	}
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("expected worktree preserved, got %v", err)
	}
}

func TestRunBatch_OverrideNoPRProceeds(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	runGit(t, dir, "checkout", "-b", branch)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{branch: mergedPR(branch, "current-sha")},
	}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)
	oldBranchExists := branchExists
	branchExists = sandbox.BranchExists
	t.Cleanup(func() { branchExists = oldBranchExists })
	oldHeadFn := currentBranchHeadFn
	currentBranchHeadFn = func(string) (string, error) { return "current-sha", nil }
	t.Cleanup(func() { currentBranchHeadFn = oldHeadFn })

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: ModeOverride}})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if len(client.ClosePRCalls) != 0 {
		t.Fatalf("expected no ClosePR, got %v", client.ClosePRCalls)
	}
	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
}

func TestRunBatch_MixedContinueStillValidatesFreshBranches(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	continueBranch := BranchName(42, "Continue issue", "")
	freshBranch := BranchName(43, "Fresh issue", "")
	runGit(t, dir, "checkout", "-b", freshBranch)
	runGit(t, dir, "checkout", "main")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Continue issue"},
			43: {Number: 43, Title: "Fresh issue"},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}, {IssueNumber: 43, Status: "success"}}}),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})

	_, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42, 43},
		Mode:           map[int]IssueMode{42: ModeContinue, 43: ModeFresh},
		Branches:       map[int]string{42: continueBranch},
		BaseBranches:   map[int]string{42: "main"},
		PreviousRunIDs: map[int]string{42: runIDFor(42) + "-prev"},
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "finish the work"},
	})
	if err == nil {
		t.Fatal("expected error when fresh issue branch already exists")
	}
	if !strings.Contains(err.Error(), freshBranch) {
		t.Fatalf("expected error to mention fresh branch %q, got %v", freshBranch, err)
	}
}

func TestRunBatch_MixedContinuePropagatesPerIssueModeMap(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	continueBranch := "42-continue-issue"
	overrideBranch := "43-fresh-issue"
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Continue issue"},
			43: {Number: 43, Title: "Fresh issue"},
		},
		PRs: map[string]*github.PR{
			continueBranch: mergedPR(continueBranch, ""),
			overrideBranch: mergedPR(overrideBranch, ""),
		},
	}
	spyLog := &spyEventLog{}
	continueSandbox := &fakeSandbox{}
	overrideSandbox := &fakeSandbox{}
	sandboxByBranch := map[string]*fakeSandbox{
		continueBranch: continueSandbox,
		overrideBranch: overrideSandbox,
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(sandboxFactoryFunc(func(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
			return sandboxByBranch[branch]
		})),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}},
			43: &controlledRunnable{result: AgentRunResult{IssueNumber: 43, Status: "success"}},
		}}),
	)

	result, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42, 43},
		Mode:           map[int]IssueMode{42: ModeContinue, 43: ModeOverride},
		Branches:       map[int]string{42: continueBranch, 43: overrideBranch},
		BaseBranches:   map[int]string{42: "main", 43: "main"},
		PreviousRunIDs: map[int]string{42: runIDFor(42) + "-prev"},
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "finish the work"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var continued bool
	var started bool
	for _, e := range spyLog.events {
		switch e.Type {
		case "run.continued":
			if e.Issue == 42 && e.Payload["previous_run_id"] == runIDFor(42)+"-prev" {
				continued = true
			}
		case "run.started":
			if e.Issue == 43 {
				if _, exists := e.Payload["previous_run_id"]; exists {
					t.Fatalf("expected override row to omit previous_run_id, got %v", e.Payload["previous_run_id"])
				}
				started = true
			}
		}
	}
	if !continued {
		t.Fatal("expected run.continued event for issue 42")
	}
	if !started {
		t.Fatal("expected run.started event for issue 43")
	}
	if !continueSandbox.startOpts.Continue || continueSandbox.startOpts.Override {
		t.Fatalf("expected issue 42 SandboxStart Continue=true Override=false, got %+v", continueSandbox.startOpts)
	}
	if !overrideSandbox.startOpts.Override || overrideSandbox.startOpts.Continue {
		t.Fatalf("expected issue 43 SandboxStart Override=true Continue=false, got %+v", overrideSandbox.startOpts)
	}
	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 run results, got %d", len(result.Runs))
	}
	for _, run := range result.Runs {
		if run.IssueNumber == 43 && run.Status != "success" {
			t.Fatalf("expected issue 43 success result, got %q", run.Status)
		}
	}
}

func TestRunBatch_FetchError(t *testing.T) {
	client := &fakeGitHubClient{IssueErr: errors.New("github api error")}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error when fetch fails")
	}
}

func TestRunBatch_LifecycleErrorsPrintedToStderr(t *testing.T) {
	var buf bytes.Buffer
	client := &fakeGitHubClient{IssueErr: errors.New("github api error")}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithErrorLog(&buf),
	)
	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, IssueTitles: map[int]string{42: "test issue"}})
	if !strings.Contains(buf.String(), "github api error") {
		t.Errorf("expected fetch error on stderr, got: %s", buf.String())
	}
}

func TestRunBatch_SandboxStartErrorPrintedToStderr(t *testing.T) {
	var buf bytes.Buffer
	sb := &fakeSandbox{startErr: errors.New("sandbox start failure")}
	factory := &fakeSandboxFactory{sandbox: sb}

	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "test", Body: "body"}}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithErrorLog(&buf),
	)
	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if !strings.Contains(buf.String(), "sandbox start failure") {
		t.Errorf("expected sandbox start error on stderr, got: %s", buf.String())
	}
}

func TestRunBatch_EmitsTerminalEventOnFetchIssueFailure(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("github api error")}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithErrorLog(io.Discard),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, IssueTitles: map[int]string{42: "test issue"}, Parallel: 1})

	finished := findEvent(spyLog.events, "run.finished")
	if finished == nil {
		t.Fatal("expected run.finished event for issue that failed to fetch, got nil")
	}
	if finished.Issue != 42 {
		t.Fatalf("expected run.finished for issue 42, got %d", finished.Issue)
	}
	status, _ := finished.Payload["status"].(string)
	if status != "failure" {
		t.Fatalf("expected run.finished status failure, got %q", status)
	}
	earlyFailure, _ := finished.Payload["early_failure"].(bool)
	if !earlyFailure {
		t.Fatal("expected early_failure=true in run.finished payload")
	}
	if started := findEvent(spyLog.events, "run.started"); started != nil {
		t.Fatal("expected no run.started event for an early-return failure")
	}
}

func TestRunBatch_EmitsTerminalEventOnSandboxStartFailure(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	sb := &fakeSandbox{startErr: errors.New("sandbox start failure")}
	factory := &fakeSandboxFactory{sandbox: sb}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "test", State: "closed"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithErrorLog(io.Discard),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Parallel: 1})

	finished := findEvent(spyLog.events, "run.finished")
	if finished == nil {
		t.Fatal("expected run.finished event for issue whose sandbox failed to start")
	}
	if finished.Issue != 42 {
		t.Fatalf("expected run.finished for issue 42, got %d", finished.Issue)
	}
	status, _ := finished.Payload["status"].(string)
	if status != "failure" {
		t.Fatalf("expected run.finished status failure, got %q", status)
	}
	earlyFailure, _ := finished.Payload["early_failure"].(bool)
	if !earlyFailure {
		t.Fatal("expected early_failure=true in run.finished payload")
	}
	if started := findEvent(spyLog.events, "run.started"); started != nil {
		t.Fatal("expected no run.started event for an early-return failure")
	}
}

func TestRunBatch_EarlyFailureDoesNotEmitDuplicateTerminalEvent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "test", State: "closed"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithErrorLog(io.Discard),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Parallel: 1})

	var finishedCount int
	for _, e := range spyLog.events {
		if e.Type == "run.finished" || e.Type == "run.aborted" {
			finishedCount++
		}
	}
	if finishedCount != 1 {
		t.Fatalf("expected exactly 1 terminal event, got %d", finishedCount)
	}
}

func TestRunBatch_EarlyFailureCascadesBlockedToDependents(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	sb := &fakeSandbox{startErr: errors.New("sandbox start failure")}
	factory := &fakeSandboxFactory{sandbox: sb}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithErrorLog(io.Discard),
	)

	result, _ := o.RunBatch(context.Background(), Request{
		Issues:       []int{42, 100},
		Dependencies: map[int][]int{100: {42}},
		Parallel:     2,
	})

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "failure" {
		t.Fatalf("expected blocker status failure (early sandbox failure), got %q", statuses[42])
	}
	if statuses[100] != "blocked" {
		t.Fatalf("expected dependent status blocked, got %q", statuses[100])
	}

	blockerFinished := findEventByIssue(spyLog.events, "run.finished", 42)
	if blockerFinished == nil {
		t.Fatal("expected run.finished for issue 42 (early failure)")
	}
	dependentBlocked := findEventByIssue(spyLog.events, "run.blocked", 100)
	if dependentBlocked == nil {
		t.Fatal("expected run.blocked for dependent issue 100")
	}
	blockedBy, _ := dependentBlocked.Payload["blocked_by"].([]int)
	if len(blockedBy) != 1 || blockedBy[0] != 42 {
		t.Fatalf("expected dependent blocked_by [42], got %v", blockedBy)
	}
}

func findEventByIssue(events []events.Event, eventType string, issue int) *events.Event {
	for i := range events {
		if events[i].Type == eventType && events[i].Issue == issue {
			return &events[i]
		}
	}
	return nil
}

func TestRunBatch_NoIssues(t *testing.T) {
	client := &fakeGitHubClient{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 0 {
		t.Errorf("expected 0 runs, got %d", len(result.Runs))
	}
}

func TestRunBatch_SyncsBaseBranchBeforeEachAgentRunStarts(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": mergedPRForBase("1-one", "", "trunk"),
			"2-two": mergedPRForBase("2-two", "", "trunk"),
		},
	}
	store := &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}
	tracker := &baseBranchSyncTracker{}
	o := NewOrchestrator(client, &noopRenderer{}, store, nil,
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 1, Status: "success"}, {IssueNumber: 2, Status: "success"}}}),
		WithRunSessionOpts(runSessionOptions{baseBranchSync: func(repoPath, sourceBranch string) error {
			tracker.mu.Lock()
			tracker.syncCalls++
			tracker.mu.Unlock()
			return nil
		}}),
		WithSandboxFactory(&syncAwareSandboxFactory{tracker: tracker}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Parallel: 2, BaseBranch: "trunk"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tracker.mu.Lock()
	if tracker.syncCalls != 2 {
		tracker.mu.Unlock()
		t.Fatalf("expected two syncs, got %d", tracker.syncCalls)
	}
	if tracker.startCalls != 2 {
		tracker.mu.Unlock()
		t.Fatalf("expected two starts, got %d", tracker.startCalls)
	}
	if tracker.beforeStart {
		tracker.mu.Unlock()
		t.Fatal("expected each worktree to start after base branch sync")
	}
	if !reflect.DeepEqual(tracker.branches, []string{"trunk", "trunk"}) {
		tracker.mu.Unlock()
		t.Fatalf("expected base branch to be passed to each worktree, got %v", tracker.branches)
	}
	tracker.mu.Unlock()
}

func TestRunBatch_RendersPromptForIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	spy := &spyPromptRenderer{result: "rendered prompt"}
	o := NewOrchestrator(client, spy, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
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
}

func TestRunBatch_RenderError(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	spy := &spyPromptRenderer{err: errors.New("render failed")}
	o := NewOrchestrator(client, spy, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error when render fails")
	}
}

func TestRunBatch_WritesPromptAndExecutesAgent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	renderer := &spyPromptRenderer{result: "rendered prompt"}
	store := &fakeConfigStore{
		config: &config.Config{
			Agent:       "test-agent",
			Sandbox:     "worktree",
			WorktreeDir: ".sandman/worktrees",
			Git:         config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "touch agent-ran.txt"},
			},
		},
	}

	o := NewOrchestrator(client, renderer, store, nil)
	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	worktreePath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Errorf("expected worktree to be auto-cleaned on success, still exists: %v", err)
	}

	if len(result.Runs) != 1 || result.Runs[0].Status != "success" {
		t.Errorf("expected success status, got %+v", result.Runs)
	}
}

func TestRunBatch_PopulatesBranch(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].Branch != "42-fix-bug" {
		t.Errorf("expected branch 42-fix-bug, got %q", result.Runs[0].Branch)
	}
}

func TestRunBatch_AgentFailure(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
	}
	renderer := &spyPromptRenderer{result: "rendered prompt"}
	store := &fakeConfigStore{
		config: &config.Config{
			Agent:       "test-agent",
			Sandbox:     "worktree",
			WorktreeDir: ".sandman/worktrees",
			Git:         config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "exit 1"},
			},
		},
	}

	o := NewOrchestrator(client, renderer, store, nil)
	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error when agent fails")
	}
	if result == nil || len(result.Runs) != 1 || result.Runs[0].Status != "failure" {
		t.Errorf("expected failure status in result, got %+v", result)
	}
}

func TestRunBatch_EndToEnd(t *testing.T) {
	if !testenv.E2EGateAllowed(testenv.E2EScenarioBatch) {
		t.Skip("set SANDMAN_E2E_GATES=batch (or all) to run end-to-end batch test")
	}
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	fakeBinDir := filepath.Join(dir, "fake-bin")
	if err := os.MkdirAll(fakeBinDir, 0755); err != nil {
		t.Fatalf("create fake bin dir: %v", err)
	}
	fakeOpencode := filepath.Join(fakeBinDir, "opencode")
	if err := os.WriteFile(fakeOpencode, []byte("#!/bin/sh\ntouch agent-ran.txt\n"), 0755); err != nil {
		t.Fatalf("write fake opencode: %v", err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	configPath := filepath.Join(dir, ".sandman", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	configData := `agent: opencode
worktree_dir: .sandman/worktrees
sandbox: worktree
cleanup_worktrees: false
`
	if err := os.WriteFile(configPath, []byte(configData), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix login bug", Body: "Users cannot log in with OAuth."},
		},
		PRs: map[string]*github.PR{
			"42-fix-login-bug": mergedPR("42-fix-login-bug", ""),
		},
	}

	store := &config.FileStore{Path: configPath}
	engine := &prompt.Engine{}
	o := NewOrchestrator(client, engine, store, nil)

	result, err := o.RunBatch(context.Background(), Request{
		Issues:       []int{42},
		PromptConfig: prompt.RenderConfig{ReviewCommand: "/sandman review", ReviewCommandSet: true},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].IssueNumber != 42 {
		t.Errorf("expected issue 42, got %d", result.Runs[0].IssueNumber)
	}
	if result.Runs[0].Status != "success" {
		t.Errorf("expected success, got %s", result.Runs[0].Status)
	}
	if result.Runs[0].Branch != "42-fix-login-bug" {
		t.Errorf("expected branch 42-fix-login-bug, got %s", result.Runs[0].Branch)
	}

	promptPath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-login-bug", ".sandman", "task.md")
	data, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "You are running inside a Sandman-created worktree.") {
		t.Errorf("prompt missing worktree context, got:\n%s", got)
	}
	if !strings.Contains(got, "Current branch: `42-fix-login-bug`") {
		t.Errorf("prompt missing branch info, got:\n%s", got)
	}
	if !strings.Contains(got, "Review command: `/sandman review`") {
		t.Errorf("prompt missing review command, got:\n%s", got)
	}

	markerPath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-login-bug", "agent-ran.txt")
	if _, err := os.Stat(markerPath); err != nil {
		t.Errorf("agent marker not found: %v", err)
	}
}

func TestRunBatch_RespectsParallelLimit(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
		},
		PRs: map[string]*github.PR{
			"1-a": mergedPR("1-a", ""),
			"2-b": mergedPR("2-b", ""),
			"3-c": mergedPR("3-c", ""),
			"4-d": mergedPR("4-d", ""),
		},
	}

	factory := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
		},
		delays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Parallel: 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if factory.max > 2 {
		t.Errorf("expected max concurrent runs <= 2, got %d", factory.max)
	}
}

func TestRunBatch_OneFailureDoesNotAbortOthers(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
		},
		PRs: map[string]*github.PR{
			"1-a": mergedPR("1-a", ""),
			"3-c": mergedPR("3-c", ""),
		},
	}

	factory := &byIssueRunnableFactory{results: map[int]AgentRunResult{
		1: {IssueNumber: 1, Status: "success"},
		2: {IssueNumber: 2, Status: "failure"},
		3: {IssueNumber: 3, Status: "success"},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3}, Parallel: 3})
	if err == nil {
		t.Fatal("expected error when some runs fail")
	}

	if len(result.Runs) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, r := range result.Runs {
		statuses[r.IssueNumber] = r.Status
	}
	if statuses[1] != "success" {
		t.Errorf("expected issue 1 to succeed, got %s", statuses[1])
	}
	if statuses[2] != "failure" {
		t.Errorf("expected issue 2 to fail, got %s", statuses[2])
	}
	if statuses[3] != "success" {
		t.Errorf("expected issue 3 to succeed, got %s", statuses[3])
	}
}

func TestRunBatch_ZeroParallelAllowsAllRunsToStart(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
			5: {Number: 5, Title: "E"},
		},
		PRs: map[string]*github.PR{
			"1-a": mergedPR("1-a", ""),
			"2-b": mergedPR("2-b", ""),
			"3-c": mergedPR("3-c", ""),
			"4-d": mergedPR("4-d", ""),
			"5-e": mergedPR("5-e", ""),
		},
	}

	release := make(chan struct{})
	started := make([]chan struct{}, 5)
	runnables := make(map[int]Runnable, 5)
	for i := 1; i <= 5; i++ {
		started[i-1] = make(chan struct{})
		runnables[i] = &controlledRunnable{
			result:  AgentRunResult{IssueNumber: i, Status: "success"},
			started: started[i-1],
			release: release,
		}
	}
	factory := &controlledRunnableFactory{runnables: runnables}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4, 5}, Parallel: 0})
		errCh <- err
	}()

	for i, ch := range started {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for run %d to start", i+1)
		}
	}

	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(factory.created) != 5 {
		t.Fatalf("expected 5 created runnables, got %d", len(factory.created))
	}
}

func TestRunBatch_NegativeParallelRejected(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1}, Parallel: -1})
	if err == nil {
		t.Fatal("expected error for negative parallel")
	}
	if !strings.Contains(err.Error(), "parallel must be 0 or greater") {
		t.Fatalf("expected validation error, got %v", err)
	}
}

func TestRunBatch_WaitsForBlockersBeforeStartingDependents(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	blockerStarted := make(chan struct{})
	dependentStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: blockerStarted,
				release: releaseBlocker,
			},
			100: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 100, Status: "success"},
				started: dependentStarted,
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent started before blocker completed")

	close(releaseBlocker)
	waitForSignal(t, dependentStarted, "expected dependent to start after blocker completed")
	waitForSignal(t, done, "expected batch to complete")
	if len(factory.created) != 2 {
		t.Fatalf("expected both runnables to be created, got %v", factory.created)
	}
}

func TestRunBatch_SkipsDependentsWhenBlockerFails(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}

	blockerStarted := make(chan struct{})
	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "failure"},
				started: blockerStarted,
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	result, err := o.RunBatch(context.Background(), Request{
		Issues:       []int{42, 100},
		Dependencies: map[int][]int{100: {42}},
		Parallel:     2,
	})
	if err == nil {
		t.Fatal("expected error when blocker fails")
	}

	waitForSignal(t, blockerStarted, "expected blocker to run")
	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "failure" {
		t.Fatalf("expected blocker failure, got %q", statuses[42])
	}
	if statuses[100] != "blocked" {
		t.Fatalf("expected dependent to be blocked, got %q", statuses[100])
	}
	if len(factory.created) != 1 || factory.created[0] != 42 {
		t.Fatalf("expected only blocker runnable to be created, got %v", factory.created)
	}

	var dependentStartedEvent bool
	var blockedEvent *events.Event
	for i := range spyLog.events {
		e := spyLog.events[i]
		if e.Type == "run.started" && e.Issue == 100 {
			dependentStartedEvent = true
		}
		if e.Type == "run.blocked" && e.Issue == 100 {
			blockedEvent = &e
		}
	}
	if dependentStartedEvent {
		t.Fatal("expected blocked issue not to emit run.started")
	}
	if blockedEvent == nil {
		t.Fatal("expected run.blocked event for blocked issue")
	}
	blockedBy, ok := blockedEvent.Payload["blocked_by"].([]int)
	if !ok || !reflect.DeepEqual(blockedBy, []int{42}) {
		t.Fatalf("expected blocked_by [42], got %#v", blockedEvent.Payload["blocked_by"])
	}
}

func TestRunBatch_SkipsIssuesBlockedByOpenExternalBlockers(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Runnable"},
			100: {Number: 100, Title: "Blocked", BlockedBy: []int{7}},
			7:   {Number: 7, Title: "External blocker"},
		},
		PRs: map[string]*github.PR{
			"42-runnable": mergedPR("42-runnable", ""),
			"100-blocked": mergedPR("100-blocked", ""),
		},
	}

	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "failure"}},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	result, err := o.RunBatch(context.Background(), Request{
		Issues:   []int{42, 100},
		Blocked:  map[int][]int{100: {7}},
		Parallel: 2,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "success" {
		t.Fatalf("expected runnable issue to succeed, got %q", statuses[42])
	}
	if statuses[100] != "blocked" {
		t.Fatalf("expected external-blocked issue to be skipped, got %q", statuses[100])
	}
	if len(factory.created) != 1 || factory.created[0] != 42 {
		t.Fatalf("expected only runnable issue to start, got %v", factory.created)
	}

	var blockedEvent *events.Event
	for i := range spyLog.events {
		e := spyLog.events[i]
		if e.Type == "run.blocked" && e.Issue == 100 {
			blockedEvent = &e
		}
	}
	if blockedEvent == nil {
		t.Fatal("expected run.blocked event for external blocker")
	}
	blockedBy, ok := blockedEvent.Payload["blocked_by"].([]int)
	if !ok || !reflect.DeepEqual(blockedBy, []int{7}) {
		t.Fatalf("expected blocked_by [7], got %#v", blockedEvent.Payload["blocked_by"])
	}
}

func TestRunBatch_InBatchBlockerSuccessReleasesDependentWhenIssueOpen(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "open"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}, State: "open"},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	var result *Result
	var err error
	go func() {
		defer close(done)
		result, err = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	close(releaseBlocker)
	waitForSignal(t, dependentStarted, "expected dependent to start although the in-batch blocker issue is still open")
	waitForSignal(t, done, "expected batch to finish")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "success" {
		t.Fatalf("expected blocker success, got %q", statuses[42])
	}
	if statuses[100] != "success" {
		t.Fatalf("expected dependent to run when the in-batch blocker succeeded with its issue still open, got %q", statuses[100])
	}

	for _, e := range spyLog.events {
		if e.Type == "run.blocked" && e.Issue == 100 {
			t.Fatalf("did not expect run.blocked for dependent when in-batch blocker succeeded: %#v", e.Payload)
		}
	}
}

func TestRunBatch_InBatchBlockerWithEmptyStatusDoesNotBlockDependent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}, State: "open"},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: ""}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	var result *Result
	var err error
	go func() {
		defer close(done)
		result, err = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent should wait for blocker to finish")
	close(releaseBlocker)

	waitForSignal(t, dependentStarted, "expected dependent to start once in-batch blocker finished (empty status is non-terminal)")
	waitForSignal(t, done, "expected batch to finish")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[100] != "success" {
		t.Fatalf("expected dependent success because in-batch blocker's empty (non-terminal) status should not block, got %q", statuses[100])
	}

	for _, e := range spyLog.events {
		if e.Type == "run.blocked" && e.Issue == 100 {
			t.Fatalf("did not expect run.blocked event for dependent when in-batch blocker had empty (non-terminal) status, got %#v", e.Payload)
		}
	}
}

func TestRunBatch_InBatchBlockerWithNonTerminalRawStatusDoesNotBlockDependent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker", State: "closed"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}, State: "open"},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    mergedPR("42-blocker", ""),
			"100-dependent": mergedPR("100-dependent", ""),
		},
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "running"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	var result *Result
	var err error
	go func() {
		defer close(done)
		result, err = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent should wait for blocker to finish")
	close(releaseBlocker)

	waitForSignal(t, dependentStarted, "expected dependent to start once in-batch blocker finished (non-terminal raw status is not a blocker)")
	waitForSignal(t, done, "expected batch to finish")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[100] != "success" {
		t.Fatalf("expected dependent success because in-batch blocker's non-terminal raw status should not block, got %q", statuses[100])
	}

	for _, e := range spyLog.events {
		if e.Type == "run.blocked" && e.Issue == 100 {
			t.Fatalf("did not expect run.blocked event for dependent when in-batch blocker had non-terminal raw status, got %#v", e.Payload)
		}
	}
}

func TestRunBatch_RechecksExternalBlockerStateBeforeDependentStart(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	releaseExternalFetch := make(chan struct{})
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Runnable", State: "closed"},
			100: {Number: 100, Title: "Blocked", BlockedBy: []int{7}},
			7:   {Number: 7, Title: "External blocker", State: "open"},
		},
		fetchRelease: map[int]<-chan struct{}{
			7: releaseExternalFetch,
		},
		PRs: map[string]*github.PR{
			"42-runnable": mergedPR("42-runnable", ""),
			"100-blocked": mergedPR("100-blocked", ""),
		},
	}

	spyLog := &spyEventLog{}
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	dependentStarted := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42:  &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}, started: dependentStarted},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	var result *Result
	var err error
	go func() {
		defer close(done)
		result, err = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Blocked:      map[int][]int{100: {7}},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentStarted, "dependent should wait for blocker to finish")
	close(releaseBlocker)

	assertNoSignal(t, dependentStarted, "dependent should wait for external blocker recheck")
	client.Issues[7].State = "closed"
	close(releaseExternalFetch)
	// Starting the dependent includes real Git worktree setup. Give that
	// subprocess-backed step its own budget on race-enabled CI runners.
	select {
	case <-dependentStarted:
	case <-done:
		select {
		case <-dependentStarted:
			// The start and completion signals may already both be ready.
		default:
			t.Fatalf("batch finished before dependent started after external blocker closed: result=%+v, err=%v", result, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected dependent to start after external blocker closes")
	}
	waitForSignal(t, done, "expected batch to finish")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(result.Runs))
	}

	statuses := make(map[int]string)
	for _, run := range result.Runs {
		statuses[run.IssueNumber] = run.Status
	}
	if statuses[42] != "success" {
		t.Fatalf("expected blocker success, got %q", statuses[42])
	}
	if statuses[100] != "success" {
		t.Fatalf("expected dependent success after blocker closed, got %q", statuses[100])
	}

	for i := range spyLog.events {
		if spyLog.events[i].Type == "run.blocked" && spyLog.events[i].Issue == 100 {
			t.Fatalf("did not expect blocked event for dependent: %#v", spyLog.events[i])
		}
	}
}

func TestRunBatch_PreservesParallelismWithinDependencyLevel(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "Blocker", State: "closed"},
			3: {Number: 3, Title: "Dependent A", BlockedBy: []int{1}},
			4: {Number: 4, Title: "Dependent B", BlockedBy: []int{1}},
		},
		PRs: map[string]*github.PR{
			"1-blocker":     mergedPR("1-blocker", ""),
			"3-dependent-a": mergedPR("3-dependent-a", ""),
			"4-dependent-b": mergedPR("4-dependent-b", ""),
		},
	}

	blockerStarted := make(chan struct{})
	dependentAStarted := make(chan struct{})
	dependentBStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	releaseDependentA := make(chan struct{})
	releaseDependentB := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			1: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 1, Status: "success"},
				started: blockerStarted,
				release: releaseBlocker,
			},
			3: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 3, Status: "success"},
				started: dependentAStarted,
				release: releaseDependentA,
			},
			4: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 4, Status: "success"},
				started: dependentBStarted,
				release: releaseDependentB,
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{1, 3, 4},
			Dependencies: map[int][]int{3: {1}, 4: {1}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	assertNoSignal(t, dependentAStarted, "dependent A started before blocker completed")
	assertNoSignal(t, dependentBStarted, "dependent B started before blocker completed")

	close(releaseBlocker)
	waitForSignal(t, dependentAStarted, "expected dependent A to start after blocker completed")
	waitForSignal(t, dependentBStarted, "expected dependent B to start after blocker completed")

	close(releaseDependentA)
	close(releaseDependentB)
	waitForSignal(t, done, "expected batch to complete")
}

func TestRunBatch_StartDelay_WaitsAfterRunFinishesBeforeNextStart(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "First"},
			2: {Number: 2, Title: "Second"},
		},
		PRs: map[string]*github.PR{
			"1-first":  mergedPR("1-first", ""),
			"2-second": mergedPR("2-second", ""),
		},
	}

	started1 := make(chan struct{})
	started2 := make(chan struct{})
	release1 := make(chan struct{})
	release2 := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release1},
			2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, release: release2},
		},
	}
	sb := &fakeSandbox{}
	var errBuf bytes.Buffer

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithErrorLog(&errBuf),
	)

	done := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := o.RunBatch(context.Background(), Request{
			Issues:        []int{1, 2},
			Parallel:      1,
			StartDelay:    100 * time.Millisecond,
			StartDelaySet: true,
		})
		errCh <- err
	}()

	var firstRelease chan struct{}
	var secondRelease chan struct{}
	var secondStarted <-chan struct{}
	select {
	case <-started1:
		firstRelease = release1
		secondRelease = release2
		secondStarted = started2
	case <-started2:
		firstRelease = release2
		secondRelease = release1
		secondStarted = started1
	case <-done:
		t.Fatalf("batch returned early: err=%v logs=%s", <-errCh, errBuf.String())
	// Initial repository setup is not part of the start-delay contract.
	case <-time.After(5 * time.Second):
		t.Fatalf("expected first run to start; sandbox started=%v created=%v logs=%s", sb.startCalled, factory.created, errBuf.String())
	}
	assertNoSignal(t, secondStarted, "second run started before first completed")

	close(firstRelease)
	assertNoSignal(t, secondStarted, "second run started before start delay elapsed")
	waitForSignal(t, secondStarted, "expected second run to start after start delay")

	close(secondRelease)
	waitForSignal(t, done, "expected batch to complete")
}

func TestRunBatch_StartDelay_DoesNotStaggerSimultaneousReadyRuns(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "Blocker", State: "closed"},
			3: {Number: 3, Title: "Dependent A", BlockedBy: []int{1}},
			4: {Number: 4, Title: "Dependent B", BlockedBy: []int{1}},
		},
		PRs: map[string]*github.PR{
			"1-blocker":     {Number: 1, State: "closed", Merged: true, HeadRefName: "1-blocker", BaseRefName: "main", Body: "Closes #1"},
			"3-dependent-a": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-dependent-a", BaseRefName: "main", Body: "Closes #3"},
			"4-dependent-b": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-dependent-b", BaseRefName: "main", Body: "Closes #4"},
		},
	}

	blockerStarted := make(chan struct{})
	dependentAStarted := make(chan struct{})
	dependentBStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	releaseDependentA := make(chan struct{})
	releaseDependentB := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: blockerStarted, release: releaseBlocker},
			3: &controlledRunnable{result: AgentRunResult{IssueNumber: 3, Status: "success"}, started: dependentAStarted, release: releaseDependentA},
			4: &controlledRunnable{result: AgentRunResult{IssueNumber: 4, Status: "success"}, started: dependentBStarted, release: releaseDependentB},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:        []int{1, 3, 4},
			Dependencies:  map[int][]int{3: {1}, 4: {1}},
			Parallel:      2,
			StartDelay:    100 * time.Millisecond,
			StartDelaySet: true,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")
	releaseAt := time.Now()
	close(releaseBlocker)

	var secondStarted <-chan struct{}
	var firstAt time.Time
	select {
	case <-dependentAStarted:
		secondStarted = dependentBStarted
		firstAt = time.Now()
	case <-dependentBStarted:
		secondStarted = dependentAStarted
		firstAt = time.Now()
	case <-time.After(1 * time.Second):
		t.Fatal("expected dependent runs to start after start delay")
	}
	if elapsed := firstAt.Sub(releaseAt); elapsed < 75*time.Millisecond {
		t.Fatalf("expected start delay before dependent runs, got %s", elapsed)
	}

	var secondAt time.Time
	select {
	case <-secondStarted:
		secondAt = time.Now()
	case <-time.After(1 * time.Second):
		t.Fatal("expected second dependent to start")
	}
	if diff := secondAt.Sub(firstAt); diff > 500*time.Millisecond {
		// The second dependent should start as soon as the first one does.
		// On CI-loaded macOS runners goroutine/timer scheduling can introduce
		// a few hundred milliseconds of jitter, so keep the anti-stagger
		// ceiling well above the start delay without allowing a full extra
		// serialized delay to pass.
		t.Fatalf("expected simultaneous ready runs to start together, got %s", diff)
	}

	close(releaseDependentA)
	close(releaseDependentB)
	waitForSignal(t, done, "expected batch to complete")
}

func TestRunBatch_StartDelay_AbortsImmediatelyOnCancel(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "First"},
			2: {Number: 2, Title: "Second"},
		},
		PRs: map[string]*github.PR{
			"1-first":  mergedPR("1-first", ""),
			"2-second": mergedPR("2-second", ""),
		},
	}

	started1 := make(chan struct{})
	started2 := make(chan struct{})
	release1 := make(chan struct{})
	release2 := make(chan struct{})

	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release1},
			2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, release: release2},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(ctx, Request{
			Issues:        []int{1, 2},
			Parallel:      1,
			StartDelay:    500 * time.Millisecond,
			StartDelaySet: true,
		})
	}()

	var firstRelease chan struct{}
	var secondStarted <-chan struct{}
	select {
	case <-started1:
		firstRelease = release1
		secondStarted = started2
	case <-started2:
		firstRelease = release2
		secondStarted = started1
	case <-time.After(2 * time.Second):
		// The first runnable's start gate is a RunBatch scheduling step,
		// not a tight timing constraint. On CI-loaded macOS runners the
		// orchestrator + worktree setup can exceed 250 ms; the 2 s ceiling
		// matches waitForSignal elsewhere in this file and stays well
		// under the cancel() deadline the test then exercises.
		t.Fatal("expected first run to start")
	}
	cancel()
	assertNoSignal(t, secondStarted, "second run started after batch cancellation")
	close(firstRelease)

	// Cancellation prevents the next run from starting immediately above;
	// allow the cancelled run time to finish its filesystem cleanup on loaded
	// CI runners before asserting that the batch has returned.
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("expected batch to abort after cancellation")
	}
}

func TestRunBatch_LogsStartedAndFinishedEvents(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	if spyLog.events[0].Type != "run.started" {
		t.Errorf("expected first event run.started, got %q", spyLog.events[0].Type)
	}
	if spyLog.events[0].Issue != 42 {
		t.Errorf("expected started event issue 42, got %d", spyLog.events[0].Issue)
	}
	if spyLog.events[1].Type != "run.finished" {
		t.Errorf("expected second event run.finished, got %q", spyLog.events[1].Type)
	}
	if spyLog.events[1].Issue != 42 {
		t.Errorf("expected finished event issue 42, got %d", spyLog.events[1].Issue)
	}
	status, _ := spyLog.events[1].Payload["status"].(string)
	if status != "success" {
		t.Errorf("expected finished status success, got %q", status)
	}
	if spyLog.events[1].Payload["base_branch"] != "main" {
		t.Errorf("expected finished base branch main, got %#v", spyLog.events[1].Payload["base_branch"])
	}
}

func TestRunBatch_UpdatesRunManifestStatusToTerminal(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}

	var manifestPath string
	_ = filepath.WalkDir(".sandman", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && filepath.Base(path) == "run.json" {
			manifestPath = path
		}
		return nil
	})
	if manifestPath == "" {
		t.Fatal("run.json not found under .sandman")
	}

	manifest, err := batchindex.ReadManifest(filepath.Dir(manifestPath))
	if err != nil {
		t.Fatalf("read run manifest: %v", err)
	}
	if manifest.Status != batchindex.RunManifestStatusSuccess {
		t.Errorf("run.json status = %q, want %q", manifest.Status, batchindex.RunManifestStatusSuccess)
	}
}

func TestRunBatch_LogsPromptMetadataOnStartedEvent(t *testing.T) {
	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}}}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Parallel: 3, Retries: 4, StartDelay: 7 * time.Second, StartDelaySet: true, ReviewTimeout: 600, ReviewTimeoutSet: true, Sandbox: "worktree", ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 5, MaxContainersSet: true, PromptConfig: prompt.RenderConfig{PromptFlag: "inline", PromptArgs: map[string]string{"FOO": "bar"}, ReviewCommand: "/custom review", ReviewCommandSet: true}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) == 0 {
		t.Fatal("expected run.started event")
	}
	started := spyLog.events[0]
	if started.Type != "run.started" {
		t.Fatalf("expected first event run.started, got %q", started.Type)
	}
	if started.Payload["prompt_source_type"] != "prompt" {
		t.Fatalf("expected prompt source type prompt, got %#v", started.Payload["prompt_source_type"])
	}
	if started.Payload["prompt_source_value"] != "inline" {
		t.Fatalf("expected prompt source value inline, got %#v", started.Payload["prompt_source_value"])
	}
	if started.Payload["base_branch"] != "main" {
		t.Fatalf("expected base branch main, got %#v", started.Payload["base_branch"])
	}
	if started.Payload["parallel"] != 3 {
		t.Fatalf("expected parallel replay, got %#v", started.Payload["parallel"])
	}
	if started.Payload["start_delay"] != 7 {
		t.Fatalf("expected start delay replay, got %#v", started.Payload["start_delay"])
	}
	if started.Payload["retries"] != 4 {
		t.Fatalf("expected retries replay, got %#v", started.Payload["retries"])
	}
	if started.Payload["sandbox"] != "worktree" {
		t.Fatalf("expected sandbox replay, got %#v", started.Payload["sandbox"])
	}
	if started.Payload["container_capacity"] != 2 {
		t.Fatalf("expected container capacity replay, got %#v", started.Payload["container_capacity"])
	}
	if started.Payload["container_capacity_set"] != true {
		t.Fatalf("expected container capacity set replay, got %#v", started.Payload["container_capacity_set"])
	}
	if started.Payload["max_containers"] != 5 {
		t.Fatalf("expected max containers replay, got %#v", started.Payload["max_containers"])
	}
	if started.Payload["max_containers_set"] != true {
		t.Fatalf("expected max containers set replay, got %#v", started.Payload["max_containers_set"])
	}
	args, ok := started.Payload["prompt_args"].(map[string]string)
	if !ok || args["FOO"] != "bar" {
		t.Fatalf("expected prompt args replay, got %#v", started.Payload["prompt_args"])
	}
	if started.Payload["review_command"] != "/custom review" {
		t.Fatalf("expected review command replay, got %#v", started.Payload["review_command"])
	}
	if started.Payload["review_timeout"] != 600 {
		t.Fatalf("expected review timeout replay, got %#v", started.Payload["review_timeout"])
	}
	if started.Payload["agent"] != "test-agent" {
		t.Fatalf("expected agent replay, got %#v", started.Payload["agent"])
	}
}

func TestRunBatch_LogsPromptOnlyTemplateSource(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	templatePath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(templatePath, []byte("Return only OK."), 0644); err != nil {
		t.Fatalf("write template: %v", err)
	}

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	tracker := &baseBranchSyncTracker{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
		WithRunSessionOpts(runSessionOptions{baseBranchSync: func(repoPath, sourceBranch string) error {
			tracker.mu.Lock()
			tracker.syncCalls++
			tracker.mu.Unlock()
			return nil
		}}),
		WithSandboxFactory(&syncAwareSandboxFactory{tracker: tracker}),
	)

	_, err := o.RunBatch(context.Background(), Request{PromptConfig: prompt.RenderConfig{TemplateFlag: templatePath}, BaseBranch: "trunk"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) == 0 {
		t.Fatal("expected run.started event")
	}
	started := spyLog.events[0]
	if started.Payload["prompt_source_type"] != "template" {
		t.Fatalf("expected prompt source type template, got %#v", started.Payload["prompt_source_type"])
	}
	if _, ok := started.Payload["prompt_source_value"]; ok {
		t.Fatalf("expected no prompt_source_value in prompt-only run, got %#v", started.Payload["prompt_source_value"])
	}
	if started.Payload["base_branch"] != "trunk" {
		t.Fatalf("expected base branch trunk, got %#v", started.Payload["base_branch"])
	}
	tracker.mu.Lock()
	if tracker.syncCalls != 1 {
		tracker.mu.Unlock()
		t.Fatalf("expected one sync, got %d", tracker.syncCalls)
	}
	if tracker.startCalls != 1 {
		tracker.mu.Unlock()
		t.Fatalf("expected one start, got %d", tracker.startCalls)
	}
	if tracker.beforeStart {
		tracker.mu.Unlock()
		t.Fatal("expected prompt-only worktree to start after base branch sync")
	}
	if !reflect.DeepEqual(tracker.branches, []string{"trunk"}) {
		tracker.mu.Unlock()
		t.Fatalf("expected prompt-only worktree to use trunk, got %v", tracker.branches)
	}
	tracker.mu.Unlock()
}

func TestRunBatch_PromptOnlyBaseBranchSyncFailureReturnsError(t *testing.T) {
	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch}
		}}),
		WithRunSessionOpts(runSessionOptions{baseBranchSync: func(repoPath, sourceBranch string) error { return errors.New("sync failed") }}),
	)

	_, err := o.RunBatch(context.Background(), Request{PromptConfig: prompt.RenderConfig{PromptFlag: "Return only OK."}, BaseBranch: "trunk"})
	if err == nil {
		t.Fatal("expected prompt-only run to fail when base branch sync fails")
	}
	if !strings.Contains(err.Error(), "prompt-only run failed") {
		t.Fatalf("expected prompt-only failure, got %v", err)
	}
}

func TestRunBatch_PromptOnlyRunSkipsIssueLookupAndUsesNullIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	var sawIssueNil bool
	var sawBranch string
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "return-only-ok-123")}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			sawIssueNil = issue == nil
			sawBranch = branch
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
	)

	result, err := o.RunBatch(context.Background(), Request{PromptConfig: prompt.RenderConfig{PromptFlag: "Return only OK."}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || len(result.Runs) != 1 {
		t.Fatalf("expected 1 prompt-only run, got %#v", result)
	}
	if !sawIssueNil {
		t.Fatal("expected prompt-only run to skip issue lookup")
	}
	if !strings.HasPrefix(sawBranch, "return-only-ok-") {
		t.Fatalf("expected prompt-only branch prefix, got %q", sawBranch)
	}
	if result.Runs[0].IssueNumber != 0 {
		t.Fatalf("expected zero legacy issue number, got %d", result.Runs[0].IssueNumber)
	}
	if result.Runs[0].Issue != nil {
		t.Fatalf("expected nil issue ref in result, got %v", *result.Runs[0].Issue)
	}
	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	for _, evt := range spyLog.events {
		if evt.IssueRef != nil {
			t.Fatalf("expected null issue in event %q, got %d", evt.Type, *evt.IssueRef)
		}
	}
}

func TestRunBatch_PortalHiddenPromptOnlyPersistsVisibilityMarker(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	spyLog := &spyEventLog{}
	o := NewOrchestrator(
		&fakeGitHubClient{IssueErr: errors.New("fetch should not run")},
		&noopRenderer{},
		&fakeConfigStore{config: &config.Config{
			Agent:          "test-agent",
			Sandbox:        "worktree",
			WorktreeDir:    ".sandman/worktrees",
			Git:            config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
		}},
		spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch}
		}}),
	)

	result, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "quota-probe"},
		PortalHidden: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || len(result.Runs) != 1 || len(spyLog.events) != 2 {
		t.Fatalf("result/events = %#v/%#v, want one run and two lifecycle events", result, spyLog.events)
	}
	for _, event := range spyLog.events {
		if event.Payload["portal_hidden"] != true {
			t.Fatalf("event %q portal_hidden = %#v, want true", event.Type, event.Payload["portal_hidden"])
		}
	}
	started := spyLog.events[0]
	batchID, ok := started.Payload["batch_id"].(string)
	if !ok || batchID == "" {
		t.Fatalf("started event batch_id = %#v, want non-empty string", started.Payload["batch_id"])
	}
	manifest, err := daemon.ReadRunManifest(filepath.Join(dir, ".sandman", "batches", batchID), started.RunID)
	if err != nil {
		t.Fatalf("read run manifest: %v", err)
	}
	if !manifest.PortalHidden {
		t.Fatal("run manifest portalHidden = false, want true")
	}
	batchManifest, err := daemon.ReadManifest(filepath.Join(dir, ".sandman", "batches", batchID))
	if err != nil {
		t.Fatalf("read batch manifest: %v", err)
	}
	if !batchManifest.PortalHidden {
		t.Fatal("batch manifest portalHidden = false, want true")
	}
}

func TestRunBatch_PromptOnlyReviewRunEmitsReviewTag(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	sb := &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "review-17-1")}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
	)

	_, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."},
		Review:       true,
		PRNumber:     17,
		ReviewFocus:  "focus on tests",
		RunID:        "PR17",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	for _, evt := range spyLog.events {
		if evt.Payload["review"] != true {
			t.Errorf("event %q missing review=true in payload, got %#v", evt.Type, evt.Payload["review"])
		}
		if evt.Payload["pr_number"] != 17 {
			t.Errorf("event %q missing pr_number=17 in payload, got %#v", evt.Type, evt.Payload["pr_number"])
		}
		if evt.Payload["review_focus"] != "focus on tests" {
			t.Errorf("event %q missing review_focus in payload, got %#v", evt.Type, evt.Payload["review_focus"])
		}
	}
	if sb.stopCalled {
		t.Fatal("successful review must preserve its worktree for decision publication")
	}
	if got := spyLog.events[1].Payload["worktree_state"]; got != "preserved" {
		t.Fatalf("successful review worktree_state = %q, want preserved", got)
	}
}

type qualityRulesTestSandbox struct {
	*fakeSandbox
	startCheck func(string)
}

func (s *qualityRulesTestSandbox) Start(opts sandbox.SandboxStart) error {
	if s.startCheck != nil {
		s.startCheck(s.workDir)
	}
	return s.fakeSandbox.Start(opts)
}

type qualityRulesTestRunnableFactory struct {
	wantBody      []byte
	expectPresent bool
	err           error
}

func (f *qualityRulesTestRunnableFactory) NewRunnable(_ *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	target := filepath.Join(sb.WorkDir(), ".sandman", "reviews", "quality-rules.md")
	got, err := os.ReadFile(target)
	if !f.expectPresent {
		if err == nil {
			f.err = fmt.Errorf("quality rules unexpectedly exist at %s", target)
		} else if os.IsNotExist(err) {
			return &fakeRunnable{result: AgentRunResult{Status: "success", Branch: branch}}
		} else {
			f.err = err
		}
		return &fakeRunnable{result: AgentRunResult{Status: "success", Branch: branch}}
	}
	if err != nil {
		f.err = err
	} else if !bytes.Equal(got, f.wantBody) {
		f.err = fmt.Errorf("quality rules body = %q, want %q", got, f.wantBody)
	}
	return &fakeRunnable{result: AgentRunResult{Status: "success", Branch: branch}}
}

func newQualityRulesPromptOnlyOrchestrator(t *testing.T, worktreeBase string, runnableFactory *qualityRulesTestRunnableFactory, startCheck func(string), errLog io.Writer) *Orchestrator {
	t.Helper()
	sandboxFactory := sandboxFactoryFunc(func(_, _, branch, _ string, _ sandbox.Container) sandbox.Sandbox {
		worktree := filepath.Join(worktreeBase, branch)
		if err := os.MkdirAll(worktree, 0755); err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		return &qualityRulesTestSandbox{
			fakeSandbox: &fakeSandbox{workDir: worktree},
			startCheck:  startCheck,
		}
	})
	opts := []OrchestratorOpt{
		WithSandboxFactory(sandboxFactory),
		WithRunnableFactory(runnableFactory),
		WithRunSessionOpts(runSessionOptions{
			baseBranchSync: func(string, string) error { return nil },
		}),
	}
	if errLog != nil {
		opts = append(opts, WithErrorLog(errLog))
	}
	return NewOrchestrator(
		&fakeGitHubClient{IssueErr: errors.New("fetch should not run")},
		&noopRenderer{},
		&fakeConfigStore{config: &config.Config{
			Agent:       "test-agent",
			Sandbox:     "worktree",
			WorktreeDir: worktreeBase,
			Git:         config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "true"},
			},
		}},
		nil,
		opts...,
	)
}

func TestRunBatch_PromptOnlyReviewCopiesQualityRulesBeforeAgent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeBase := filepath.Join(dir, "worktrees")
	source := filepath.Join(dir, "quality-rules.md")
	wantBody := []byte("# quality rules\n")
	if err := os.WriteFile(source, wantBody, 0644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	var startSawTarget bool
	runnableFactory := &qualityRulesTestRunnableFactory{wantBody: wantBody, expectPresent: true}

	o := newQualityRulesPromptOnlyOrchestrator(t, worktreeBase, runnableFactory, func(workDir string) {
		_, err := os.Stat(filepath.Join(workDir, ".sandman", "reviews", "quality-rules.md"))
		startSawTarget = err == nil
	}, nil)

	_, err := o.RunBatch(context.Background(), Request{
		Review:           true,
		PRNumber:         2400,
		QualityRulesFile: source,
		Mode:             map[int]IssueMode{0: ModeOverride},
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "Review the PR.",
			Branch:     "review-2400",
		},
		RunID:      "PR2400",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("prompt-only review: %v", err)
	}
	if startSawTarget {
		t.Fatal("quality rules copied before sandbox startup completed")
	}
	if runnableFactory.err != nil {
		t.Fatalf("quality rules were not available before agent creation: %v", runnableFactory.err)
	}
}

func TestRunBatch_PromptOnlyImplementationDoesNotCopyQualityRules(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeBase := filepath.Join(dir, "worktrees")
	source := filepath.Join(dir, "quality-rules.md")
	if err := os.WriteFile(source, []byte("# quality rules\n"), 0644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	runnableFactory := &qualityRulesTestRunnableFactory{}
	o := newQualityRulesPromptOnlyOrchestrator(t, worktreeBase, runnableFactory, nil, nil)

	_, err := o.RunBatch(context.Background(), Request{
		QualityRulesFile: source,
		Mode:             map[int]IssueMode{0: ModeOverride},
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "Run the implementation.",
			Branch:     "implementation-2401",
		},
		RunID:      "prompt2401",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("prompt-only implementation: %v", err)
	}
	if runnableFactory.err != nil {
		t.Fatalf("implementation run copied quality rules: %v", runnableFactory.err)
	}
}

func TestRunBatch_PromptOnlyReviewMissingQualityRulesIsNonFatal(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeBase := filepath.Join(dir, "worktrees")
	source := filepath.Join(dir, "missing-quality-rules.md")
	runnableFactory := &qualityRulesTestRunnableFactory{}
	o := newQualityRulesPromptOnlyOrchestrator(t, worktreeBase, runnableFactory, nil, nil)

	_, err := o.RunBatch(context.Background(), Request{
		Review:           true,
		PRNumber:         2400,
		QualityRulesFile: source,
		Mode:             map[int]IssueMode{0: ModeOverride},
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "Review the PR.",
			Branch:     "review-missing-quality-rules",
		},
		RunID:      "PR2400missing",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("review with missing quality rules: %v", err)
	}
	if runnableFactory.err != nil {
		t.Fatalf("missing source made review non-fatal contract fail: %v", runnableFactory.err)
	}
}

func TestRunBatch_PromptOnlyReviewQualityRulesReadErrorIsNonFatal(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeBase := filepath.Join(dir, "worktrees")
	source := filepath.Join(dir, "quality-rules-directory")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatalf("create source directory: %v", err)
	}
	runnableFactory := &qualityRulesTestRunnableFactory{}
	var errLog bytes.Buffer
	o := newQualityRulesPromptOnlyOrchestrator(t, worktreeBase, runnableFactory, nil, &errLog)

	_, err := o.RunBatch(context.Background(), Request{
		Review:           true,
		PRNumber:         2400,
		QualityRulesFile: source,
		Mode:             map[int]IssueMode{0: ModeOverride},
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "Review the PR.",
			Branch:     "review-quality-rules-read-error",
		},
		RunID:      "PR2400readerror",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("review with unreadable quality rules: %v", err)
	}
	if runnableFactory.err != nil {
		t.Fatalf("quality-rules read error prevented review execution: %v", runnableFactory.err)
	}
	if !strings.Contains(errLog.String(), "warn: copy quality rules into review worktree for prompt-only run") {
		t.Fatalf("quality-rules read error was not logged as a warning: %q", errLog.String())
	}
}

func TestRunBatch_PromptOnlyReviewRunResultCarriesReviewIdentity(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "review-17-1")}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
	)

	result, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."},
		Review:       true,
		PRNumber:     17,
		RunID:        "PR17",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if !result.Runs[0].Review {
		t.Errorf("expected result.Runs[0].Review == true")
	}
	if result.Runs[0].RunID != "PR17" {
		t.Errorf("expected result.Runs[0].RunID == \"PR17\", got %q", result.Runs[0].RunID)
	}
}

// capturingAgentRunFactory returns a real *AgentRun and captures it on a
// channel so the test can inspect the env map the orchestrator's
// runSession.execute site set.
type capturingAgentRunFactory struct {
	agentRunCh chan *AgentRun
}

func (f *capturingAgentRunFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	ar := NewAgentRun(issue, branch, sb)
	select {
	case f.agentRunCh <- ar:
	default:
	}
	return ar
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestRunBatch_ReviewRunFolderHonorsReqRunDir pins the orchestrator ↔
// daemon contract for review runs: when the caller sets
// `Request.RunDir` (which the review daemon does, as
// the daemon's `prepareReviewRun` lookup target for `decision.md`),
// the orchestrator's AgentRun.runFolder MUST equal `req.RunDir`
// exactly. Otherwise the reviewer bot writes `decision.md` to a path
// the daemon never reads and the review comment is silently dropped
// (issue discovered on PR #1875 where the per-row RunID
// `<ts>-<sid>-<linkedIssue>-PR<pr>` diverged from the legacy batch
// dir `<ts>-<sid>-PR<pr>` that `prepareReviewRun` uses as the
// batch-level parent).
func TestRunBatch_ReviewRunFolderHonorsReqRunDir(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	agentRunCh := make(chan *AgentRun, 1)
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "review-17-1855-1")}}),
		WithRunnableFactory(&capturingAgentRunFactory{agentRunCh: agentRunCh}),
	)

	// PR 17 with linked issue 1855: the per-row RunID
	// `<ts>-<sid>-<linkedIssue>-PR<pr>` diverges from the legacy
	// batch dir `<ts>-<sid>-PR<pr>` that cmd/review.go's
	// prepareReviewRun mints. This divergence is what made
	// `decision.md` orphan on PR #1875.
	const perRowRunID = "260618113825-abcd-1855-PR17"
	const legacyBatchDir = "260618113825-abcd-PR17"
	runDir := filepath.Join(dir, ".sandman", "batches", legacyBatchDir, "runs", perRowRunID)

	_, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."},
		Review:       true,
		PRNumber:     17,
		RunID:        perRowRunID,
		RunDir:       runDir,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case ar := <-agentRunCh:
		if ar.runFolder != runDir {
			t.Errorf("agentRun.runFolder = %q, want %q (req.RunDir)", ar.runFolder, runDir)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AgentRun to be created")
	}
}

// TestRunBatch_ReviewRunFolderMatchesLegacyBatchDirFormula pins the
// orchestrator ↔ daemon agreement for review runs that close an
// issue. The cmd layer sets `Request.RunDir` to
// `<batchesDir>/<legacyBatchDir>/runs/<perRowRunID>`, where
// `legacyBatchDir = <ts>-<sid>-PR<pr>` and
// `perRowRunID = <ts>-<sid>-<linkedIssue>-PR<pr>`. The orchestrator's
// `agentRun.runFolder` MUST equal `req.RunDir` exactly, otherwise
// the reviewer bot writes `decision.md` to a path the daemon never
// reads and the post step silently marks the review as failure
// (PR #1875 incident).
//
// This is the cross-seam e2e regression test: it pins the contract
// that `req.RunDir` is the authoritative path both sides agree on.
// Failing here means the bot will silently drop review comments on
// any PR that closes an issue.
func TestRunBatch_ReviewRunFolderMatchesLegacyBatchDirFormula(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-agree-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	agentRunCh := make(chan *AgentRun, 1)
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "test-agent",
		Sandbox:     "worktree",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"test-agent": {Command: "true"},
		},
	}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "review-1875-1")}}),
		WithRunnableFactory(&capturingAgentRunFactory{agentRunCh: agentRunCh}),
	)

	// Compose the run folder the same way cmd/review.go does:
	// legacy batch dir as parent, per-row RunID as run folder. The
	// per-row RunID includes the linked-issue segment which is
	// what made the bug surface only on PRs that close an issue.
	const prNumber = 1875
	const linkedIssue = 1855
	const ts = "260618113825"
	const shortid = "abcd"
	legacyBatchDir := runid.NewBatchID(runid.KindReview, 1, fmt.Sprintf("%d", prNumber), ts, shortid)
	perRowRunID := runid.NewRunID(runid.KindReview, fmt.Sprintf("%d-PR%d", linkedIssue, prNumber), ts, shortid)
	runDir := filepath.Join(dir, ".sandman", "batches", legacyBatchDir, "runs", perRowRunID)

	_, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "Review the PR."},
		Review:       true,
		PRNumber:     prNumber,
		RunID:        perRowRunID,
		RunDir:       runDir,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case ar := <-agentRunCh:
		if ar.runFolder != runDir {
			t.Errorf("orchestrator/daemon path mismatch:\n  orchestrator agentRun.runFolder = %q\n  cmd-layer req.RunDir          = %q\n  (the daemon reads decision.md from this exact path; the orchestrator must place agentRun.runFolder at the same path or the reviewer bot's decision.md orphans)", ar.runFolder, runDir)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AgentRun to be created")
	}
}

// TestRunBatch_PromptOnlyBatchDirRunDir pins that a batch-directory RunDir
// is the home of the run folder, run.json and the run.started batch_id.
func TestRunBatch_PromptOnlyBatchDirRunDir(t *testing.T) {
	tests := []struct {
		name        string
		ts, shortid string
		userRunID   string
		wantBatchID string
		wantRunID   string
	}{
		{
			name: "generated id",
			ts:   orchTestRunTS, shortid: orchTestRunShortID,
			wantBatchID: "260618113825-abcd-prompt",
			wantRunID:   "260618113825-abcd-prompt",
		},
		{
			name: "user run id",
			ts:   orchTestRunTS, shortid: orchTestRunShortID,
			userRunID:   "my-run",
			wantBatchID: "260618113825-abcd-prompt-my-run",
			wantRunID:   "260618113825-abcd-prompt-my-run",
		},
		{
			name:        "continue by multi-dash run id without ts and shortid",
			userRunID:   "a-b-c",
			wantBatchID: "a-b-c",
			wantRunID:   "a-b-c",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := testenv.MkdirShort(t, "sm-orch-po-")
			t.Chdir(dir)
			initGitRepo(t, dir)

			spyLog := &spyEventLog{}
			agentRunCh := make(chan *AgentRun, 1)
			o := NewOrchestrator(&fakeGitHubClient{IssueErr: errors.New("fetch should not run")}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
				Agent:       "test-agent",
				Sandbox:     "worktree",
				WorktreeDir: ".sandman/worktrees",
				Git:         config.GitConfig{BaseBranch: "main"},
				AgentProviders: map[string]config.Agent{
					"test-agent": {Command: "true"},
				},
			}}, spyLog,
				WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "prompt-only")}}),
				WithRunnableFactory(&capturingAgentRunFactory{agentRunCh: agentRunCh}),
			)

			batchRel := filepath.Join(".sandman", "batches", tc.wantBatchID)
			_, err := o.RunBatch(context.Background(), Request{
				PromptConfig: prompt.RenderConfig{PromptFlag: "Do the thing."},
				RunID:        tc.userRunID,
				BatchTS:      tc.ts,
				BatchShortID: tc.shortid,
				RunDir:       batchRel,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			select {
			case ar := <-agentRunCh:
				wantSuffix := filepath.ToSlash(filepath.Join(batchRel, "runs", tc.wantRunID))
				if got := filepath.ToSlash(ar.runFolder); !strings.HasSuffix(got, wantSuffix) {
					t.Errorf("agentRun.runFolder = %q, want suffix %q", got, wantSuffix)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for AgentRun to be created")
			}

			entries, err := os.ReadDir(filepath.Join(dir, ".sandman", "batches"))
			if err != nil {
				t.Fatalf("read batches dir: %v", err)
			}
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if len(names) != 1 || names[0] != tc.wantBatchID {
				t.Errorf("batches dir entries = %v, want exactly [%s] (no sibling batch folder)", names, tc.wantBatchID)
			}
			manifest, err := batchindex.ReadManifest(filepath.Join(dir, batchRel, "runs", tc.wantRunID))
			if err != nil {
				t.Fatalf("run.json not written under the batch directory: %v", err)
			}
			if manifest.BatchID != tc.wantBatchID {
				t.Errorf("run.json batchId = %q, want %q", manifest.BatchID, tc.wantBatchID)
			}

			var started []string
			for _, e := range spyLog.snapshot() {
				if e.Type != "run.started" {
					continue
				}
				id, _ := e.Payload["batch_id"].(string)
				started = append(started, id)
			}
			if len(started) != 1 || started[0] != tc.wantBatchID {
				t.Errorf("run.started batch_id = %v, want [%s]", started, tc.wantBatchID)
			}
		})
	}
}

func TestRunBatch_PromptOnlyReviewRunWithEmptyFocus(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "review-3-1")}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
	)

	_, err := o.RunBatch(context.Background(), Request{
		PromptConfig: prompt.RenderConfig{PromptFlag: "Review."},
		Review:       true,
		PRNumber:     3,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	for _, evt := range spyLog.events {
		if evt.Payload["review"] != true {
			t.Errorf("event %q missing review=true, got %#v", evt.Type, evt.Payload["review"])
		}
		if _, ok := evt.Payload["review_focus"]; !ok {
			t.Errorf("event %q missing review_focus key (should be present with empty value), payload keys: %v", evt.Type, payloadKeys(evt.Payload))
		}
		if evt.Payload["review_focus"] != "" {
			t.Errorf("event %q review_focus should be empty string, got %#v", evt.Type, evt.Payload["review_focus"])
		}
	}
}

func TestRunBatch_PromptOnlyImplementationRunOmitsReviewKey(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{IssueErr: errors.New("fetch should not run")}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(".sandman", "worktrees", "sandman", "p-1")}}),
		WithRunnableFactory(&promptOnlyRunnableFactory{hook: func(issue *github.Issue, branch string) AgentRunResult {
			return AgentRunResult{Status: "success", Branch: branch, WorktreePath: filepath.Join(".sandman", "worktrees", branch)}
		}}),
	)

	_, err := o.RunBatch(context.Background(), Request{PromptConfig: prompt.RenderConfig{PromptFlag: "Implement X."}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	for _, evt := range spyLog.events {
		for _, key := range []string{"review", "pr_number", "review_focus"} {
			if _, ok := evt.Payload[key]; ok {
				t.Errorf("implementation event %q should not include %q key, payload: %#v", evt.Type, key, evt.Payload)
			}
		}
	}
}

func TestRunBatch_IssueDrivenImplementationRunOmitsReviewKey(t *testing.T) {
	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}}}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	for _, evt := range spyLog.events {
		for _, key := range []string{"review", "pr_number", "review_focus"} {
			if _, ok := evt.Payload[key]; ok {
				t.Errorf("issue-driven event %q should not include %q key, payload: %#v", evt.Type, key, evt.Payload)
			}
		}
	}
}

func payloadKeys(payload map[string]any) []string {
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	return keys
}

func TestRunBatch_LogsContinuedEventWithPreviousRunID(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}}}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: ModeContinue}, PreviousRunIDs: map[int]string{42: runIDFor(42)}, BaseBranch: "main", Parallel: 2, Retries: 1, StartDelay: 5 * time.Second, StartDelaySet: true, ReviewTimeout: 600, ReviewTimeoutSet: true, Sandbox: "worktree", ContainerCapacity: 4, ContainerCapacitySet: true, MaxContainers: 6, MaxContainersSet: true, PromptConfig: prompt.RenderConfig{TaskPrompt: "finish the tests"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) == 0 {
		t.Fatal("expected run.continued event")
	}
	continued := spyLog.events[0]
	if continued.Type != "run.continued" {
		t.Fatalf("expected first event run.continued, got %q", continued.Type)
	}
	if continued.Payload["previous_run_id"] != runIDFor(42) {
		t.Fatalf("expected previous run ID from current Request, got %#v", continued.Payload["previous_run_id"])
	}
	if continued.Payload["agent"] != "test-agent" {
		t.Fatalf("expected agent from current Request, got %#v", continued.Payload["agent"])
	}
	if continued.Payload["base_branch"] != "main" {
		t.Fatalf("expected base branch from current Request, got %#v", continued.Payload["base_branch"])
	}
	if continued.Payload["parallel"] != 2 {
		t.Fatalf("expected parallel from current Request, got %#v", continued.Payload["parallel"])
	}
	if continued.Payload["start_delay"] != 5 {
		t.Fatalf("expected start delay from current Request, got %#v", continued.Payload["start_delay"])
	}
	if continued.Payload["review_timeout"] != 600 {
		t.Fatalf("expected review timeout from current Request, got %#v", continued.Payload["review_timeout"])
	}
	if continued.Payload["retries"] != 1 {
		t.Fatalf("expected retries from current Request, got %#v", continued.Payload["retries"])
	}
	if continued.Payload["sandbox"] != "worktree" {
		t.Fatalf("expected sandbox from current Request, got %#v", continued.Payload["sandbox"])
	}
	if continued.Payload["container_capacity"] != 4 {
		t.Fatalf("expected container capacity from current Request, got %#v", continued.Payload["container_capacity"])
	}
	if continued.Payload["container_capacity_set"] != true {
		t.Fatalf("expected container capacity set from current Request, got %#v", continued.Payload["container_capacity_set"])
	}
	if continued.Payload["max_containers"] != 6 {
		t.Fatalf("expected max containers from current Request, got %#v", continued.Payload["max_containers"])
	}
	if continued.Payload["max_containers_set"] != true {
		t.Fatalf("expected max containers set from current Request, got %#v", continued.Payload["max_containers_set"])
	}
}

func TestRunBatch_ContinuationUsesPerIssuePrompts(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": mergedPR("1-one", ""),
			"2-two": mergedPR("2-two", ""),
		},
	}
	spyLog := &spyEventLog{}
	workDir := t.TempDir()

	type promptSandboxFactory struct {
		mu        sync.Mutex
		sandboxes map[string]*fakeSandbox
	}

	factory := &promptSandboxFactory{sandboxes: make(map[string]*fakeSandbox)}
	factoryNew := func(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
		sb := &fakeSandbox{workDir: filepath.Join(worktreeBase, branch)}
		factory.mu.Lock()
		factory.sandboxes[branch] = sb
		factory.mu.Unlock()
		return sb
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: workDir, Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(sandboxFactoryFunc(factoryNew)),
	)

	_, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{1, 2},
		Branches:       map[int]string{1: "1-one", 2: "2-two"},
		Mode:           map[int]IssueMode{1: ModeContinue, 2: ModeContinue},
		PreviousRunIDs: map[int]string{1: runIDFor(1) + "-prev", 2: runIDFor(2) + "-prev"},
		TaskPrompts:    map[int]string{1: "prompt-one", 2: "prompt-two"},
		BaseBranch:     "main",
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "shared-prompt"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for branch, want := range map[string]string{"1-one": "prompt-one", "2-two": "prompt-two"} {
		factory.mu.Lock()
		sb := factory.sandboxes[branch]
		factory.mu.Unlock()
		if sb == nil {
			t.Fatalf("missing sandbox for %s", branch)
		}
		promptPath := filepath.Join(sb.workDir, ".sandman", "task.md")
		if _, err := os.Stat(promptPath); !os.IsNotExist(err) {
			t.Fatalf("terminal continuation wrote prompt for %s: %v", branch, err)
		}
		if want == "" {
			t.Fatal("continuation prompt expectation must not be empty")
		}
	}
	if len(spyLog.events) == 0 {
		t.Fatal("expected run events")
	}
}

func TestRunBatch_PerIssuePreviousRunIDLookup(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
			43: {Number: 43, Title: "Add tests"},
		},
		PRs: map[string]*github.PR{
			"42-fix-bug":   mergedPR("42-fix-bug", ""),
			"43-add-tests": mergedPR("43-add-tests", ""),
		},
	}
	spyLog := &threadSafeSpyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}},
			43: &controlledRunnable{result: AgentRunResult{IssueNumber: 43, Status: "success"}},
		}}),
	)

	_, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42, 43},
		Mode:           map[int]IssueMode{42: ModeContinue, 43: ModeContinue},
		PreviousRunIDs: map[int]string{42: runIDFor(42) + "-prev", 43: runIDFor(43) + "-prev"},
		BaseBranch:     "main",
		Parallel:       1,
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "finish the work"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	continuedByIssue := map[int]events.Event{}
	for _, evt := range spyLog.Snapshot() {
		if evt.Type == "run.continued" {
			continuedByIssue[evt.Issue] = evt
		}
	}
	if len(continuedByIssue) != 2 {
		t.Fatalf("expected run.continued events for issues 42 and 43, got %#v", continuedByIssue)
	}
	if continuedByIssue[42].Payload["previous_run_id"] != runIDFor(42)+"-prev" {
		t.Fatalf("expected issue 42 previous run id %s, got %#v", runIDFor(42)+"-prev", continuedByIssue[42].Payload["previous_run_id"])
	}
	if continuedByIssue[43].Payload["previous_run_id"] != runIDFor(43)+"-prev" {
		t.Fatalf("expected issue 43 previous run id %s, got %#v", runIDFor(43)+"-prev", continuedByIssue[43].Payload["previous_run_id"])
	}
}

func TestRunBatch_MultiIssueContinuationLogsPerIssuePreviousRunID(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug A"},
			99: {Number: 99, Title: "Fix bug B"},
		},
		PRs: map[string]*github.PR{
			"42-fix-bug-a": mergedPR("42-fix-bug-a", ""),
			"99-fix-bug-b": mergedPR("99-fix-bug-b", ""),
		},
	}
	spyLog := &threadSafeSpyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}},
			99: &controlledRunnable{result: AgentRunResult{IssueNumber: 99, Status: "success"}},
		}}),
	)

	_, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42, 99},
		Mode:           map[int]IssueMode{42: ModeContinue, 99: ModeContinue},
		PreviousRunIDs: map[int]string{42: runIDFor(42) + "-7", 99: runIDFor(99) + "-3"},
		BaseBranch:     "main",
		Parallel:       1,
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "finish them"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	prevByIssue := map[int]string{}
	for _, evt := range spyLog.Snapshot() {
		if evt.Type != "run.continued" {
			continue
		}
		got, _ := evt.Payload["previous_run_id"].(string)
		prevByIssue[evt.Issue] = got
	}
	if prevByIssue[42] != runIDFor(42)+"-7" {
		t.Fatalf("expected issue 42 previous_run_id=%s, got %q", runIDFor(42)+"-7", prevByIssue[42])
	}
	if prevByIssue[99] != runIDFor(99)+"-3" {
		t.Fatalf("expected issue 99 previous_run_id=%s, got %q", runIDFor(99)+"-3", prevByIssue[99])
	}
}

func TestRunBatch_ContinuationSkipsBaseBranchSync(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	tracker := &baseBranchSyncTracker{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "trunk"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&syncAwareSandboxFactory{tracker: tracker}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}}}}),
		WithRunSessionOpts(runSessionOptions{baseBranchSync: func(repoPath, sourceBranch string) error {
			tracker.mu.Lock()
			tracker.syncCalls++
			tracker.mu.Unlock()
			return nil
		}}),
	)

	worktreePath := filepath.Join(".sandman", "worktrees", "42-fix-bug")
	if err := os.MkdirAll(worktreePath, 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Mode: map[int]IssueMode{42: ModeContinue}, BaseBranch: "main", PreviousRunIDs: map[int]string{42: runIDFor(42)}, PromptConfig: prompt.RenderConfig{TaskPrompt: "finish the tests"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.syncCalls != 0 {
		t.Fatalf("expected no base branch sync, got %d", tracker.syncCalls)
	}
	if !reflect.DeepEqual(tracker.branches, []string{"main"}) {
		t.Fatalf("expected stored base branch passed to sandbox, got %v", tracker.branches)
	}
}

func TestRunBatch_ChainedContinuationFlow(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(".sandman", "worktrees", branch)
	if err := os.MkdirAll(worktreePath, 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	state := &continuationFlowState{writes: 0, contexts: []string{
		"## Completed\nInitial run.\n",
		"## Completed\nFirst continue.\n",
		"## Completed\nSecond continue.\n",
	}}
	log := &spyEventLog{}
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}, PRs: map[string]*github.PR{branch: {Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}}}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: filepath.Join(".sandman", "worktrees"), Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}, log,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}),
		WithRunnableFactory(&continuationFlowRunnableFactory{state: state}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: "261004120000", RunShortID: "first"})
	if err != nil {
		t.Fatalf("initial run failed: %v", err)
	}
	sandmanDir := filepath.Join(worktreePath, ".sandman")
	if _, err := os.Stat(sandmanDir); err != nil {
		t.Fatalf("expected .sandman dir to exist (runnable should have created it), err=%v", err)
	}
	_, err = os.Stat(filepath.Join(sandmanDir, "task.md"))
	if err != nil {
		t.Fatalf("expected task.md to be preserved after merged PR, err=%v", err)
	}

	_, err = o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: "261004121000", RunShortID: "next", Mode: map[int]IssueMode{42: ModeContinue}, BaseBranch: "main", PreviousRunIDs: map[int]string{42: log.events[0].RunID}, PromptConfig: prompt.RenderConfig{TaskPrompt: "finish the tests"}})
	if err != nil {
		t.Fatalf("first continue failed: %v", err)
	}
	if state.writes != 1 || len(state.prompts) != 0 {
		t.Fatalf("merged continuation launched agent: writes=%d prompts=%#v", state.writes, state.prompts)
	}
	if len(log.events) < 4 || log.events[2].Type != "run.continued" || log.events[3].Type != "run.finished" {
		t.Fatalf("unexpected terminal continuation events: %#v", log.events)
	}
}

func TestRunBatch_ModeContinueAgentSuccessUnmergedPROpenGate(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)

	branch := "42-fix-bug"
	worktreePath := filepath.Join(".sandman", "worktrees", branch)
	if err := os.MkdirAll(worktreePath, 0755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	log := &spyEventLog{}
	o := NewOrchestrator(&fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs: map[string]*github.PR{branch: {Number: 1, State: "open", Merged: false, HeadRefName: branch, HeadRefOid: "current-sha",
			// Running CI is the actively resolving operation this
			// continuation await is pinned to (issue #2743).
			StatusCheckRollup: "pending", MergeStateStatus: "BLOCKED"}},
	}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: filepath.Join(".sandman", "worktrees"), Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}, log,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{workDir: worktreePath}}),
		WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{
			42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}},
		}}),
		WithRunSessionOpts(gateTestRunOptions()),
	)

	_, err := o.RunBatch(context.Background(), Request{
		Issues:         []int{42},
		Mode:           map[int]IssueMode{42: ModeContinue},
		PreviousRunIDs: map[int]string{42: runIDFor(42) + "-prev"},
		BaseBranch:     "main",
		PromptConfig:   prompt.RenderConfig{TaskPrompt: "finish the work"},
	})
	if err != nil {
		t.Fatalf("expected external gate to finish as blocked without an agent error, got %v", err)
	}

	events, _ := log.Read()
	if len(events) < 2 {
		t.Fatalf("expected at least 2 events (run.continued + run.await), got %d: %v", len(events), events)
	}
	if events[0].Type != "run.continued" {
		t.Fatalf("expected first event run.continued, got %q", events[0].Type)
	}
	if events[1].Type != "run.await" {
		t.Fatalf("expected second event run.await, got %q", events[1].Type)
	}
	if awaitFlag, _ := events[1].Payload["await"].(bool); !awaitFlag {
		t.Fatalf("expected await flag true, got %v", events[1].Payload["await"])
	}
}

func TestRunBatch_LogsModelOnStartedEvent(t *testing.T) {
	tests := []struct {
		name      string
		cfgModel  string
		reqModel  string
		wantModel string
	}{
		{
			name:      "config model",
			cfgModel:  "gpt-config",
			wantModel: "gpt-config",
		},
		{
			name:      "request override",
			cfgModel:  "gpt-config",
			reqModel:  "gpt-override",
			wantModel: "gpt-override",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			branch := BranchName(42, "Fix bug", "")
			client := &fakeGitHubClient{
				Issues: map[int]*github.Issue{
					42: {Number: 42, Title: "Fix bug"},
				},
				PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
			}
			spyLog := &spyEventLog{}
			o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Model: tt.cfgModel}}}}, spyLog,
				WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
				WithRunnableFactory(&controlledRunnableFactory{runnables: map[int]Runnable{42: &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "success"}}}}),
			)

			_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Model: tt.reqModel})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			started := spyLog.events[0]
			if got := started.Payload["model"]; got != tt.wantModel {
				t.Fatalf("expected model metadata %q, got %#v", tt.wantModel, got)
			}
		})
	}
}

func TestRunBatch_LogsFinishedEventWithBranch(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	branch, _ = spyLog.events[1].Payload["branch"].(string)
	if branch != "42-fix-bug" {
		t.Errorf("expected branch 42-fix-bug, got %q", branch)
	}
}

func TestRunBatch_LogsWorktreeStateDeletedOnSuccess(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	state, _ := spyLog.events[1].Payload["worktree_state"].(string)
	if state != "cleaned" {
		t.Errorf("expected worktree_state cleaned, got %q", state)
	}
}

func TestRunBatch_LogsWorktreeStatePreservedOnFailure(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "exit 1"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error")
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	state, _ := spyLog.events[1].Payload["worktree_state"].(string)
	if state != "preserved" {
		t.Errorf("expected worktree_state preserved, got %q", state)
	}
}

func TestRunBatch_DebugPrintsWorktreePathOnFailure(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	sb := &fakeSandbox{workDir: "/tmp/42-fix-bug"}
	factory := &fakeSandboxFactory{sandbox: sb}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&fakeRunnableFactory{
			results: []AgentRunResult{{IssueNumber: 42, Status: "failure"}},
		}),
	)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error")
	}

	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].Status != "failure" {
		t.Errorf("expected failure status, got %q", result.Runs[0].Status)
	}
}

func TestRunBatch_RecordsWorktreePathOnFailure(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	sb := &fakeSandbox{workDir: "/tmp/42-fix-bug"}
	factory := &fakeSandboxFactory{sandbox: sb}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
		WithRunnableFactory(&fakeRunnableFactory{
			results: []AgentRunResult{{IssueNumber: 42, Status: "failure"}},
		}),
	)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error")
	}

	if len(result.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(result.Runs))
	}
	if result.Runs[0].Status != "failure" {
		t.Errorf("expected failure status, got %q", result.Runs[0].Status)
	}
}

func TestRunBatch_LogsWorktreeStatePreservedOnSuccess(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	state, _ := spyLog.events[1].Payload["worktree_state"].(string)
	if state != "cleaned" {
		t.Errorf("expected worktree_state cleaned, got %q", state)
	}
}

func TestRunBatch_LogsFinishedEventOnFailure(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "exit 1"}}}}, spyLog)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error")
	}

	if len(spyLog.events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(spyLog.events))
	}
	status, _ := spyLog.events[1].Payload["status"].(string)
	if status != "failure" {
		t.Errorf("expected finished status failure, got %q", status)
	}
}

func TestFinishTerminal_PreservesWorktreeStateWhenCleanupFails(t *testing.T) {
	stopErr := errors.New("worktree removal failed")
	sb := &fakeSandbox{stopError: stopErr}
	spyLog := &spyEventLog{}
	s := &runSession{
		deps:        runDeps{eventLog: spyLog, errorLog: io.Discard},
		baseBranch:  "main",
		issueNumber: 42,
	}

	status := s.finishTerminal(context.Background(), "run-id", AgentRunResult{Status: "success"}, nil, sb, "42-fix-bug")
	if status != "success" {
		t.Fatalf("status = %q, want success", status)
	}
	if !sb.restoreHostPathsCalled || !sb.stopCalled {
		t.Fatalf("cleanup calls = restore:%v stop:%v, want both", sb.restoreHostPathsCalled, sb.stopCalled)
	}
	if len(spyLog.events) != 1 {
		t.Fatalf("events = %d, want 1", len(spyLog.events))
	}
	if got := spyLog.events[0].Payload["worktree_state"]; got != "preserved" {
		t.Errorf("worktree_state = %q, want preserved", got)
	}
}

func TestFinishTerminal_PreservesSuccessfulWorktreeWhenCleanupDisabled(t *testing.T) {
	sb := &fakeSandbox{}
	spyLog := &spyEventLog{}
	cleanup := false
	s := &runSession{
		cfg:         &config.Config{CleanupWorktrees: &cleanup},
		deps:        runDeps{eventLog: spyLog, errorLog: io.Discard},
		baseBranch:  "main",
		issueNumber: 42,
	}

	status := s.finishTerminal(context.Background(), "run-id", AgentRunResult{Status: "success"}, nil, sb, "42-fix-bug")
	if status != "success" {
		t.Fatalf("status = %q, want success", status)
	}
	if sb.restoreHostPathsCalled || sb.stopCalled {
		t.Fatal("cleanup called with cleanup_worktrees disabled")
	}
	if got := spyLog.events[0].Payload["worktree_state"]; got != "preserved" {
		t.Errorf("worktree_state = %q, want preserved", got)
	}
}

func TestFinishTerminalReportsRemovedWorktreeAfterPartialCleanupFailure(t *testing.T) {
	stopErr := errors.New("container stop failed")
	workDir := t.TempDir()
	sb := &fakeSandbox{
		workDir: workDir,
		stopFunc: func() error {
			if err := os.RemoveAll(workDir); err != nil {
				t.Fatalf("remove worktree: %v", err)
			}
			return stopErr
		},
	}
	spyLog := &spyEventLog{}
	s := &runSession{deps: runDeps{eventLog: spyLog, errorLog: io.Discard}, baseBranch: "main", issueNumber: 42}

	s.finishTerminal(context.Background(), "run-id", AgentRunResult{Status: "success"}, nil, sb, "42-fix-bug")
	if len(spyLog.events) != 1 {
		t.Fatalf("events = %d, want 1", len(spyLog.events))
	}
	if got := spyLog.events[0].Payload["worktree_state"]; got != "cleaned" {
		t.Errorf("worktree_state = %q, want cleaned", got)
	}
	if got := spyLog.events[0].Payload["cleanup_error"]; got != stopErr.Error() {
		t.Errorf("cleanup_error = %q, want %q", got, stopErr)
	}
}

type fakeContainerForOrchestrator struct {
	id          string
	stopCalled  bool
	stopError   error
	dead        uint32
	aliveChecks uint32
}

func (f *fakeContainerForOrchestrator) ID() string {
	return f.id
}

func (f *fakeContainerForOrchestrator) Alive() (bool, error) {
	atomic.AddUint32(&f.aliveChecks, 1)
	return atomic.LoadUint32(&f.dead) == 0, nil
}

func (f *fakeContainerForOrchestrator) Stop() error {
	f.stopCalled = true
	return f.stopError
}

type fakeContainerStarter struct {
	mu              sync.Mutex
	startCalled     bool
	startCount      int
	startImage      string
	startDelay      time.Duration
	startStarted    chan<- struct{}
	startRelease    <-chan struct{}
	startOpts       sandbox.StartOptions
	container       sandbox.Container
	containers      []sandbox.Container
	err             error
	buildImageTag   string
	buildImageErr   error
	buildImageCount int
	buildImageRepo  string
}

func (f *fakeContainerStarter) BuildImage(ctx context.Context, repoPath string) (string, error) {
	f.buildImageCount++
	f.buildImageRepo = repoPath
	if f.buildImageErr != nil {
		return "", f.buildImageErr
	}
	if f.buildImageTag != "" {
		return f.buildImageTag, nil
	}
	return "sandman-custom:latest", nil
}

func (f *fakeContainerStarter) Start(ctx context.Context, image, repoPath string, opts sandbox.StartOptions) (sandbox.Container, error) {
	f.mu.Lock()
	f.startCalled = true
	f.startCount++

	startCount := f.startCount
	startDelay := f.startDelay
	startStarted := f.startStarted
	startRelease := f.startRelease
	startErr := f.err
	containers := append([]sandbox.Container(nil), f.containers...)
	container := f.container
	f.startImage = image
	f.startOpts = opts
	f.mu.Unlock()

	if startStarted != nil {
		startStarted <- struct{}{}
	}
	if startRelease != nil {
		select {
		case <-startRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if startDelay > 0 {
		select {
		case <-time.After(startDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if startErr != nil {
		return nil, startErr
	}
	if len(containers) >= startCount {
		return containers[startCount-1], nil
	}
	if container != nil {
		return container, nil
	}
	return &fakeContainerForOrchestrator{id: fmt.Sprintf("container-%d", startCount)}, nil
}

type fakeContainerRuntimeFactory struct {
	starter sandbox.ContainerStarter
}

func (f *fakeContainerRuntimeFactory) New(binary string) sandbox.ContainerStarter {
	return f.starter
}

func TestOrchestrator_ContainerMetadataDriftFailsBeforeBuild(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)

	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte("# sandman build-tools: go\n# sandman installed-agents: opencode\nFROM debian:bookworm-slim\n"), 0644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}

	starter := &fakeContainerStarter{}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "opencode",
		Sandbox:     "podman",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Command: "true"},
		},
	}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "podman"})
	if err == nil {
		t.Fatal("expected metadata drift error")
	}
	if !strings.Contains(err.Error(), "scaffold metadata drift") {
		t.Fatalf("expected drift error, got: %v", err)
	}
	if starter.buildImageCount != 0 {
		t.Fatalf("expected BuildImage not to run, got %d calls", starter.buildImageCount)
	}
}

func TestOrchestrator_ReviewAgentMissingFromImageFailsBeforeBuild(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "sm-orch-review-")
	t.Chdir(dir)

	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	dockerfile := "# sandman build-tools: generic\n# sandman installed-agents: opencode\nFROM debian:bookworm-slim\n"
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte(dockerfile), 0644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}

	starter := &fakeContainerStarter{}
	cfg := &config.Config{
		DefaultAgent:       "opencode",
		Agent:              "opencode",
		DefaultReviewAgent: "claude",
		Sandbox:            "podman",
		WorktreeDir:        ".sandman/worktrees",
		Git:                config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Command: "true"},
			"claude":   {Preset: "claude", Command: "true"},
		},
	}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: cfg}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Agent: cfg.EffectiveReviewAgent(), Review: true, Sandbox: "podman"})
	if err == nil || !strings.Contains(err.Error(), `agent "claude" is not installed in the sandbox image`) {
		t.Fatalf("expected missing review-agent preset error, got: %v", err)
	}
	if starter.buildImageCount != 0 || starter.startCalled {
		t.Fatalf("refused review built %d images and started=%v; want neither", starter.buildImageCount, starter.startCalled)
	}
}

func TestOrchestrator_MetadataFreeDockerfileSkipsDriftValidation(t *testing.T) {
	if _, err := sandbox.ResolveRuntime("podman"); err != nil {
		t.Skip("container runtime unavailable")
	}
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())

	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte("FROM debian:bookworm-slim\n"), 0644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}

	starter := &fakeContainerStarter{buildImageTag: "sandman-custom:latest"}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:       "opencode",
		Sandbox:     "podman",
		WorktreeDir: ".sandman/worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{
			"opencode": {Command: "true"},
		},
	}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Sandbox: "podman"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if starter.buildImageCount != 1 {
		t.Fatalf("expected BuildImage to run once, got %d calls", starter.buildImageCount)
	}
}

type trackingSandbox struct {
	fakeSandbox
	containerID string
	container   *fakeContainerForOrchestrator
}

type trackingSandboxFactory struct{}

func (f *trackingSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	sb := &trackingSandbox{}
	if container != nil {
		sb.containerID = container.ID()
		if fc, ok := container.(*fakeContainerForOrchestrator); ok {
			sb.container = fc
		}
	}
	return sb
}

type deadContainerRunnable struct {
	container *fakeContainerForOrchestrator
	result    AgentRunResult
}

func (r *deadContainerRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if r.container != nil {
		atomic.StoreUint32(&r.container.dead, 1)
	}
	return r.result
}

type aliveCheckingRunnable struct {
	container *fakeContainerForOrchestrator
	result    AgentRunResult
}

func (r *aliveCheckingRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	if !containerAlive(r.container) {
		return AgentRunResult{IssueNumber: r.result.IssueNumber, Status: "failure"}
	}
	return r.result
}

type recoveryRunnableFactory struct {
	mu               sync.Mutex
	containerByIssue map[int]string
	issue1           AgentRunResult
	issue2           AgentRunResult
}

func (f *recoveryRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	f.mu.Lock()
	defer f.mu.Unlock()
	ts, ok := sb.(*trackingSandbox)
	if ok {
		if f.containerByIssue == nil {
			f.containerByIssue = make(map[int]string)
		}
		f.containerByIssue[issue.Number] = ts.containerID
	}
	switch issue.Number {
	case 1:
		return &deadContainerRunnable{container: ts.container, result: f.issue1}
	case 2:
		return &aliveCheckingRunnable{container: ts.container, result: f.issue2}
	default:
		return &fakeRunnable{result: AgentRunResult{IssueNumber: issue.Number, Status: "failure"}}
	}
}

type trackingRunnableFactory struct {
	mu               sync.Mutex
	results          map[int]AgentRunResult
	runnables        map[int]Runnable
	containerByIssue map[int]string
}

func (f *trackingRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ts, ok := sb.(*trackingSandbox); ok {
		if f.containerByIssue == nil {
			f.containerByIssue = make(map[int]string)
		}
		f.containerByIssue[issue.Number] = ts.containerID
	}
	if r := f.runnables[issue.Number]; r != nil {
		return r
	}
	if res, ok := f.results[issue.Number]; ok {
		return &fakeRunnable{result: res}
	}
	return &fakeRunnable{result: AgentRunResult{IssueNumber: issue.Number, Status: "failure"}}
}

func TestRunBatch_PassesStartOptionsToContainerRuntime(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Ensure a .gitconfig exists so buildStartOptions includes it.
	gitconfigPath := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(gitconfigPath, []byte("[user]\n\tname = Test\n\temail = test@test.com\n"), 0644); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}

	// Ensure ~/.config/gh exists so buildStartOptions includes it.
	ghConfigDir := filepath.Join(home, ".config", "gh")
	if err := os.MkdirAll(ghConfigDir, 0755); err != nil {
		t.Fatalf("create gh config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ghConfigDir, "hosts.yml"), []byte("github.com:\n    user: test-user\n    oauth_token: test-token\n"), 0600); err != nil {
		t.Fatalf("write gh hosts.yml: %v", err)
	}

	// Ensure ~/.config/git exists so buildStartOptions includes the XDG git config dir.
	gitConfigDir := filepath.Join(home, ".config", "git")
	if err := os.MkdirAll(gitConfigDir, 0755); err != nil {
		t.Fatalf("create git config dir: %v", err)
	}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true", ConfigDirs: []string{"~/.config/test"}, ConfigFiles: []string{"~/.config/test.json"}}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithContainerRuntimeFactory(factory),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker"})

	if !starter.startCalled {
		t.Fatal("expected container starter to be called")
	}
	if starter.startOpts.GitConfigPath != "" {
		t.Errorf("expected GitConfigPath to be moved into ConfigMounts, got %q", starter.startOpts.GitConfigPath)
	}
	if len(starter.startOpts.AgentConfigDirs) != 3 {
		t.Errorf("expected 3 agent config dirs (preset + gh + xdg git), got %d", len(starter.startOpts.AgentConfigDirs))
	}
	if len(starter.startOpts.AgentConfigFiles) != 1 {
		t.Errorf("expected 1 agent config file, got %d", len(starter.startOpts.AgentConfigFiles))
	}
	if starter.startOpts.UserID == "" {
		t.Error("expected UserID to be set")
	}
	if starter.startImage != "sandman-custom:latest" {
		t.Errorf(`expected image "sandman-custom:latest", got %q`, starter.startImage)
	}
	if starter.buildImageCount != 1 {
		t.Errorf("expected BuildImage to be called once, got %d", starter.buildImageCount)
	}
	if len(starter.startOpts.ConfigMounts) == 0 {
		t.Error("expected ConfigMounts to be populated when agent configs exist")
	}
	for _, mount := range starter.startOpts.ConfigMounts {
		if mount.Source == "" {
			t.Error("expected non-empty Source in ConfigMount")
		}
		if mount.Target == "" {
			t.Error("expected non-empty Target in ConfigMount")
		}
		if !filepath.IsAbs(mount.Source) {
			t.Errorf("expected absolute Source path, got %q", mount.Source)
		}
	}
	seenTargets := map[string]bool{}
	for _, mount := range starter.startOpts.ConfigMounts {
		seenTargets[mount.Target] = true
	}
	for _, target := range []string{"/.gitconfig", "/.config/gh", "/.config/git"} {
		if !seenTargets[target] {
			t.Errorf("expected ConfigMount target %q, got %v", target, seenTargets)
		}
	}
}

func TestRunBatch_ReusesIdleContainerWithinBatchAndStopsItAtEnd(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	first := &fakeContainerForOrchestrator{id: "container-1"}
	second := &fakeContainerForOrchestrator{id: "container-2"}
	starter := &fakeContainerStarter{containers: []sandbox.Container{first, second}}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &trackingRunnableFactory{results: map[int]AgentRunResult{
		1: {IssueNumber: 1, Status: "success"},
		2: {IssueNumber: 2, Status: "success"},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 1, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 1 {
		t.Fatalf("expected 1 container to start, got %d", starter.startCount)
	}
	if got := runnables.containerByIssue[1]; got == "" {
		t.Fatal("expected first run to receive a container")
	}
	if runnables.containerByIssue[1] != runnables.containerByIssue[2] {
		t.Fatalf("expected both runs to reuse the same container, got %q and %q", runnables.containerByIssue[1], runnables.containerByIssue[2])
	}
	if !first.stopCalled {
		t.Fatal("expected pooled container to stop when the batch finishes")
	}
}

func TestRunBatch_ReplacesDeadContainerBeforeNextRun(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	first := &fakeContainerForOrchestrator{id: "container-1"}
	second := &fakeContainerForOrchestrator{id: "container-2"}
	starter := &fakeContainerStarter{containers: []sandbox.Container{first, second}}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &recoveryRunnableFactory{
		issue1: AgentRunResult{IssueNumber: 1, Status: "success"},
		issue2: AgentRunResult{IssueNumber: 2, Status: "success"},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 1, ContainerCapacity: 1, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if atomic.LoadUint32(&first.dead) == 0 {
		t.Fatal("expected the first container to be marked dead")
	}
	if containerAlive(first) {
		t.Fatal("expected the first container live check to fail")
	}
	if atomic.LoadUint32(&first.aliveChecks) == 0 {
		t.Fatal("expected the pool to probe the first container")
	}
	if runnables.containerByIssue[2] == "" {
		t.Fatal("expected issue 2 to run")
	}
	if runnables.containerByIssue[1] == "" {
		t.Fatal("expected issue 1 to run")
	}
}

func TestRunBatch_MaxContainersAutoDoesNotOverprovisionWhileContainerStarts(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	first := &fakeContainerForOrchestrator{id: "container-1"}
	second := &fakeContainerForOrchestrator{id: "container-2"}
	// Keep the first container start in flight long enough for a second Acquire call.
	starter := &fakeContainerStarter{startDelay: 200 * time.Millisecond, containers: []sandbox.Container{first, second}}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &trackingRunnableFactory{results: map[int]AgentRunResult{
		1: {IssueNumber: 1, Status: "success"},
		2: {IssueNumber: 2, Status: "success"},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 2, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 1 {
		t.Fatalf("expected auto mode to start 1 container, got %d", starter.startCount)
	}
	if runnables.containerByIssue[1] != runnables.containerByIssue[2] {
		t.Fatalf("expected concurrent runs to share the same started container, got %q and %q", runnables.containerByIssue[1], runnables.containerByIssue[2])
	}
}

func TestRunBatch_PrefersLeastLoadedContainerWhenReusingIdleCapacity(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three", State: "closed"},
			4: {Number: 4, Title: "Four"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
			"4-four":  {Number: 4, State: "closed", Merged: true, HeadRefName: "4-four", BaseRefName: "main", Body: "Closes #4"},
		},
	}
	starter := &fakeContainerStarter{containers: []sandbox.Container{
		&fakeContainerForOrchestrator{id: "container-1"},
		&fakeContainerForOrchestrator{id: "container-2"},
	}}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	release1 := make(chan struct{})
	release2 := make(chan struct{})
	release3 := make(chan struct{})
	release4 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})
	started3 := make(chan struct{})
	started4 := make(chan struct{})
	finished2 := make(chan struct{})
	finished3 := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release1},
		2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, finished: finished2, release: release2},
		3: &controlledRunnable{result: AgentRunResult{IssueNumber: 3, Status: "success"}, started: started3, finished: finished3, release: release3},
		4: &controlledRunnable{result: AgentRunResult{IssueNumber: 4, Status: "success"}, started: started4, release: release4},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{
			Issues:               []int{1, 2, 3, 4},
			Dependencies:         map[int][]int{4: {3}},
			Sandbox:              "docker",
			Parallel:             4,
			ContainerCapacity:    2,
			ContainerCapacitySet: true,
			MaxContainers:        2,
			MaxContainersSet:     true,
		})
		errCh <- err
	}()

	waitForSignal(t, started1, "expected issue 1 to start")
	waitForSignal(t, started2, "expected issue 2 to start")
	waitForSignal(t, started3, "expected issue 3 to start")
	assertNoSignal(t, started4, "issue 4 should wait for issue 3 to finish")

	close(release2)
	waitForSignal(t, finished2, "expected issue 2 to finish")
	assertNoSignal(t, started4, "issue 4 should still be blocked by issue 3")

	close(release3)
	waitForSignal(t, finished3, "expected issue 3 to finish")
	waitForSignal(t, started4, "expected issue 4 to start after issue 3 finishes")

	if runnables.containerByIssue[4] != runnables.containerByIssue[1] && runnables.containerByIssue[4] != runnables.containerByIssue[2] && runnables.containerByIssue[4] != runnables.containerByIssue[3] {
		t.Fatalf("expected issue 4 to reuse an existing container, got %q", runnables.containerByIssue[4])
	}

	close(release1)
	close(release4)
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunBatch_QueuesEligibleRunsWhenAllContainerSlotsAreOccupied(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	release1 := make(chan struct{})
	release2 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release1},
		2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, release: release2},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 2, ContainerCapacity: 1, ContainerCapacitySet: true, MaxContainers: 1, MaxContainersSet: true})
		errCh <- err
	}()

	select {
	case <-started1:
		assertNoSignal(t, started2, "expected issue 2 to stay queued while the only container slot is occupied")
	case <-started2:
		t.Fatal("expected issue 1 to start first when only one container slot is available")
	case <-time.After(250 * time.Millisecond):
		t.Fatal("expected one issue to start")
	}

	close(release1)
	waitForSignal(t, started2, "expected issue 2 to start after the container slot is released")
	close(release2)

	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunBatch_PreservesStartOrderWhenStartCapacityIsOne(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
			4: {Number: 4, Title: "Four"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
			"4-four":  {Number: 4, State: "closed", Merged: true, HeadRefName: "4-four", BaseRefName: "main", Body: "Closes #4"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	releases := map[int]chan struct{}{
		1: make(chan struct{}),
		2: make(chan struct{}),
		3: make(chan struct{}),
		4: make(chan struct{}),
	}
	started := map[int]chan struct{}{
		1: make(chan struct{}),
		2: make(chan struct{}),
		3: make(chan struct{}),
		4: make(chan struct{}),
	}
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started[1], release: releases[1]},
		2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started[2], release: releases[2]},
		3: &controlledRunnable{result: AgentRunResult{IssueNumber: 3, Status: "success"}, started: started[3], release: releases[3]},
		4: &controlledRunnable{result: AgentRunResult{IssueNumber: 4, Status: "success"}, started: started[4], release: releases[4]},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{
			Issues:               []int{1, 2, 3, 4},
			Sandbox:              "docker",
			Parallel:             4,
			ContainerCapacity:    1,
			ContainerCapacitySet: true,
			MaxContainers:        1,
			MaxContainersSet:     true,
		})
		errCh <- err
	}()

	// When effective start capacity is 1, the input order must be preserved.
	waitForSignal(t, started[1], "expected issue 1 to start first")
	assertNoSignal(t, started[2], "expected issue 2 to stay queued behind issue 1")
	assertNoSignal(t, started[3], "expected issue 3 to stay queued behind issue 1")
	assertNoSignal(t, started[4], "expected issue 4 to stay queued behind issue 1")

	close(releases[1])
	waitForSignal(t, started[2], "expected issue 2 to start after issue 1 releases the slot")
	assertNoSignal(t, started[3], "expected issue 3 to stay queued behind issue 2")
	assertNoSignal(t, started[4], "expected issue 4 to stay queued behind issue 2")

	close(releases[2])
	waitForSignal(t, started[3], "expected issue 3 to start after issue 2 releases the slot")
	assertNoSignal(t, started[4], "expected issue 4 to stay queued behind issue 3")

	close(releases[3])
	waitForSignal(t, started[4], "expected issue 4 to start after issue 3 releases the slot")
	close(releases[4])

	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunBatch_StartFailureWakesQueuedWaiters(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
		},
	}
	started := make(chan struct{}, 3)
	queued := make(chan struct{}, 3)
	release := make(chan struct{})
	var releaseOnce sync.Once
	starter := &fakeContainerStarter{startStarted: started, startRelease: release, err: errors.New("start failed")}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(&fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 1, Status: "success"}, {IssueNumber: 2, Status: "success"}, {IssueNumber: 3, Status: "success"}}}),
		WithSandboxFactory(&trackingSandboxFactory{}),
		WithRunSessionOpts(runSessionOptions{startWaiterQueued: func(bool) { queued <- struct{}{} }}),
	)

	errCh := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("batch did not stop after cleanup cancellation")
		}
	})
	go func() {
		defer close(finished)
		_, err := o.RunBatch(ctx, Request{Issues: []int{1, 2, 3}, Sandbox: "docker", Parallel: 3, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 1, MaxContainersSet: true})
		errCh <- err
	}()

	// Hold the first startup until the batch is active, then fail it. Every
	// subsequent startup proves another queued waiter was woken by the failure.
	waitForSignal(t, started, "expected first container startup")
	waitForSignal(t, queued, "expected a queued admission before the startup fails")
	releaseOnce.Do(func() { close(release) })
	waitForSignal(t, started, "expected second waiter to retry container startup")
	waitForSignal(t, started, "expected third waiter to retry container startup")
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected start failure to be returned")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected queued waiters to wake up after container start failure")
	}
}

func TestRunBatch_ContainerCapacityOneStartsOneContainerPerConcurrentRun(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	started1, started2 := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	runnables := &controlledRunnableFactory{runnables: map[int]Runnable{
		1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release},
		2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, release: release},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	errCh := make(chan error, 1)
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("batch did not stop after cleanup cancellation")
		}
	})
	go func() {
		defer close(finished)
		_, err := o.RunBatch(ctx, Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 2, ContainerCapacity: 1, ContainerCapacitySet: true})
		errCh <- err
	}()
	// Neither row can release its slot until both have started. The assertion
	// therefore tests concurrent capacity instead of a 50 ms scheduling window.
	waitForSignal(t, started1, "expected issue 1 to start concurrently")
	waitForSignal(t, started2, "expected issue 2 to start concurrently")
	releaseOnce.Do(func() { close(release) })
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// effectiveParallelCap(2, 1, 0) = 2 in auto mode, so the start gate
	// permits both issues through and the pool spawns one container per
	// concurrent run (capacity=1 means each container holds a single run).
	// See issue #1076.
	if starter.startCount != 2 {
		t.Fatalf("expected 2 containers to start (auto mode spawns one container per concurrent run), got %d", starter.startCount)
	}
}

type blockingContainerStarter struct {
	started chan struct{}
	release <-chan struct{}
	count   atomic.Int32
}

func (s *blockingContainerStarter) BuildImage(context.Context, string) (string, error) {
	return "test:latest", nil
}

func (s *blockingContainerStarter) Start(ctx context.Context, _ string, _ string, _ sandbox.StartOptions) (sandbox.Container, error) {
	id := s.count.Add(1)
	s.started <- struct{}{}
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &fakeContainerForOrchestrator{id: fmt.Sprintf("container-%d", id)}, nil
}

func TestContainerPool_CapacityOneStartsContainersConcurrently(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	starter := &blockingContainerStarter{
		started: make(chan struct{}, 4),
		release: release,
	}
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	pool := newContainerPool(starter, "img", ".", sandbox.StartOptions{}, 1, 0)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := pool.Acquire(t.Context())
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			lease.Release()
		}()
	}

	for i := 0; i < 4; i++ {
		select {
		case <-starter.started:
		case <-time.After(250 * time.Millisecond):
			t.Fatalf("container startups = %d, want 4 before any startup completes", starter.count.Load())
		}
	}
	releaseOnce.Do(func() { close(release) })
	wg.Wait()
}

func TestContainerPool_RespectsCapacityAndMaxUnderContention(t *testing.T) {
	starter := &fakeContainerStarter{startDelay: 5 * time.Millisecond}
	pool := newContainerPool(starter, "img", ".", sandbox.StartOptions{}, 3, 2)

	const (
		capacity     = 3
		maxContainer = 2
		acquirers    = 100
		holdFor      = 2 * time.Millisecond
	)

	var (
		observedMaxContainers atomic.Int32
		observedMaxActive     atomic.Int32
		violation             atomic.Value
	)
	violation.Store(false)

	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		for {
			select {
			case <-stopSampler:
				return
			default:
			}
			pool.mu.Lock()
			n := int32(len(pool.shared))
			if n > observedMaxContainers.Load() {
				observedMaxContainers.Store(n)
			}
			if n > int32(maxContainer) {
				violation.Store(true)
				t.Errorf("maxContainers=%d violated: pool has %d containers", maxContainer, n)
			}
			for _, entry := range pool.shared {
				if entry.active > int(capacity) {
					violation.Store(true)
					t.Errorf("capacity=%d violated: entry has active=%d", capacity, entry.active)
				}
				if entry.active > int(observedMaxActive.Load()) {
					observedMaxActive.Store(int32(entry.active))
				}
			}
			pool.mu.Unlock()
			runtime.Gosched()
		}
	}()

	var wg sync.WaitGroup
	wg.Add(acquirers)
	for i := 0; i < acquirers; i++ {
		go func() {
			defer wg.Done()
			lease, err := pool.Acquire(t.Context())
			if err != nil {
				t.Errorf("acquire failed: %v", err)
				return
			}
			time.Sleep(holdFor)
			lease.Release()
		}()
	}
	wg.Wait()

	close(stopSampler)
	<-samplerDone

	if violation.Load().(bool) {
		t.FailNow()
	}
	if got := observedMaxContainers.Load(); got > int32(maxContainer) {
		t.Fatalf("maxContainers=%d violated: sampler observed %d containers", maxContainer, got)
	}
	if got := observedMaxActive.Load(); got > int32(capacity) {
		t.Fatalf("capacity=%d violated: sampler observed active=%d", capacity, got)
	}
	if starter.startCount == 0 {
		t.Fatal("expected the pool to start at least one container")
	}
	if starter.startCount > maxContainer {
		t.Fatalf("pool started %d containers, expected at most %d", starter.startCount, maxContainer)
	}
}

func TestRunBatch_PreservesStartOrderWhenSkippedDependency(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Root", State: "closed"},
			100: {Number: 100, Title: "Dependent"},
			200: {Number: 200, Title: "Lone"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	releaseRoot := make(chan struct{})
	releaseLone := make(chan struct{})
	startedRoot := make(chan struct{})
	startedLone := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "blocked"}, started: make(chan struct{}), release: make(chan struct{})},
		200: &controlledRunnable{result: AgentRunResult{IssueNumber: 200, Status: "success"}, started: startedLone, release: releaseLone},
	}}
	runnables.runnables[42] = &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "failure"}, started: startedRoot, release: releaseRoot}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{
			Issues:               []int{42, 100, 200},
			Dependencies:         map[int][]int{100: {42}},
			Sandbox:              "docker",
			Parallel:             4,
			ContainerCapacity:    1,
			ContainerCapacitySet: true,
			MaxContainers:        1,
			MaxContainersSet:     true,
		})
		errCh <- err
	}()

	waitForSignal(t, startedRoot, "expected issue 42 to start")
	close(releaseRoot)
	waitForSignal(t, startedLone, "expected issue 200 to start after issue 100 was skipped due to dependency failure")
	close(releaseLone)

	if err := <-errCh; err == nil {
		t.Fatal("expected batch to surface the failure from issue 42")
	}
}

func TestRunBatch_PreservesStartOrderWhenSkippedDependentHasHigherTurn(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Root", State: "closed"},
			200: {Number: 200, Title: "Independent"},
			100: {Number: 100, Title: "Dependent"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	releaseRoot := make(chan struct{})
	releaseIndependent := make(chan struct{})
	startedRoot := make(chan struct{})
	startedIndependent := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		200: &controlledRunnable{result: AgentRunResult{IssueNumber: 200, Status: "success"}, started: startedIndependent, release: releaseIndependent},
		100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "blocked"}, started: make(chan struct{}), release: make(chan struct{})},
	}}
	runnables.runnables[42] = &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "failure"}, started: startedRoot, release: releaseRoot}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{
			Issues:               []int{42, 200, 100},
			Dependencies:         map[int][]int{100: {42}},
			Sandbox:              "docker",
			Parallel:             4,
			ContainerCapacity:    1,
			ContainerCapacitySet: true,
			MaxContainers:        1,
			MaxContainersSet:     true,
		})
		errCh <- err
	}()

	waitForSignal(t, startedRoot, "expected issue 42 to start")
	close(releaseRoot)
	waitForSignal(t, startedIndependent, "expected issue 200 to be served before the skipped dependent 100 jumps the queue")
	close(releaseIndependent)

	if err := <-errCh; err == nil {
		t.Fatal("expected batch to surface the failure from issue 42")
	}
}

func TestRunBatch_PreservesStartOrderWhenOutOfOrderSkips(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Root", State: "closed"},
			300: {Number: 300, Title: "Skipped high turn", State: "closed"},
			200: {Number: 200, Title: "Skipped low turn", State: "closed"},
			400: {Number: 400, Title: "Independent"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	releaseRoot := make(chan struct{})
	releaseIndependent := make(chan struct{})
	startedRoot := make(chan struct{})
	startedIndependent := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		300: &controlledRunnable{result: AgentRunResult{IssueNumber: 300, Status: "blocked"}, started: make(chan struct{}), release: make(chan struct{})},
		200: &controlledRunnable{result: AgentRunResult{IssueNumber: 200, Status: "blocked"}, started: make(chan struct{}), release: make(chan struct{})},
		400: &controlledRunnable{result: AgentRunResult{IssueNumber: 400, Status: "success"}, started: startedIndependent, release: releaseIndependent},
	}}
	runnables.runnables[42] = &controlledRunnable{result: AgentRunResult{IssueNumber: 42, Status: "failure"}, started: startedRoot, release: releaseRoot}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{
			Issues:               []int{42, 300, 200, 400},
			Dependencies:         map[int][]int{300: {42}, 200: {42}},
			Sandbox:              "docker",
			Parallel:             4,
			ContainerCapacity:    1,
			ContainerCapacitySet: true,
			MaxContainers:        1,
			MaxContainersSet:     true,
		})
		errCh <- err
	}()

	waitForSignal(t, startedRoot, "expected issue 42 to start")
	close(releaseRoot)
	waitForSignal(t, startedIndependent, "expected issue 400 to be served even when skipped dependents return out of turn order")
	close(releaseIndependent)

	if err := <-errCh; err == nil {
		t.Fatal("expected batch to surface the failure from issue 42")
	}
}

func TestRunBatch_MaxContainersLimitRestrictsSharedContainerConcurrency(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	release1 := make(chan struct{})
	release2 := make(chan struct{})
	release3 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})
	started3 := make(chan struct{})
	runnables := &trackingRunnableFactory{runnables: map[int]Runnable{
		1: &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}, started: started1, release: release1},
		2: &controlledRunnable{result: AgentRunResult{IssueNumber: 2, Status: "success"}, started: started2, release: release2},
		3: &controlledRunnable{result: AgentRunResult{IssueNumber: 3, Status: "success"}, started: started3, release: release3},
	}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&trackingSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3}, Sandbox: "docker", Parallel: 3, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 1, MaxContainersSet: true})
		errCh <- err
	}()

	started := map[int]chan struct{}{1: started1, 2: started2, 3: started3}
	released := map[int]chan struct{}{1: release1, 2: release2, 3: release3}
	startedIssues := make([]int, 0, 2)
	for len(startedIssues) < 2 {
		select {
		case <-started1:
			if !containsInt(startedIssues, 1) {
				startedIssues = append(startedIssues, 1)
			}
		case <-started2:
			if !containsInt(startedIssues, 2) {
				startedIssues = append(startedIssues, 2)
			}
		case <-started3:
			if !containsInt(startedIssues, 3) {
				startedIssues = append(startedIssues, 3)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("expected two issues to start")
		}
	}

	queuedIssue := 0
	for _, issue := range []int{1, 2, 3} {
		if !containsInt(startedIssues, issue) {
			queuedIssue = issue
			break
		}
	}
	assertNoSignal(t, started[queuedIssue], "expected the third issue to stay queued while both container slots are occupied")

	close(released[startedIssues[0]])
	waitForSignal(t, started[queuedIssue], "expected the queued issue to start after a container slot is released")

	for _, issue := range []int{1, 2, 3} {
		if issue != startedIssues[0] {
			close(released[issue])
		}
	}
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunBatch_MaxContainersAutoSpawnsContainersForCapacity(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
			4: {Number: 4, Title: "Four"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
			"4-four":  {Number: 4, State: "closed", Merged: true, HeadRefName: "4-four", BaseRefName: "main", Body: "Closes #4"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{{IssueNumber: 1, Status: "success"}, {IssueNumber: 2, Status: "success"}, {IssueNumber: 3, Status: "success"}, {IssueNumber: 4, Status: "success"}},
		delays:  []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Sandbox: "docker", Parallel: 4, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// effectiveParallelCap(4, 2, 0) = 4 in auto mode, so the start gate lets
	// all 4 issues through. With capacity=2 per container, the pool spawns
	// 4/2 = 2 concurrent containers. See issue #1076.
	if starter.startCount != 2 {
		t.Fatalf("expected 2 containers to start (auto mode with effectiveParallel=4 and capacity=2 spawns 2 containers), got %d", starter.startCount)
	}
}

func TestRunBatch_UsesConfigContainerSettingsWhenRequestUnset(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
		},
		PRs: map[string]*github.PR{
			"1-one": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{{IssueNumber: 1, Status: "success"}, {IssueNumber: 2, Status: "success"}},
		delays:  []time.Duration{50 * time.Millisecond, 50 * time.Millisecond},
	}
	store := &fakeConfigStore{config: &config.Config{Agent: "test-agent", ContainerCapacity: 1, MaxContainers: 0, Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2}, Sandbox: "docker", Parallel: 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 2 {
		t.Fatalf("expected config container_capacity=1 to start 2 containers in auto mode (effectiveParallel=parallel=2, one container per run), got %d", starter.startCount)
	}
}

func TestEffectiveParallel_AutoContainerMode(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Chdir(dir)
	initGitRepo(t, dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
		},
		PRs: map[string]*github.PR{
			"1-a": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-a", BaseRefName: "main", Body: "Closes #1"},
			"2-b": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-b", BaseRefName: "main", Body: "Closes #2"},
			"3-c": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-c", BaseRefName: "main", Body: "Closes #3"},
			"4-d": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-d", BaseRefName: "main", Body: "Closes #4"},
		},
	}

	factory := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
		},
		delays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: &fakeContainerStarter{}}),
		WithRunnableFactory(factory),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Sandbox: "docker", Parallel: 4, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if factory.max > 4 {
		t.Errorf("expected max concurrent runs <= 4 (parallel=4 in auto mode, container pool manages capacity), got %d", factory.max)
	}
}

func TestEffectiveParallel_ExplicitMaxContainers(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Chdir(dir)
	initGitRepo(t, dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
		},
		PRs: map[string]*github.PR{
			"1-a": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-a", BaseRefName: "main", Body: "Closes #1"},
			"2-b": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-b", BaseRefName: "main", Body: "Closes #2"},
			"3-c": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-c", BaseRefName: "main", Body: "Closes #3"},
			"4-d": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-d", BaseRefName: "main", Body: "Closes #4"},
		},
	}

	factory := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
		},
		delays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: &fakeContainerStarter{}}),
		WithRunnableFactory(factory),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Sandbox: "docker", Parallel: 4, ContainerCapacity: 2, ContainerCapacitySet: true, MaxContainers: 2, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if factory.max > 4 {
		t.Errorf("expected max concurrent runs <= 4 (totalSlots = 2*2), got %d", factory.max)
	}
}

func TestEffectiveParallel_UnlimitedParallel(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Chdir(dir)
	initGitRepo(t, dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
		},
		PRs: map[string]*github.PR{
			"1-a": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-a", BaseRefName: "main", Body: "Closes #1"},
			"2-b": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-b", BaseRefName: "main", Body: "Closes #2"},
			"3-c": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-c", BaseRefName: "main", Body: "Closes #3"},
			"4-d": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-d", BaseRefName: "main", Body: "Closes #4"},
		},
	}

	release := make(chan struct{})
	started := make([]chan struct{}, 4)
	runnables := make(map[int]Runnable, 4)
	for i := 1; i <= 4; i++ {
		started[i-1] = make(chan struct{})
		runnables[i] = &controlledRunnable{
			result:  AgentRunResult{IssueNumber: i, Status: "success"},
			started: started[i-1],
			release: release,
		}
	}
	factory := &controlledRunnableFactory{runnables: runnables}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: &fakeContainerStarter{}}),
		WithRunnableFactory(factory),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Sandbox: "docker", Parallel: 0, ContainerCapacity: 4, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
		errCh <- err
	}()

	for i, ch := range started {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for run %d to start", i+1)
		}
	}

	if len(factory.created) != 4 {
		t.Fatalf("expected 4 created runnables (parallel=0 means unlimited), got %d", len(factory.created))
	}

	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEffectiveParallel_NoRegressionWhenParallelEqualsCapacity(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Chdir(dir)
	initGitRepo(t, dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "A"},
			2: {Number: 2, Title: "B"},
			3: {Number: 3, Title: "C"},
			4: {Number: 4, Title: "D"},
		},
		PRs: map[string]*github.PR{
			"1-a": {Number: 1, State: "closed", Merged: true, HeadRefName: "1-a", BaseRefName: "main", Body: "Closes #1"},
			"2-b": {Number: 2, State: "closed", Merged: true, HeadRefName: "2-b", BaseRefName: "main", Body: "Closes #2"},
			"3-c": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-c", BaseRefName: "main", Body: "Closes #3"},
			"4-d": {Number: 4, State: "closed", Merged: true, HeadRefName: "4-d", BaseRefName: "main", Body: "Closes #4"},
		},
	}

	factory := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
		},
		delays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: &fakeContainerStarter{}}),
		WithRunnableFactory(factory),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4}, Sandbox: "docker", Parallel: 4, ContainerCapacity: 4, ContainerCapacitySet: true, MaxContainers: 0, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if factory.max > 4 {
		t.Errorf("expected max concurrent runs <= 4 (parallel equals capacity, no cap needed), got %d", factory.max)
	}
}

func TestRunBatch_ContainerCapacityZeroInConfigMeansUnlimited(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
			4: {Number: 4, Title: "Four"},
			5: {Number: 5, Title: "Five"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
			"4-four":  {Number: 4, State: "closed", Merged: true, HeadRefName: "4-four", BaseRefName: "main", Body: "Closes #4"},
			"5-five":  {Number: 5, State: "closed", Merged: true, HeadRefName: "5-five", BaseRefName: "main", Body: "Closes #5"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
			{IssueNumber: 5, Status: "success"},
		},
		delays: []time.Duration{
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
		},
	}
	store := &fakeConfigStore{config: &config.Config{Agent: "test-agent", ContainerCapacity: 0, MaxContainers: 0, Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4, 5}, Sandbox: "docker", Parallel: 5})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 1 {
		t.Fatalf("expected config container_capacity=0 to mean unlimited and start 1 container, got %d", starter.startCount)
	}
}

func TestRunBatch_ContainerCapacityZeroRequestMeansUnlimited(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1: {Number: 1, Title: "One"},
			2: {Number: 2, Title: "Two"},
			3: {Number: 3, Title: "Three"},
			4: {Number: 4, Title: "Four"},
			5: {Number: 5, Title: "Five"},
		},
		PRs: map[string]*github.PR{
			"1-one":   {Number: 1, State: "closed", Merged: true, HeadRefName: "1-one", BaseRefName: "main", Body: "Closes #1"},
			"2-two":   {Number: 2, State: "closed", Merged: true, HeadRefName: "2-two", BaseRefName: "main", Body: "Closes #2"},
			"3-three": {Number: 3, State: "closed", Merged: true, HeadRefName: "3-three", BaseRefName: "main", Body: "Closes #3"},
			"4-four":  {Number: 4, State: "closed", Merged: true, HeadRefName: "4-four", BaseRefName: "main", Body: "Closes #4"},
			"5-five":  {Number: 5, State: "closed", Merged: true, HeadRefName: "5-five", BaseRefName: "main", Body: "Closes #5"},
		},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 1, Status: "success"},
			{IssueNumber: 2, Status: "success"},
			{IssueNumber: 3, Status: "success"},
			{IssueNumber: 4, Status: "success"},
			{IssueNumber: 5, Status: "success"},
		},
		delays: []time.Duration{
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
			50 * time.Millisecond,
		},
	}
	store := &fakeConfigStore{config: &config.Config{Agent: "test-agent", ContainerCapacity: 2, MaxContainers: 0, Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{1, 2, 3, 4, 5}, Sandbox: "docker", Parallel: 5, ContainerCapacity: 0, ContainerCapacitySet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 1 {
		t.Fatalf("expected request container_capacity=0 to mean unlimited and start 1 container, got %d", starter.startCount)
	}
}

func TestRunBatch_WorktreeSandboxIgnoresContainerSettings(t *testing.T) {
	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	runnables := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithRunnableFactory(runnables),
		WithSandboxFactory(&freshSandboxFactory{}),
	)

	// Worktree mode should ignore container-only settings, even when those values
	// would be invalid for a container-backed batch.
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "worktree", ContainerCapacity: 0, ContainerCapacitySet: true, MaxContainers: -1, MaxContainersSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if starter.startCount != 0 {
		t.Fatalf("expected no containers to start in worktree mode, got %d", starter.startCount)
	}
}

func TestResolveSandboxExecutionPolicy_WorktreeModeDoesNotBuildContainerImage(t *testing.T) {
	starter := &fakeContainerStarter{}
	factory := &fakeContainerRuntimeFactory{starter: starter}
	o := &Orchestrator{containerRuntimeFactory: factory}

	policy, err := o.resolveSandboxExecutionPolicy(context.Background(), &config.Config{DefaultAgent: "test-agent", Agent: "test-agent", BuildTools: "generic"}, config.Agent{Command: "true"}, Request{}, "worktree")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if policy == nil {
		t.Fatal("expected policy")
	}
	if policy.mode != "worktree" {
		t.Fatalf("expected worktree mode, got %q", policy.mode)
	}
	if policy.containerAlloc != nil {
		t.Fatal("expected no container allocator in worktree mode")
	}
	if starter.buildImageCount != 0 {
		t.Fatalf("expected no container image build in worktree mode, got %d", starter.buildImageCount)
	}
}

func TestRunBatch_UsesNonInteractiveRunPath(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}

	factory := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 42, Status: "success"},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(factory.created) != 1 {
		t.Fatalf("expected 1 runnable, got %d", len(factory.created))
	}
	// The run succeeded through the normal execution path.
	if factory.results[0].IssueNumber != 42 {
		t.Errorf("expected issue 42, got %d", factory.results[0].IssueNumber)
	}
}

func TestRunBatch_RejectsKeychainAuthAgent(t *testing.T) {
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"opencode": {Name: "opencode", Command: "opencode", KeychainAuth: true}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error for keychain auth agent")
	}
	if !strings.Contains(err.Error(), "keychain") {
		t.Errorf("expected error to mention keychain, got: %v", err)
	}
}

func TestRunBatch_DefaultSandbox_ResolvesToPodman(t *testing.T) {
	dir := t.TempDir()
	podmanPath := filepath.Join(dir, "podman")
	if err := os.WriteFile(podmanPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write podman: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithContainerRuntimeFactory(factory),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})

	if !starter.startCalled {
		t.Fatal("expected container starter to be called with podman")
	}
}

func TestRunBatch_PodmanMissingFallsBackToDocker(t *testing.T) {
	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithContainerRuntimeFactory(factory),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})

	if !starter.startCalled {
		t.Fatal("expected container starter to be called with docker")
	}
}

func TestRunBatch_NeitherRuntimeAvailable_ReturnsError(t *testing.T) {
	t.Setenv("PATH", "")

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected error when no container runtime is available")
	}
	if !strings.Contains(err.Error(), "podman") || !strings.Contains(err.Error(), "docker") {
		t.Errorf("expected error to mention podman and docker, got: %v", err)
	}
}

func TestRunBatch_SharedContainer_ReturnsErrorWhenDockerUnavailable(t *testing.T) {
	t.Setenv("PATH", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker"})
	if err == nil {
		t.Fatal("expected error when docker is unavailable")
	}
}

func TestRunBatch_ReturnsErrorWhenBuildImageFails(t *testing.T) {
	if _, err := sandbox.ResolveRuntime("podman"); err != nil {
		t.Skip("podman unavailable")
	}
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	starter := &fakeContainerStarter{buildImageErr: errors.New("build failed")}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithContainerRuntimeFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "podman"})
	if err == nil {
		t.Fatal("expected error when build image fails")
	}
	if !strings.Contains(err.Error(), "build container image") {
		t.Errorf("expected error to mention build container image, got: %v", err)
	}
	if starter.buildImageCount != 1 {
		t.Errorf("expected BuildImage to be called once, got %d", starter.buildImageCount)
	}
}

func TestBuildStartOptions_IncludesSharedSkillsDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	agentCfg := config.BuiltInAgentPresets["opencode"].Agent("opencode")
	opts, err := buildStartOptions(agentCfg, lookupEnvFrom(nil))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}

	want := filepath.Join(home, ".agents")
	for _, dir := range opts.AgentConfigDirs {
		if dir == want {
			return
		}
	}
	t.Fatalf("expected shared skills dir %q in agent config dirs, got %v", want, opts.AgentConfigDirs)
}

func TestRunBatch_UsesDotGitconfigIdentityOverRepoLocalConfig(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n\tname = Alice\n\temail = alice@example.com\n"), 0644); err != nil {
		t.Fatalf("write .gitconfig: %v", err)
	}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	store := &fakeConfigStore{
		config: &config.Config{
			DefaultAgent: "test-agent",
			Agent:        "test-agent",
			Sandbox:      "worktree",
			WorktreeDir:  ".sandman/worktrees",
			Git: config.GitConfig{
				BaseBranch: "main",
			},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "touch test-file.txt && git add test-file.txt && git commit -m \"test commit\""},
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil)
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	worktreePath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree to be auto-cleaned on success, worktree still exists: %v", err)
	}
	// Branch remains after worktree auto-clean; verify commit author via branch from main repo.
	assertGitCommitAuthorOnBranch(t, dir, "42-fix-bug", "Alice <alice@example.com>")
}

func TestRunBatch_UsesXDGGitIdentityWhenDotGitconfigLacksIdentity(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\teditor = true\n"), 0644); err != nil {
		t.Fatalf("write .gitconfig: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0755); err != nil {
		t.Fatalf("mkdir xdg git dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[user]\n\tname = XDG User\n\temail = xdg@example.com\n"), 0644); err != nil {
		t.Fatalf("write xdg git config: %v", err)
	}

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	store := &fakeConfigStore{
		config: &config.Config{
			DefaultAgent: "test-agent",
			Agent:        "test-agent",
			Sandbox:      "worktree",
			WorktreeDir:  ".sandman/worktrees",
			Git: config.GitConfig{
				BaseBranch: "main",
			},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "touch test-file.txt && git add test-file.txt && git commit -m \"test commit\""},
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil)
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	worktreePath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree to be auto-cleaned on success, worktree still exists: %v", err)
	}
	assertGitCommitAuthorOnBranch(t, dir, "42-fix-bug", "XDG User <xdg@example.com>")
}

func TestRunBatch_FallsBackToRepoLocalGitIdentity(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	store := &fakeConfigStore{
		config: &config.Config{
			DefaultAgent: "test-agent",
			Agent:        "test-agent",
			Sandbox:      "worktree",
			WorktreeDir:  ".sandman/worktrees",
			Git: config.GitConfig{
				BaseBranch: "main",
			},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "touch test-file.txt && git add test-file.txt && git commit -m \"test commit\""},
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, store, nil)
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	worktreePath := filepath.Join(dir, ".sandman", "worktrees", "42-fix-bug")
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree to be auto-cleaned on success, worktree still exists: %v", err)
	}
	assertGitCommitAuthorOnBranch(t, dir, "42-fix-bug", "Test <test@test.com>")
}

func TestRunBatch_FailsWhenNoGitIdentityResolved(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if out, err := exec.Command("git", "config", "--unset", "user.name").CombinedOutput(); err != nil {
		t.Fatalf("unset repo user.name: %v: %s", err, out)
	}
	if out, err := exec.Command("git", "config", "--unset", "user.email").CombinedOutput(); err != nil {
		t.Fatalf("unset repo user.email: %v: %s", err, out)
	}

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
	}
	store := &fakeConfigStore{
		config: &config.Config{
			DefaultAgent: "test-agent",
			Agent:        "test-agent",
			Sandbox:      "worktree",
			WorktreeDir:  ".sandman/worktrees",
			Git: config.GitConfig{
				BaseBranch: "main",
			},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "touch test-file.txt && git add test-file.txt && git commit -m \"test commit\""},
			},
		},
	}

	var errBuf bytes.Buffer
	o := NewOrchestrator(client, &noopRenderer{}, store, nil,
		WithErrorLog(&errBuf),
	)
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err == nil {
		t.Fatal("expected git identity resolution error")
	}
	if !strings.Contains(errBuf.String(), "resolve git identity") {
		t.Fatalf("expected git identity resolution error in stderr, got err=%v stderr=%q", err, errBuf.String())
	}
}

func assertGitCommitAuthor(t *testing.T, worktreePath, want string) {
	t.Helper()
	cmd := exec.Command("git", "log", "--format=%an <%ae>", "-1")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git log author: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("commit author: got %q, want %q", got, want)
	}
}

func assertGitCommitAuthorOnBranch(t *testing.T, repoPath, branch, want string) {
	t.Helper()
	cmd := exec.Command("git", "log", "--format=%an <%ae>", "-1", branch)
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git log author on branch %s: %v", branch, err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("commit author on branch %s: got %q, want %q", branch, got, want)
	}
}

func assertLocalGitIdentity(t *testing.T, worktreePath, wantName, wantEmail string) {
	t.Helper()
	cmd := exec.Command("git", "config", "--local", "user.name")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git config --local user.name: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != wantName {
		t.Fatalf("local user.name: got %q, want %q", got, wantName)
	}

	cmd = exec.Command("git", "config", "--local", "user.email")
	cmd.Dir = worktreePath
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("git config --local user.email: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != wantEmail {
		t.Fatalf("local user.email: got %q, want %q", got, wantEmail)
	}
}

func TestRunBatch_ContainerCapacityOneReturnsErrorWhenDockerUnavailable(t *testing.T) {
	t.Setenv("PATH", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker", ContainerCapacity: 1, ContainerCapacitySet: true})
	if err == nil {
		t.Fatal("expected error when docker is unavailable")
	}
}

func TestSlugify(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"Fix bug", "fix-bug"},
		{"Hello World 123", "hello-world-123"},
		{"  Special!@#Chars  ", "specialchars"},
		{"Already-slugified", "already-slugified"},
		{"UPPERCASE", "uppercase"},
		{"", ""},
	}
	for _, tt := range tests {
		got := Slugify(tt.input)
		if got != tt.want {
			t.Errorf("Slugify(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestBranchName(t *testing.T) {
	tests := []struct {
		number       int
		title        string
		sourceBranch string
		want         string
	}{
		{42, "Fix bug", "", "42-fix-bug"},
		{42, "Fix bug", "main", "42-fix-bug"},
		{1, "Hello World", "", "1-hello-world"},
		{100, "UPPERCASE title", "main", "100-uppercase-title"},
		{955, "Conventional PR gate", "feat/release-pipeline-2026q3", "955-conventional-pr-gate"},
		{42, "Cut from feature branch", "feature-x", "42-cut-from-feature-branch"},
	}
	for _, tt := range tests {
		got := BranchName(tt.number, tt.title, tt.sourceBranch)
		if got != tt.want {
			t.Errorf("BranchName(%d, %q, %q) = %q, want %q", tt.number, tt.title, tt.sourceBranch, got, tt.want)
		}
	}
}

func TestClearIssueArtifacts_RemovesWorktree(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	worktreeDir := filepath.Join(".sandman", "worktrees")

	cmd := exec.Command("git", "worktree", "add", "-b", branch, filepath.Join(worktreeDir, branch), "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create worktree: %v: %s", err, out)
	}

	wtPath := filepath.Join(worktreeDir, branch)
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("worktree should exist: %v", err)
	}

	batchID := "test-batch-42"
	batchPath := filepath.Join(".sandman", "batches", batchID)
	runID := runIDFor(42)
	logPath := filepath.Join(batchPath, "runs", runID, "run.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("test log"), 0644); err != nil {
		t.Fatalf("write log: %v", err)
	}

	batchesIndexPath := filepath.Join(".sandman", "batches", "index.json")
	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{{
		ID:     batchID,
		Path:   batchPath,
		Kind:   batchindex.KindIssue,
		Status: batchindex.StatusActive,
		Issues: []int{42},
	}}}
	if err := idx.Save(batchesIndexPath); err != nil {
		t.Fatalf("save batches index: %v", err)
	}

	el := &spyEventLog{
		events: []events.Event{
			{Type: "run.started", RunID: runID, Issue: 42, IssueRef: issueRef(42)},
			{Type: "run.finished", RunID: runID, Issue: 42, IssueRef: issueRef(42)},
		},
	}

	ClearIssueArtifacts(42, branch, worktreeDir, el, io.Discard, "main", nil, batchesIndexPath, ".")

	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Errorf("expected worktree to be removed, got %v", err)
	}

	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		t.Errorf("expected log to be preserved, got %v", err)
	}

	revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
	if out, err := revCmd.CombinedOutput(); err == nil {
		t.Errorf("expected branch to be removed, rev-parse succeeded: %s", out)
	}

	events, err := el.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	found42 := false
	for _, e := range events {
		if e.Issue == 42 || (e.IssueRef != nil && *e.IssueRef == 42) {
			found42 = true
		}
	}
	if !found42 {
		t.Errorf("expected events for issue 42 to be retained after override")
	}
}

func TestClearIssueArtifacts_DoesNotPruneSiblingContainerWorktree(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
	targetBranch := "42-target"
	siblingBranch := "43-sibling"
	targetPath := filepath.Join(worktreeDir, targetBranch)
	siblingPath := filepath.Join(worktreeDir, siblingBranch)
	runGit(t, dir, "worktree", "add", "-b", targetBranch, targetPath, "main")
	runGit(t, dir, "worktree", "add", "-b", siblingBranch, siblingPath, "main")

	registration := strings.TrimSpace(runGit(t, siblingPath, "rev-parse", "--git-dir"))
	if !filepath.IsAbs(registration) {
		registration = filepath.Join(siblingPath, registration)
	}
	// Container sandboxes rewrite the worktree's forward .git pointer to
	// /workspace, while the registration's reverse pointer remains a host
	// path that does not exist inside the container. A global worktree prune
	// therefore misclassifies this live sibling as prunable.
	if err := os.WriteFile(filepath.Join(registration, "gitdir"), []byte("/host/path/not-visible/in-container/.git\n"), 0644); err != nil {
		t.Fatalf("rewrite sibling registration gitdir: %v", err)
	}

	ClearIssueArtifacts(42, targetBranch, worktreeDir, &spyEventLog{}, io.Discard, "main", nil, "", ".")

	if _, err := os.Stat(registration); err != nil {
		t.Fatalf("sibling worktree registration was removed while clearing another issue: %v", err)
	}
	if out, err := exec.Command("git", "-C", siblingPath, "status", "--short").CombinedOutput(); err != nil {
		t.Fatalf("sibling worktree became unusable: %v: %s", err, out)
	}
	if got := strings.TrimSpace(runGit(t, dir, "symbolic-ref", "--quiet", "HEAD")); got != "refs/heads/main" {
		t.Fatalf("main worktree HEAD changed: got %q, want refs/heads/main", got)
	}
}

func TestClearIssueArtifacts_Idempotent(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	el := &spyEventLog{}
	ClearIssueArtifacts(42, "42-nonexistent", ".sandman/worktrees", el, io.Discard, "main", nil, "", ".")
}

func TestClearIssueArtifacts_RemovesOrphanWorktreeDirectory(t *testing.T) {
	// Simulate a previous run that crashed inside `git worktree add` after the
	// directory was created but before git registered it. The dir exists with
	// throwaway content; git never knew about the worktree, so
	// `git worktree remove --force` / `git branch -D`
	// all no-op. ClearIssueArtifacts must still clean up the orphan dir.
	// See #545.
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	worktreeDir := filepath.Join(".sandman", "worktrees")
	wtPath := filepath.Join(worktreeDir, branch)
	if err := os.MkdirAll(wtPath, 0755); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "orphan.txt"), []byte("from a crashed run\n"), 0644); err != nil {
		t.Fatalf("write orphan file: %v", err)
	}

	listCmd := exec.Command("git", "worktree", "list")
	listCmd.Dir = dir
	if out, err := listCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree list: %v: %s", err, out)
	} else if strings.Contains(string(out), wtPath) {
		t.Fatalf("git should not know about the orphan dir, got:\n%s", out)
	}

	batchID := "test-batch-42"
	batchPath := filepath.Join(".sandman", "batches", batchID)
	runID := runIDFor(42)
	logPath := filepath.Join(batchPath, "runs", runID, "run.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("stale log"), 0644); err != nil {
		t.Fatalf("write stale log: %v", err)
	}

	batchesIndexPath := filepath.Join(".sandman", "batches", "index.json")
	idx := batchindex.Index{Version: batchindex.IndexVersion, Batches: []batchindex.Batch{{
		ID:     batchID,
		Path:   batchPath,
		Kind:   batchindex.KindIssue,
		Status: batchindex.StatusActive,
		Issues: []int{42},
	}}}
	if err := idx.Save(batchesIndexPath); err != nil {
		t.Fatalf("save batches index: %v", err)
	}

	el := &spyEventLog{
		events: []events.Event{
			{Type: "run.started", RunID: runID, Issue: 42, IssueRef: issueRef(42)},
		},
	}
	ClearIssueArtifacts(42, branch, worktreeDir, el, io.Discard, "main", nil, batchesIndexPath, ".")

	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Errorf("expected orphan worktree dir to be removed, got err=%v", err)
	}
	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		t.Errorf("expected log to be preserved, got err=%v", err)
	}
}

func TestClearIssueArtifacts_OnlyRemovesTargetIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	// Create two branches and worktrees
	for _, n := range []int{42, 99} {
		branch := fmt.Sprintf("%d-fix-bug", n)
		worktreeDir := filepath.Join(".sandman", "worktrees")
		cmd := exec.Command("git", "worktree", "add", "-b", branch, filepath.Join(worktreeDir, branch), "main")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create worktree %d: %v: %s", n, err, out)
		}
	}

	el := &spyEventLog{
		events: []events.Event{
			{Type: "run.started", RunID: runIDFor(42), Issue: 42, IssueRef: issueRef(42)},
			{Type: "run.finished", RunID: runIDFor(42), Issue: 42, IssueRef: issueRef(42)},
			{Type: "run.started", RunID: runIDFor(99), Issue: 99, IssueRef: issueRef(99)},
			{Type: "run.finished", RunID: runIDFor(99), Issue: 99, IssueRef: issueRef(99)},
		},
	}

	ClearIssueArtifacts(42, "42-fix-bug", ".sandman/worktrees", el, io.Discard, "main", nil, "", ".")

	// Issue 99 branch should still exist
	revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/99-fix-bug")
	if out, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("expected issue 99 branch to remain, err: %v: %s", err, out)
	}

	// Override retains prior AgentRun history: both issues' events remain
	events, err := el.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var found42, found99 bool
	for _, e := range events {
		if e.Issue == 42 || (e.IssueRef != nil && *e.IssueRef == 42) {
			found42 = true
		}
		if e.Issue == 99 || (e.IssueRef != nil && *e.IssueRef == 99) {
			found99 = true
		}
	}
	if !found42 {
		t.Error("expected events for issue 42 to be retained after override")
	}
	if !found99 {
		t.Error("expected events for issue 99 to remain")
	}
}

// TestClearIssueArtifacts_ReconcilesStrandedWorktreeInMainRepo stages both
// recovery paths added by #938. When `git branch -D` from the main repo fails
// with "used by worktree at" (the main repo is checked out on the target
// branch) and `strandedReconcile` is true, the function must auto-recover
// so that the branch is gone and no error is logged. The two subtests
// cover the stranded-worktree path and the base-branch-checkout path
// respectively; the nil/false belt-and-suspenders behaviours are covered
// by TestClearIssueArtifacts_NoReconcileKeepsBeltAndSuspenders and
// TestClearIssueArtifacts_ExplicitFalseReconcileKeepsBeltAndSuspenders.
func TestClearIssueArtifacts_ReconcilesStrandedWorktreeInMainRepo(t *testing.T) {
	branch := "42-fix-bug"
	otherBranch := "99-other-branch"

	t.Run("recovers via stranded worktree", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		initGitRepo(t, dir)

		worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
		if err := os.MkdirAll(worktreeDir, 0755); err != nil {
			t.Fatalf("mkdir worktree base: %v", err)
		}

		// Stage: a stranded worktree exists at <worktreeBase>/<branch>
		// but its HEAD is on `otherBranch` (created via `git worktree
		// add --force`). The main repo is then checked out on the
		// target branch, which is what triggers the "used by worktree
		// at" error from `git branch -D` in the main repo cwd.
		runGit(t, dir, "branch", branch)
		runGit(t, dir, "branch", otherBranch)
		wtPath := filepath.Join(worktreeDir, branch)
		runGit(t, dir, "worktree", "add", "--force", wtPath, otherBranch)
		runGit(t, dir, "checkout", "--quiet", branch)

		logDir := filepath.Join(dir, ".sandman", "logs")
		if err := os.MkdirAll(logDir, 0755); err != nil {
			t.Fatalf("mkdir logs: %v", err)
		}

		el := &spyEventLog{}
		logBuf := &bytes.Buffer{}

		trueVal := true
		ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &trueVal, "", ".")

		// The branch must be gone from the main repo.
		revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
		if out, err := revCmd.CombinedOutput(); err == nil {
			t.Errorf("expected branch %q to be deleted, rev-parse succeeded: %s", branch, out)
		}
		// No error must be logged.
		if strings.Contains(logBuf.String(), "error:") {
			t.Errorf("expected no error log on the stranded-worktree recovery path, got:\n%s", logBuf.String())
		}
	})

	t.Run("recovers via in-main-repo ref-drop when no stranded worktree", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		initGitRepo(t, dir)

		worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
		if err := os.MkdirAll(worktreeDir, 0755); err != nil {
			t.Fatalf("mkdir worktree base: %v", err)
		}

		// Stage: the main repo is checked out on the target branch,
		// there is NO stranded worktree at <worktreeBase>/<branch>.
		// `git branch -D <branch>` from the main repo cwd will still
		// fail with "used by worktree at" (because the main repo IS
		// the worktree holding that branch). Recovery must take the
		// ref-drop path: `git checkout --detach` then
		// `git branch -D <branch>` (which re-checks worktree holders
		// atomically with the delete). The main repo's working-tree
		// commit is preserved (it stays at the same commit, just in
		// detached HEAD state) instead of being silently switched to
		// the base branch.
		runGit(t, dir, "branch", branch)
		runGit(t, dir, "checkout", "--quiet", branch)

		parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

		logDir := filepath.Join(dir, ".sandman", "logs")
		if err := os.MkdirAll(logDir, 0755); err != nil {
			t.Fatalf("mkdir logs: %v", err)
		}

		el := &spyEventLog{}
		logBuf := &bytes.Buffer{}

		trueVal := true
		ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &trueVal, "", ".")

		// The branch must be gone.
		revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
		if out, err := revCmd.CombinedOutput(); err == nil {
			t.Errorf("expected branch %q to be deleted, rev-parse succeeded: %s", branch, out)
		}
		// The main repo's working-tree commit must NOT have changed —
		// we preserve HEAD even though the branch ref is gone.
		parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
		if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
			t.Errorf("parent repo HEAD commit moved during ClearIssueArtifacts: before=%q after=%q",
				strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
		}
		// The main repo must NOT have been moved onto the base branch
		// (the buggy behaviour we are fixing). `git symbolic-ref`
		// exits non-zero on a detached HEAD, so use exec.Command
		// directly.
		symRefCmd := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
		symRefOut, _ := symRefCmd.CombinedOutput()
		if strings.TrimSpace(string(symRefOut)) == "refs/heads/main" {
			t.Errorf("parent repo HEAD moved to source branch refs/heads/main — the buggy behaviour we are fixing")
		}
		// No error must be logged.
		if strings.Contains(logBuf.String(), "error:") {
			t.Errorf("expected no error log on the in-main-repo ref-drop recovery path, got:\n%s", logBuf.String())
		}
	})
}

// TestClearIssueArtifacts_PreservesMainRepoBranch pins the contract that
// ClearIssueArtifacts must not flip the operator's checked-out branch in the
// parent repo. The previous `recoverBranchDeleteFromMainRepo` strategy
// force-checked out `baseBranch` in the cwd when the issue branch was held
// by the parent repo, which silently switched the operator's working copy
// to the base branch. The fix uses `git checkout --detach` followed by
// `git branch -D <branch>` (which re-checks worktree holders atomically
// with the delete) instead, leaving the parent's working-tree HEAD
// commit unchanged.
func TestClearIssueArtifacts_PreservesMainRepoBranch(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", "--quiet", branch)

	worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
	el := &spyEventLog{}
	logBuf := &bytes.Buffer{}

	parentHeadBefore := strings.TrimSpace(runGit(t, dir, "symbolic-ref", "--quiet", "HEAD"))
	if parentHeadBefore != "refs/heads/"+branch {
		t.Fatalf("precondition: parent repo HEAD should be %q, got %q", branch, parentHeadBefore)
	}
	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

	trueVal := true
	ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &trueVal, "", ".")

	parentCommitAfter, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("read post-clear HEAD commit: %v: %s", err, parentCommitAfter)
	}
	if strings.TrimSpace(string(parentCommitAfter)) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved during ClearIssueArtifacts: before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(string(parentCommitAfter)))
	}

	// The parent repo should NOT have been moved to the source branch
	// (the buggy behaviour we are fixing). `git symbolic-ref` exits
	// non-zero on a detached HEAD, so use exec.Command directly.
	symRefCmd := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
	symRefOut, _ := symRefCmd.CombinedOutput()
	if strings.TrimSpace(string(symRefOut)) == "refs/heads/main" {
		t.Errorf("parent repo HEAD moved to source branch refs/heads/main — the buggy behaviour we are fixing")
	}
}

// TestClearIssueArtifacts_ForeignWorktreeHolderPreserved pins the contract
// that when the issue branch is checked out in a foreign worktree at a
// non-canonical path (not <worktreeBase>/<branch>), ClearIssueArtifacts
// must release the branch in that foreign worktree (detach HEAD only)
// rather than dropping the ref from under it. The foreign worktree's
// directory, `.git` gitlink, and `.git/worktrees/<name>` registration
// all stay intact, mirroring the contract pinned for WorktreeSandbox
// by TestWorktreeSandbox_OverrideDoesNotDeleteForeignLiveWorktree.
//
// Regression test for the foreign-worktree safety required by #2187
// and the review feedback on PR #2377.
func TestClearIssueArtifacts_ForeignWorktreeHolderPreserved(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	runGit(t, dir, "branch", branch)

	// Parent is on main (canonical operator state), NOT on the issue
	// branch. A foreign worktree at a non-canonical path holds the
	// branch instead — and is the only thing holding it, so the
	// recovery strategy here is the foreign-worktree detach (not a
	// parent ref-drop).
	foreignAbs := filepath.Join(dir, "foreign")
	if err := os.MkdirAll(foreignAbs, 0755); err != nil {
		t.Fatalf("mkdir foreign: %v", err)
	}
	addCmd := exec.Command("git", "worktree", "add", "--detach", foreignAbs, branch)
	addCmd.Dir = dir
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add (foreign): %v: %s", err, out)
	}
	// Move the foreign's HEAD to the branch ref via symbolic-ref, so
	// it behaves like a normal "checked out on branch" worktree (not
	// a detached worktree).
	symRefCmd := exec.Command("git", "symbolic-ref", "HEAD", "refs/heads/"+branch)
	symRefCmd.Dir = foreignAbs
	if out, err := symRefCmd.CombinedOutput(); err != nil {
		t.Fatalf("foreign symbolic-ref: %v: %s", err, out)
	}

	// CRITICAL: pre-create the worktree base directory so
	// sandbox.StrandedWorktree and sandbox.ForeignStrandedWorktree
	// (which os.Stat the base and bail if it is missing) can run.
	worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
	if err := os.MkdirAll(worktreeDir, 0755); err != nil {
		t.Fatalf("mkdir worktreeDir: %v", err)
	}

	t.Cleanup(func() {
		exec.Command("git", "worktree", "remove", "--force", foreignAbs).Run()
	})

	el := &spyEventLog{}
	logBuf := &bytes.Buffer{}

	parentCommitBefore := runGit(t, dir, "rev-parse", "HEAD")

	trueVal := true
	ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &trueVal, "", ".")

	// Parent HEAD commit must be unchanged: parent was on main, the
	// branch was held by a foreign worktree, the recovery must not
	// touch the parent at all.
	parentCommitAfter := runGit(t, dir, "rev-parse", "HEAD")
	if strings.TrimSpace(parentCommitAfter) != strings.TrimSpace(parentCommitBefore) {
		t.Errorf("parent repo HEAD commit moved during ClearIssueArtifacts: before=%q after=%q",
			strings.TrimSpace(parentCommitBefore), strings.TrimSpace(parentCommitAfter))
	}

	// Foreign worktree directory must still exist (#2187: scoped
	// recovery — no destruction).
	if _, err := os.Stat(foreignAbs); err != nil {
		t.Errorf("foreign worktree dir was removed at %q (recovery must preserve foreign worktrees): %v", foreignAbs, err)
	}
	// Foreign worktree's .git gitlink must still resolve to a real
	// gitdir (the foreign worktree must remain a usable worktree).
	gitlinkPath := filepath.Join(foreignAbs, ".git")
	gitlinkBytes, err := os.ReadFile(gitlinkPath)
	if err != nil {
		t.Fatalf("foreign worktree .git file was removed or unreadable: %v", err)
	}
	gitlink := strings.TrimSpace(string(gitlinkBytes))
	const prefix = "gitdir: "
	if !strings.HasPrefix(gitlink, prefix) {
		t.Fatalf("foreign worktree .git content unexpected: %q", gitlink)
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(gitlink, prefix))
	if _, err := os.Stat(gitdir); err != nil {
		t.Errorf("foreign worktree .git gitdir %q no longer exists: %v", gitdir, err)
	}
	// Foreign worktree registration under .git/worktrees/<name> must
	// still exist (so the foreign worktree remains in `git worktree
	// list`).
	wtName := filepath.Base(foreignAbs)
	regPath := filepath.Join(dir, ".git", "worktrees", wtName)
	if _, err := os.Stat(regPath); err != nil {
		t.Errorf("foreign worktree registration at %q no longer exists: %v", regPath, err)
	}
	// Foreign HEAD must now be detached (the recovery released the
	// branch by detaching HEAD; the ref itself was NOT dropped under
	// the foreign worktree). After ClearIssueArtifacts, the foreign
	// worktree is left in detached-HEAD state at the same commit,
	// and `git branch -D` was then able to delete the branch.
	foreignHeadOut, err := exec.Command("git", "-C", foreignAbs, "rev-parse", "--abbrev-ref", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("read foreign HEAD: %v: %s", err, foreignHeadOut)
	}
	foreignHeadBranch := strings.TrimSpace(string(foreignHeadOut))
	if foreignHeadBranch == branch {
		t.Errorf("foreign worktree still on branch %q; expected detached HEAD after foreign-release recovery", branch)
	}
}

// TestClearIssueArtifacts_NoReconcileKeepsBeltAndSuspenders asserts that
// when `strandedReconcile` is nil, today's belt-and-suspenders behaviour is
// preserved: the delete failure is logged, the function continues, and the
// branch is NOT auto-recovered (it stays so the operator can fix it).
func TestClearIssueArtifacts_NoReconcileKeepsBeltAndSuspenders(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", "--quiet", branch)

	worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
	el := &spyEventLog{}
	logBuf := &bytes.Buffer{}

	ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", nil, "", ".")

	// The branch should still exist (no recovery ran).
	revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
	if out, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("expected branch %q to still exist when strandedReconcile is nil, rev-parse failed: %s", branch, out)
	}
	if !strings.Contains(logBuf.String(), "error:") {
		t.Errorf("expected an error log when strandedReconcile is nil, got:\n%s", logBuf.String())
	}
}

// TestClearIssueArtifacts_ExplicitFalseReconcileKeepsBeltAndSuspenders
// asserts that an explicit `strandedReconcile=false` preserves today's
// belt-and-suspenders behaviour (the opt-out gate from --no-reconcile-stranded).
func TestClearIssueArtifacts_ExplicitFalseReconcileKeepsBeltAndSuspenders(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	runGit(t, dir, "branch", branch)
	runGit(t, dir, "checkout", "--quiet", branch)

	worktreeDir := filepath.Join(dir, ".sandman", "worktrees")
	el := &spyEventLog{}
	logBuf := &bytes.Buffer{}

	falseVal := false
	ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &falseVal, "", ".")

	// The branch should still exist (no recovery ran).
	revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
	if out, err := revCmd.CombinedOutput(); err != nil {
		t.Errorf("expected branch %q to still exist when strandedReconcile is false, rev-parse failed: %s", branch, out)
	}
	if !strings.Contains(logBuf.String(), "error:") {
		t.Errorf("expected an error log when strandedReconcile is false, got:\n%s", logBuf.String())
	}
}

func TestClearIssueArtifacts_RemovesPrunableWorktree(t *testing.T) {
	branch := "42-fix-bug"
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	worktreeDir := filepath.Join(".sandman", "worktrees")
	wtPath := filepath.Join(worktreeDir, branch)

	if err := os.MkdirAll(worktreeDir, 0755); err != nil {
		t.Fatalf("mkdir worktree base: %v", err)
	}

	runGit(t, dir, "worktree", "add", "-b", branch, wtPath, "main")

	if err := os.WriteFile(filepath.Join(wtPath, ".git"), []byte("gitdir: /nonexistent/path\n"), 0644); err != nil {
		t.Fatalf("corrupt .git file: %v", err)
	}

	listCmd := exec.Command("git", "worktree", "list")
	listCmd.Dir = dir
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v: %s", err, listOut)
	}
	if !strings.Contains(string(listOut), wtPath) {
		t.Fatalf("worktree should be registered, got:\n%s", listOut)
	}

	el := &spyEventLog{}
	logBuf := &bytes.Buffer{}
	trueVal := true
	ClearIssueArtifacts(42, branch, worktreeDir, el, logBuf, "main", &trueVal, "", ".")

	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Errorf("expected prunable worktree dir to be removed, got err=%v", err)
	}

	if strings.Contains(logBuf.String(), "error:") {
		t.Errorf("expected no error log on prunable worktree recovery, got:\n%s", logBuf.String())
	}

	revCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+branch)
	if out, err := revCmd.CombinedOutput(); err == nil {
		t.Errorf("expected branch %q to be deleted, rev-parse succeeded: %s", branch, out)
	}
}

func TestOrchestrator_EmitsRunQueuedEventWhenBlocked(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}

	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: blockerStarted,
				release: releaseBlocker,
			},
			100: &controlledRunnable{
				result: AgentRunResult{IssueNumber: 100, Status: "success"},
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")

	var queuedEvent *events.Event
	for i := range spyLog.events {
		if spyLog.events[i].Type == "run.queued" && spyLog.events[i].Issue == 100 {
			queuedEvent = &spyLog.events[i]
			break
		}
	}
	if queuedEvent == nil {
		t.Fatal("expected run.queued event for blocked issue 100")
	}

	var startedEvent bool
	for i := range spyLog.events {
		if spyLog.events[i].Type == "run.started" && spyLog.events[i].Issue == 100 {
			startedEvent = true
			break
		}
	}
	if startedEvent {
		t.Fatal("did not expect run.started for issue 100 (it should remain queued)")
	}

	close(releaseBlocker)
	waitForSignal(t, done, "expected batch to complete")
}

func TestOrchestrator_QueuedEventCarriesIssueTitle(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}

	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: blockerStarted,
				release: releaseBlocker,
			},
			100: &controlledRunnable{
				result: AgentRunResult{IssueNumber: 100, Status: "success"},
			},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")

	var queuedEvent *events.Event
	for i := range spyLog.events {
		if spyLog.events[i].Type == "run.queued" && spyLog.events[i].Issue == 100 {
			queuedEvent = &spyLog.events[i]
			break
		}
	}
	if queuedEvent == nil {
		t.Fatal("expected run.queued event for blocked issue 100")
	}
	if got := queuedEvent.Payload["issue_title"]; got != "Dependent" {
		t.Fatalf("queued issue_title = %#v, want %q", got, "Dependent")
	}

	close(releaseBlocker)
	waitForSignal(t, done, "expected batch to complete")
}

func TestOrchestrator_RunQueuedOnlyForWaitingIssues(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			1:   {Number: 1, Title: "Unblocked"},
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}

	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	spyLog := &spyEventLog{}
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: blockerStarted,
				release: releaseBlocker,
			},
			1:   &controlledRunnable{result: AgentRunResult{IssueNumber: 1, Status: "success"}},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}},
		},
	}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{1, 42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     3,
		})
	}()

	waitForSignal(t, blockerStarted, "expected blocker to start")

	// Use the thread-safe snapshot rather than the un-synchronised
	// spyLog.events slice; the orchestrator's run goroutines call
	// Log() concurrently with this main goroutine, and a direct read
	// races the write at orchestrator_test.go:505.
	snapshot := spyLog.snapshot()
	var queuedEvent *events.Event
	for i := range snapshot {
		if snapshot[i].Type == "run.queued" && snapshot[i].Issue == 100 {
			queuedEvent = &snapshot[i]
			break
		}
	}
	if queuedEvent == nil {
		t.Fatal("expected run.queued event for blocked issue 100")
	}

	var unblockedQueued bool
	for i := range snapshot {
		if snapshot[i].Type == "run.queued" && snapshot[i].Issue == 1 {
			unblockedQueued = true
			break
		}
	}
	if unblockedQueued {
		t.Fatal("did not expect run.queued for unblocked issue 1")
	}

	close(releaseBlocker)
	waitForSignal(t, done, "expected batch to complete")
}

func TestSyncBaseBranchRoutesWarningsToRunErrorLog(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("uncommitted change\n"), 0644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	var warning bytes.Buffer
	opts := runSessionOptions{baseBranchSyncMu: &sync.Mutex{}}
	if err := syncBaseBranch(opts, nil, dir, "main", &warning); err != nil {
		t.Fatalf("sync base branch: %v", err)
	}
	if !strings.Contains(warning.String(), "not clean") {
		t.Fatalf("expected dirty-base warning in run error log, got %q", warning.String())
	}
}

func TestSyncBaseBranchSerializesAcrossParallelCalls(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	o := NewOrchestrator(nil, nil, nil, nil,
		WithRunSessionOpts(runSessionOptions{baseBranchSync: func(repoPath, sourceBranch string) error {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				mx := maxInFlight.Load()
				if cur <= mx {
					break
				}
				if maxInFlight.CompareAndSwap(mx, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			return nil
		}}),
	)

	const callers = 32
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := syncBaseBranch(o.runSessionOpts, o.sandboxFactory, ".", "main"); err != nil {
				t.Errorf("sync failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := maxInFlight.Load(); got > 1 {
		t.Fatalf("expected serialized syncBaseBranch, observed max in-flight=%d", got)
	}
	if got := inFlight.Load(); got != 0 {
		t.Fatalf("expected in-flight count to drain to 0, got %d", got)
	}
}

func TestSyncBaseBranchSerializesAgainstRealGitFetch(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)
	for i := 0; i < 5; i++ {
		runGit(t, dir, "commit", "--allow-empty", "-m", fmt.Sprintf("seed-%d", i))
		runGit(t, dir, "push", "origin", "main")
	}

	o := NewOrchestrator(nil, nil, nil, nil,
		WithRunSessionOpts(runSessionOptions{baseBranchSync: nil}),
	)

	const callers = 16
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := syncBaseBranch(o.runSessionOpts, o.sandboxFactory, ".", "main"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("parallel syncBaseBranch failed: %v", err)
	}
}

func TestRunBatch_LogsAbortedForQueuedRunOnCancel(t *testing.T) {
	t.Run("turn-wait", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		initGitRepo(t, dir)

		client := &fakeGitHubClient{
			Issues: map[int]*github.Issue{
				42: {Number: 42, Title: "First"},
				43: {Number: 43, Title: "Second"},
			},
		}

		proc := makeFakeProcess()
		sb := &fakeSandbox{process: proc}
		factory := &fakeSandboxFactory{sandbox: sb}
		blockRunnable := &blockingRunnable{delayAfterCancel: 50 * time.Millisecond, running: make(chan struct{})}
		spyLog := &spyEventLog{}

		o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
			WithSandboxFactory(factory),
			WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
		)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = o.RunBatch(ctx, Request{Issues: []int{42, 43}, Parallel: 1})
		}()

		// Cancel only once issue 42 holds the single slot, so issue 43 is
		// queued behind it; a fixed sleep raced batch startup on slow runners.
		waitForSignal(t, blockRunnable.running, "first run started")
		cancel()
		waitForSignal(t, done, "expected batch to complete")

		assertQueuedThenAbortedWithSameRunID(t, spyLog.events, 43)
	})

	t.Run("startGate", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		initGitRepo(t, dir)

		client := &fakeGitHubClient{
			Issues: map[int]*github.Issue{
				42: {Number: 42, Title: "First"},
				43: {Number: 43, Title: "Second"},
			},
		}

		started1 := make(chan struct{})
		release1 := make(chan struct{})
		started2 := make(chan struct{})
		factory := &controlledRunnableFactory{
			runnables: map[int]Runnable{
				42: &controlledRunnable{
					result:  AgentRunResult{IssueNumber: 42, Status: "success"},
					started: started1,
					release: release1,
				},
				43: &controlledRunnable{
					result:  AgentRunResult{IssueNumber: 43, Status: "success"},
					started: started2,
				},
			},
		}
		spyLog := &spyEventLog{}

		o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
			WithRunnableFactory(factory),
		)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = o.RunBatch(ctx, Request{
				Issues:        []int{42, 43},
				Parallel:      1,
				StartDelay:    500 * time.Millisecond,
				StartDelaySet: true,
			})
		}()

		waitForSignal(t, started1, "expected first issue to start")
		close(release1)
		time.Sleep(50 * time.Millisecond)
		cancel()
		assertNoSignal(t, started2, "second issue should not have started")
		waitForSignal(t, done, "expected batch to complete")

		assertQueuedThenAbortedWithSameRunID(t, spyLog.events, 43)
	})
}

func TestRunBatch_CascadesAbortFromBlockerToDependents(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	blockRunnable := &blockingRunnable{delayAfterCancel: 50 * time.Millisecond, running: make(chan struct{})}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(ctx, Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	waitForSignal(t, done, "expected batch to complete")

	queuedEvent, abortedEvent := findQueuedAndAborted(t, spyLog.events, 100)
	if queuedEvent.RunID != abortedEvent.RunID {
		t.Fatalf("expected same runID for queued and aborted events, got %q vs %q", queuedEvent.RunID, abortedEvent.RunID)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
	if abortedBy, _ := abortedEvent.Payload["aborted_by"].([]int); !reflect.DeepEqual(abortedBy, []int{42}) {
		t.Fatalf("expected aborted_by [42], got %#v", abortedEvent.Payload["aborted_by"])
	}
	if _, ok := abortedEvent.Payload["worktree_state"]; ok {
		t.Fatalf("unstarted cascade abort payload = %v, want no worktree evidence", abortedEvent.Payload)
	}

	for i := range spyLog.events {
		e := spyLog.events[i]
		if e.Issue == 100 && e.Type == "run.blocked" {
			t.Fatal("did not expect run.blocked event for dependent (should be run.aborted)")
		}
	}

	runs := events.ProjectRunStates(spyLog.events)
	var depRun *events.RunState
	for i := range runs {
		if runs[i].IssueNumber() == 100 {
			depRun = &runs[i]
			break
		}
	}
	if depRun == nil {
		t.Fatal("expected projected run for dependent issue 100")
	}
	if depRun.IsActive() {
		t.Fatal("expected dependent run to be terminal")
	}
	if depRun.Status() != "aborted" {
		t.Fatalf("expected dependent status aborted, got %q", depRun.Status())
	}
}

func assertQueuedThenAbortedWithSameRunID(t *testing.T, recorded []events.Event, issueNum int) {
	t.Helper()
	queuedEvent, abortedEvent := findQueuedAndAborted(t, recorded, issueNum)
	if queuedEvent.RunID != abortedEvent.RunID {
		t.Fatalf("expected same runID for queued and aborted events, got %q vs %q", queuedEvent.RunID, abortedEvent.RunID)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
	for i := range recorded {
		e := recorded[i]
		if e.Issue == issueNum && e.Type == "run.blocked" {
			t.Fatalf("did not expect run.blocked event for issue %d (should be run.aborted)", issueNum)
		}
	}
	runs := events.ProjectRunStates(recorded)
	for i := range runs {
		if runs[i].IssueNumber() == issueNum {
			if runs[i].IsActive() {
				t.Fatalf("expected issue %d run to be terminal, got active", issueNum)
			}
			if runs[i].Status() != "aborted" {
				t.Fatalf("expected issue %d status aborted, got %q", issueNum, runs[i].Status())
			}
			return
		}
	}
	t.Fatalf("expected projected run for issue %d", issueNum)
}

func findQueuedAndAborted(t *testing.T, recorded []events.Event, issueNum int) (*events.Event, *events.Event) {
	t.Helper()
	var queuedEvent, abortedEvent *events.Event
	for i := range recorded {
		e := &recorded[i]
		if e.Issue != issueNum {
			continue
		}
		switch e.Type {
		case "run.queued":
			queuedEvent = e
		case "run.aborted":
			abortedEvent = e
		}
	}
	if queuedEvent == nil {
		t.Fatalf("expected run.queued event for issue %d", issueNum)
	}
	if abortedEvent == nil {
		t.Fatalf("expected run.aborted event for issue %d", issueNum)
	}
	return queuedEvent, abortedEvent
}

func TestOrchestrator_AbortIssue_AlreadyFinishedReturnsErrNoSuchIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := "42-fix-bug"
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
		PRs: map[string]*github.PR{branch: {Number: 42, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: "Closes #42"}},
	}
	factory := &fakeRunnableFactory{results: []AgentRunResult{{IssueNumber: 42, Status: "success"}}}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithRunnableFactory(factory),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
	)

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
		t.Fatalf("RunBatch returned error: %v", err)
	}

	if err := o.AbortIssue(42); !errors.Is(err, ErrNoSuchIssue) {
		t.Fatalf("expected ErrNoSuchIssue, got %v", err)
	}
}

func TestOrchestrator_AbortIssue_ActiveRun(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	proc := makeFakeProcess()
	sb := &fakeSandbox{process: proc}
	factory := &fakeSandboxFactory{sandbox: sb}
	blockRunnable := &blockingRunnable{delayAfterCancel: 50 * time.Millisecond, running: make(chan struct{})}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(&blockingRunnableFactory{runnable: blockRunnable}),
	)

	abortReturned := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})
	}()

	select {
	case <-blockRunnable.running:
	case <-time.After(2 * time.Second):
		t.Fatal("expected active runnable to be running")
	}
	abortReturned <- o.AbortIssue(42)
	waitForSignal(t, done, "expected batch to complete after AbortIssue")

	select {
	case err := <-abortReturned:
		if err != nil {
			t.Fatalf("AbortIssue returned error: %v", err)
		}
	default:
	}

	var abortedEvent *events.Event
	for i := range spyLog.events {
		e := &spyLog.events[i]
		if e.Issue == 42 && e.Type == "run.aborted" {
			abortedEvent = e
			break
		}
	}
	if abortedEvent == nil {
		t.Fatalf("expected run.aborted event for issue 42, got %v", spyLog.events)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
	// Per-issue abort cancels the per-issue ctx; the runnable
	// unblocks on ctx.Done and returns. The supervisor is scoped
	// to the parent ctx (batch-wide cancellation), so it does
	// NOT signal the per-aborted issue's process. The "sibling
	// Ctrl+C path" guarantee is preserved by the per-session
	// scope of the supervisor. This test exercises the
	// single-process case to assert the supervisor does not fire
	// on per-issue abort.
	if proc.sigTermObserved() {
		t.Fatal("per-issue abort must not signal the aborted issue's process; the supervisor only fires on parent-ctx cancellation")
	}
}

func TestOrchestrator_ConcurrentBatchesKeepPhaseOutputIsolated(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
	}
	runnables := &concurrentBatchRunnableFactory{started: make(chan struct{}, 2), release: make(chan struct{})}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees",
		Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}}, nil, WithSandboxFactory(&freshSandboxFactory{}), WithRunnableFactory(runnables))

	var first, second bytes.Buffer
	done := make(chan error, 2)
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: "20260101T000001Z", RunShortID: "first", PhaseWriter: &first})
		done <- err
	}()
	go func() {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, RunTS: "20260101T000002Z", RunShortID: "second", PhaseWriter: &second})
		done <- err
	}()

	for range 2 {
		waitForSignal(t, runnables.started, "expected concurrent batch runnable to start")
	}
	close(runnables.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("RunBatch returned error: %v", err)
		}
	}

	for name, output := range map[string]string{"first": first.String(), "second": second.String()} {
		if !strings.Contains(output, "phase first-sandbox-start") {
			t.Fatalf("%s batch did not retain its first-sandbox phase output: %q", name, output)
		}
	}
}

type concurrentBatchRunnableFactory struct {
	started chan struct{}
	release chan struct{}
}

func (f *concurrentBatchRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &concurrentBatchRunnable{started: f.started, release: f.release, issueNumber: issue.Number}
}

type concurrentBatchRunnable struct {
	started     chan struct{}
	release     chan struct{}
	issueNumber int
}

func (r *concurrentBatchRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	r.started <- struct{}{}
	select {
	case <-r.release:
		return AgentRunResult{IssueNumber: r.issueNumber, Status: "success"}
	case <-ctx.Done():
		return AgentRunResult{IssueNumber: r.issueNumber, Status: "aborted"}
	}
}

// TestOrchestrator_AbortIssue_ActiveRunContainer_ReachesAbortedTerminal
// wires a REAL *sandbox.ContainerSandbox into runSingle so the production
// waitCmd path (negative-PGID SIGKILL via the Setpgid: true cmd.SysProcAttr
// added in PR #1018) is exercised end-to-end. The previous abort tests use a
// blockingRunnable + fakeSandbox, which prove the issueCtx propagates but not
// that the underlying process is actually killed. This test closes that gap:
// it injects a long-running `sleep 60` exec.Cmd through the
// sandbox.ExecCommandFn seam, calls AbortIssue, and asserts (a) the cancel
// is found, (b) a terminal run.aborted event lands, and (c) the orchestrator
// goroutine returns within a 3 s deadline — which only happens if waitCmd
// actually killed the sleep process.
func TestOrchestrator_AbortIssue_ActiveRunContainer_ReachesAbortedTerminal(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	dir := t.TempDir()
	dockerPath := filepath.Join(dir, "docker")
	if err := os.WriteFile(dockerPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	// Prepend the fake-docker directory to PATH so ResolveRuntime("docker")
	// succeeds without taking over the rest of PATH (which still needs `git`
	// for initGitRepo below).
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())

	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	wt := &fakeWorktreeForContainerAbortTest{workDir: "/host/repo/.sandman/worktrees/42-fix-bug"}
	ctr := &fakeContainerForAbortTest{id: "container-abort-42"}

	var sleepMu sync.Mutex
	var sleepCmd *exec.Cmd
	prevExecCommandFn := sandbox.ExecCommandFn
	defer func() { sandbox.ExecCommandFn = prevExecCommandFn }()
	sandbox.ExecCommandFn = func(name string, arg ...string) *exec.Cmd {
		sleepMu.Lock()
		defer sleepMu.Unlock()
		sleepCmd = exec.Command("sleep", "60")
		return sleepCmd
	}

	starter := &fakeContainerStarter{container: ctr}
	factory := &fakeContainerRuntimeFactory{starter: starter}

	sbFactory := sandboxFactoryFunc(func(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
		return sandbox.NewContainerSandbox(wt, container, "docker", repoPath)
	})

	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "docker", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithContainerRuntimeFactory(factory),
		WithSandboxFactory(sbFactory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker"})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		sleepMu.Lock()
		spawned := sleepCmd
		sleepMu.Unlock()
		if spawned != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expected ContainerSandbox.Exec to be reached and sleep to be spawned")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := o.AbortIssue(42); err != nil {
		t.Fatalf("AbortIssue returned error: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		// The orchestrator goroutine returns only after waitCmd unblocks.
		// waitCmd calls syscall.Kill(-pgid, SIGKILL) on context cancel, so
		// a stuck 3 s deadline means Setpgid is missing on ContainerSandbox
		// (see PR #1018 / issue #1008) and the negative-PGID kill targets
		// the daemon's PGID instead of the sleep process group.
		t.Fatal("orchestrator goroutine did not return within 3s — AbortIssue did not unblock the production waitCmd")
	}

	var abortedEvent *events.Event
	for i := range spyLog.events {
		e := &spyLog.events[i]
		if e.Issue == 42 && e.Type == "run.aborted" {
			abortedEvent = e
			break
		}
	}
	if abortedEvent == nil {
		t.Fatalf("expected run.aborted event for issue 42, got %v", spyLog.events)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
}

// TestOrchestrator_AbortIssue_ActiveRunWorktree_KillsSleepChild is the
// worktree analogue of TestOrchestrator_AbortIssue_ActiveRunContainer
// _ReachesAbortedTerminal. It wires a real *sandbox.WorktreeSandbox into
// runSingle so the production waitCmd path (negative-PGID SIGKILL via the
// Setpgid: true cmd.SysProcAttr added in #1782) is exercised end-to-end:
// the fake runnable spawns a sleep loop through sb.ExecInteractive, the
// test calls AbortIssue, and asserts the spawned PID is dead within 2s,
// the orchestrator goroutine returns within 3s, and a run.aborted event
// lands. Regression for #1782.
func TestOrchestrator_AbortIssue_ActiveRunWorktree_KillsSleepChild(t *testing.T) {
	if err := exec.Command("sleep", "0").Run(); err != nil {
		t.Skipf("sleep command not available: %v", err)
	}

	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
		},
	}

	sbFactory := sandboxFactoryFunc(func(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
		return sandbox.NewWorktreeSandbox(repoPath, worktreeBase, branch, sourceBranch)
	})

	worktreeDir := filepath.Join(".", ".sandman", "worktrees", "42-fix-bug")
	pidFile := filepath.Join(worktreeDir, "agent.pid")

	factory := &worktreeSleepRunnableFactory{
		pidFile: pidFile,
	}

	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(sbFactory),
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}})
	}()

	absPidFile, err := filepath.Abs(pidFile)
	if err != nil {
		t.Fatalf("abs pidfile: %v", err)
	}
	waitForChildReadyFileTB(t, absPidFile, 5*time.Second)

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", strings.TrimSpace(string(pidBytes)), err)
	}

	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected child pid %d alive before abort, got kill-0 err: %v", pid, err)
	}

	if err := o.AbortIssue(42); err != nil {
		t.Fatalf("AbortIssue returned error: %v", err)
	}

	killDeadline := time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			break
		}
		if time.Now().After(killDeadline) {
			t.Fatalf("child pid %d still alive 2s after AbortIssue — negative-PGID SIGKILL did not reach the agent process group (Setpgid missing on WorktreeSandbox.ExecInteractive?)", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("orchestrator goroutine did not return within 3s — AbortIssue did not unblock the production waitCmd")
	}

	var abortedEvent *events.Event
	for i := range spyLog.events {
		e := &spyLog.events[i]
		if e.Issue == 42 && e.Type == "run.aborted" {
			abortedEvent = e
			break
		}
	}
	if abortedEvent == nil {
		t.Fatalf("expected run.aborted event for issue 42, got %v", spyLog.events)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
}

// worktreeSleepRunnableFactory is the fake runnable factory used by
// TestOrchestrator_AbortIssue_ActiveRunWorktree_KillsSleepChild. The
// runnable it produces calls sb.ExecInteractive(ctx, "sh -c 'echo $$ >
// pidfile; touch ready; sleep 60'") and lets the production waitCmd
// path (ctx-cancel → negative-PGID SIGKILL) do the killing. The pidfile
// lets the test observe the child was forked before asserting it is
// gone after abort.
type worktreeSleepRunnableFactory struct {
	pidFile string
}

func (f *worktreeSleepRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &worktreeSleepRunnable{factory: f, sb: sb}
}

type worktreeSleepRunnable struct {
	factory *worktreeSleepRunnableFactory
	sb      sandbox.Sandbox
}

// waitForChildReadyFileTB polls for a file to exist; fails the test on
// timeout. Used to gate on a spawned child having written its PID/ready
// marker before the test calls AbortIssue.
func waitForChildReadyFileTB(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *worktreeSleepRunnable) Run(ctx context.Context, _ prompt.IssueRenderer, _ string, _ prompt.RenderConfig) AgentRunResult {
	abs, err := filepath.Abs(r.factory.pidFile)
	if err != nil {
		return AgentRunResult{Status: "failure"}
	}
	absReady := abs + ".ready"
	cmd := fmt.Sprintf("echo $$ > %s; touch %s; sleep 60", shellenv.Quote(abs), shellenv.Quote(absReady))
	if err := r.sb.ExecInteractive(ctx, cmd); err != nil {
		return AgentRunResult{Status: "failure"}
	}
	return AgentRunResult{Status: "success"}
}

// fakeWorktreeForContainerAbortTest is a minimal sandbox.Sandbox used only by
// TestOrchestrator_AbortIssue_ActiveRunContainer_ReachesAbortedTerminal. It
// avoids touching the real worktree so the test stays hermetic; the production
// waitCmd path lives on the ContainerSandbox wrapping it, which is what this
// test exists to exercise.
type fakeWorktreeForContainerAbortTest struct {
	workDir string
}

func (f *fakeWorktreeForContainerAbortTest) Start(sandbox.SandboxStart) error { return nil }
func (f *fakeWorktreeForContainerAbortTest) Stop() error                      { return nil }
func (f *fakeWorktreeForContainerAbortTest) WorkDir() string                  { return f.workDir }
func (f *fakeWorktreeForContainerAbortTest) RepoPath() string                 { return "" }
func (f *fakeWorktreeForContainerAbortTest) WritePrompt(string) error {
	return nil
}
func (f *fakeWorktreeForContainerAbortTest) Exec(ctx context.Context, _ string, _, _ io.Writer) error {
	return nil
}
func (f *fakeWorktreeForContainerAbortTest) ExecInteractive(_ context.Context, _ string) error {
	return nil
}
func (f *fakeWorktreeForContainerAbortTest) Process() sandbox.Process { return nil }
func (f *fakeWorktreeForContainerAbortTest) RestoreHostPaths() error {
	return nil
}

// fakeContainerForAbortTest is a minimal sandbox.Container used only by
// TestOrchestrator_AbortIssue_ActiveRunContainer_ReachesAbortedTerminal. It
// satisfies the public sandbox.Container interface so it can be threaded
// through the real ContainerSandbox constructor and the orchestrator's
// container pool without leaking the sandbox package's private fakes.
type fakeContainerForAbortTest struct {
	id string
}

func (f *fakeContainerForAbortTest) ID() string  { return f.id }
func (f *fakeContainerForAbortTest) Stop() error { return nil }

// TestOrchestrator_AbortIssue_SiblingIsNotSignalled verifies the
// per-session scope of the unified superviseShutdown supervisor: when
// AbortIssue cancels a single issue, only that issue's process is
// signalled — its siblings are untouched. This is the "sibling Ctrl+C
// path" guarantee the original TestOrchestrator_AbortIssue_ActiveRun
// test was written to assert, generalised to a multi-issue batch.
func TestOrchestrator_AbortIssue_SiblingIsNotSignalled(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
			43: {Number: 43, Title: "Other bug"},
		},
	}

	proc42 := makeFakeProcess()
	proc43 := makeFakeProcess()
	sb42 := &fakeSandbox{process: proc42}
	sb43 := &fakeSandbox{process: proc43}

	// Multi-sandbox factory: returns a different fakeSandbox per
	// issue so the two sessions are independent.
	twoSandboxFactory := &twoSandboxFactory{
		primaryIssue:   42,
		primary:        sb42,
		secondaryIssue: 43,
		secondary:      sb43,
	}

	runnable42 := &blockingRunnable{delayAfterCancel: 50 * time.Millisecond, running: make(chan struct{})}
	// Sibling runnable returns success after a short natural delay
	// (it does not depend on ctx.Done) so the batch can complete
	// after the per-issue abort of issue 42.
	runnable43 := &shortSuccessRunnable{returnAfter: 50 * time.Millisecond, running: make(chan struct{})}
	runFactory := &twoRunnableFactory{
		primaryIssue:   42,
		primary:        runnable42,
		secondaryIssue: 43,
		secondary:      runnable43,
	}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(twoSandboxFactory),
		WithRunnableFactory(runFactory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42, 43}})
	}()

	// Wait for both runnables to be running.
	select {
	case <-runnable42.running:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runnable for 42 to start")
	}
	select {
	case <-runnable43.running:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runnable for 43 to start")
	}

	// Abort only issue 42.
	if err := o.AbortIssue(42); err != nil {
		t.Fatalf("AbortIssue(42) returned error: %v", err)
	}

	// Wait for the batch to complete (both runnables unblock on
	// their respective ctxs after the per-issue abort and a brief
	// settle delay; runnable43 finishes naturally on the merged
	// PR short-circuit path).
	waitForSignal(t, done, "expected batch to complete after AbortIssue(42)")

	if proc42.sigTermObserved() {
		t.Fatal("per-issue abort must not signal SIGTERM on the aborted issue's process; the supervisor only fires on parent-ctx cancellation")
	}
	if proc43.sigTermObserved() {
		t.Fatal("per-issue abort must not signal sibling issue 43's process")
	}

	// Negative assertion: the twoSandboxFactory must actually dispatch
	// by branch. A regression that always returned f.primary would let
	// this test pass vacuously (the proc43.sigTermObserved check above
	// only fires if proc43 is wired to a runnable that gets started).
	// Asserting that both fake sandboxes had Start called proves the
	// dispatch happened — if a future branch-name change ever drops the
	// secondary case again, the new twoSandboxFactory.NewSandbox panic
	// will fail loud before this assertion ever runs.
	if !sb42.startCalled {
		t.Fatal("expected sb42 to be started for issue 42; dispatch did not happen")
	}
	if !sb43.startCalled {
		t.Fatal("expected sb43 to be started for issue 43; dispatch did not happen")
	}
}

// twoSandboxFactory hands out a different fakeSandbox per issue
// number so sibling-safety tests can verify that AbortIssue on one
// issue does not signal a sibling's process.
type twoSandboxFactory struct {
	primaryIssue   int
	primary        *fakeSandbox
	secondaryIssue int
	secondary      *fakeSandbox
}

func (f *twoSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	switch branch {
	case fmt.Sprintf("%d-fix-bug", f.primaryIssue):
		return f.primary
	case fmt.Sprintf("%d-other-bug", f.secondaryIssue):
		return f.secondary
	}
	// Negative assertion: a regression that always returned f.primary (e.g. by
	// forgetting the secondary case) would silently re-wire the sibling
	// sandbox into every runSession. Surface a sentinel so the dispatch
	// failure is loud. The runtime must not fall back to f.primary when the
	// branch is unexpected — the orchestrator's runSession will own the
	// fallback path itself, not the factory.
	panic(fmt.Sprintf("twoSandboxFactory: unexpected branch %q (primary=%d, secondary=%d)", branch, f.primaryIssue, f.secondaryIssue))
}

type twoRunnableFactory struct {
	primaryIssue   int
	primary        Runnable
	secondaryIssue int
	secondary      Runnable
}

func (f *twoRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	if issue.Number == f.secondaryIssue {
		return f.secondary
	}
	return f.primary
}

// shortSuccessRunnable signals it is running, waits returnAfter, and
// returns success. Used as the "sibling" in sibling-safety tests so
// the batch can complete without depending on ctx cancellation.
type shortSuccessRunnable struct {
	returnAfter time.Duration
	running     chan struct{}
	once        sync.Once
}

func (r *shortSuccessRunnable) Run(ctx context.Context, _ prompt.IssueRenderer, _ string, _ prompt.RenderConfig) AgentRunResult {
	if r.running != nil {
		r.once.Do(func() { close(r.running) })
	}
	time.Sleep(r.returnAfter)
	return AgentRunResult{IssueNumber: 43, Status: "success", Branch: "43-other-bug"}
}

func TestOrchestrator_AbortIssue_QueuedRun(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "First"},
			43: {Number: 43, Title: "Second"},
		},
	}

	started42 := make(chan struct{})
	release42 := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: started42,
				release: release42,
			},
			43: &controlledRunnable{result: AgentRunResult{IssueNumber: 43, Status: "success"}},
		},
	}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:   []int{42, 43},
			Parallel: 1,
		})
	}()

	waitForSignal(t, started42, "expected 42 to start")
	time.Sleep(10 * time.Millisecond)
	if err := o.AbortIssue(43); err != nil {
		t.Fatalf("AbortIssue(43) returned error: %v", err)
	}
	close(release42)
	waitForSignal(t, done, "expected batch to complete after AbortIssue")

	assertQueuedThenAbortedWithSameRunID(t, spyLog.events, 43)
}

func TestOrchestrator_AbortIssue_BlockedRun(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42:  {Number: 42, Title: "Blocker"},
			100: {Number: 100, Title: "Dependent", BlockedBy: []int{42}},
		},
		PRs: map[string]*github.PR{
			"42-blocker":    {Number: 42, State: "closed", Merged: true, HeadRefName: "42-blocker", BaseRefName: "main", Body: "Closes #42"},
			"100-dependent": {Number: 100, State: "closed", Merged: true, HeadRefName: "100-dependent", BaseRefName: "main", Body: "Closes #100"},
		},
	}

	started42 := make(chan struct{})
	release42 := make(chan struct{})
	factory := &controlledRunnableFactory{
		runnables: map[int]Runnable{
			42: &controlledRunnable{
				result:  AgentRunResult{IssueNumber: 42, Status: "success"},
				started: started42,
				release: release42,
			},
			100: &controlledRunnable{result: AgentRunResult{IssueNumber: 100, Status: "success"}},
		},
	}
	spyLog := &spyEventLog{}

	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(factory),
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.RunBatch(context.Background(), Request{
			Issues:       []int{42, 100},
			Dependencies: map[int][]int{100: {42}},
			Parallel:     2,
		})
	}()

	waitForSignal(t, started42, "expected 42 to start")
	time.Sleep(10 * time.Millisecond)
	if err := o.AbortIssue(100); err != nil {
		t.Fatalf("AbortIssue(100) returned error: %v", err)
	}
	close(release42)
	waitForSignal(t, done, "expected batch to complete after AbortIssue")

	for i := range spyLog.events {
		e := &spyLog.events[i]
		if e.Issue == 100 && e.Type == "run.blocked" {
			t.Fatal("did not expect run.blocked for 100 (per-issue abort should override)")
		}
	}
	var abortedEvent *events.Event
	for i := range spyLog.events {
		e := &spyLog.events[i]
		if e.Issue == 100 && e.Type == "run.aborted" {
			abortedEvent = e
			break
		}
	}
	if abortedEvent == nil {
		t.Fatalf("expected run.aborted event for 100, got %v", spyLog.events)
	}
	if status, _ := abortedEvent.Payload["status"].(string); status != "aborted" {
		t.Fatalf("expected aborted terminal status, got %q", status)
	}
}

func TestRunSession_StartOptsFor_CapturesOverrideTrue(t *testing.T) {
	s := &runSession{
		deps:             runDeps{errorLog: io.Discard},
		mode:             ModeOverride,
		issueNumber:      42,
		identityResolver: noopIdentityResolver(),
	}

	opts, _, ok := s.startOptsFor("42-fix-bug")
	if !ok {
		t.Fatal("expected startOptsFor to succeed")
	}

	if !opts.Override {
		t.Error("expected Override=true in SandboxStart for ModeOverride")
	}
	if opts.Identity.Name != "" || opts.Identity.Email != "" {
		t.Errorf("expected noop identity to leave name/email unset, got name=%q email=%q",
			opts.Identity.Name, opts.Identity.Email)
	}
}

func TestRunSession_StartOptsFor_PropagatesOverrideFalse(t *testing.T) {
	s := &runSession{
		deps:             runDeps{errorLog: io.Discard},
		mode:             ModeFresh,
		issueNumber:      7,
		identityResolver: noopIdentityResolver(),
	}

	opts, _, ok := s.startOptsFor("7-other")
	if !ok {
		t.Fatal("expected startOptsFor to succeed")
	}

	if opts.Override {
		t.Error("expected Override=false in SandboxStart for ModeFresh")
	}
}

// TestRunSession_StartOptsFor_PropagatesContinueTrue pins the
// orchestrator's wiring of ModeContinue (issue #2189). ModeContinue must
// set Continue=true in the SandboxStart so WorktreeSandbox.Start() can
// normalize the preserved worktree's .git pointer.
func TestRunSession_StartOptsFor_PropagatesContinueTrue(t *testing.T) {
	s := &runSession{
		deps:             runDeps{errorLog: io.Discard},
		mode:             ModeContinue,
		issueNumber:      42,
		identityResolver: noopIdentityResolver(),
	}

	opts, _, ok := s.startOptsFor("42-fix-bug")
	if !ok {
		t.Fatal("expected startOptsFor to succeed")
	}

	if !opts.Continue {
		t.Error("expected Continue=true in SandboxStart for ModeContinue")
	}
}

// TestRunSession_StartOptsFor_PropagatesContinueFalse pins that
// non-ModeContinue runs do not turn on the continue signal.
func TestRunSession_StartOptsFor_PropagatesContinueFalse(t *testing.T) {
	s := &runSession{
		deps:             runDeps{errorLog: io.Discard},
		mode:             ModeFresh,
		issueNumber:      7,
		identityResolver: noopIdentityResolver(),
	}

	opts, _, ok := s.startOptsFor("7-other")
	if !ok {
		t.Fatal("expected startOptsFor to succeed")
	}

	if opts.Continue {
		t.Error("expected Continue=false in SandboxStart for ModeFresh")
	}
}

// TestRunBatch_CallsRestoreHostPathsAfterSuccessfulRun pins behavior 5
// of issue #2189: the orchestrator must guarantee the sandbox's
// RestoreHostPaths() runs at the end of every runSession.execute —
// including normal completion — so container sandboxes normalize the
// preserved worktree's .git pointer back to host paths on every exit.
// Succeeded runs are now auto-cleaned (the worktree is removed while the
// branch remains), so Stop is expected to be called; failed runs remain
// preserved.
func TestRunBatch_CallsRestoreHostPathsAfterSuccessfulRun(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug", Body: "Users cannot log in."},
		},
		PRs: map[string]*github.PR{"42-fix-bug": {Number: 42, State: "closed", Merged: true, HeadRefName: "42-fix-bug", BaseRefName: "main", Body: "Closes #42"}},
	}
	sb := &fakeSandbox{}
	factory := &fakeSandboxFactory{sandbox: sb}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(factory),
	)

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !sb.restoreHostPathsCalled {
		t.Error("expected RestoreHostPaths to be called after successful run")
	}
	if !sb.stopCalled {
		t.Error("expected Stop to be called after successful run (auto-clean)")
	}
}

func TestRunBatch_RestoresHostPathsBeforeSuccessfulReconcile(t *testing.T) {
	branch := "42-fix-bug"
	_, repoPath, worktreePath, _ := stageReconcileWorktree(t, branch, "")
	gitFile := filepath.Join(worktreePath, ".git")
	hostGitFile, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatalf("read worktree .git file: %v", err)
	}
	containerGitFile := strings.Replace(string(hostGitFile), repoPath, "/workspace", 1)
	if containerGitFile == string(hostGitFile) {
		t.Fatalf("worktree .git file does not contain repo path %q", repoPath)
	}
	if err := os.WriteFile(gitFile, []byte(containerGitFile), 0644); err != nil {
		t.Fatalf("write container worktree .git file: %v", err)
	}

	sb := &fakeSandbox{
		workDir:  worktreePath,
		repoPath: repoPath,
		restoreHostPathsFunc: func() error {
			return os.WriteFile(gitFile, hostGitFile, 0644)
		},
	}
	var errorBuf bytes.Buffer
	o := NewOrchestrator(
		&fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: mergedPR(branch, "")},
		},
		&noopRenderer{},
		&fakeConfigStore{config: &config.Config{
			Agent:       "test-agent",
			Sandbox:     "worktree",
			WorktreeDir: "worktrees",
			Git:         config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{
				"test-agent": {Command: "true"},
			},
		}},
		nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithErrorLog(&errorBuf),
	)

	result, err := o.RunBatch(context.Background(), Request{Issues: []int{42}})
	if err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	if len(result.Runs) != 1 || result.Runs[0].Status != "success" {
		t.Fatalf("run result = %#v, want one successful run", result.Runs)
	}
	if strings.Contains(errorBuf.String(), "not a valid git directory") {
		t.Fatalf("reconcile ran before host paths were restored:\n%s", errorBuf.String())
	}
	if !sb.stopCalled {
		t.Error("expected Stop to be called on successful run (auto-clean)")
	}
	if !sandbox.IsGitDir(worktreePath) {
		t.Fatalf("expected worktree to remain host-visible after fake Stop (fake does not delete real worktree), got not git dir")
	}
}

func TestOrchestrator_ResetRetryBranch_Command(t *testing.T) {
	ctx := context.Background()
	sb := &fakeSandbox{}
	o := &Orchestrator{errorLog: io.Discard}

	err := resetRetryBranch(o.runSessionOpts, ctx, sb, "42-fix-bug", "main")
	if err != nil {
		t.Fatalf("resetRetryBranch returned error: %v", err)
	}

	expected := fmt.Sprintf("git reset --hard && git checkout -f -B %s %s && git clean -fd",
		shellenv.Quote("42-fix-bug"), shellenv.Quote("main"))
	if sb.execCommand != expected {
		t.Errorf("expected exec command %q, got %q", expected, sb.execCommand)
	}
}

// strandRunnable switches the worktree to an unexpected branch when Run is called,
// simulating what a real agent does during PR merge (checking out a non-feature branch).
type strandRunnable struct {
	sb sandbox.Sandbox
}

func (r *strandRunnable) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	// Create a branch in the main repo (not checked out in any worktree) and
	// switch the worktree to it, stranding it on the wrong branch.
	// Note: we use "wrong-branch" instead of "main" because git prevents
	// checking out a branch that is already active in the main worktree.
	if err := r.sb.Exec(ctx, "git branch wrong-branch main && git checkout -f wrong-branch", io.Discard, io.Discard); err != nil {
		return AgentRunResult{IssueNumber: 42, Status: "failure"}
	}
	return AgentRunResult{IssueNumber: 42, Status: "success", Branch: "42-fix-bug"}
}

type strandRunnableFactory struct{}

func (f *strandRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return &strandRunnable{sb: sb}
}

func TestRunSingle_WorktreeBranchMismatch(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	initGitRepo(t, workDir)

	branch := "42-fix-bug"
	pr := mergedPR(branch, "")
	var errorBuf bytes.Buffer
	o := &Orchestrator{
		githubClient: &fakeGitHubClient{
			Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			PRs:    map[string]*github.PR{branch: pr},
		},
		renderer:        &noopRenderer{},
		errorLog:        &errorBuf,
		runnableFactory: &strandRunnableFactory{},
	}

	cfg := &config.Config{
		WorktreeDir: "worktrees",
		Git:         config.GitConfig{BaseBranch: "main"},
	}

	// Step 1: Create worktree and strand it on the wrong branch via the strand runnable.
	result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &defaultSandboxFactory{}, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
	if !started {
		t.Fatal("expected strand run to start")
	}
	if result.Status != "success" {
		t.Fatalf("strand run status = %q, want success", result.Status)
	}
	t.Cleanup(func() {
		worktreePath := filepath.Join(workDir, "worktrees", branch)
		if _, err := os.Stat(worktreePath); err == nil {
			exec.Command("git", "worktree", "remove", "-f", worktreePath).Run()
		}
	})

	// Remove the strand factory so subsequent runs use the default runnable.
	o.runnableFactory = nil

	// The first run strands the worktree on the wrong branch (via the
	// strand runnable) and succeeds. With auto-clean on success, the
	// worktree is removed; with the previous reconcile behavior (issue #941)
	// it was restored to the issue branch. In either case, ensure a
	// stranded worktree exists for the next subtests.
	worktreePath := filepath.Join(workDir, "worktrees", branch)
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		if out, err := exec.Command("git", "worktree", "add", worktreePath, branch).CombinedOutput(); err != nil {
			t.Fatalf("recreate worktree after auto-clean: %v: %s", err, out)
		}
	}
	if out, err := exec.Command("git", "-C", worktreePath, "checkout", "-f", "wrong-branch").CombinedOutput(); err != nil {
		t.Fatalf("re-strand worktree: %v: %s", err, out)
	}

	t.Run("no force fails on branch mismatch", func(t *testing.T) {
		errorBuf.Reset()
		result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &defaultSandboxFactory{}, nil, false, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
		if started {
			t.Fatal("expected run not to start when worktree is on wrong branch")
		}
		if result.Status != "failure" {
			t.Fatalf("status = %q, want failure", result.Status)
		}
		if !strings.Contains(errorBuf.String(), `expected "42-fix-bug"; re-run with --override to reconcile`) {
			t.Fatalf("error log does not contain branch mismatch message:\n%s", errorBuf.String())
		}
	})

	t.Run("override reconciles branch mismatch", func(t *testing.T) {
		result, started := o.runSingle(context.Background(), context.Background(), 42, cfg, "opencode", config.Agent{Command: "echo hi"}, false, nil, noopIdentityResolver(), map[int]string{42: branch}, prompt.RenderConfig{}, nil, &defaultSandboxFactory{}, nil, true, "main", nil, 0, 0, 0, 0, "", 0, false, 0, false, false, false, "", "")
		if !started {
			t.Fatal("expected override run to start")
		}
		if result.Status != "success" {
			t.Fatalf("override status = %q, want success", result.Status)
		}
		worktreePath := filepath.Join(workDir, "worktrees", branch)
		if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
			t.Fatalf("expected worktree to be auto-cleaned on success after override, still exists: %v", err)
		}
		if branchOut := strings.TrimSpace(runGit(t, workDir, "branch", "--list", branch)); branchOut == "" {
			t.Fatalf("expected branch %s to remain after auto-clean", branch)
		}
	})
}

// stageReconcileWorktree sets up a real git repo at workDir with a main branch,
// creates a worktree on issueBranch, and returns the worktree's path, the parent
// repo path, and the WorktreeSandbox. The worktree is left on issueBranch. If
// wrongBranch is non-empty, the worktree is also configured to start on it
// (created from main and force-checked out) so reconcileWorktreeBranch has
// something to fix.
func stageReconcileWorktree(t *testing.T, issueBranch, wrongBranch string) (workDir, repoPath, worktreePath string, sb sandbox.Sandbox) {
	t.Helper()
	workDir = t.TempDir()
	repoPath = workDir
	t.Chdir(workDir)
	initGitRepo(t, workDir)
	worktreeBase := filepath.Join(workDir, "worktrees")

	// Ensure the issue branch does not already exist so the sandbox Start
	// call does not fail. Pre-clean any leftover from a previous run.
	exec.Command("git", "branch", "-D", issueBranch).Run()
	exec.Command("git", "branch", "-D", wrongBranch).Run()

	sb = sandbox.NewWorktreeSandbox(repoPath, worktreeBase, issueBranch, "main")
	if err := sb.Start(sandbox.SandboxStart{}); err != nil {
		t.Fatalf("sandbox start: %v", err)
	}
	worktreePath = sb.WorkDir()

	if wrongBranch != "" {
		// Create wrongBranch from main and force-check it out in the worktree,
		// mimicking what sandman-pr-merge does after `gh pr merge --squash`.
		if out, err := exec.Command("git", "branch", wrongBranch, "main").CombinedOutput(); err != nil {
			t.Fatalf("git branch %s: %v: %s", wrongBranch, err, out)
		}
		if out, err := exec.Command("git", "-C", worktreePath, "checkout", "-f", wrongBranch).CombinedOutput(); err != nil {
			t.Fatalf("git checkout -f %s: %v: %s", wrongBranch, err, out)
		}
	}

	t.Cleanup(func() {
		exec.Command("git", "-C", repoPath, "worktree", "remove", "-f", worktreePath).Run()
		exec.Command("git", "-C", repoPath, "branch", "-D", issueBranch).Run()
		exec.Command("git", "-C", repoPath, "branch", "-D", wrongBranch).Run()
	})
	return workDir, repoPath, worktreePath, sb
}

func readWorktreeRef(t *testing.T, worktreePath string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = worktreePath
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse --abbrev-ref HEAD: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestReconcileWorktreeBranch_NoOpWhenCorrect(t *testing.T) {
	branch := "42-fix-bug"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, "")

	if got := readWorktreeRef(t, worktreePath); got != branch {
		t.Fatalf("staging: worktree HEAD on %q, want %q", got, branch)
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	before := readWorktreeRef(t, worktreePath)
	s.reconcileWorktreeBranch(sb, branch)
	after := readWorktreeRef(t, worktreePath)

	if before != branch {
		t.Fatalf("worktree HEAD before call: got %q, want %q", before, branch)
	}
	if after != branch {
		t.Errorf("worktree HEAD after call: got %q, want %q (no-op should leave HEAD unchanged)", after, branch)
	}
}

func TestReconcileWorktreeBranch_RestoresBranch(t *testing.T) {
	branch := "42-fix-bug"
	wrong := "42-wrong-branch"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, wrong)

	if got := readWorktreeRef(t, worktreePath); got != wrong {
		t.Fatalf("staging: worktree HEAD on %q, want %q", got, wrong)
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	s.reconcileWorktreeBranch(sb, branch)

	after := readWorktreeRef(t, worktreePath)
	if after != branch {
		t.Errorf("worktree HEAD after reconcile: got %q, want %q", after, branch)
	}
}

func TestReconcileWorktreeBranch_LogsAndContinuesOnMissingBranch(t *testing.T) {
	branch := "42-fix-bug"
	wrong := "42-wrong-branch"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, wrong)

	if got := readWorktreeRef(t, worktreePath); got != wrong {
		t.Fatalf("staging: worktree HEAD on %q, want %q", got, wrong)
	}

	// Simulate `gh pr merge --delete-branch`: the local branch ref is gone,
	// but the worktree is still registered on the (deleted) branch. The
	// reconcile method must detect the missing branch and return without
	// erroring out the run.
	if out, err := exec.Command("git", "-C", filepath.Dir(worktreePath), "branch", "-D", branch).CombinedOutput(); err != nil {
		t.Fatalf("delete branch: %v: %s", err, out)
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	s.reconcileWorktreeBranch(sb, branch)

	logged := errorBuf.String()
	if !strings.Contains(logged, "warning:") {
		t.Errorf("expected a warning to be logged, got %q", logged)
	}
	if !strings.Contains(logged, "was deleted") {
		t.Errorf("expected warning to mention the deleted branch, got %q", logged)
	}
}

func TestReconcileWorktreeBranch_RestoresFromDetachedHead(t *testing.T) {
	branch := "42-fix-bug"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, "")

	// Detach HEAD inside the worktree. `currentBranchRef` returns an error
	// in this state (symbolic-ref --quiet fails with exit 1 and no output),
	// so the reconcile method must fall through to the BranchExists +
	// checkout path, not bail out with a warning.
	sha := runGit(t, worktreePath, "rev-parse", "HEAD")
	if out, err := exec.Command("git", "-C", worktreePath, "checkout", "--detach", strings.TrimSpace(sha)).CombinedOutput(); err != nil {
		t.Fatalf("detach HEAD: %v: %s", err, out)
	}

	if got := readWorktreeRef(t, worktreePath); got != "HEAD" {
		t.Fatalf("staging: detached HEAD read as %q, want %q", got, "HEAD")
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	s.reconcileWorktreeBranch(sb, branch)

	if after := readWorktreeRef(t, worktreePath); after != branch {
		t.Errorf("worktree HEAD after reconcile: got %q, want %q", after, branch)
	}
	if logged := errorBuf.String(); strings.Contains(logged, "resolve HEAD:") {
		t.Errorf("expected no resolve-HEAD warning, got %q", logged)
	}
}

func TestReconcileWorktreeBranch_LogsAndContinuesOnFailure(t *testing.T) {
	branch := "42-fix-bug"
	wrong := "42-wrong-branch"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, wrong)

	if got := readWorktreeRef(t, worktreePath); got != wrong {
		t.Fatalf("staging: worktree HEAD on %q, want %q", got, wrong)
	}

	// Simulate a worktree in a state where the checkout cannot run. The
	// spec ("dirty worktree") is loose here: `git checkout -f` does not
	// refuse dirty files, so a literal uncommitted-edit setup cannot
	// produce a deterministic failure. Removing the worktree directory
	// is the simplest, deterministic way to make `git -C <workdir>
	// checkout -f <branch>` fail while leaving the parent repo and the
	// branch ref intact (BranchExists returns true).
	if err := os.RemoveAll(worktreePath); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	s.reconcileWorktreeBranch(sb, branch)

	logged := errorBuf.String()
	if !strings.Contains(logged, "warning:") {
		t.Errorf("expected a warning to be logged, got %q", logged)
	}
	if !strings.Contains(logged, "reconcile worktree branch") {
		t.Errorf("expected warning to mention reconcile, got %q", logged)
	}
}

func TestReconcileWorktreeBranch_LogsAndSkipsOnBrokenWorktree(t *testing.T) {
	branch := "42-fix-bug"
	wrong := "42-wrong-branch"
	_, _, worktreePath, sb := stageReconcileWorktree(t, branch, wrong)

	// Corrupt the .git file to point to a nonexistent worktree
	// registration, simulating the stale-gitdir race that produces
	// "fatal: not a git repository: (null)". The worktree directory
	// itself still exists, so the empty-workDir guard does not fire.
	gitfilePath := filepath.Join(worktreePath, ".git")
	staleGitdir := filepath.Join(worktreePath, ".stale-registration")
	if err := os.WriteFile(gitfilePath, []byte("gitdir: "+staleGitdir+"\n"), 0644); err != nil {
		t.Fatalf("write corrupted .git file: %v", err)
	}

	var errorBuf bytes.Buffer
	s := &runSession{
		deps:     runDeps{errorLog: &errorBuf},
		branches: map[int]string{42: branch},
	}

	s.reconcileWorktreeBranch(sb, branch)

	logged := errorBuf.String()
	if !strings.Contains(logged, "not a valid git directory") {
		t.Errorf("expected warning about broken worktree, got %q", logged)
	}
	if strings.Contains(logged, "(null)") {
		t.Errorf("should not contain (null) in warning, got %q", logged)
	}
}

func TestBuildRunID_IssueKind(t *testing.T) {
	got := buildRunID(42, orchTestRunTS, orchTestRunShortID)
	want := runIDFor(42)
	if got != want {
		t.Fatalf("buildRunID(42, ts, shortid) = %q, want %q", got, want)
	}
}

// TestBatchIDFromRunID_StripsSubjectFromNewShape pins the helper that
// the orchestrator uses to derive a stable batch directory name from a
// per-row RunID. The new shape is <ts>-<sid>-<subject> (runid.NewRunID);
// the helper strips the subject suffix and returns the <ts>-<sid>
// prefix so the per-run folder can still be scoped under the per-batch
// directory when the caller did not pre-compute a batchID.
//
// Issue #1945: this is the reverse-derivation that lets the orchestrator
// route a per-row runID back to its batchID without trusting the
// (legacy) segment order. The test covers issue-driven, review (linked
// and orphan), and prompt-only RunIDs and asserts the
// helper never returns the legacy <shortid>-<ts>-... prefix.
func TestBatchIDFromRunID_StripsSubjectFromNewShape(t *testing.T) {
	ts, sid := orchTestRunTS, orchTestRunShortID
	wantPrefix := ts + "-" + sid

	tests := []struct {
		name        string
		runID       string
		wantBatchID string
	}{
		{
			name:        "issue",
			runID:       runid.NewRunID(runid.KindIssue, "42", ts, sid),
			wantBatchID: wantPrefix,
		},
		{
			name:        "review orphan",
			runID:       runid.NewRunID(runid.KindReview, "PR42", ts, sid),
			wantBatchID: wantPrefix,
		},
		{
			name:        "review linked",
			runID:       runid.NewRunID(runid.KindReview, "1551-PR42", ts, sid),
			wantBatchID: wantPrefix,
		},
		{
			name:        "prompt-only with userid",
			runID:       runid.NewRunID(runid.KindPromptOnly, "myid", ts, sid),
			wantBatchID: wantPrefix,
		},
		{
			name:        "prompt-only without userid",
			runID:       runid.NewRunID(runid.KindPromptOnly, "", ts, sid),
			wantBatchID: wantPrefix,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := batchIDFromRunID(tt.runID)
			if got != tt.wantBatchID {
				t.Errorf("batchIDFromRunID(%q) = %q, want %q (timestamp-first <ts>-<sid> prefix)",
					tt.runID, got, tt.wantBatchID)
			}
			if !strings.HasPrefix(got, ts) {
				t.Errorf("batchIDFromRunID(%q) = %q, must start with RunTS %q (timestamp-first order)",
					tt.runID, got, ts)
			}
		})
	}
}

// TestBatchIDFromRunID_LegacyAndEmptyInputs is the safety net: the
// helper must not panic on empty input, and for inputs that lack the
// canonical two-dash shape it must fall back to returning the full
// runID so the path still has a batchID segment rather than dropping
// the directory scoping entirely. Issue #1945 AC#2: batch and run
// folders follow the new order, so any reverse-derivation must land in
// the new <ts>-<sid> shape — never the legacy <sid>-<ts>.
func TestBatchIDFromRunID_LegacyAndEmptyInputs(t *testing.T) {
	if got := batchIDFromRunID(""); got != "" {
		t.Errorf("batchIDFromRunID(\"\") = %q, want empty string", got)
	}
	// No-dash input: the helper cannot split, so it returns the full
	// string (no batchID segment). This is the documented legacy
	// fallback and must not regress.
	if got := batchIDFromRunID("nodash"); got != "nodash" {
		t.Errorf("batchIDFromRunID(\"nodash\") = %q, want %q", got, "nodash")
	}
	// Single-dash input: only one dash, so the helper returns the
	// full string (legacy fallback).
	if got := batchIDFromRunID("ts-abcd"); got != "ts-abcd" {
		t.Errorf("batchIDFromRunID(\"ts-abcd\") = %q, want %q", got, "ts-abcd")
	}
}

// TestRunBatch_PerRowRunIDsShareBatchPrefix verifies that when an
// issue-driven batch is run with explicit RunTS/RunShortID, every per-row
// run.started / run.finished event carries the new-shape RunID
// <ts>-<sid>-<num> and that all rows share the batch prefix.
// This is acceptance criterion #3 for #2234 (`sandman run 42 43 44`).
func TestRunBatch_PerRowRunIDsShareBatchPrefix(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	initGitRepo(t, workDir)

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{
			42: {Number: 42, Title: "Fix bug"},
			43: {Number: 43, Title: "Improve"},
			44: {Number: 44, Title: "Refactor"},
		},
		PRs: map[string]*github.PR{
			"42-fix-bug":  {Number: 1, State: "closed", Merged: true, HeadRefName: "42-fix-bug", BaseRefName: "main", Body: "Closes #42"},
			"43-improve":  {Number: 2, State: "closed", Merged: true, HeadRefName: "43-improve", BaseRefName: "main", Body: "Closes #43"},
			"44-refactor": {Number: 3, State: "closed", Merged: true, HeadRefName: "44-refactor", BaseRefName: "main", Body: "Closes #44"},
		},
	}
	factory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{
			{IssueNumber: 42, Status: "success"},
			{IssueNumber: 43, Status: "success"},
			{IssueNumber: 44, Status: "success"},
		},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(runnables),
	)
	oldBranchExists := branchExists
	oldBranchValidationEnabled := branchValidationEnabled
	branchExists = sandbox.BranchExists
	branchValidationEnabled = true
	t.Cleanup(func() {
		branchExists = oldBranchExists
		branchValidationEnabled = oldBranchValidationEnabled
	})

	_, err = o.RunBatch(context.Background(), Request{
		Issues:     []int{42, 43, 44},
		RunTS:      orchTestRunTS,
		RunShortID: orchTestRunShortID,
		BaseBranch: "main",
		Mode:       map[int]IssueMode{42: ModeOverride, 43: ModeOverride, 44: ModeOverride},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	events, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	wantByIssue := map[int]string{
		42: runIDFor(42),
		43: runIDFor(43),
		44: runIDFor(44),
	}
	gotRunIDs := make(map[int]string)
	for _, e := range events {
		if e.Type != "run.started" {
			continue
		}
		want, ok := wantByIssue[e.Issue]
		if !ok {
			continue
		}
		if e.RunID != want {
			t.Errorf("issue %d run.started RunID = %q, want %q", e.Issue, e.RunID, want)
		}
		gotRunIDs[e.Issue] = e.RunID
	}
	for issue, want := range wantByIssue {
		if gotRunIDs[issue] != want {
			t.Errorf("issue %d: missing or wrong run.started RunID, got %q, want %q", issue, gotRunIDs[issue], want)
		}
	}
	// All three RunIDs share the <shortid>-<ts> prefix.
	prefix := orchTestRunTS + "-" + orchTestRunShortID
	for issue, rid := range gotRunIDs {
		if !strings.HasPrefix(rid, prefix) {
			t.Errorf("issue %d RunID %q does not start with shared prefix %q", issue, rid, prefix)
		}
	}
}

// TestRunBatch_ContinuedRunReplaysPreviousRunID verifies that --continue
// reads back a new-shape PreviousRunIDs entry and reuses it as the
// previous_run_id in the run.continued event payload (acceptance
// criterion #5 for #2234).
func TestRunBatch_ContinuedRunReplaysPreviousRunID(t *testing.T) {
	workDir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{"42-fix-bug": {Number: 1, State: "closed", Merged: true, HeadRefName: "42-fix-bug", BaseRefName: "main", Body: "Closes #42"}},
	}
	factory := &fakeSandboxFactory{sandbox: &fakeSandbox{workDir: filepath.Join(workDir, "worktree")}}
	runnables := &fakeRunnableFactory{
		results: []AgentRunResult{{IssueNumber: 42, Status: "success"}},
	}
	spyLog := &spyEventLog{}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{
		Agent:          "test-agent",
		Sandbox:        "worktree",
		WorktreeDir:    ".sandman/worktrees",
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}}, spyLog,
		WithSandboxFactory(factory),
		WithRunnableFactory(runnables),
	)

	prev := runIDFor(42)
	_, err = o.RunBatch(context.Background(), Request{
		Issues:         []int{42},
		RunTS:          orchTestRunTS,
		RunShortID:     orchTestRunShortID,
		BaseBranch:     "main",
		Branches:       map[int]string{42: "42-fix-bug"},
		Mode:           map[int]IssueMode{42: ModeContinue},
		PreviousRunIDs: map[int]string{42: prev},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	evs, err := spyLog.Read()
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var continued *events.Event
	for i := range evs {
		if evs[i].Type == "run.continued" {
			continued = &evs[i]
			break
		}
	}
	if continued == nil {
		t.Fatal("expected run.continued event")
	}
	if got, _ := continued.Payload["previous_run_id"].(string); got != prev {
		t.Fatalf("previous_run_id = %q, want %q", got, prev)
	}
}

func TestLogAborted_EventLogWriteErrorIsSurfacedOnErrorLog(t *testing.T) {
	var errBuf bytes.Buffer
	writeErr := errors.New("disk full on run.aborted write")
	log := &spyEventLog{err: writeErr}
	o := &Orchestrator{eventLog: log, errorLog: &errBuf}

	o.logAborted(42, "test-run-id", []int{1, 2})

	if !strings.Contains(errBuf.String(), writeErr.Error()) {
		t.Errorf("expected run.aborted error %q on errorLog, got:\n%s", writeErr.Error(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "run.aborted") {
		t.Errorf("expected errorLog line to mention run.aborted, got:\n%s", errBuf.String())
	}
}

// TestPromptOnlyBatchLocation_RunDirShapes pins the batch-directory and
// per-run-folder RunDir shapes of unindexed canonical Batches, which keep
// their directory name as identity; anything else yields the empty result.
func TestPromptOnlyBatchLocation_RunDirShapes(t *testing.T) {
	const promptBatch = "260504123456-ab12-prompt"
	const namedBatch = "260504123456-ab12-prompt-my-run"
	root := t.TempDir()
	layout := paths.NewLayout(&config.Config{}, root)
	tests := []struct {
		name   string
		runDir string
		want   string
	}{
		{"relative batch dir", filepath.Join(".sandman", "batches", promptBatch), promptBatch},
		{"absolute batch dir", filepath.Join(root, ".sandman", "batches", promptBatch), promptBatch},
		{"batch dir with trailing separator", filepath.Join(".sandman", "batches", promptBatch) + string(filepath.Separator), promptBatch},
		{"batch dir with user run id", filepath.Join(".sandman", "batches", namedBatch), namedBatch},
		{"per-run folder", filepath.Join(".sandman", "batches", promptBatch, "runs", promptBatch), promptBatch},
		{"per-run folder with user run id", filepath.Join(".sandman", "batches", namedBatch, "runs", namedBatch), namedBatch},
		{"batches root itself", filepath.Join(".sandman", "batches"), ""},
		{"bare batches name", "batches", ""},
		{"arbitrary directory", filepath.Join(string(filepath.Separator), "tmp", "scratch"), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			location, err := promptOnlyBatchLocation(layout, orchTestRunTS, orchTestRunShortID, "", tc.runDir)
			if got := location.ID; err != nil || got != tc.want {
				t.Fatalf("promptOnlyBatchLocation(runDir=%q) = %q, %v; want %q", tc.runDir, got, err, tc.want)
			}
		})
	}
}

// TestBatchIDForPromptOnly_EmptyRunIDAndRunDir_EmitsTsSid pins the
// segment order of the prompt-only BatchId fallback so the cleanup of
// #1943 (issue #2042) cannot regress to the legacy shortid-first
// shape. With runDir == "" and userRunID == "" the function still
// receives a non-empty (ts, shortid) pair from the orchestrator and
// must emit the timestamp segment BEFORE the short-id segment via the
// shared identity engine.
func TestBatchIDForPromptOnly_EmptyRunIDAndRunDir_EmitsTsSid(t *testing.T) {
	want := runid.NewBatchID(runid.KindPromptOnly, 1, "", orchTestRunTS, orchTestRunShortID)

	got := batchIDForPromptOnly(orchTestRunTS, orchTestRunShortID, "")

	if got != want {
		t.Fatalf("batchIDForPromptOnly(%q, %q, \"\") = %q, want %q (must route through runid.NewBatchID for ts-sid shape)",
			orchTestRunTS, orchTestRunShortID, got, want)
	}

	// Pin the segment order: the timestamp segment (12 digits) must
	// precede the short-id segment (4 hex chars). This is the
	// regression net for #1943 — if a future refactor reintroduces
	// the legacy shortid-first concat, this assertion fails.
	parts := strings.SplitN(got, "-", 3)
	if len(parts) < 2 {
		t.Fatalf("batchIDForPromptOnly output %q is not a hyphen-separated id", got)
	}
	if parts[0] != orchTestRunTS {
		t.Errorf("expected timestamp segment %q as the first segment, got %q (regression to legacy shortid-first shape)",
			orchTestRunTS, parts[0])
	}
	if parts[1] != orchTestRunShortID {
		t.Errorf("expected short-id segment %q as the second segment, got %q", orchTestRunShortID, parts[1])
	}
}

func TestRunBatch_ReportsStartupPhases(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	branch := BranchName(42, "Fix bug", "")
	client := &fakeGitHubClient{
		Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
		PRs:    map[string]*github.PR{branch: mergedPR(branch, "")},
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, nil,
		WithSandboxFactory(&fakeSandboxFactory{sandbox: &fakeSandbox{}}),
		WithRunnableFactory(&byIssueRunnableFactory{results: map[int]AgentRunResult{42: {IssueNumber: 42, Status: "success"}}}),
	)
	var output bytes.Buffer

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, PhaseWriter: &output}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, phase := range []string{"sandbox-preflight", "branch-validation", "first-sandbox-start"} {
		if !strings.Contains(output.String(), "phase "+phase) {
			t.Fatalf("expected phase timing for %s, got %q", phase, output.String())
		}
	}
}

func TestValidateBatchBranches_UsesPreparedTitleWithoutFetchingIssue(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	log := &spyEventLog{}
	o := NewOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, log)
	oldBranchValidationEnabled := branchValidationEnabled
	branchValidationEnabled = true
	t.Cleanup(func() { branchValidationEnabled = oldBranchValidationEnabled })

	if err := o.validateBatchBranches(context.Background(), Request{Issues: []int{42}, IssueTitles: map[int]string{42: "Prepared title"}}, "main"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateBatchBranches_ReadsEventLogOnce(t *testing.T) {
	dir := testenv.MkdirShort(t, "sm-orch-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	issues := make(map[int]*github.Issue)
	titles := make(map[int]string)
	numbers := make([]int, 5)
	for idx := range numbers {
		number := 100 + idx
		numbers[idx] = number
		title := fmt.Sprintf("Issue %d", number)
		issues[number] = &github.Issue{Number: number, Title: title}
		titles[number] = title
	}
	log := &spyEventLog{}
	o := NewOrchestrator(&fakeGitHubClient{Issues: issues}, &noopRenderer{}, &fakeConfigStore{config: &config.Config{Agent: "test-agent", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}, AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}}}}, log)
	oldBranchValidationEnabled := branchValidationEnabled
	branchValidationEnabled = true
	t.Cleanup(func() { branchValidationEnabled = oldBranchValidationEnabled })

	if err := o.validateBatchBranches(context.Background(), Request{Issues: numbers, IssueTitles: titles}, "main"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if log.readCalls != 1 {
		t.Fatalf("expected one event-log read, got %d", log.readCalls)
	}
}

// TestRunSession_CopyQualityRulesIntoWorktree pins issue #2367: the review
// daemon materialises `.sandman/reviews/quality-rules.md` on the host and
// threads the path into batch.Request.QualityRulesFile. The runSession must
// copy that file into the per-row worktree at the relative path the review
// prompt points at, so the agent's CWD resolves it.
func TestRunSession_CopyQualityRulesIntoWorktree(t *testing.T) {
	branch := "316-fix-quality-rules-prompt-path"
	worktreeRoot := t.TempDir()
	worktree := filepath.Join(worktreeRoot, branch)
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "quality-rules.md")
	wantBody := []byte("# Test rules\nApplies to: [all]\n")
	if err := os.WriteFile(srcPath, wantBody, 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}

	s := &runSession{
		deps: runDeps{
			errorLog: io.Discard,
			layout:   paths.Layout{RepoRoot: worktreeRoot, WorktreeDir: worktreeRoot},
		},
		branches:         map[int]string{0: branch},
		review:           true,
		qualityRulesFile: srcPath,
	}

	if err := s.copyQualityRulesIntoWorktree(branch); err != nil {
		t.Fatalf("copyQualityRulesIntoWorktree: %v", err)
	}

	target := filepath.Join(worktree, ".sandman", "reviews", "quality-rules.md")
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target %s: %v", target, err)
	}
	if string(got) != string(wantBody) {
		t.Errorf("target body = %q, want %q", got, wantBody)
	}
}

// TestRunSession_CopyQualityRulesSkipsNonReview confirms the copy is gated
// on s.review so implementation runs do not accidentally pull the host
// rules file into the worktree.
func TestRunSession_CopyQualityRulesSkipsNonReview(t *testing.T) {
	branch := "42-fix-bug"
	worktreeRoot := t.TempDir()
	worktree := filepath.Join(worktreeRoot, branch)
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "quality-rules.md")
	if err := os.WriteFile(srcPath, []byte("rules"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}

	s := &runSession{
		deps: runDeps{
			errorLog: io.Discard,
			layout:   paths.Layout{RepoRoot: worktreeRoot, WorktreeDir: worktreeRoot},
		},
		branches:         map[int]string{42: branch},
		review:           false,
		qualityRulesFile: srcPath,
	}

	if err := s.copyQualityRulesIntoWorktree(branch); err != nil {
		t.Fatalf("copyQualityRulesIntoWorktree: %v", err)
	}
	target := filepath.Join(worktree, ".sandman", "reviews", "quality-rules.md")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("expected non-review session not to write %s; stat err = %v", target, err)
	}
}

// TestRunSession_CopyQualityRulesMissingSource confirms the copy is
// best-effort: a missing source leaves the worktree untouched so the agent
// renders the canonical "Quality rules unavailable in this repository"
// verdict.
func TestRunSession_CopyQualityRulesMissingSource(t *testing.T) {
	branch := "316-fix-quality-rules-prompt-path"
	worktreeRoot := t.TempDir()
	worktree := filepath.Join(worktreeRoot, branch)
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	srcPath := filepath.Join(t.TempDir(), "does-not-exist.md")

	s := &runSession{
		deps: runDeps{
			errorLog: io.Discard,
			layout:   paths.Layout{RepoRoot: worktreeRoot, WorktreeDir: worktreeRoot},
		},
		branches:         map[int]string{0: branch},
		review:           true,
		qualityRulesFile: srcPath,
	}

	if err := s.copyQualityRulesIntoWorktree(branch); err != nil {
		t.Errorf("expected nil error for missing source, got %v", err)
	}
	target := filepath.Join(worktree, ".sandman", "reviews", "quality-rules.md")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("expected missing-source to leave target absent; stat err = %v", err)
	}
}

// TestPrepareContainerConfigMounts_ClaudePresetSharesTranscriptsWithTheHost
// pins that container Claude Code writes its session transcripts straight into
// the host's ~/.claude/projects, created when the host never ran Claude Code,
// so `claude --resume <id>` on the host finds them.
func TestPrepareContainerConfigMounts_ClaudePresetSharesTranscriptsWithTheHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}

	startOpts, err := buildStartOptions(config.BuiltInAgentPresets["claude"].Agent("claude"), lookupEnvFrom(nil))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}
	cleanup, err := PrepareContainerConfigMounts(context.Background(), t.TempDir(), "", &startOpts, func(context.Context) (string, error) { return "", nil })
	if err != nil {
		t.Fatalf("prepare container config mounts: %v", err)
	}
	defer cleanup()

	projects := filepath.Join(claudeDir, "projects")
	if info, err := os.Stat(projects); err != nil || !info.IsDir() {
		t.Fatalf("host transcript directory = %v, %v; want it created", info, err)
	}
	snapshotAt, transcriptsAt := -1, -1
	var snapshotSource string
	for i, mount := range startOpts.ConfigMounts {
		switch mount.Target {
		case "/.claude":
			snapshotAt, snapshotSource = i, mount.Source
		case "/.claude/projects":
			transcriptsAt = i
			if mount.Source != projects {
				t.Errorf("transcript mount source = %q, want the host directory %q", mount.Source, projects)
			}
		}
	}
	if snapshotAt < 0 || transcriptsAt < 0 {
		t.Fatalf("mounts = %v, want the ~/.claude snapshot and the live transcript mount", startOpts.ConfigMounts)
	}
	if transcriptsAt < snapshotAt {
		t.Errorf("transcript mount at %d precedes the snapshot at %d; it must shadow the snapshot", transcriptsAt, snapshotAt)
	}
	if _, err := os.Stat(filepath.Join(snapshotSource, "settings.json")); err != nil {
		t.Errorf("expected settings.json in the snapshot: %v", err)
	}
}

// TestBuildStartOptions_ClaudePresetCreatesNothingOnTheHost pins that building
// start options, which every sandbox mode does, leaves the host untouched; only
// container mount preparation creates the live-mounted transcript directory.
func TestBuildStartOptions_ClaudePresetCreatesNothingOnTheHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	opts, err := buildStartOptions(config.BuiltInAgentPresets["claude"].Agent("claude"), lookupEnvFrom(nil))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}
	projects := filepath.Join(home, ".claude", "projects")
	if _, err := os.Stat(projects); !os.IsNotExist(err) {
		t.Fatalf("stat %s = %v, want it not created by option building", projects, err)
	}
	if len(opts.LiveMountDirs) != 1 || opts.LiveMountDirs[0] != projects {
		t.Fatalf("LiveMountDirs = %v, want [%s]", opts.LiveMountDirs, projects)
	}
}

// claudeCredentialHome creates a HOME with Claude Code subscription
// credentials and returns the credentials path.
func claudeCredentialHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(claudeDir, ".credentials.json")
	if err := os.WriteFile(credentials, []byte(`{"claudeAiOauth":{"refreshToken":"host"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	return credentials
}

func lookupEnvFrom(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func snapshotHasClaudeCredentials(t *testing.T, startOpts *sandbox.StartOptions) bool {
	t.Helper()
	cleanup, err := PrepareContainerConfigMounts(context.Background(), t.TempDir(), "", startOpts, func(context.Context) (string, error) { return "", nil })
	if err != nil {
		t.Fatalf("prepare container config mounts: %v", err)
	}
	t.Cleanup(cleanup)
	for _, mount := range startOpts.ConfigMounts {
		if mount.Target != "/.claude" {
			continue
		}
		_, err := os.Stat(filepath.Join(mount.Source, ".credentials.json"))
		return err == nil
	}
	t.Fatalf("mounts = %v, want a ~/.claude snapshot", startOpts.ConfigMounts)
	return false
}

// TestBuildStartOptions_ClaudeOAuthTokenReplacesSnapshotCredentials pins that
// a long-lived Claude Code token in the host environment reaches the container
// by name and keeps the rotating subscription credentials out of the snapshot,
// so no container ever spends the host's refresh token.
func TestBuildStartOptions_ClaudeOAuthTokenReplacesSnapshotCredentials(t *testing.T) {
	claudeCredentialHome(t)
	startOpts, err := buildStartOptions(config.BuiltInAgentPresets["claude"].Agent("claude"), lookupEnvFrom(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sentinel"}))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}
	if want := []string{"CLAUDE_CODE_OAUTH_TOKEN"}; !reflect.DeepEqual(startOpts.PassEnv, want) {
		t.Fatalf("PassEnv = %v, want %v", startOpts.PassEnv, want)
	}
	if snapshotHasClaudeCredentials(t, &startOpts) {
		t.Fatal("snapshot contains .credentials.json; the token must replace it")
	}
}

func TestBuildStartOptions_ClaudeWithoutOAuthTokenKeepsSnapshotCredentials(t *testing.T) {
	claudeCredentialHome(t)
	startOpts, err := buildStartOptions(config.BuiltInAgentPresets["claude"].Agent("claude"), lookupEnvFrom(nil))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}
	if len(startOpts.PassEnv) != 0 {
		t.Fatalf("PassEnv = %v, want none", startOpts.PassEnv)
	}
	if !snapshotHasClaudeCredentials(t, &startOpts) {
		t.Fatal("snapshot lacks .credentials.json without a token")
	}
}

// TestRunBatch_ClaudeOAuthTokenNeverLeaves pins the token passthrough end to
// end: the container receives the variable by name, and its value appears in
// no container start option, rendered agent command, or file under .sandman/.
func TestRunBatch_ClaudeOAuthTokenNeverLeaves(t *testing.T) {
	const sentinel = "sk-ant-oat01-sentinel-never-persist"
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)
	claudeCredentialHome(t)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", sentinel)

	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	sb := &fakeSandbox{}
	o := NewOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: &config.Config{Agent: "claude", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"claude": config.BuiltInAgentPresets["claude"].Agent("claude")}}}, nil,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker"})

	if !starter.startCalled {
		t.Fatal("expected container starter to be called")
	}
	if want := []string{"CLAUDE_CODE_OAUTH_TOKEN"}; !reflect.DeepEqual(starter.startOpts.PassEnv, want) {
		t.Fatalf("PassEnv = %v, want %v", starter.startOpts.PassEnv, want)
	}
	if opts := fmt.Sprintf("%+v", starter.startOpts); strings.Contains(opts, sentinel) {
		t.Fatalf("container start options carry the token value: %s", opts)
	}
	if !sb.execCalled {
		t.Fatal("expected the agent command to run")
	}
	if strings.Contains(sb.execCommand, sentinel) {
		t.Fatalf("rendered agent command carries the token value: %s", sb.execCommand)
	}
	scanned := 0
	err := filepath.WalkDir(filepath.Join(dir, ".sandman"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		scanned++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), sentinel) {
			t.Errorf("%s contains the token value", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk .sandman: %v", err)
	}
	if scanned == 0 {
		t.Fatal("expected run artifacts under .sandman/")
	}
}

// TestRunBatch_ClaudeCredentialRotationReachesHost pins the wiring from the
// batch snapshot to every launch: a token the container rotates during a
// launch is written back to the host credentials, so the host is not logged
// out by the refresh it can no longer use.
func TestRunBatch_ClaudeCredentialRotationReachesHost(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)
	hostCredentials := claudeCredentialHome(t)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	sb := &fakeSandbox{}
	sb.execFunc = func(context.Context, string, io.Writer, io.Writer) error {
		for _, mount := range starter.startOpts.ConfigMounts {
			if mount.Target == "/.claude" {
				return os.WriteFile(filepath.Join(mount.Source, ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":"rotated"}}`), 0600)
			}
		}
		return errors.New("no ~/.claude snapshot mounted")
	}
	o := NewOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: &config.Config{Agent: "claude", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"claude": config.BuiltInAgentPresets["claude"].Agent("claude")}}}, nil,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: sb}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
	)

	_, _ = o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: "docker"})

	if !sb.execCalled {
		t.Fatal("expected the agent command to run")
	}
	data, err := os.ReadFile(hostCredentials)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "rotated") {
		t.Fatalf("host credentials = %s, want the container's rotated token", data)
	}
}
