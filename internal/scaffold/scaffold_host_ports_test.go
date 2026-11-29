package scaffold

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

// sandbox_host_ports is opt-in: init never writes it, and re-running init
// keeps the ports a user configured.

func TestScaffold_FreshConfigOmitsSandboxHostPorts(t *testing.T) {
	dir := t.TempDir()
	scaffoldBaseBranch(t, dir, Options{}, &fakeGitOps{isRepo: true, defaultBranch: "main"})

	raw, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if strings.Contains(string(raw), "sandbox_host_ports") {
		t.Fatalf("a fresh config must not write sandbox_host_ports:\n%s", raw)
	}
}

func TestScaffold_ReInitKeepsSandboxHostPorts(t *testing.T) {
	for _, opts := range []Options{{}, {BaseBranch: "develop"}, {Agent: "claude"}} {
		dir := t.TempDir()
		writeExistingConfig(t, dir, &config.Config{DefaultAgent: "opencode", ReviewCommand: "/oc review", SandboxHostPorts: []int{18080, 11435}, Git: config.GitConfig{BaseBranch: "main"}})
		scaffoldBaseBranch(t, dir, opts, &fakeGitOps{isRepo: true})

		cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if want := []int{18080, 11435}; !slices.Equal(cfg.SandboxHostPorts, want) {
			t.Errorf("init %+v: sandbox_host_ports = %v, want the preserved %v", opts, cfg.SandboxHostPorts, want)
		}
	}
}
