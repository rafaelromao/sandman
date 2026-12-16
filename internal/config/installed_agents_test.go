package config

import (
	"strings"
	"testing"
)

func TestModelProviderOwner_ClaudeOwnsTheClaudeAgentProvider(t *testing.T) {
	owner, ok := ModelProviderOwner("claude-agent/claude-haiku-4-5-20251001")
	if !ok || owner != "claude" {
		t.Fatalf("ModelProviderOwner(claude-agent/...) = %q, %t; want claude, true", owner, ok)
	}
	for _, model := range []string{"opencode/big-pickle", "openai/gpt-6", "sonnet", "", "claude-agent"} {
		if owner, ok := ModelProviderOwner(model); ok {
			t.Errorf("ModelProviderOwner(%q) = %q, want no owner", model, owner)
		}
	}
}

func TestBuiltInAgentPresets_OnlyClaudeOwnsClaudeAgentModels(t *testing.T) {
	var owners []string
	for name, preset := range BuiltInAgentPresets {
		for _, provider := range preset.OwnedModelProviders {
			if provider == "claude-agent" {
				owners = append(owners, name)
			}
		}
	}
	if len(owners) != 1 || owners[0] != "claude" {
		t.Fatalf("presets owning claude-agent models = %v, want only claude", owners)
	}
}

func TestInstalledAgents_UnenforcedAllowsEverything(t *testing.T) {
	var none InstalledAgents
	if none.Enforced() || !none.Has("claude") {
		t.Fatalf("the zero value must impose nothing: enforced=%t has(claude)=%t", none.Enforced(), none.Has("claude"))
	}
	opencode := BuiltInAgentPresets["opencode"].Agent("opencode")
	if err := ValidateInstalled(AgentModelKeys{Agent: "agent", Model: "model"}, "opencode", opencode, "claude-agent/sonnet", none); err != nil {
		t.Fatalf("worktree mode and opaque Dockerfiles accept owned-provider models: %v", err)
	}
}

func TestValidateInstalled_NamesTheMissingAgentAndTheFix(t *testing.T) {
	opencode := BuiltInAgentPresets["opencode"].Agent("opencode")
	claude := BuiltInAgentPresets["claude"].Agent("claude")
	only := func(presets ...string) InstalledAgents { return EnforceInstalledAgents(presets) }
	keys := AgentModelKeys{Agent: "--agent", Model: "--model"}

	tests := []struct {
		name      string
		agentName string
		agent     Agent
		model     string
		installed InstalledAgents
		wants     []string
	}{
		{name: "agent missing from the image", agentName: "claude", agent: claude, model: "sonnet", installed: only("opencode"),
			wants: []string{`--agent "claude" is not installed`, "installed agents: opencode", "re-run `sandman init --install-agents opencode,claude`"}},
		{name: "owner of the model provider missing", agentName: "opencode", agent: opencode, model: "claude-agent/sonnet", installed: only("opencode"),
			wants: []string{`--model "claude-agent/sonnet" on agent "opencode" needs the claude agent in the sandbox image`, "the claude-agent provider runs the Claude Code CLI", "re-run `sandman init --install-agents opencode,claude`"}},
		{name: "owner installed", agentName: "opencode", agent: opencode, model: "claude-agent/sonnet", installed: only("opencode", "claude")},
		{name: "owner running its own provider", agentName: "claude", agent: claude, model: "claude-agent/sonnet", installed: only("claude")},
		{name: "another provider needs no owner", agentName: "opencode", agent: opencode, model: "openai/gpt-6", installed: only("opencode")},
		{name: "deprecated spelling in the header", agentName: "opencode", agent: opencode, model: "claude-agent/sonnet", installed: only("opencode-v2", "claude")},
		{name: "an empty set refuses every agent", agentName: "opencode", agent: opencode, model: "", installed: only(),
			wants: []string{`--agent "opencode" is not installed`, "installed agents: none", "re-run `sandman init --install-agents opencode`"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateInstalled(keys, tt.agentName, tt.agent, tt.model, tt.installed)
			if len(tt.wants) == 0 {
				if err != nil {
					t.Fatalf("ValidateInstalled: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateInstalled accepted %s with model %q, want an error mentioning %q", tt.agentName, tt.model, tt.wants)
			}
			for _, want := range tt.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err.Error(), want)
				}
			}
		})
	}
}

func TestValidateInstalled_LabelsTheConfigKeysWhenNoFlagsAreInvolved(t *testing.T) {
	claude := BuiltInAgentPresets["claude"].Agent("claude")
	err := ValidateInstalled(AgentModelKeys{Agent: "review_agent", Model: "review_model"}, "claude", claude, "sonnet", EnforceInstalledAgents([]string{"opencode"}))
	if err == nil || !strings.Contains(err.Error(), `review_agent "claude" is not installed`) {
		t.Fatalf("error = %v, want the review_agent key named", err)
	}
	err = ValidateInstalled(AgentModelKeys{Model: "agents.opencode.model"}, "opencode", BuiltInAgentPresets["opencode"].Agent("opencode"), "claude-agent/x", EnforceInstalledAgents([]string{"opencode"}))
	if err == nil || !strings.Contains(err.Error(), `agents.opencode.model "claude-agent/x" on agent "opencode"`) {
		t.Fatalf("error = %v, want the agents.<name>.model key named", err)
	}
}

func TestConfigValidateInstalled_ChecksTheDefaultAndReviewPairings(t *testing.T) {
	cfg := &Config{DefaultAgent: "opencode", DefaultModel: "claude-agent/sonnet", DefaultReviewAgent: "claude", DefaultReviewModel: "sonnet"}
	if err := cfg.ValidateInstalled(EnforceInstalledAgents([]string{"opencode", "claude"})); err != nil {
		t.Fatalf("both agents installed: %v", err)
	}
	if err := cfg.ValidateInstalled(InstalledAgents{}); err != nil {
		t.Fatalf("unenforced: %v", err)
	}
	err := cfg.ValidateInstalled(EnforceInstalledAgents([]string{"opencode"}))
	if err == nil || !strings.Contains(err.Error(), `model "claude-agent/sonnet" on agent "opencode"`) {
		t.Fatalf("error = %v, want the default pairing refused first", err)
	}
	cfg.DefaultModel = "openai/gpt-6"
	err = cfg.ValidateInstalled(EnforceInstalledAgents([]string{"opencode"}))
	if err == nil || !strings.Contains(err.Error(), `review_agent "claude" is not installed`) {
		t.Fatalf("error = %v, want the review agent refused", err)
	}
}

func TestValidateInstalledKey_ChecksOnlyThePairingTheKeyChanges(t *testing.T) {
	// Both pairings name an agent the image lacks, so a whole-config check
	// would block the fix of either one.
	cfg := &Config{DefaultAgent: "claude", DefaultReviewAgent: "claude"}
	installed := EnforceInstalledAgents([]string{"opencode"})
	for _, tt := range []struct {
		key     string
		wantErr string
	}{
		{"agent", `agent "claude" is not installed`},
		{"model", `agent "claude" is not installed`},
		{"review_agent", `review_agent "claude" is not installed`},
		{"review_model", `review_agent "claude" is not installed`},
		{"sandbox", ""},
		{"retries", ""},
	} {
		t.Run(tt.key, func(t *testing.T) {
			err := cfg.ValidateInstalledKey(tt.key, installed)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("key %q must not be checked, got %v", tt.key, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
	if err := cfg.ValidateInstalledKey("agent", InstalledAgents{}); err != nil {
		t.Fatalf("an unenforced set must accept everything, got %v", err)
	}
}

func TestValidateInstalledKey_TheFixOfOnePairingIsNeverBlockedByTheOther(t *testing.T) {
	cfg := &Config{DefaultAgent: "opencode", DefaultReviewAgent: "claude"}
	installed := EnforceInstalledAgents([]string{"opencode"})
	if err := cfg.ValidateInstalledKey("agent", installed); err != nil {
		t.Fatalf("setting agent must not be blocked by the review pairing: %v", err)
	}
	if err := cfg.ValidateInstalledKey("review_agent", installed); err == nil {
		t.Fatal("the review pairing still names a missing agent and must be refused")
	}
}
