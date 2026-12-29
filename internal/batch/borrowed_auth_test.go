package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

const borrowedSentinel = "sk-ant-oat01-borrowed-sentinel-never-persist"

// openCodeOn resolves the OpenCode agent of cfg running model, the way
// RunBatch does before it resolves the launch's borrowed auth.
func openCodeOn(t *testing.T, cfg *config.Config, model string) config.Agent {
	t.Helper()
	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("resolve opencode: %v", err)
	}
	agent.Model = model
	agent, err = cfg.WithBorrowedAuth(agent)
	if err != nil {
		t.Fatalf("borrow auth: %v", err)
	}
	return agent
}

// An OpenCode launch of a claude-agent model borrows Claude's container auth:
// the credential env by name only, the credential files out of the snapshot,
// the config files and dirs, the live mounts and the env.
func TestBuildStartOptions_OpenCodeClaudeAgentModelBorrowsClaudeAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := &config.Config{}
	agent := openCodeOn(t, cfg, "claude-agent/claude-haiku-4-5-20251001")

	opts, err := buildStartOptions(agent, lookupEnvFrom(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": borrowedSentinel}))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}

	if want := []string{"CLAUDE_CODE_OAUTH_TOKEN"}; !reflect.DeepEqual(opts.PassEnv, want) {
		t.Fatalf("PassEnv = %v, want %v", opts.PassEnv, want)
	}
	if rendered := fmt.Sprintf("%+v", opts); strings.Contains(rendered, borrowedSentinel) {
		t.Fatalf("start options carry the token value: %s", rendered)
	}
	credentials := filepath.Join(home, ".claude", ".credentials.json")
	if !slices.Contains(opts.AgentConfigExcludes, credentials) {
		t.Fatalf("AgentConfigExcludes = %v, want the credential file %s kept out of the snapshot", opts.AgentConfigExcludes, credentials)
	}
	if !slices.Contains(opts.AgentConfigExcludes, filepath.Join(home, ".claude", "projects")) {
		t.Fatalf("AgentConfigExcludes = %v, want the owner's snapshot excludes", opts.AgentConfigExcludes)
	}
	if want := filepath.Join(home, ".claude.json"); !slices.Contains(opts.AgentConfigFiles, want) {
		t.Fatalf("AgentConfigFiles = %v, want the owner's config file %s", opts.AgentConfigFiles, want)
	}
	if n := countOf(opts.AgentConfigDirs, filepath.Join(home, ".claude")); n != 1 {
		t.Fatalf("AgentConfigDirs = %v, want ~/.claude exactly once, got %d", opts.AgentConfigDirs, n)
	}
	transcripts := filepath.Join(home, ".claude", "projects")
	if !slices.Contains(opts.LiveMountDirs, transcripts) || !slices.Contains(opts.LiveMounts, transcripts) {
		t.Fatalf("live mounts = %v / %v, want the owner's transcript directory %s", opts.LiveMounts, opts.LiveMountDirs, transcripts)
	}
	if want := filepath.Join(home, ".local", "share", "opencode"); !slices.Contains(opts.LiveMountDirs, want) {
		t.Fatalf("LiveMountDirs = %v, want OpenCode's own %s kept", opts.LiveMountDirs, want)
	}
	if agent.Env["IS_SANDBOX"] != "1" {
		t.Fatalf("env = %v, want the owner's env on the launch", agent.Env)
	}
	if got := credentialFiles(agent); !slices.Contains(got, credentials) {
		t.Fatalf("credentialFiles = %v, want the owner's %s reconciled with the host", got, credentials)
	}
}

func TestBuildStartOptions_BorrowedClaudeAuthWithoutATokenKeepsTheSnapshotCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agent := openCodeOn(t, &config.Config{}, "claude-agent/claude-haiku-4-5-20251001")

	opts, err := buildStartOptions(agent, lookupEnvFrom(nil))
	if err != nil {
		t.Fatalf("build start options: %v", err)
	}
	if len(opts.PassEnv) != 0 {
		t.Fatalf("PassEnv = %v, want none without a token", opts.PassEnv)
	}
	if slices.Contains(opts.AgentConfigExcludes, filepath.Join(home, ".claude", ".credentials.json")) {
		t.Fatalf("AgentConfigExcludes = %v, want the credentials kept in the snapshot without a token", opts.AgentConfigExcludes)
	}
}

// A launch that does not use an owned provider never gets the owner's auth.
func TestBuildStartOptions_OpenCodeWithAnotherModelBorrowsNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	env := lookupEnvFrom(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": borrowedSentinel})
	for _, model := range []string{"opencode/big-pickle", "anthropic/claude-haiku-4-5", ""} {
		t.Run("model="+model, func(t *testing.T) {
			agent := openCodeOn(t, &config.Config{}, model)
			opts, err := buildStartOptions(agent, env)
			if err != nil {
				t.Fatalf("build start options: %v", err)
			}
			if len(opts.PassEnv) != 0 {
				t.Fatalf("PassEnv = %v, want none", opts.PassEnv)
			}
			if want := filepath.Join(home, ".claude.json"); slices.Contains(opts.AgentConfigFiles, want) {
				t.Fatalf("AgentConfigFiles = %v, must not mount %s", opts.AgentConfigFiles, want)
			}
			if slices.Contains(opts.LiveMountDirs, filepath.Join(home, ".claude", "projects")) {
				t.Fatalf("LiveMountDirs = %v, must not mount Claude transcripts", opts.LiveMountDirs)
			}
			if slices.Contains(opts.AgentConfigExcludes, filepath.Join(home, ".claude", ".credentials.json")) {
				t.Fatalf("AgentConfigExcludes = %v, must not exclude Claude credentials", opts.AgentConfigExcludes)
			}
			if _, set := agent.Env["IS_SANDBOX"]; set {
				t.Fatalf("env = %v, must not carry Claude's env", agent.Env)
			}
			if got := credentialFiles(agent); len(got) != 0 {
				t.Fatalf("credentialFiles = %v, want none", got)
			}
		})
	}
}

// The claude agent's own launch is unchanged by borrowing.
func TestBuildStartOptions_ClaudeAgentLaunchIsUnchangedByBorrowing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := &config.Config{}
	claude, err := cfg.ResolveAgentProvider("claude")
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := cfg.WithBorrowedAuth(claude)
	if err != nil {
		t.Fatal(err)
	}
	env := lookupEnvFrom(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": borrowedSentinel})
	want, err := buildStartOptions(claude, env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := buildStartOptions(borrowed, env)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("start options changed by borrowing:\n got  %+v\n want %+v", got, want)
	}
}

// borrowedLaunchHarness runs an OpenCode launch of a claude-agent model
// through RunBatch with a fake container runtime and sandbox.
type borrowedLaunchHarness struct {
	dir     string
	starter *fakeContainerStarter
	sb      *fakeSandbox
	run     func() error
}

func newBorrowedLaunchHarness(t *testing.T, model string) *borrowedLaunchHarness {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	// Unlike fakeRuntimePath, keep the HOME that claudeCredentialHome set up.
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)
	writeImageDockerfile(t, dir, "opencode, claude")
	h := &borrowedLaunchHarness{
		dir:     dir,
		starter: &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}},
		sb:      &fakeSandbox{},
	}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: &config.Config{Agent: "opencode", Sandbox: "docker", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"}}}, nil,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: h.sb}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: h.starter}),
	)
	h.run = func() error {
		_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Agent: "opencode", Model: model, Sandbox: "docker"})
		return err
	}
	return h
}

// The credential reaches the container by name only: its value appears in no
// start option, rendered command or .sandman file.
func TestRunBatch_OpenCodeClaudeAgentModelPassesTheTokenByNameOnly(t *testing.T) {
	claudeCredentialHome(t)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", borrowedSentinel)
	h := newBorrowedLaunchHarness(t, "claude-agent/claude-haiku-4-5-20251001")

	// The fake agent run fails the batch; what matters is what the launch got.
	if err := h.run(); err != nil && strings.Contains(err.Error(), "needs the claude agent") {
		t.Fatalf("the launch was refused by the image check: %v", err)
	}

	if !h.starter.startCalled {
		t.Fatal("expected the container to start")
	}
	if want := []string{"CLAUDE_CODE_OAUTH_TOKEN"}; !reflect.DeepEqual(h.starter.startOpts.PassEnv, want) {
		t.Fatalf("PassEnv = %v, want %v", h.starter.startOpts.PassEnv, want)
	}
	if rendered := fmt.Sprintf("%+v", h.starter.startOpts); strings.Contains(rendered, borrowedSentinel) {
		t.Fatalf("container start options carry the token value: %s", rendered)
	}
	if !h.sb.execCalled {
		t.Fatal("expected the agent command to run")
	}
	if h.sb.execEnv["IS_SANDBOX"] != "1" {
		t.Fatalf("launch environment = %v, want the borrowed owner's env on the launch", h.sb.execEnv)
	}
	if rendered := fmt.Sprintf("%s %v", h.sb.execCommand, h.sb.execEnv); strings.Contains(rendered, borrowedSentinel) {
		t.Fatalf("rendered agent command or its environment carries the token value: %s", rendered)
	}
	scanned := 0
	err := filepath.WalkDir(filepath.Join(h.dir, ".sandman"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		scanned++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), borrowedSentinel) {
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

// A token the container rotates during an OpenCode launch of a claude-agent
// model is written back to the host credentials, as for the claude agent.
func TestRunBatch_OpenCodeClaudeAgentModelCredentialRotationReachesHost(t *testing.T) {
	hostCredentials := claudeCredentialHome(t)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	h := newBorrowedLaunchHarness(t, "claude-agent/claude-haiku-4-5-20251001")
	h.sb.execFunc = func(context.Context, string, io.Writer, io.Writer) error {
		for _, mount := range h.starter.startOpts.ConfigMounts {
			if mount.Target == "/.claude" {
				return os.WriteFile(filepath.Join(mount.Source, ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":"rotated"}}`), 0o600)
			}
		}
		return errors.New("no ~/.claude snapshot mounted")
	}

	_ = h.run()

	if !h.sb.execCalled {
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

// The OS-keychain gate protects the borrowed owner like the run's own agent.
func TestRunBatch_RefusesABorrowedOwnerThatUsesKeychainAuth(t *testing.T) {
	claudeCredentialHome(t)
	h := newBorrowedLaunchHarness(t, "claude-agent/claude-haiku-4-5-20251001")
	cfg := &config.Config{Agent: "opencode", Sandbox: "docker", WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"},
		Agents: map[string]config.Agent{"claude": {KeychainAuth: true}}}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: cfg}, nil, WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: h.sb}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: h.starter}))

	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Agent: "opencode", Model: "claude-agent/claude-haiku-4-5-20251001", Sandbox: "docker"})
	if err == nil || !strings.Contains(err.Error(), `agent "claude" uses OS keychain auth`) {
		t.Fatalf("RunBatch error = %v, want the keychain refusal for the borrowed claude agent", err)
	}
	if h.starter.startCalled || h.starter.buildImageCount != 0 {
		t.Fatalf("refused launch built %d images and started=%v; want neither", h.starter.buildImageCount, h.starter.startCalled)
	}
}
