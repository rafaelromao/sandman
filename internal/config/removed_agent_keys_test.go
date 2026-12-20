package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigYAML(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// Custom agent providers and custom commands are gone: a config that still
// uses one fails to load with the contract error, which names the key as
// written and the fix.
func TestLoad_RemovedAgentKeysFailWithTheContractError(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantKey string
		wantFix string
	}{
		{
			name:    "non-preset agent entry",
			yaml:    "agents:\n  fake:\n    command: echo hi\n",
			wantKey: "agents.fake",
			wantFix: "remove agents.fake",
		},
		{
			name:    "non-preset agent entry without a command",
			yaml:    "agents:\n  fake:\n    model: provider/model\n",
			wantKey: "agents.fake",
			wantFix: "remove agents.fake",
		},
		{
			name:    "command under opencode",
			yaml:    "agents:\n  opencode:\n    command: opencode-wrapper\n",
			wantKey: "agents.opencode.command",
			wantFix: "remove agents.opencode.command",
		},
		{
			name:    "command under claude",
			yaml:    "agents:\n  claude:\n    command: claude -p\n",
			wantKey: "agents.claude.command",
			wantFix: "remove agents.claude.command",
		},
		{
			name:    "command under the deprecated alias is named as written",
			yaml:    "agents:\n  opencode-v2:\n    command: opencode-wrapper\n",
			wantKey: "agents.opencode-v2.command",
			wantFix: "remove agents.opencode-v2.command",
		},
		{
			name:    "preset key",
			yaml:    "agents:\n  claude:\n    preset: claude\n",
			wantKey: "agents.claude.preset",
			wantFix: "remove agents.claude.preset",
		},
		{
			name:    "name key",
			yaml:    "agents:\n  opencode:\n    name: mine\n",
			wantKey: "agents.opencode.name",
			wantFix: "remove agents.opencode.name",
		},
		{
			name:    "first invalid field in lexical order for the first invalid agent",
			yaml:    "agents:\n  opencode:\n    name: second agent\n  claude:\n    preset: claude\n    name: old name\n    command: claude -p\n",
			wantKey: "agents.claude.command",
			wantFix: "remove agents.claude.command",
		},
		{
			name:    "non-preset agent",
			yaml:    "agent: fake\n",
			wantKey: "agent",
			wantFix: "set agent to claude or opencode",
		},
		{
			name:    "non-preset review_agent",
			yaml:    "review_agent: fake\n",
			wantKey: "review_agent",
			wantFix: "set review_agent to claude or opencode",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfigYAML(t, tt.yaml))
			if err == nil {
				t.Fatalf("Load succeeded for %q, want a contract error", tt.yaml)
			}
			if !errors.Is(err, ErrBreakingContract) {
				t.Fatalf("Load error = %v, want it to wrap ErrBreakingContract", err)
			}
			if !strings.Contains(err.Error(), tt.wantKey) {
				t.Errorf("Load error = %q, want it to name %q", err, tt.wantKey)
			}
			if !strings.Contains(err.Error(), tt.wantFix) {
				t.Errorf("Load error = %q, want the fix %q", err, tt.wantFix)
			}
		})
	}
}

// The first removed key in name order is reported, so the error is stable.
func TestLoad_RemovedAgentKeysAreReportedInNameOrder(t *testing.T) {
	_, err := Load(writeConfigYAML(t, "agents:\n  zeta:\n    command: z\n  alpha:\n    command: a\n"))
	if err == nil || !strings.Contains(err.Error(), "agents.alpha") {
		t.Fatalf("Load error = %v, want it to name agents.alpha first", err)
	}
}

// An empty or null agents map is not a removed key.
func TestLoad_EmptyAgentsMapLoads(t *testing.T) {
	for name, content := range map[string]string{
		"null":  "agents:\n",
		"empty": "agents: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfigYAML(t, content)); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// The tuning fields stay the supported way to adjust a built-in agent.
func TestLoad_TuningFieldsApplyToBuiltInAgents(t *testing.T) {
	cfg, err := Load(writeConfigYAML(t, `agents:
  opencode:
    model: provider/model
    env:
      FOO: bar
    config_dirs: ["~/.custom/opencode"]
    config_files: ["~/.custom/opencode.json"]
    keychain_auth: true
  claude:
    model: opus
    permission_mode: acceptEdits
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	opencode, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("resolve opencode: %v", err)
	}
	if opencode.Model != "provider/model" {
		t.Errorf("opencode model = %q, want provider/model", opencode.Model)
	}
	if opencode.Env["FOO"] != "bar" {
		t.Errorf("opencode env = %v, want FOO=bar", opencode.Env)
	}
	if len(opencode.ConfigDirs) != 1 || opencode.ConfigDirs[0] != "~/.custom/opencode" {
		t.Errorf("opencode config_dirs = %v, want the override", opencode.ConfigDirs)
	}
	if len(opencode.ConfigFiles) != 1 || opencode.ConfigFiles[0] != "~/.custom/opencode.json" {
		t.Errorf("opencode config_files = %v, want the override", opencode.ConfigFiles)
	}
	if !opencode.KeychainAuth {
		t.Error("opencode keychain_auth = false, want true")
	}
	if want := BuiltInAgentPresets["opencode"].Command; opencode.Command != want {
		t.Errorf("opencode command = %q, want the built-in command", opencode.Command)
	}

	claude, err := cfg.ResolveAgentProvider("claude")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	if claude.Model != "opus" || claude.PermissionMode != "acceptEdits" {
		t.Errorf("claude = model %q, permission_mode %q, want opus and acceptEdits", claude.Model, claude.PermissionMode)
	}
	if want := BuiltInAgentPresets["claude"].Command; claude.Command != want {
		t.Errorf("claude command = %q, want the built-in command", claude.Command)
	}
}
