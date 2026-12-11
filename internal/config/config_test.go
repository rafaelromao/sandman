package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

func TestLoad_ExplicitEmptyReviewCommandSelectsBlindReview(t *testing.T) {
	for name, content := range map[string]string{
		"empty":           "review_command: \"\"\n",
		"whitespace-only": "review_command: \"  \"\n",
		"null":            "review_command:\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.EffectiveReviewCommand(); got != "" {
				t.Fatalf("EffectiveReviewCommand = %q, want empty (blind review)", got)
			}
			if got, err := cfg.GetValue("review_command"); err != nil || got != "" {
				t.Fatalf("GetValue(review_command) = %q, %v; want empty", got, err)
			}
		})
	}
}

func TestSetValue_EmptyReviewCommandIsAcceptedAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("review_command: /custom review\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.SetValue("review_command", ""); err != nil {
		t.Fatalf("SetValue: %v", err)
	}
	if got := cfg.EffectiveReviewCommand(); got != "" {
		t.Fatalf("after set, EffectiveReviewCommand = %q, want empty", got)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.EffectiveReviewCommand(); got != "" {
		t.Fatalf("after save+load, EffectiveReviewCommand = %q, want empty", got)
	}
}

func TestLoad_ValidConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
build_tools: go
review_command: /review please
parallel: 3
start_delay: 5
retries: 2
worktree_dir: /tmp/wt
sandbox: worktree
git:
  base_branch: trunk
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultAgent != "opencode" {
		t.Errorf("agent: got %q, want %q", cfg.DefaultAgent, "opencode")
	}
	if cfg.Agent != cfg.DefaultAgent {
		t.Errorf("agent alias: got %q, want %q", cfg.Agent, cfg.DefaultAgent)
	}
	if cfg.BuildTools != "go" {
		t.Errorf("build_tools: got %q, want %q", cfg.BuildTools, "go")
	}
	if cfg.ReviewCommand != "/review please" {
		t.Errorf("review_command: got %q, want %q", cfg.ReviewCommand, "/review please")
	}
	if cfg.DefaultParallel != 3 {
		t.Errorf("parallel: got %d, want %d", cfg.DefaultParallel, 3)
	}
	if cfg.StartDelay != 5 {
		t.Errorf("start_delay: got %d, want %d", cfg.StartDelay, 5)
	}
	if cfg.Retries != 2 {
		t.Errorf("retries: got %d, want %d", cfg.Retries, 2)
	}
	if cfg.WorktreeDir != "/tmp/wt" {
		t.Errorf("worktree_dir: got %q, want %q", cfg.WorktreeDir, "/tmp/wt")
	}
	if cfg.Sandbox != "worktree" {
		t.Errorf("sandbox: got %q, want %q", cfg.Sandbox, "worktree")
	}
	if !cfg.EffectiveCleanupWorktrees() {
		t.Error("cleanup_worktrees defaulted to false, want true")
	}
	if cfg.Git.BaseBranch != "trunk" {
		t.Errorf("git.base_branch: got %q, want %q", cfg.Git.BaseBranch, "trunk")
	}
	if _, ok := cfg.AgentProviders["opencode"]; !ok {
		t.Fatal("expected built-in opencode agent in derived map")
	}
}

func TestConfig_CleanupWorktreesCanBeDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("cleanup_worktrees: false\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.EffectiveCleanupWorktrees() {
		t.Fatal("cleanup_worktrees = true, want false")
	}
	if got, err := cfg.GetValue("cleanup_worktrees"); err != nil || got != "false" {
		t.Fatalf("GetValue(cleanup_worktrees) = %q, %v", got, err)
	}
	if err := cfg.SetValue("cleanup_worktrees", "true"); err != nil {
		t.Fatalf("SetValue(cleanup_worktrees): %v", err)
	}
	if !cfg.EffectiveCleanupWorktrees() {
		t.Fatal("cleanup_worktrees remained false after SetValue")
	}
}

func TestReviewVariantConfigIsOptionalAndTrimmed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("review_variant: '  provider/foo bar  '\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.EffectiveReviewVariant(); got != "provider/foo bar" {
		t.Fatalf("EffectiveReviewVariant = %q, want trimmed value", got)
	}
	if got, err := cfg.GetValue("review_variant"); err != nil || got != "provider/foo bar" {
		t.Fatalf("GetValue(review_variant) = %q, %v", got, err)
	}

	if err := cfg.SetValue("review_variant", "  provider/bar baz  "); err != nil {
		t.Fatalf("SetValue(review_variant): %v", err)
	}
	if got := cfg.ReviewVariant; got != "provider/bar baz" {
		t.Fatalf("ReviewVariant after set = %q, want trimmed value", got)
	}
	if !slices.Contains(SupportedKeys(), "review_variant") {
		t.Fatal("SupportedKeys missing review_variant")
	}
}

func TestReviewVariantConfigDefaultsToEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.EffectiveReviewVariant(); got != "" {
		t.Fatalf("EffectiveReviewVariant = %q, want empty", got)
	}
}

func TestContextRolloverPhraseConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("context_error_phrases:\n  - '  Provider Context Exhausted  '\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.ContextErrorPhrases, []string{"provider context exhausted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ContextErrorPhrases = %#v, want %#v", got, want)
	}
}

func TestContextRolloverPhraseConfigValidation(t *testing.T) {
	for _, content := range []string{
		"context_error_phrases:\n  - '   '\n",
		"context_error_phrases:\n  - ' Provider exhausted '\n  - 'provider EXHAUSTED'\n",
	} {
		t.Run(strings.ReplaceAll(content, "\n", " "), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			if _, err := Load(path); err == nil {
				t.Fatal("Load succeeded, want validation error")
			}
		})
	}
}

func TestLoad_IgnoresLegacyGitAuthorFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `git:
  base_branch: main
  author_name: Dev
  author_email: dev@example.com
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Git.BaseBranch != "main" {
		t.Fatalf("git.base_branch: got %q, want %q", cfg.Git.BaseBranch, "main")
	}
}

func TestLoad_RejectsLegacyGitBranchKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `git:
  default_branch: main
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "git.default_branch was renamed to git.base_branch") {
		t.Fatalf("expected rename error, got %v", err)
	}
}

func TestLoad_DefaultAgentDefaultsToOpenCode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `git:
  base_branch: main
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultAgent != DefaultAgent {
		t.Fatalf("agent: got %q, want %q", cfg.DefaultAgent, DefaultAgent)
	}
}

func TestLoad_RejectsUnknownDefaultAgent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: nonexistent
git:
  base_branch: main
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "agent \"nonexistent\" not found") {
		t.Fatalf("expected unknown agent error, got %v", err)
	}
}

func TestConfig_ResolveAgentProvider_BuiltInPreset(t *testing.T) {
	cfg := &Config{}

	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if agent.Preset != "opencode" {
		t.Errorf("preset: got %q, want %q", agent.Preset, "opencode")
	}
	wantCmd := `opencode run --format json{{if .ContinueFlag}} --continue{{end}}{{if .SessionFlag}} --session {{.SessionFlag}}{{end}}{{if .DangerouslySkipPermissions}} --dangerously-skip-permissions{{end}}{{if .SessionName}} --title '{{.SessionName}}'{{end}}{{if .ModelFlag}} {{.ModelFlag}}{{end}}{{if .VariantFlag}} {{.VariantFlag}}{{end}} < "{{.PromptFile}}"`
	if agent.Command != wantCmd {
		t.Errorf("command: got %q, want %q", agent.Command, wantCmd)
	}
	wantDirs := []string{"~/.config/opencode", "~/.local/share/opencode", "~/.claude", "~/.agents"}
	if !reflect.DeepEqual(agent.ConfigDirs, wantDirs) {
		t.Errorf("config_dirs: got %v, want %v", agent.ConfigDirs, wantDirs)
	}
	if agent.KeychainAuth {
		t.Error("keychain_auth: expected false")
	}
}

func TestBuiltInAgentPresets_OpencodeExcludesMutableState(t *testing.T) {
	preset, ok := BuiltInAgentPresets["opencode"]
	if !ok {
		t.Fatal("expected opencode preset to exist")
	}

	wantExcluded := []string{
		"~/.local/share/opencode/token-optimizer",
		"~/.local/share/opencode/storage",
		"~/.local/share/opencode/snapshot",
		"~/.local/share/opencode/tool-output",
		"~/.local/share/opencode/repos",
		"~/.local/share/opencode/log",
		"~/.local/share/opencode/node_modules",
		"~/.local/share/opencode/opencode.db",
		"~/.local/share/opencode/opencode.db-shm",
		"~/.local/share/opencode/opencode.db-wal",
	}
	for _, want := range wantExcluded {
		if !slices.Contains(preset.SnapshotExcludes, want) {
			t.Errorf("expected SnapshotExcludes to contain %q, got %v", want, preset.SnapshotExcludes)
		}
	}
}

func TestBuiltInAgentPresets_OpencodeLiveMountsDatabase(t *testing.T) {
	preset, ok := BuiltInAgentPresets["opencode"]
	if !ok {
		t.Fatal("expected opencode preset to exist")
	}

	wantLive := []string{
		"~/.local/share/opencode/opencode.db",
		"~/.local/share/opencode/opencode.db-shm",
		"~/.local/share/opencode/opencode.db-wal",
	}
	for _, want := range wantLive {
		if !slices.Contains(preset.LiveMounts, want) {
			t.Errorf("expected LiveMounts to contain %q, got %v", want, preset.LiveMounts)
		}
	}
}

func TestBuiltInAgentPresets_OpencodeEnvPermissionAllowAll(t *testing.T) {
	preset, ok := BuiltInAgentPresets["opencode"]
	if !ok {
		t.Fatal("expected opencode preset to exist")
	}

	raw, ok := preset.Env["OPENCODE_PERMISSION"]
	if !ok {
		t.Fatal("expected opencode preset to set OPENCODE_PERMISSION")
	}

	var parsed map[string]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("OPENCODE_PERMISSION must be valid JSON object: %v\nraw=%s", err, raw)
	}

	wantKeys := []string{"external_directory"}
	if len(parsed) != len(wantKeys) {
		t.Errorf("OPENCODE_PERMISSION map size: got %d, want %d (keys=%v)", len(parsed), len(wantKeys), keysOf(parsed))
	}
	for _, key := range wantKeys {
		value, present := parsed[key]
		if !present {
			t.Errorf("OPENCODE_PERMISSION missing key %q (got keys=%v)", key, keysOf(parsed))
			continue
		}
		if value != "allow" {
			t.Errorf("OPENCODE_PERMISSION[%q]: got %q, want %q", key, value, "allow")
		}
	}

	if _, ok := parsed["external_directory"]; !ok {
		t.Error("OPENCODE_PERMISSION must contain external_directory (the key that caused the observed subagent hang)")
	}
}

func TestAgentWithOverrides_MergesPresetEnv(t *testing.T) {
	preset := AgentPreset{
		DisplayName: "OpenCode",
		Command:     "opencode",
		Env:         map[string]string{"OPENCODE_PERMISSION": OpencodePermissionExternalDirectoryAllow},
	}

	agent := preset.AgentWithOverrides("opencode", Agent{Env: map[string]string{"API_KEY": "abc123"}})
	if agent.Env["OPENCODE_PERMISSION"] != OpencodePermissionExternalDirectoryAllow {
		t.Fatalf("expected preset OPENCODE_PERMISSION to be preserved, got %#v", agent.Env)
	}
	if agent.Env["API_KEY"] != "abc123" {
		t.Fatalf("expected override env to be merged, got %#v", agent.Env)
	}
}

func TestAgentWithOverrides_UserOpencodePermissionOverridesPreset(t *testing.T) {
	preset := AgentPreset{
		DisplayName: "OpenCode",
		Command:     "opencode",
		Env:         map[string]string{"OPENCODE_PERMISSION": OpencodePermissionExternalDirectoryAllow},
	}

	agent := preset.AgentWithOverrides("opencode", Agent{Env: map[string]string{"OPENCODE_PERMISSION": `{"external_directory":"allow","read":"allow"}`}})
	if got := agent.Env["OPENCODE_PERMISSION"]; got != `{"external_directory":"allow","read":"allow"}` {
		t.Fatalf("expected user OPENCODE_PERMISSION to override preset, got %q", got)
	}
	if agent.OpencodePermissionMode != "custom" {
		t.Fatalf("expected custom permission mode, got %q", agent.OpencodePermissionMode)
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestAgent_ConfigFilesCopiedFromPreset(t *testing.T) {
	preset := AgentPreset{
		DisplayName: "test",
		Command:     "test",
		ConfigDirs:  []string{"~/.config/test"},
		ConfigFiles: []string{"~/.config/test.json"},
	}

	agent := preset.Agent("test")
	if len(agent.ConfigFiles) != 1 || agent.ConfigFiles[0] != "~/.config/test.json" {
		t.Errorf("ConfigFiles: got %v, want [\"~/.config/test.json\"]", agent.ConfigFiles)
	}
}

func TestAgentWithOverrides_ConfigFilesOverridden(t *testing.T) {
	preset := AgentPreset{
		DisplayName: "test",
		Command:     "test",
		ConfigDirs:  []string{"~/.config/test"},
		ConfigFiles: []string{"~/.config/test.json"},
	}

	override := Agent{
		ConfigFiles: []string{"~/.custom.json"},
	}

	agent := preset.AgentWithOverrides("test", override)
	if len(agent.ConfigFiles) != 1 || agent.ConfigFiles[0] != "~/.custom.json" {
		t.Errorf("ConfigFiles: got %v, want [\"~/.custom.json\"]", agent.ConfigFiles)
	}
}

func TestLoad_AgentWithKeychainAuth(t *testing.T) {
	cfg := &Config{
		DefaultAgent: "opencode",
		AgentProviders: map[string]Agent{
			"opencode": {
				Preset:       "opencode",
				Command:      "opencode",
				KeychainAuth: true,
			},
		},
	}

	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if agent.Command != "opencode" {
		t.Errorf("agents.opencode.command: got %q, want %q", agent.Command, "opencode")
	}
	if agent.Preset != "opencode" {
		t.Errorf("agents.opencode.preset: got %q, want %q", agent.Preset, "opencode")
	}
	if !agent.KeychainAuth {
		t.Error("agents.opencode.keychain_auth: expected true")
	}
}

func TestLoad_MissingOptionalFields_AppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultParallel != 1 {
		t.Errorf("parallel: got %d, want %d", cfg.DefaultParallel, 1)
	}
	if cfg.BuildTools != DefaultBuildToolsPreset {
		t.Errorf("build_tools: got %q, want %q", cfg.BuildTools, DefaultBuildToolsPreset)
	}
	if cfg.WorktreeDir != ".sandman/worktrees" {
		t.Errorf("worktree_dir: got %q, want %q", cfg.WorktreeDir, ".sandman/worktrees")
	}
	if cfg.Sandbox != "podman" {
		t.Errorf("sandbox: got %q, want %q", cfg.Sandbox, "podman")
	}
	if cfg.Git.BaseBranch != "" {
		t.Errorf("git.base_branch: got %q, want empty until the repository default is resolved", cfg.Git.BaseBranch)
	}
	if cfg.ReviewCommand != "" {
		t.Errorf("review_command: got %q, want empty (blind review)", cfg.ReviewCommand)
	}
	if cfg.Retries != DefaultRetries {
		t.Errorf("retries: got %d, want %d", cfg.Retries, DefaultRetries)
	}
}

func TestLoad_MissingContainerSettings_AppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.ContainerCapacity != 4 {
		t.Errorf("container_capacity: got %d, want %d", cfg.ContainerCapacity, 4)
	}
	if cfg.MaxContainers != 0 {
		t.Errorf("max_containers: got %d, want %d", cfg.MaxContainers, 0)
	}
	if cfg.StartDelay != 0 {
		t.Errorf("start_delay: got %d, want %d", cfg.StartDelay, 0)
	}
}

func TestLoad_MissingRunIdleTimeout_AppliesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RunIdleTimeout != DefaultRunIdleTimeout {
		t.Errorf("run_idle_timeout: got %d, want %d", cfg.RunIdleTimeout, DefaultRunIdleTimeout)
	}
	if DefaultRunIdleTimeout != 3600 {
		t.Errorf("DefaultRunIdleTimeout: got %d, want 3600", DefaultRunIdleTimeout)
	}
}

func TestLoad_MissingReviewTimeout_AppliesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.ReviewTimeout != DefaultReviewTimeout {
		t.Errorf("review_timeout: got %d, want %d", cfg.ReviewTimeout, DefaultReviewTimeout)
	}
}

func TestConfig_ReviewTimeoutGetAndSet(t *testing.T) {
	cfg := &Config{ReviewTimeout: DefaultReviewTimeout}

	if got, err := cfg.GetValue("review_timeout"); err != nil || got != "1800" {
		t.Fatalf("GetValue(review_timeout) = %q, %v", got, err)
	}
	if err := cfg.SetValue("review_timeout", "240"); err != nil {
		t.Fatalf("SetValue(review_timeout): %v", err)
	}
	if got, err := cfg.GetValue("review_timeout"); err != nil || got != "240" {
		t.Fatalf("GetValue(review_timeout) after set = %q, %v", got, err)
	}
	if !slices.Contains(SupportedKeys(), "review_timeout") {
		t.Fatal("SupportedKeys missing review_timeout")
	}
}

func TestLoad_ReviewTimeoutValidation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "below minimum", value: "239", wantErr: "review_timeout must be at least 240 seconds"},
		{name: "zero", value: "0", wantErr: "review_timeout must be at least 240 seconds"},
		{name: "negative", value: "-1", wantErr: "review_timeout must be at least 240 seconds"},
		{name: "string", value: `"240"`, wantErr: "review_timeout"},
		{name: "fraction", value: "240.5", wantErr: "review_timeout"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "agent: opencode\nreview_timeout: " + tt.value + "\n"
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestConfig_SetReviewTimeoutValidation(t *testing.T) {
	cfg := &Config{}
	for _, value := range []string{"239", "0", "-1", "not-a-number"} {
		if err := cfg.SetValue("review_timeout", value); err == nil {
			t.Errorf("SetValue(review_timeout, %q) expected an error", value)
		} else if !strings.Contains(err.Error(), "review_timeout") {
			t.Errorf("SetValue(review_timeout, %q) error = %v, want review_timeout", value, err)
		}
	}
}

func TestLoad_MissingRetries_AppliesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `default_agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Retries != DefaultRetries {
		t.Errorf("retries: got %d, want %d", cfg.Retries, DefaultRetries)
	}
	if DefaultRetries != 3 {
		t.Errorf("DefaultRetries: got %d, want 3", DefaultRetries)
	}
}

func TestLoad_RetriesZeroIsAccepted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `default_agent: opencode
retries: 0
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Retries != 0 {
		t.Errorf("retries: got %d, want 0", cfg.Retries)
	}
}

func TestLoad_RunIdleTimeoutZeroIsAccepted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
run_idle_timeout: 0
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RunIdleTimeout != 0 {
		t.Errorf("run_idle_timeout: got %d, want 0", cfg.RunIdleTimeout)
	}
}

func TestLoad_RunIdleTimeoutPositive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
run_idle_timeout: 600
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RunIdleTimeout != 600 {
		t.Errorf("run_idle_timeout: got %d, want 600", cfg.RunIdleTimeout)
	}
}

func TestLoad_RunIdleTimeoutExplicitOldDefaultIsPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
run_idle_timeout: 1800
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RunIdleTimeout != 1800 {
		t.Errorf("run_idle_timeout: got %d, want explicit value 1800", cfg.RunIdleTimeout)
	}
}

func TestLoad_InvalidContainerSettings_ReturnValidationError(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "negative container capacity",
			content: `agent: opencode
container_capacity: -1
`,
			wantErr: "container_capacity must be 0 or greater",
		},
		{
			name: "negative max containers",
			content: `agent: opencode
max_containers: -1
`,
			wantErr: "max_containers must be 0 or greater",
		},
		{
			name: "negative start delay",
			content: `agent: opencode
start_delay: -1
`,
			wantErr: "start_delay must be 0 or greater",
		},
		{
			name: "negative run idle timeout",
			content: `agent: opencode
run_idle_timeout: -1
`,
			wantErr: "run_idle_timeout must be 0 or greater",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(tt.content), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestLoad_ContainerCapacityZeroIsAccepted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
container_capacity: 0
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.ContainerCapacity != 0 {
		t.Errorf("container_capacity: got %d, want %d", cfg.ContainerCapacity, 0)
	}
}

func TestLoad_NegativeDefaultParallel_DefaultsToOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
parallel: -2
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultParallel != 1 {
		t.Errorf("parallel: got %d, want %d", cfg.DefaultParallel, 1)
	}
}

func TestLoad_MissingFile_ReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonexistent.yaml")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !strings.Contains(err.Error(), "read config") {
		t.Errorf("error message should mention 'read config', got: %v", err)
	}
}

func TestConfig_GetAndSetDefaultAgent(t *testing.T) {
	cfg := &Config{DefaultAgent: DefaultAgent}

	if got, err := cfg.GetValue("agent"); err != nil || got != DefaultAgent {
		t.Fatalf("GetValue(agent) = %q, %v", got, err)
	}
	if got, err := cfg.GetValue("retries"); err != nil || got != "0" {
		t.Fatalf("GetValue(retries) = %q, %v", got, err)
	}
	if err := cfg.SetValue("agent", "opencode"); err != nil {
		t.Fatalf("SetValue(agent): %v", err)
	}
	if cfg.DefaultAgent != "opencode" || cfg.Agent != "opencode" {
		t.Fatalf("agent not updated: %#v", cfg)
	}
	if _, err := cfg.GetValue("default_agent"); err == nil {
		t.Fatal("expected old key to be rejected")
	}
	if err := cfg.SetValue("default_agent", "opencode"); err == nil {
		t.Fatal("expected old key to be rejected")
	}
	if err := cfg.SetValue("retries", "3"); err != nil {
		t.Fatalf("SetValue(retries): %v", err)
	}
	if cfg.Retries != 3 {
		t.Fatalf("retries not updated: %#v", cfg)
	}
}

func TestConfig_GetAndSetBaseBranch(t *testing.T) {
	cfg := &Config{Git: GitConfig{BaseBranch: "main"}}

	if got, err := cfg.GetValue("git.base_branch"); err != nil || got != "main" {
		t.Fatalf("GetValue(git.base_branch) = %q, %v", got, err)
	}
	if err := cfg.SetValue("git.base_branch", "trunk"); err != nil {
		t.Fatalf("SetValue(git.base_branch): %v", err)
	}
	if cfg.Git.BaseBranch != "trunk" {
		t.Fatalf("base_branch not updated: %#v", cfg)
	}
	if _, err := cfg.GetValue("git.default_branch"); err == nil || !strings.Contains(err.Error(), "renamed") {
		t.Fatal("expected old get key to be rejected with rename error")
	}
	if err := cfg.SetValue("git.default_branch", "main"); err == nil || !strings.Contains(err.Error(), "renamed") {
		t.Fatal("expected old set key to be rejected with rename error")
	}
}

func TestBuiltInPresets_AreOnlySupportedAgents(t *testing.T) {
	want := []string{"claude", "opencode", "opencode-v2"}
	got := make([]string, 0, len(BuiltInAgentPresets))
	for name := range BuiltInAgentPresets {
		got = append(got, name)
	}
	if !reflect.DeepEqual(sorted(got), want) {
		t.Fatalf("built-in presets mismatch: got %v, want %v", got, want)
	}
}

func TestLoad_AgentsMapDoesNotPopulateAgentProviders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
agents:
  custom-agent:
    name: custom-agent
    command: custom-command
  another-custom:
    name: another-custom
    preset: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := cfg.AgentProviders["opencode"]; !ok {
		t.Fatal("expected opencode built-in in AgentProviders")
	}
	if _, ok := cfg.AgentProviders["custom-agent"]; ok {
		t.Error("custom-agent should not be in AgentProviders")
	}
	if _, ok := cfg.AgentProviders["another-custom"]; ok {
		t.Error("another-custom should not be in AgentProviders")
	}
}

func TestConfig_ResolveAgentProvider_NonBuiltIn_ReturnsNotFound(t *testing.T) {
	cfg := &Config{}

	_, err := cfg.ResolveAgentProvider("custom-agent")
	if err == nil {
		t.Fatal("expected error for unknown agent")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}

	_, err = cfg.ResolveAgentProvider("another-custom")
	if err == nil {
		t.Fatal("expected error for unknown agent")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func sorted(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

func TestConfig_SetValue(t *testing.T) {
	cfg := &Config{Agent: "opencode"}

	tests := []struct {
		key     string
		value   string
		wantErr bool
	}{
		{"agent", "opencode", false},
		{"build_tools", "go", false},
		{"review_command", "/oc review", false},
		{"review_model", "opencode/big-pickle", false},
		{"parallel", "4", false},
		{"start_delay", "0", false},
		{"start_delay", "5", false},
		{"run_idle_timeout", "0", false},
		{"run_idle_timeout", "1800", false},
		{"retries", "0", false},
		{"retries", "3", false},
		{"container_capacity", "4", false},
		{"container_capacity", "0", false},
		{"max_containers", "0", false},
		{"worktree_dir", "/tmp/wt", false},
		{"sandbox", "podman", false},
		{"git.base_branch", "master", false},
		{"git.default_branch", "master", true},
		{"unknown_key", "value", true},
		{"parallel", "not-a-number", true},
		{"parallel", "-1", true},
		{"start_delay", "not-a-number", true},
		{"start_delay", "-1", true},
		{"run_idle_timeout", "not-a-number", true},
		{"run_idle_timeout", "-1", true},
		{"retries", "-1", true},
		{"container_capacity", "not-a-number", true},
		{"max_containers", "-1", true},
		{"max_containers", "not-a-number", true},
	}

	for _, tt := range tests {
		t.Run(tt.key+"_"+tt.value, func(t *testing.T) {
			// Work on a fresh copy for each test
			c := &Config{Agent: cfg.Agent}
			err := c.SetValue(tt.key, tt.value)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SetValue(%q, %q) error = %v, wantErr %v", tt.key, tt.value, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			got, _ := c.GetValue(tt.key)
			if got != tt.value {
				t.Errorf("after SetValue(%q, %q), GetValue = %q, want %q", tt.key, tt.value, got, tt.value)
			}
		})
	}
}

func TestLoad_DefaultModelAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultModel != "" {
		t.Fatalf("model: got %q, want empty string to preserve per-agent model", cfg.DefaultModel)
	}
}

func TestLoad_ModelEmptyPreservesPerAgentModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
model: ""
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultModel != "" {
		t.Fatalf("model: got %q, want empty string to preserve per-agent model", cfg.DefaultModel)
	}
}

func TestLoad_ModelFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
model: openai/gpt-4.1
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultModel != "openai/gpt-4.1" {
		t.Fatalf("model: got %q, want %q", cfg.DefaultModel, "openai/gpt-4.1")
	}
}

func TestLoad_DefaultReviewParallelFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
parallel_reviews: 8
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultReviewParallel != 8 {
		t.Fatalf("parallel_reviews: got %d, want %d", cfg.DefaultReviewParallel, 8)
	}
}

func TestLoad_DefaultReviewParallelNotSet_RawZero(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultReviewParallel != DefaultReviewParallel {
		t.Fatalf("parallel_reviews: got %d, want %d", cfg.DefaultReviewParallel, DefaultReviewParallel)
	}
	if got := cfg.EffectiveReviewParallel(); got != DefaultReviewParallel {
		t.Fatalf("EffectiveReviewParallel: got %d, want %d", got, DefaultReviewParallel)
	}
}

func TestLoad_NegativeDefaultReviewParallel_RawNegative(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
parallel_reviews: -2
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultReviewParallel != DefaultReviewParallel {
		t.Fatalf("parallel_reviews: got %d, want %d", cfg.DefaultReviewParallel, DefaultReviewParallel)
	}
	if got := cfg.EffectiveReviewParallel(); got != DefaultReviewParallel {
		t.Fatalf("EffectiveReviewParallel: got %d, want %d", got, DefaultReviewParallel)
	}
}

func TestLoad_ParallelFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
parallel: 8
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultParallel != 8 {
		t.Fatalf("parallel: got %d, want %d", cfg.DefaultParallel, 8)
	}
}

func TestDefaultParallelConstant(t *testing.T) {
	if DefaultParallel != 1 {
		t.Fatalf("DefaultParallel: got %d, want 1", DefaultParallel)
	}
}

func TestDefaultReviewParallelConstant(t *testing.T) {
	if DefaultReviewParallel != 1 {
		t.Fatalf("DefaultReviewParallel: got %d, want 1", DefaultReviewParallel)
	}
}

func TestDefaultModelConstant(t *testing.T) {
	if DefaultModel != "opencode/big-pickle" {
		t.Fatalf("DefaultModel: got %q, want %q", DefaultModel, "opencode/big-pickle")
	}
}

func TestConfig_GetAndSetModel(t *testing.T) {
	cfg := &Config{DefaultModel: DefaultModel}

	if got, err := cfg.GetValue("model"); err != nil || got != DefaultModel {
		t.Fatalf("GetValue(model) = %q, %v", got, err)
	}
	if err := cfg.SetValue("model", "openai/gpt-4.1"); err != nil {
		t.Fatalf("SetValue(model): %v", err)
	}
	if cfg.DefaultModel != "openai/gpt-4.1" {
		t.Fatalf("model not updated: %#v", cfg)
	}
}

func TestConfig_GetAndSetVariantTrimsOpaqueValue(t *testing.T) {
	cfg := &Config{}

	if got, err := cfg.GetValue("variant"); err != nil || got != "" {
		t.Fatalf("GetValue(variant) = %q, %v", got, err)
	}
	if err := cfg.SetValue("variant", "  provider-specific/foo bar  "); err != nil {
		t.Fatalf("SetValue(variant): %v", err)
	}
	if cfg.Variant != "provider-specific/foo bar" {
		t.Fatalf("variant not trimmed: %q", cfg.Variant)
	}
}

func TestLoad_TrimsVariantAndDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("variant: '  provider/foo  '\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Variant != "provider/foo" {
		t.Fatalf("variant = %q, want trimmed value", cfg.Variant)
	}

	if err := os.WriteFile(path, []byte("model: opencode/big-pickle\n"), 0644); err != nil {
		t.Fatalf("write default config: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.Variant != "" {
		t.Fatalf("default variant = %q, want empty", cfg.Variant)
	}
}

func TestConfig_GetAndSetParallel(t *testing.T) {
	cfg := &Config{DefaultParallel: DefaultParallel}

	if got, err := cfg.GetValue("parallel"); err != nil || got != "1" {
		t.Fatalf("GetValue(parallel) = %q, %v", got, err)
	}
	if err := cfg.SetValue("parallel", "8"); err != nil {
		t.Fatalf("SetValue(parallel): %v", err)
	}
	if cfg.DefaultParallel != 8 {
		t.Fatalf("parallel not updated: %#v", cfg)
	}
	if err := cfg.SetValue("parallel", "-1"); err == nil {
		t.Fatal("expected error for negative parallel")
	}
}

func TestLoad_ReviewModelFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
model: openai/gpt-4.1
review_model: openai/gpt-5
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultReviewModel != "openai/gpt-5" {
		t.Errorf("review_model: got %q, want %q", cfg.DefaultReviewModel, "openai/gpt-5")
	}
}

func TestLoad_ReviewModelDefaultsToDefaultReviewModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
model: openai/gpt-4.1
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DefaultReviewModel != DefaultReviewModel {
		t.Errorf("review_model fallback: got %q, want %q", cfg.DefaultReviewModel, DefaultReviewModel)
	}
}

func TestConfig_ReviewAgentAndModelResolution(t *testing.T) {
	tests := []struct {
		name         string
		defaultAgent string
		defaultModel string
		reviewModel  string
		wantAgent    string
		wantModel    string
	}{
		{
			name:         "review defaults follow configured agent preset",
			defaultAgent: "opencode",
			defaultModel: "openai/gpt-5",
			wantAgent:    "opencode",
			wantModel:    DefaultReviewModel,
		},
		{
			name:         "review default ignores implementation model",
			defaultAgent: "claude",
			defaultModel: "opus",
			wantAgent:    "claude",
			wantModel:    "sonnet",
		},
		{
			name:         "explicit review model wins",
			defaultAgent: "claude",
			defaultModel: "sonnet",
			reviewModel:  "openai/gpt-5",
			wantAgent:    "claude",
			wantModel:    "openai/gpt-5",
		},
		{
			name:         "empty agent uses default preset",
			defaultAgent: "",
			wantAgent:    DefaultAgent,
			wantModel:    DefaultReviewModel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				DefaultAgent:       tt.defaultAgent,
				DefaultModel:       tt.defaultModel,
				DefaultReviewModel: tt.reviewModel,
			}

			if got := cfg.EffectiveReviewAgent(); got != tt.wantAgent {
				t.Errorf("EffectiveReviewAgent: got %q, want %q", got, tt.wantAgent)
			}
			if got := cfg.EffectiveReviewModel(); got != tt.wantModel {
				t.Errorf("EffectiveReviewModel: got %q, want %q", got, tt.wantModel)
			}
		})
	}
}

func TestConfig_SetAgentUpdatesDerivedReviewModelDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if err := cfg.SetValue("agent", "claude"); err != nil {
		t.Fatalf("set agent: %v", err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if got := cfg.EffectiveReviewModel(); got != "sonnet" {
		t.Fatalf("review model after changing agent = %q, want %q", got, "sonnet")
	}
}

func TestConfig_SetAgentPreservesExplicitReviewModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\nreview_model: openai/gpt-5\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if err := cfg.SetValue("agent", "claude"); err != nil {
		t.Fatalf("set agent: %v", err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if got := cfg.EffectiveReviewModel(); got != "openai/gpt-5" {
		t.Fatalf("explicit review model after changing agent = %q, want %q", got, "openai/gpt-5")
	}
}

func TestConfig_LegacyReviewAgentIsIgnoredAndUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("agent: claude\nreview_agent: opencode\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config with legacy key: %v", err)
	}
	if cfg.EffectiveReviewAgent() != "claude" {
		t.Fatalf("effective review agent = %q, want configured agent %q", cfg.EffectiveReviewAgent(), "claude")
	}
	if _, err := cfg.GetValue("review_agent"); err == nil {
		t.Fatal("GetValue(review_agent) succeeded, want unknown-key error")
	}
	if err := cfg.SetValue("review_agent", "opencode"); err == nil {
		t.Fatal("SetValue(review_agent) succeeded, want unknown-key error")
	}
	for _, key := range SupportedKeys() {
		if key == "review_agent" {
			t.Fatal("review_agent remains in supported keys")
		}
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(data), "review_agent") {
		t.Fatalf("saved config retained legacy key:\n%s", data)
	}
}

func TestConfig_GetAndSetParallelReviews(t *testing.T) {
	cfg := &Config{DefaultReviewParallel: 0}

	if got, err := cfg.GetValue("parallel_reviews"); err != nil || got != "1" {
		t.Fatalf("GetValue(parallel_reviews) = %q, %v", got, err)
	}
	if err := cfg.SetValue("parallel_reviews", "8"); err != nil {
		t.Fatalf("SetValue(parallel_reviews): %v", err)
	}
	if cfg.DefaultReviewParallel != 8 {
		t.Fatalf("parallel_reviews not updated: %#v", cfg)
	}
	if got, err := cfg.GetValue("parallel_reviews"); err != nil || got != "8" {
		t.Fatalf("GetValue(parallel_reviews) after set = %q, %v", got, err)
	}
}

func TestConfig_SetValueParallelReviews_Invalid(t *testing.T) {
	cfg := &Config{}

	tests := []struct {
		value   string
		wantErr string
	}{
		{"-1", "must be greater than 0"},
		{"0", "must be greater than 0"},
		{"not-a-number", "invalid value"},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			err := cfg.SetValue("parallel_reviews", tt.value)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestConfig_EffectiveReviewParallel(t *testing.T) {
	tests := []struct {
		name           string
		reviewParallel int
		parallel       int
		nilConfig      bool
		want           int
	}{
		{
			name:           "explicit review_parallel wins",
			reviewParallel: 8,
			parallel:       6,
			want:           8,
		},
		{
			name:           "falls back to default when review_parallel is zero",
			reviewParallel: 0,
			parallel:       6,
			want:           DefaultReviewParallel,
		},
		{
			name:           "falls back to default when review_parallel is negative",
			reviewParallel: -1,
			parallel:       6,
			want:           DefaultReviewParallel,
		},
		{
			name:           "falls back to default when both are zero",
			reviewParallel: 0,
			parallel:       0,
			want:           DefaultReviewParallel,
		},
		{
			name:           "default when nil config",
			reviewParallel: 0,
			parallel:       0,
			nilConfig:      true,
			want:           DefaultReviewParallel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg *Config
			if tt.nilConfig {
				cfg = nil
			} else {
				cfg = &Config{
					DefaultReviewParallel: tt.reviewParallel,
					DefaultParallel:       tt.parallel,
				}
			}
			if got := cfg.EffectiveReviewParallel(); got != tt.want {
				t.Errorf("EffectiveReviewParallel: got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAndSetReviewModel(t *testing.T) {
	cfg := &Config{DefaultAgent: "opencode", DefaultModel: "opencode/big-pickle"}

	if got, err := cfg.GetValue("review_model"); err != nil || got != "opencode/big-pickle" {
		t.Fatalf("GetValue(review_model) = %q, %v", got, err)
	}

	if err := cfg.SetValue("review_model", "openai/gpt-5"); err != nil {
		t.Fatalf("SetValue(review_model): %v", err)
	}
	if cfg.DefaultReviewModel != "openai/gpt-5" {
		t.Fatalf("review_model not updated: %#v", cfg)
	}
}

// TestSave_AtomicRenameLeavesPreviousIntact asserts that Save writes the
// destination through a unique temp file, so a previous-good file at the
// destination is either fully replaced with the new contents or left intact
// (never a torn mix), and no .tmp* siblings remain in the directory.
func TestSave_AtomicRenameLeavesPreviousIntact(t *testing.T) {
	t.Run("happy path replaces stale destination atomically", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yml")
		prevContent := `agent: opencode
git:
  base_branch: main
parallel: 1
`
		if err := os.WriteFile(path, []byte(prevContent), 0644); err != nil {
			t.Fatalf("write stale config: %v", err)
		}

		newCfg := &Config{
			DefaultAgent:    "opencode",
			DefaultParallel: 7,
			Git:             GitConfig{BaseBranch: "main"},
		}
		if err := Save(path, newCfg); err != nil {
			t.Fatalf("Save: %v", err)
		}

		loaded, err := Load(path)
		if err != nil {
			t.Fatalf("Load after Save: %v", err)
		}
		if loaded.DefaultParallel != 7 {
			t.Errorf("DefaultParallel after Save: got %d, want 7 (torn mix would decode to stale value)", loaded.DefaultParallel)
		}
		if loaded.DefaultAgent != "opencode" {
			t.Errorf("DefaultAgent after Save: got %q, want %q", loaded.DefaultAgent, "opencode")
		}

		matches, err := filepath.Glob(filepath.Join(dir, "*.tmp.*"))
		if err != nil {
			t.Fatalf("glob tmp files: %v", err)
		}
		if len(matches) != 0 {
			t.Errorf("temp files still exist after Save: %v", matches)
		}
	})

	t.Run("rename failure leaves previous file intact and no leftover tmp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yml")
		prevContent := `agent: opencode
git:
  base_branch: main
`
		if err := os.WriteFile(path, []byte(prevContent), 0644); err != nil {
			t.Fatalf("write prev: %v", err)
		}

		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("not a dir"), 0644); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		dst := filepath.Join(blocker, "config.yml")

		newCfg := &Config{
			DefaultAgent: "opencode",
			Git:          GitConfig{BaseBranch: "main"},
		}
		if err := Save(dst, newCfg); err == nil {
			t.Fatal("expected Save to fail when destination parent is a regular file")
		}

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read previous file: %v", err)
		}
		if string(got) != prevContent {
			t.Errorf("previous file mutated on failed Save\n got: %q\nwant: %q", got, prevContent)
		}

		matches, err := filepath.Glob(filepath.Join(dir, "*.tmp.*"))
		if err != nil {
			t.Fatalf("glob tmp files: %v", err)
		}
		if len(matches) != 0 {
			t.Errorf("temp files leaked into dir after failed Save: %v", matches)
		}
	})
}

func TestConfig_StatusLabelsIsOptInAndValidated(t *testing.T) {
	load := func(t *testing.T, body string) (*Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return Load(path)
	}

	t.Run("defaults to off", func(t *testing.T) {
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.EffectiveStatusLabels() {
			t.Fatal("status_labels defaulted to true, want false")
		}
		if got, err := cfg.GetValue("status_labels"); err != nil || got != "false" {
			t.Fatalf("GetValue(status_labels) = %q, %v; want false", got, err)
		}
	})

	t.Run("loads true", func(t *testing.T) {
		cfg, err := load(t, "status_labels: true\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.EffectiveStatusLabels() {
			t.Fatal("status_labels = false, want true")
		}
		if got, err := cfg.GetValue("status_labels"); err != nil || got != "true" {
			t.Fatalf("GetValue(status_labels) = %q, %v; want true", got, err)
		}
	})

	t.Run("loads explicit false", func(t *testing.T) {
		cfg, err := load(t, "status_labels: false\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.EffectiveStatusLabels() {
			t.Fatal("status_labels = true, want false")
		}
	})

	t.Run("rejects a non-boolean value at load", func(t *testing.T) {
		_, err := load(t, "status_labels: sometimes\n")
		if err == nil {
			t.Fatal("Load accepted status_labels: sometimes")
		}
		if !strings.Contains(err.Error(), "status_labels") {
			t.Fatalf("Load error %q does not name status_labels", err)
		}
	})

	t.Run("round-trips through SetValue and Save", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("status_labels", "true"); err != nil {
			t.Fatalf("SetValue(status_labels, true): %v", err)
		}
		if !cfg.EffectiveStatusLabels() {
			t.Fatal("status_labels remained false after SetValue true")
		}
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		reloaded, err := Load(path)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		if !reloaded.EffectiveStatusLabels() {
			t.Fatal("status_labels did not survive Save and Load")
		}
		if err := reloaded.SetValue("status_labels", "false"); err != nil {
			t.Fatalf("SetValue(status_labels, false): %v", err)
		}
		if reloaded.EffectiveStatusLabels() {
			t.Fatal("status_labels remained true after SetValue false")
		}
	})

	t.Run("SetValue refuses a non-boolean", func(t *testing.T) {
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("status_labels", "sometimes"); err == nil {
			t.Fatal("SetValue accepted status_labels=sometimes")
		}
		if cfg.EffectiveStatusLabels() {
			t.Fatal("a refused SetValue changed status_labels")
		}
	})

	t.Run("is a supported key", func(t *testing.T) {
		for _, key := range SupportedKeys() {
			if key == "status_labels" {
				return
			}
		}
		t.Fatal("SupportedKeys does not list status_labels")
	})

	t.Run("nil config is off", func(t *testing.T) {
		var cfg *Config
		if cfg.EffectiveStatusLabels() {
			t.Fatal("nil config reported status_labels on")
		}
	})
}
