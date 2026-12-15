package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodePreset(t *testing.T) {
	cfg := &Config{}
	cfg.DefaultAgent, cfg.DefaultReviewAgent = "opencode", "opencode"
	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatal(err)
	}
	if agent.Preset != "opencode" || !strings.Contains(agent.Command, "--auto") || strings.Contains(agent.Command, "--variant") || strings.Contains(agent.Command, "--dangerously-skip-permissions") {
		t.Fatalf("wrong OpenCode command: %+v", agent)
	}
	if _, found := agent.Env["OPENCODE_PERMISSION"]; found {
		t.Fatal("OpenCode inherited v1 permission defaults")
	}
	preset := BuiltInAgentPresets[agent.Preset]
	if preset.DisplayName != "OpenCode" {
		t.Fatalf("display name = %q, want OpenCode", preset.DisplayName)
	}
	if len(preset.LiveMounts) != 0 || len(preset.LiveMountDirs) != 1 || preset.LiveMountDirs[0] != "~/.local/share/opencode" {
		t.Fatalf("OpenCode must share the data directory for newly created sidecars: files=%v dirs=%v", preset.LiveMounts, preset.LiveMountDirs)
	}
}

func TestResolveAgentProvider_AliasResolvesToOpenCode(t *testing.T) {
	agent, err := (&Config{}).ResolveAgentProvider("opencode-v2")
	if err != nil {
		t.Fatal(err)
	}
	if agent.Preset != "opencode" || agent.Command != BuiltInAgentPresets["opencode"].Command {
		t.Fatalf("alias resolved to %+v, want the opencode preset", agent)
	}
}

func TestLoad_OpenCodeV2AliasNormalizesWithOneWarning(t *testing.T) {
	cfg, err := loadConfigText(t, `agent: opencode-v2
review_agent: opencode-v2
agents:
  opencode-v2:
    model: opencode/custom
  mine:
    preset: opencode-v2
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.DefaultAgent != "opencode" || cfg.Agent != "opencode" || cfg.DefaultReviewAgent != "opencode" {
		t.Fatalf("agents = %q/%q/%q, want opencode", cfg.DefaultAgent, cfg.Agent, cfg.DefaultReviewAgent)
	}
	if _, kept := cfg.Agents["opencode-v2"]; kept || cfg.Agents["opencode"].Model != "opencode/custom" {
		t.Fatalf("agents map was not canonicalized: %+v", cfg.Agents)
	}
	if cfg.Agents["mine"].Preset != "opencode" {
		t.Fatalf("preset = %q, want opencode", cfg.Agents["mine"].Preset)
	}
	if len(cfg.Warnings) != 1 || strings.Contains(cfg.Warnings[0], "\n") || !strings.Contains(cfg.Warnings[0], "opencode-v2") || !strings.Contains(cfg.Warnings[0], "deprecated") {
		t.Fatalf("warnings = %q, want one one-line deprecation warning", cfg.Warnings)
	}
}

func TestLoad_CanonicalConfigHasNoWarning(t *testing.T) {
	cfg, err := loadConfigText(t, "agent: opencode\nreview_agent: claude\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("warnings = %q, want none", cfg.Warnings)
	}
}

func TestLoad_WithoutAgentFallsBackToOpenCodeV2(t *testing.T) {
	cfg, err := loadConfigText(t, "parallel: 2\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	agent, err := cfg.ResolveAgentProvider(cfg.DefaultAgent)
	if err != nil || cfg.DefaultAgent != "opencode" || !strings.Contains(agent.Command, "--auto") {
		t.Fatalf("default agent = %q, %+v, %v; want OpenCode v2", cfg.DefaultAgent, agent, err)
	}
}

func TestSave_RewritesOpenCodeV2Alias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	text := "agent: opencode-v2\nreview_agent: opencode-v2\nagents:\n  opencode-v2:\n    model: opencode/custom\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if err := Save(path, cfg); err != nil {
		t.Fatalf("save: %v", err)
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "opencode-v2") {
		t.Fatalf("saved config still names the alias:\n%s", saved)
	}
	reloaded, err := Load(path)
	if err != nil || len(reloaded.Warnings) != 0 || reloaded.DefaultAgent != "opencode" || reloaded.Agents["opencode"].Model != "opencode/custom" {
		t.Fatalf("reloaded = %+v, %v", reloaded, err)
	}
}

func TestLoad_OpenCodeV2AliasCollisionIsRejected(t *testing.T) {
	_, err := loadConfigText(t, "agents:\n  opencode:\n    model: opencode/one\n  opencode-v2:\n    model: opencode/two\n")
	if err == nil || !strings.Contains(err.Error(), "agents.opencode") || !strings.Contains(err.Error(), "agents.opencode-v2") {
		t.Fatalf("error = %v, want a collision naming both agents entries", err)
	}
}

func TestSetValue_AgentAliasIsStoredCanonically(t *testing.T) {
	cfg := &Config{}
	for _, key := range []string{"agent", "review_agent"} {
		if err := cfg.SetValue(key, "opencode-v2"); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	if cfg.DefaultAgent != "opencode" || cfg.Agent != "opencode" || cfg.DefaultReviewAgent != "opencode" {
		t.Fatalf("stored %q/%q/%q, want opencode", cfg.DefaultAgent, cfg.Agent, cfg.DefaultReviewAgent)
	}
}
