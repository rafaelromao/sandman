package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/skill"
)

func TestConfigGet_NoArgsReturnsUsageError(t *testing.T) {
	var buf bytes.Buffer
	cmd := NewConfigGetCmd(&fakeStore{config: &config.Config{}})
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when no key provided")
	}
	var target *UsageError
	if !errors.As(err, &target) {
		t.Fatalf("expected *UsageError, got %T: %v", err, err)
	}
}

func TestConfigSet_NoArgsReturnsUsageError(t *testing.T) {
	var buf bytes.Buffer
	cmd := NewConfigSetCmd(&fakeStore{config: &config.Config{}})
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when no key/value provided")
	}
	var target *UsageError
	if !errors.As(err, &target) {
		t.Fatalf("expected *UsageError, got %T: %v", err, err)
	}
}

func TestConfigSet_OneArgReturnsUsageError(t *testing.T) {
	var buf bytes.Buffer
	cmd := NewConfigSetCmd(&fakeStore{config: &config.Config{}})
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"agent"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when only key provided")
	}
	var target *UsageError
	if !errors.As(err, &target) {
		t.Fatalf("expected *UsageError, got %T: %v", err, err)
	}
}

func TestConfigGet_DefaultAgent(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode"},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"agent"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "opencode") {
		t.Errorf("expected output to contain 'opencode', got: %q", buf.String())
	}
}

func TestConfigGet_MaxContainers(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", MaxContainers: 0},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"max_containers"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "0") {
		t.Errorf("expected output to contain '0', got: %q", buf.String())
	}
}

func TestConfigGet_BuildTools(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", BuildTools: "go"},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"build_tools"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "go") {
		t.Errorf("expected output to contain 'go', got: %q", buf.String())
	}
}

func TestConfigGet_ReviewCommand(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", ReviewCommand: "/review please"},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"review_command"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "/review please") {
		t.Errorf("expected output to contain review command, got: %q", buf.String())
	}
}

func TestConfigGet_ContainerCapacity(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", ContainerCapacity: 4},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"container_capacity"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "4") {
		t.Errorf("expected output to contain '4', got: %q", buf.String())
	}
}

func TestConfigGet_StartDelay(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", StartDelay: 12},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"start_delay"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "12") {
		t.Errorf("expected output to contain '12', got: %q", buf.String())
	}
}

func TestConfigGet_RunIdleTimeout(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode", RunIdleTimeout: config.DefaultRunIdleTimeout},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"run_idle_timeout"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "3600") {
		t.Errorf("expected output to contain '3600', got: %q", buf.String())
	}
}

func TestConfigGet_UnknownKey_ReturnsError(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{
		config: &config.Config{DefaultAgent: "opencode", Agent: "opencode"},
	}
	cmd := NewConfigGetCmd(store)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"unknown_key"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "unknown config key") {
		t.Errorf("expected error to mention 'unknown config key', got: %v", err)
	}
}

func TestConfigList_PrintsSupportedKeysAndEffectiveValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `agent: opencode
model: openai/gpt-4.1
build_tools: go
review_command: /review please
parallel: 3
start_delay: 5
container_capacity: 7
max_containers: 2
worktree_dir: /tmp/wt
sandbox: worktree
sandbox_host_ports: [18080, 11435]
git:
  base_branch: trunk
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var buf bytes.Buffer
	cmd := NewConfigListCmd(&config.FileStore{Path: path})
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{
		"agent: opencode",
		"model: openai/gpt-4.1",
		"variant: ",
		"review_model: opencode/big-pickle",
		"review_variant: ",
		"build_tools: go",
		"review_command: /review please",
		"parallel: 3",
		"parallel_reviews: 1",
		"start_delay: 5",
		"run_idle_timeout: 3600",
		"review_timeout: 1800",
		"retries: 3",
		"container_capacity: 7",
		"max_containers: 2",
		"worktree_dir: /tmp/wt",
		"sandbox: worktree",
		"sandbox_host_ports: 18080,11435",
		"cleanup_worktrees: true",
		"status_labels: false",
		"task_compact_bytes: 49152",
		"git.base_branch: trunk",
	}

	got := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if strings.Contains(buf.String(), "review_agent") {
		t.Fatalf("config list exposed unsupported review_agent key: %q", buf.String())
	}
	if len(got) != len(want) {
		t.Fatalf("unexpected line count: got %d, want %d; output: %q", len(got), len(want), buf.String())
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestConfigList_LoadError_ReturnsError(t *testing.T) {
	var buf bytes.Buffer
	cmd := NewConfigListCmd(&fakeStore{err: fmt.Errorf("boom")})
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when config load fails")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected load error to surface, got: %v", err)
	}
}

func TestConfigSet_AgentRequiresInit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := "agent: opencode\n"
	if err := os.WriteFile(path, []byte(original), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"agent", "opencode"})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "sandman init --agent") {
		t.Fatalf("config set agent error = %v, want init guidance", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if string(data) != original {
		t.Fatalf("config.yaml changed to %q, want unchanged %q", data, original)
	}
}

func TestConfigSet_BuildTools_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"build_tools", "go"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.BuildTools != "go" {
		t.Errorf("build_tools: got %q, want %q", cfg.BuildTools, "go")
	}
}

// The shared skill tree is repository-independent, so a repository's review
// command lives only in its configuration and changing it leaves the shared
// skills untouched.
func TestConfigSet_ReviewCommand_SavesWithoutSyncingSkills(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\nreview_command: /old review\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	oldSync := syncSandmanSkill
	syncSandmanSkill = func(skill.SyncOptions) error {
		t.Error("config set review_command must not synchronize the shared skills")
		return fmt.Errorf("unexpected skill sync")
	}
	t.Cleanup(func() { syncSandmanSkill = oldSync })

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"review_command", `@bot "$x" review`})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.ReviewCommand != `@bot "$x" review` {
		t.Errorf("review_command: got %q, want %q", cfg.ReviewCommand, `@bot "$x" review`)
	}
}

func TestConfigSet_StartDelay_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"start_delay", "9"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.StartDelay != 9 {
		t.Errorf("start_delay: got %d, want %d", cfg.StartDelay, 9)
	}
}

func TestConfigSet_StatusLabels_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"status_labels", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if !cfg.EffectiveStatusLabels() {
		t.Error("status_labels: got false after config set status_labels true")
	}

	cmd = NewConfigSetCmd(store)
	cmd.SetArgs([]string{"status_labels", "sometimes"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil {
		t.Fatal("config set accepted status_labels=sometimes")
	}
	cfg, err = config.Load(path)
	if err != nil {
		t.Fatalf("reload config after refused set: %v", err)
	}
	if !cfg.EffectiveStatusLabels() {
		t.Error("a refused config set changed status_labels")
	}
}

func TestConfigSet_ReviewTimeout_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetArgs([]string{"review_timeout", "600"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.ReviewTimeout != 600 {
		t.Errorf("review_timeout: got %d, want 600", cfg.ReviewTimeout)
	}
}

func TestConfigSet_UnknownKey_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"unknown_key", "value"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "unknown config key") {
		t.Errorf("expected error to mention 'unknown config key', got: %v", err)
	}
}

func TestConfigSet_DefaultParallel_InvalidValue_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"parallel", "not-a-number"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for invalid parallel")
	}
	if !strings.Contains(err.Error(), "invalid value for parallel") {
		t.Errorf("expected error to mention 'invalid value for parallel', got: %v", err)
	}
}

func TestConfigSet_DefaultParallel_NegativeValue_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"parallel", "-1"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for negative parallel")
	}
	if !strings.Contains(err.Error(), "must be greater than 0") {
		t.Errorf("expected error to mention 'must be greater than 0', got: %v", err)
	}
}

func TestConfigSet_GitAuthorName_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"git.author_name", "Alice"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for removed git author key")
	}
	if !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("expected unknown config key error, got: %v", err)
	}
}

func TestConfigSet_MaxContainers_AutoModeUpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\ncontainer_capacity: 4\nmax_containers: 2\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"max_containers", "0"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.MaxContainers != 0 {
		t.Errorf("max_containers: got %d, want %d", cfg.MaxContainers, 0)
	}
}

func TestConfigSet_ContainerCapacity_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\ncontainer_capacity: 4\nmax_containers: 0\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	store := &config.FileStore{Path: path}
	cmd := NewConfigSetCmd(store)
	cmd.SetArgs([]string{"container_capacity", "2"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if cfg.ContainerCapacity != 2 {
		t.Errorf("container_capacity: got %d, want %d", cfg.ContainerCapacity, 2)
	}
}

func TestConfigSet_SandboxHostPorts_UpdatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agent: opencode\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := NewConfigSetCmd(&config.FileStore{Path: path})
	cmd.SetArgs([]string{"sandbox_host_ports", "18080,11435"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(raw), "sandbox_host_ports:\n    - 18080\n    - 11435\n") {
		t.Errorf("ports were not saved as a YAML list:\n%s", raw)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if got := fmt.Sprint(cfg.SandboxHostPorts); got != "[18080 11435]" {
		t.Errorf("reloaded ports = %s", got)
	}
}

func TestConfigSet_SandboxHostPortsDockerConflict_LeavesFileUnchanged(t *testing.T) {
	for _, tc := range []struct{ name, content, key, value string }{
		{"docker sandbox with ports set", "agent: opencode\nsandbox_host_ports: [18080]\n", "sandbox", "docker"},
		{"ports with docker sandbox", "agent: opencode\nsandbox: docker\n", "sandbox_host_ports", "18080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}

			cmd := NewConfigSetCmd(&config.FileStore{Path: path})
			cmd.SetArgs([]string{tc.key, tc.value})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") {
				t.Fatalf("error = %v, want a refusal naming sandbox_host_ports", err)
			}
			if raw, _ := os.ReadFile(path); string(raw) != tc.content {
				t.Errorf("a refused set changed the file:\n%s", raw)
			}
		})
	}
}
