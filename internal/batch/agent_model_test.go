package batch

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/testenv"
)

const claudeAgentRefusal = `model "claude-agent/sonnet" on agent "opencode" needs the claude agent`

// launchRecorder stands in for the runnable and sandbox factories, so a
// launch the check fails to stop runs a fake instead of a real agent, and the
// test can tell it was reached.
type launchRecorder struct {
	mu        sync.Mutex
	runnables int
	sandboxes int
}

func (r *launchRecorder) NewRunnable(issue *github.Issue, _ string, _ sandbox.Sandbox) Runnable {
	r.mu.Lock()
	r.runnables++
	r.mu.Unlock()
	result := AgentRunResult{Status: "failure"}
	if issue != nil {
		result.IssueNumber = issue.Number
	}
	return &fakeRunnable{result: result}
}

func (r *launchRecorder) NewSandbox(string, string, string, string, sandbox.Container) sandbox.Sandbox {
	r.mu.Lock()
	r.sandboxes++
	r.mu.Unlock()
	return &fakeSandbox{}
}

func (r *launchRecorder) requireNothingLaunched(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runnables != 0 || r.sandboxes != 0 {
		t.Fatalf("a refused pairing reached launch: %d runnables, %d sandboxes", r.runnables, r.sandboxes)
	}
}

func requireNoSandmanState(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, ".sandman")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused launch prepared .sandman state: %v", err)
	}
}

// writeImageDockerfile writes a Sandman-scaffolded Dockerfile that installs the
// given agents, so container-mode launches have an image to check.
func writeImageDockerfile(t *testing.T, dir string, agents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0o755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	dockerfile := "# sandman build-tools: generic\n# sandman installed-agents: " + agents + "\nFROM debian:bookworm-slim\n"
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
}

func requireOnlyTheDockerfileInSandman(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, ".sandman"))
	if err != nil {
		t.Fatalf("read .sandman: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != "Dockerfile" {
			t.Fatalf("a refused launch prepared .sandman/%s", entry.Name())
		}
	}
}

func containerBatchConfig() *config.Config {
	return &config.Config{Agent: "opencode", Sandbox: "podman", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}}
}

// RunBatch is the last net under every launch path (run, continuation, the
// review daemon and the Portal): a pairing the image cannot serve never
// reaches a batch.
func TestRunBatch_RefusesAnOwnedProviderModelWhoseOwnerIsNotInstalled(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "agent-model-")
	t.Chdir(dir)
	writeImageDockerfile(t, dir, "opencode")
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	launches := &launchRecorder{}
	starter := &fakeContainerStarter{}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: containerBatchConfig()}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(launches), WithSandboxFactory(launches),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}))

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Agent: "opencode", Model: "claude-agent/sonnet"})
	if err == nil || !strings.Contains(err.Error(), claudeAgentRefusal) {
		t.Fatalf("RunBatch error = %v, want it to mention %q", err, claudeAgentRefusal)
	}
	if !strings.Contains(err.Error(), "sandman init --install-agents opencode,claude") {
		t.Fatalf("RunBatch error = %v, want it to name the init fix", err)
	}
	launches.requireNothingLaunched(t)
	if starter.buildImageCount != 0 || starter.startCalled {
		t.Fatalf("refused launch built %d images and started=%v; want neither", starter.buildImageCount, starter.startCalled)
	}
	requireOnlyTheDockerfileInSandman(t, dir)
}

func TestRunBatch_RefusesAnAgentMissingFromTheImage(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "agent-model-")
	t.Chdir(dir)
	writeImageDockerfile(t, dir, "opencode")
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	launches := &launchRecorder{}
	starter := &fakeContainerStarter{}
	cfg := containerBatchConfig()
	cfg.AgentProviders = map[string]config.Agent{"claude": {Preset: "claude", Command: "true"}}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(launches), WithSandboxFactory(launches),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}))

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Agent: "claude"})
	if err == nil || !strings.Contains(err.Error(), `agent "claude" is not installed in the sandbox image`) {
		t.Fatalf("RunBatch error = %v, want the missing-agent refusal", err)
	}
	launches.requireNothingLaunched(t)
	if starter.buildImageCount != 0 || starter.startCalled {
		t.Fatalf("refused launch built %d images and started=%v; want neither", starter.buildImageCount, starter.startCalled)
	}
	requireOnlyTheDockerfileInSandman(t, dir)
}

func TestRunBatch_AcceptsAnOwnedProviderModelWhenTheOwnerIsInstalled(t *testing.T) {
	fakeRuntimePath(t, "podman")
	dir := testenv.MkdirShort(t, "agent-model-")
	t.Chdir(dir)
	writeImageDockerfile(t, dir, "opencode, claude")
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	starter := &fakeContainerStarter{}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: containerBatchConfig()}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(&launchRecorder{}), WithSandboxFactory(&launchRecorder{}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}))

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Agent: "opencode", Model: "claude-agent/sonnet"})
	if err != nil && (strings.Contains(err.Error(), "needs the claude agent") || strings.Contains(err.Error(), "does not include agent")) {
		t.Fatalf("RunBatch refused an installed owner: %v", err)
	}
	if starter.buildImageCount == 0 {
		t.Fatalf("the launch never reached the image build (err = %v)", err)
	}
}

func TestRunBatch_WorktreeModeAcceptsAnOwnedProviderModel(t *testing.T) {
	dir := testenv.MkdirShort(t, "agent-model-")
	t.Chdir(dir)
	// A header-bearing image that lacks claude must not matter on the host.
	writeImageDockerfile(t, dir, "opencode")
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	cfg := &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}}
	launches := &launchRecorder{}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(launches), WithSandboxFactory(launches))

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Agent: "opencode", Model: "claude-agent/sonnet"})
	if err != nil && strings.Contains(err.Error(), "needs the claude agent") {
		t.Fatalf("worktree mode refused an owned-provider model: %v", err)
	}
	launches.mu.Lock()
	defer launches.mu.Unlock()
	if launches.runnables == 0 {
		t.Fatalf("the worktree launch never reached the agent (err = %v)", err)
	}
}

func TestRunBatch_WorktreeModeAcceptsAnAgentMissingFromTheImage(t *testing.T) {
	dir := testenv.MkdirShort(t, "agent-model-")
	t.Chdir(dir)
	writeImageDockerfile(t, dir, "opencode")
	client := &fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}
	cfg := &config.Config{Agent: "opencode", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"claude": {Preset: "claude", Command: "true"}}}
	launches := &launchRecorder{}
	o := newTestOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: cfg}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(launches), WithSandboxFactory(launches))

	_, err := o.RunBatch(t.Context(), Request{Issues: []int{42}, Agent: "claude"})
	if err != nil && strings.Contains(err.Error(), "not installed in the sandbox image") {
		t.Fatalf("worktree mode refused an agent the image lacks: %v", err)
	}
}

// Repair runs on the host repository like worktree mode, so the installed
// agents of an image do not constrain it.
func TestRunRepair_RunsOnTheHostWithoutAnInstalledAgentsCheck(t *testing.T) {
	dir := testenv.MkdirShort(t, "agent-model-repair-")
	t.Chdir(dir)
	writeImageDockerfile(t, dir, "opencode")
	cfg := &config.Config{DefaultAgent: "opencode", Sandbox: "podman",
		AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Model: "claude-agent/sonnet"}}}
	o := newTestOrchestrator(nil, &noopRenderer{}, &fakeConfigStore{config: cfg}, nil,
		WithErrorLog(io.Discard), WithRunnableFactory(&launchRecorder{}), WithSandboxFactory(&launchRecorder{}))

	_, err := o.RunRepair(t.Context(), Request{RunID: "261009123456-abcd-prompt-health-repair",
		PromptConfig: prompt.RenderConfig{TaskPrompt: "diagnose and repair"}}, cfg)
	if err != nil && strings.Contains(err.Error(), "needs the claude agent") {
		t.Fatalf("repair refused an owned-provider model on the host: %v", err)
	}
}

// The container preflight is the net under callers that reach it without the
// entry-point check (continuations, the Portal): an image that lacks the
// agent, or the owner of the model's provider, fails before any image build or
// container start, and names the init fix.
func TestResolveSandboxExecutionPolicy_RefusesAnImageWithoutTheAgentOrTheOwnerOfItsModel(t *testing.T) {
	for _, tt := range []struct {
		name      string
		preset    string
		model     string
		wantAgent string
	}{
		{"owner of the model provider", "opencode", "claude-agent/claude-haiku-4-5-20251001", "claude"},
		{"the run agent itself", "claude", "", "claude"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := testenv.MkdirShort(t, "agent-preflight-")
			t.Chdir(dir)
			writeImageDockerfile(t, dir, "opencode")
			starter := &fakeContainerStarter{}
			o := newTestOrchestrator(&fakeGitHubClient{}, &noopRenderer{}, &fakeConfigStore{config: containerBatchConfig()}, nil,
				WithErrorLog(io.Discard), WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}))
			cfg := containerBatchConfig()
			agent, err := cfg.ResolveAgentProvider(tt.preset)
			if err != nil {
				t.Fatal(err)
			}
			agent.Model = tt.model

			_, err = o.resolveSandboxExecutionPolicy(t.Context(), cfg, agent, Request{Issues: []int{42}, Sandbox: "podman"}, "podman")
			want := `does not include agent "` + tt.wantAgent + `"`
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "sandman init --install-agents") {
				t.Fatalf("preflight error = %v, want %q and the --install-agents fix", err, want)
			}
			if starter.buildImageCount != 0 || starter.startCalled {
				t.Fatalf("refused preflight built %d images and started=%v; want neither", starter.buildImageCount, starter.startCalled)
			}
		})
	}
}
