package batch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

// sandbox_host_ports reaches every container a batch starts, for `sandman
// run` and the review daemon alike, because both start containers through
// RunBatch. A runtime that cannot forward the ports is refused before any
// image build or container start.

func fakeRuntimePath(t *testing.T, binaries ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range binaries {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("HOME", t.TempDir())
}

func runHostPortsBatch(t *testing.T, cfgSandbox, reqSandbox string, sandboxes *fakeSandboxFactory) (*fakeContainerStarter, error) {
	t.Helper()
	starter := &fakeContainerStarter{container: &fakeContainerForOrchestrator{id: "shared123"}}
	o := newTestOrchestrator(&fakeGitHubClient{Issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}}},
		&noopRenderer{}, &fakeConfigStore{config: &config.Config{
			Agent: "test-agent", Sandbox: cfgSandbox, SandboxHostPorts: []int{18080, 11435},
			WorktreeDir: ".sandman/worktrees", Git: config.GitConfig{BaseBranch: "main"},
			AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
		}}, nil,
		WithSandboxFactory(sandboxes),
		WithContainerRuntimeFactory(&fakeContainerRuntimeFactory{starter: starter}),
	)
	_, err := o.RunBatch(context.Background(), Request{Issues: []int{42}, Sandbox: reqSandbox})
	return starter, err
}

func TestRunBatch_ForwardsSandboxHostPortsToPodmanContainers(t *testing.T) {
	chdirTempRepo(t)

	fakeRuntimePath(t, "podman")

	starter, _ := runHostPortsBatch(t, "podman", "", &fakeSandboxFactory{sandbox: &fakeSandbox{}})

	if !starter.startCalled {
		t.Fatal("expected the podman container to start")
	}
	if want := []int{18080, 11435}; !slices.Equal(starter.startOpts.HostPorts, want) {
		t.Fatalf("HostPorts = %v, want %v", starter.startOpts.HostPorts, want)
	}
}

func TestRunBatch_RefusesSandboxHostPortsOnDocker(t *testing.T) {
	for _, tc := range []struct {
		name, cfgSandbox, reqSandbox string
		binaries                     []string
	}{
		{name: "docker requested", cfgSandbox: "podman", reqSandbox: "docker", binaries: []string{"podman", "docker"}},
		{name: "podman default falls back to docker", cfgSandbox: "podman", binaries: []string{"docker"}},
		{name: "unset sandbox falls back to docker", binaries: []string{"docker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRuntimePath(t, tc.binaries...)

			starter, err := runHostPortsBatch(t, tc.cfgSandbox, tc.reqSandbox, &fakeSandboxFactory{sandbox: &fakeSandbox{}})

			if err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") || !strings.Contains(err.Error(), "docker") {
				t.Fatalf("error = %v, want a refusal naming sandbox_host_ports and docker", err)
			}
			if starter.buildImageCount != 0 || starter.startCalled {
				t.Fatalf("refused batch built %d images and started=%v; want neither", starter.buildImageCount, starter.startCalled)
			}
		})
	}
}

func TestRunBatch_WorktreeSandboxIgnoresSandboxHostPorts(t *testing.T) {
	chdirTempRepo(t)

	fakeRuntimePath(t)

	worktree := &fakeSandbox{}
	starter, err := runHostPortsBatch(t, "worktree", "", &fakeSandboxFactory{sandbox: worktree})

	if err != nil && strings.Contains(err.Error(), "sandbox_host_ports") {
		t.Fatalf("worktree sandbox refused host ports: %v", err)
	}
	worktree.mu.Lock()
	started := worktree.startCalled
	worktree.mu.Unlock()
	if !started {
		t.Fatalf("the worktree sandbox never started (err %v); host ports must not stop a worktree batch", err)
	}
	if starter.buildImageCount != 0 || starter.startCalled {
		t.Fatal("worktree sandbox must not use the container runtime")
	}
}
