package config

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Fake credentials. "sentinel" must never appear in an error.
const (
	fakeClaudeToken = "sk-ant-oat01-sentinel-not-a-real-token"
	fakeGitHubToken = "ghp_sentinel"
)

func assertNoSentinel(t *testing.T, err error) {
	t.Helper()
	if strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("the error repeats the value: %v", err)
	}
}

func TestLoad_PassEnv(t *testing.T) {
	t.Run("reaches the resolved agent and survives a save", func(t *testing.T) {
		cfg, err := Load(writeConfigYAML(t, "agents:\n  claude:\n    pass_env: [ANTHROPIC_API_KEY, HTTPS_PROXY]\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		saved := filepath.Join(t.TempDir(), "config.yaml")
		if err := Save(saved, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		reloaded, err := Load(saved)
		if err != nil {
			t.Fatalf("Load saved config: %v", err)
		}
		want := []string{"ANTHROPIC_API_KEY", "HTTPS_PROXY"}
		for name, loaded := range map[string]*Config{"loaded": cfg, "reloaded": reloaded} {
			agent, err := loaded.ResolveAgentProvider("claude")
			if err != nil {
				t.Fatalf("%s: resolve claude: %v", name, err)
			}
			if !reflect.DeepEqual(agent.PassEnv, want) {
				t.Errorf("%s: PassEnv = %v, want %v", name, agent.PassEnv, want)
			}
		}
	})

	t.Run("refuses an entry that is not a name without repeating it", func(t *testing.T) {
		for name, entry := range map[string]string{
			"assignment":           `"ANTHROPIC_API_KEY=` + fakeClaudeToken + `"`,
			"pasted claude token":  fakeClaudeToken,
			"pasted github token":  fakeGitHubToken,
			"shell characters":     `"sentinel; rm -rf /"`,
			"leading digit":        "1sentinel",
			"surrounding space":    `" sentinel "`,
			"empty":                `""`,
			"with a removed key":   fakeClaudeToken + "]\n    preset: claude\n    config_dirs: [x",
			"with a removed agent": fakeClaudeToken + "]\n  custom:\n    config_dirs: [x",
		} {
			t.Run(name, func(t *testing.T) {
				_, err := Load(writeConfigYAML(t, "agents:\n  claude:\n    pass_env: [GOOD_NAME, "+entry+"]\n"))
				if err == nil {
					t.Fatal("Load accepted the entry")
				}
				assertNoSentinel(t, err)
				if !strings.Contains(err.Error(), "agents.claude.pass_env[1]") {
					t.Errorf("Load error = %q, want it to give the entry's position", err)
				}
				if errors.Is(err, ErrBreakingContract) {
					t.Errorf("Load error = %q, must not invite init to replace the config", err)
				}
			})
		}
	})

	t.Run("refuses a name that env also sets", func(t *testing.T) {
		_, err := Load(writeConfigYAML(t, "agents:\n  claude:\n    env:\n      MY_SETTING: sentinel\n    pass_env: [MY_SETTING]\n"))
		if err == nil {
			t.Fatal("Load accepted the same name in env and pass_env")
		}
		assertNoSentinel(t, err)
		if !strings.Contains(err.Error(), "MY_SETTING") {
			t.Errorf("Load error = %q, want it to name MY_SETTING", err)
		}
	})
}

// The YAML library's own type errors quote the start of a value, and all of a
// short one, so a wrong shape needs an error of ours.
func TestLoad_MalformedAgentVariablesAreNotRepeated(t *testing.T) {
	for name, tt := range map[string]struct{ yaml, wantKey string }{
		"pass_env is one value":         {"pass_env: sentinel", "agents.claude.pass_env"},
		"pass_env is a mapping":         {"pass_env: {MY_TOKEN: sentinel}", "agents.claude.pass_env"},
		"pass_env holds a mapping":      {"pass_env: [{MY_TOKEN: sentinel}]", "agents.claude.pass_env"},
		"env is one value":              {"env: sentinel", "agents.claude.env"},
		"env is a list":                 {"env: [MY_TOKEN=sentinel]", "agents.claude.env"},
		"env holds a list":              {"env: {MY_SETTING: [sentinel]}", "agents.claude.env"},
		"env is one value, removed key": {"env: sentinel\n    preset: claude", "agents.claude.env"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfigYAML(t, "agents:\n  claude:\n    "+tt.yaml+"\n"))
			if err == nil {
				t.Fatal("Load accepted the setting")
			}
			assertNoSentinel(t, err)
			if !strings.Contains(err.Error(), tt.wantKey+" must ") {
				t.Errorf("Load error = %q, want it to say what %s must be", err, tt.wantKey)
			}
			if errors.Is(err, ErrBreakingContract) {
				t.Errorf("Load error = %q, must not invite init to replace the config", err)
			}
		})
	}

	t.Run("absent, null and aliased settings still load", func(t *testing.T) {
		cfg, err := Load(writeConfigYAML(t, `agents:
  opencode:
    env: &shared
      MY_SETTING: plain
    pass_env:
  claude:
    env: *shared
`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Agents["claude"].Env["MY_SETTING"]; got != "plain" {
			t.Errorf("aliased env MY_SETTING = %q, want plain", got)
		}
	})
}

func TestLoad_RefusesCredentialInConfig(t *testing.T) {
	refused := []struct {
		name, yaml, wantKey string
	}{
		{"token", "claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: " + fakeClaudeToken, "agents.claude.env.CLAUDE_CODE_OAUTH_TOKEN"},
		{"key", "opencode:\n    env:\n      OPENAI_API_KEY: sentinel", "agents.opencode.env.OPENAI_API_KEY"},
		{"secret", "opencode:\n    env:\n      CLIENT_SECRET: sentinel", "agents.opencode.env.CLIENT_SECRET"},
		{"password", "opencode:\n    env:\n      DB_PASSWORD: sentinel", "agents.opencode.env.DB_PASSWORD"},
		{"name in lower case", "opencode:\n    env:\n      my_api_key: sentinel", "agents.opencode.env.my_api_key"},
		{"deprecated alias", "opencode-v2:\n    env:\n      OPENAI_API_KEY: sentinel", "agents.opencode-v2.env.OPENAI_API_KEY"},
		{"known prefix under a neutral name", "opencode:\n    env:\n      MY_SETTING: " + fakeGitHubToken, "agents.opencode.env.MY_SETTING"},
		{"known prefix after a space", "opencode:\n    env:\n      MY_SETTING: \" " + fakeGitHubToken + "\"", "agents.opencode.env.MY_SETTING"},
		// These would otherwise be contract errors, on which init offers to
		// replace the whole file.
		{"with a removed key", "claude:\n    preset: claude\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: " + fakeClaudeToken, "agents.claude.env.CLAUDE_CODE_OAUTH_TOKEN"},
		{"under a removed agent", "custom:\n    command: x\n    env:\n      MY_TOKEN: sentinel", "agents.custom.env.MY_TOKEN"},
		{"next to an entry that does not decode", "claude:\n    env:\n      BROKEN: [1]\n      MY_TOKEN: sentinel", "agents.claude.env.MY_TOKEN"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfigYAML(t, "agents:\n  "+tt.yaml+"\n"))
			if !errors.Is(err, ErrCredentialInConfig) {
				t.Fatalf("Load error = %v, want ErrCredentialInConfig", err)
			}
			if errors.Is(err, ErrBreakingContract) {
				t.Errorf("Load error = %q, must not invite init to replace the config", err)
			}
			assertNoSentinel(t, err)
			if !strings.Contains(err.Error(), tt.wantKey) {
				t.Errorf("Load error = %q, want it to name %s", err, tt.wantKey)
			}
		})
	}

	t.Run("every known prefix", func(t *testing.T) {
		for _, prefix := range credentialValuePrefixes {
			_, err := Load(writeConfigYAML(t, "agents:\n  opencode:\n    env:\n      MY_SETTING: "+prefix+"sentinel\n"))
			if !errors.Is(err, ErrCredentialInConfig) {
				t.Errorf("prefix %s: Load error = %v, want ErrCredentialInConfig", prefix, err)
			}
		}
	})

	t.Run("the fix fits the variable", func(t *testing.T) {
		_, err := Load(writeConfigYAML(t, "agents:\n  claude:\n    env:\n      ANTHROPIC_API_KEY: sentinel\n"))
		if err == nil || !strings.Contains(err.Error(), "export ANTHROPIC_API_KEY") || !strings.Contains(err.Error(), "agents.claude.pass_env") {
			t.Errorf("Load error = %v, want the export and pass_env steps", err)
		}
		_, err = Load(writeConfigYAML(t, "agents:\n  claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: sentinel\n"))
		if err == nil || !strings.Contains(err.Error(), "export CLAUDE_CODE_OAUTH_TOKEN") || strings.Contains(err.Error(), "pass_env") {
			t.Errorf("Load error = %v, want only the export step: the preset passes this variable itself", err)
		}
	})

	t.Run("other values load", func(t *testing.T) {
		cfg, err := Load(writeConfigYAML(t, `agents:
  claude:
    env:
      MAX_THINKING_TOKENS: "8000"
      ANTHROPIC_API_KEY: ""
      EMPTY_TOKEN:
      KEYBOARD: us
  opencode:
    env:
      OPENCODE_DISABLE_AUTOUPDATE: "true"
`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Agents["claude"].Env["MAX_THINKING_TOKENS"]; got != "8000" {
			t.Errorf("MAX_THINKING_TOKENS = %q, want 8000", got)
		}
	})
}

func TestWithBorrowedAuth_PassEnv(t *testing.T) {
	cfg := &Config{Agents: map[string]Agent{"claude": {
		Env:     map[string]string{"FROM_HOST": "owner literal"},
		PassEnv: []string{"SHARED", "OWNER_ONLY", "AGENT_LITERAL"},
	}}}
	agent := Agent{
		Preset:  "opencode",
		Model:   "claude-agent/sonnet",
		Env:     map[string]string{"AGENT_LITERAL": "agent"},
		PassEnv: append(make([]string, 0, 8), "SHARED", "FROM_HOST"),
	}

	got, err := cfg.WithBorrowedAuth(agent)
	if err != nil {
		t.Fatalf("WithBorrowedAuth: %v", err)
	}
	if want := []string{"SHARED", "FROM_HOST", "OWNER_ONLY"}; !reflect.DeepEqual(got.PassEnv, want) {
		t.Errorf("PassEnv = %v, want %v", got.PassEnv, want)
	}
	if got.Env["AGENT_LITERAL"] != "agent" {
		t.Errorf("env = %v, want the agent's own value to win over the owner's pass_env", got.Env)
	}
	if _, ok := got.Env["FROM_HOST"]; ok {
		t.Errorf("env = %v, want the agent's pass_env to win over the owner's value", got.Env)
	}

	if want := []string{"SHARED", "FROM_HOST"}; !reflect.DeepEqual(agent.PassEnv, want) || slices.Contains(agent.PassEnv[:cap(agent.PassEnv)], "OWNER_ONLY") {
		t.Errorf("the input agent's pass_env was mutated: %v", agent.PassEnv[:cap(agent.PassEnv)])
	}
	if cfg.Agents["claude"].Env["FROM_HOST"] != "owner literal" || len(cfg.Agents["claude"].PassEnv) != 3 {
		t.Errorf("the configuration was mutated: %+v", cfg.Agents["claude"])
	}
}
