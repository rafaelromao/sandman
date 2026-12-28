package batch

import (
	"context"
	"fmt"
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

const passEnvSentinel = "sentinel-not-a-real-key"

type passEnvHarness struct {
	dir     string
	starter *fakeContainerStarter
	sb      *fakeSandbox
	o       *Orchestrator
}

func newPassEnvHarness(t *testing.T, agent config.Agent, hostEnv map[string]string) *passEnvHarness {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write docker: %v", err)
	}
	t.Setenv("PATH", dir)
	claudeCredentialHome(t)

	h := &passEnvHarness{
		dir:     dir,
		starter: &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}},
		sb:      &fakeSandbox{},
	}
	cfg := &config.Config{
		Agent: "claude", Sandbox: "worktree", WorktreeDir: ".sandman/worktrees",
		Git:    config.GitConfig{BaseBranch: "main"},
		Agents: map[string]config.Agent{"claude": agent},
	}
	h.o = newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}}, &noopRenderer{},
		&fakeConfigStore{config: cfg}, nil,
		WithErrorLog(io.Discard),
		WithSandboxFactory(&fakeSandboxFactory{sandbox: h.sb}),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: h.starter}),
	)
	h.o.lookupEnv = lookupEnvFrom(hostEnv)
	return h
}

// TestRunBatch_PassEnv pins pass_env end to end: a listed host variable
// reaches the agent in every sandbox mode, its value reaches nothing else, and
// a batch that lacks one stops before it starts anything.
func TestRunBatch_PassEnv(t *testing.T) {
	for _, mode := range []string{"worktree", "docker"} {
		t.Run(mode+" launch receives the host value and nothing stores it", func(t *testing.T) {
			agent := config.Agent{
				Env: map[string]string{"PLAIN": "configured"},
				// IS_SANDBOX is a value the preset sets itself.
				PassEnv: []string{"ANTHROPIC_API_KEY", "IS_SANDBOX"},
			}
			h := newPassEnvHarness(t, agent, map[string]string{"ANTHROPIC_API_KEY": passEnvSentinel, "IS_SANDBOX": "host", "UNLISTED_API_KEY": "unlisted"})

			_, _ = h.o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: mode})

			if !h.sb.execCalled {
				t.Fatal("expected the agent command to run")
			}
			for name, want := range map[string]string{"ANTHROPIC_API_KEY": passEnvSentinel, "IS_SANDBOX": "host", "PLAIN": "configured", "DISABLE_AUTOUPDATER": "1"} {
				if got := h.sb.execEnv[name]; got != want {
					t.Errorf("launch %s = %q, want %q", name, got, want)
				}
			}
			if _, ok := h.sb.execEnv["UNLISTED_API_KEY"]; ok {
				t.Error("a variable that is not listed was passed")
			}
			if strings.Contains(h.sb.execCommand, passEnvSentinel) {
				t.Errorf("the agent command carries the value: %s", h.sb.execCommand)
			}
			if opts := fmt.Sprintf("%+v", h.starter.startOpts); strings.Contains(opts, passEnvSentinel) {
				t.Errorf("the container start options carry the value: %s", opts)
			}
			if _, ok := config.BuiltInAgentPresets["claude"].Env["ANTHROPIC_API_KEY"]; ok {
				t.Error("the value was written into the built-in preset")
			}
			if got := config.BuiltInAgentPresets["claude"].Env["IS_SANDBOX"]; got != "1" {
				t.Errorf("the built-in preset was mutated: IS_SANDBOX = %q", got)
			}

			scanned := 0
			err := filepath.WalkDir(filepath.Join(h.dir, ".sandman"), func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				scanned++
				data, err := os.ReadFile(path)
				if err == nil && strings.Contains(string(data), passEnvSentinel) {
					t.Errorf("%s contains the value", path)
				}
				return err
			})
			if err != nil {
				t.Fatalf("walk .sandman: %v", err)
			}
			if scanned == 0 {
				t.Fatal("expected run artifacts under .sandman/")
			}
		})

		t.Run(mode+" batch stops when a listed variable is missing", func(t *testing.T) {
			h := newPassEnvHarness(t, config.Agent{PassEnv: []string{"PRESENT", "UNSET_KEY", "BLANK_KEY", "UNSET_KEY"}},
				map[string]string{"PRESENT": passEnvSentinel, "BLANK_KEY": "  "})

			_, err := h.o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: mode})

			if err == nil {
				t.Fatal("RunBatch succeeded without the listed variables")
			}
			for _, want := range []string{"agents.claude.pass_env", "UNSET_KEY, BLANK_KEY", "export", "review daemon"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "PRESENT") || strings.Contains(err.Error(), passEnvSentinel) {
				t.Errorf("error = %q, want only the missing names", err)
			}
			if h.starter.buildImageCount != 0 || h.starter.startCalled || h.sb.startCalled || h.sb.execCalled {
				t.Errorf("started work before the check: image builds %d, container %t, worktree %t, agent %t",
					h.starter.buildImageCount, h.starter.startCalled, h.sb.startCalled, h.sb.execCalled)
			}
		})
	}
}

// A borrowed variable is configured under its owner, so the error names the
// owner's key.
func TestWithPassedHostEnv_NamesTheBorrowedOwnersKey(t *testing.T) {
	cfg := &config.Config{Agents: map[string]config.Agent{"claude": {PassEnv: []string{"OWNER_KEY"}}}}
	agent, err := cfg.WithBorrowedAuth(config.Agent{Preset: "opencode", Model: "claude-agent/sonnet", PassEnv: []string{"OWN_KEY"}})
	if err != nil {
		t.Fatalf("WithBorrowedAuth: %v", err)
	}
	_, err = withPassedHostEnv(agent, lookupEnvFrom(nil))
	if err == nil || !strings.Contains(err.Error(), "agents.opencode.pass_env lists OWN_KEY") || !strings.Contains(err.Error(), "agents.claude.pass_env lists OWNER_KEY") {
		t.Fatalf("error = %v, want each variable under the key that lists it", err)
	}
}

// A repair Run launches on the host without RunBatch, so it needs the same
// handling of its own.
func TestRunRepair_PassEnv(t *testing.T) {
	newRepair := func(t *testing.T, hostEnv map[string]string) (*Orchestrator, *repairRunnableFactory, *config.Config, string) {
		dir := testenv.MkdirShort(t, "repair-")
		t.Chdir(dir)
		if err := os.WriteFile("opencode", []byte("#!/bin/sh\ncat > /dev/null\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		factory := &repairRunnableFactory{}
		cfg := &config.Config{DefaultAgent: "opencode", Agents: map[string]config.Agent{"opencode": {PassEnv: []string{"REPAIR_API_KEY"}}}}
		o := newTestOrchestrator(nil, &noopRenderer{}, &fakeConfigStore{config: cfg}, &spyEventLog{},
			WithErrorLog(io.Discard), WithRunnableFactory(factory))
		o.lookupEnv = lookupEnvFrom(hostEnv)
		return o, factory, cfg, dir
	}
	req := Request{RunID: "repair-pass-env", PromptConfig: prompt.RenderConfig{TaskPrompt: "repair"}}

	t.Run("launch receives the host value", func(t *testing.T) {
		o, factory, cfg, _ := newRepair(t, map[string]string{"REPAIR_API_KEY": passEnvSentinel})
		if _, err := o.RunRepair(t.Context(), req, cfg); err != nil {
			t.Fatal(err)
		}
		if got := factory.run.env["REPAIR_API_KEY"]; got != passEnvSentinel {
			t.Errorf("REPAIR_API_KEY = %q, want the host value", got)
		}
	})

	t.Run("a missing variable stops it before it prepares anything", func(t *testing.T) {
		o, factory, cfg, dir := newRepair(t, nil)
		_, err := o.RunRepair(t.Context(), req, cfg)
		if err == nil || !strings.Contains(err.Error(), "agents.opencode.pass_env lists REPAIR_API_KEY") {
			t.Fatalf("error = %v, want the missing variable", err)
		}
		if factory.run != nil {
			t.Error("the repair agent was prepared")
		}
		if _, err := os.Stat(filepath.Join(dir, ".sandman", "batches")); !os.IsNotExist(err) {
			t.Errorf("repair artifacts were written: %v", err)
		}
	})
}
