package config

import (
	"reflect"
	"testing"
)

func TestWithBorrowedAuth_AnOwnedProviderModelBorrowsTheOwnersAuth(t *testing.T) {
	cfg := &Config{Agents: map[string]Agent{"claude": {Env: map[string]string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS": "5"}}}}
	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("resolve opencode: %v", err)
	}
	agent.Model = "claude-agent/claude-haiku-4-5-20251001"

	got, err := cfg.WithBorrowedAuth(agent)
	if err != nil {
		t.Fatalf("WithBorrowedAuth: %v", err)
	}
	if len(got.Borrows) != 1 || got.Borrows[0].Preset != "claude" {
		t.Fatalf("Borrows = %+v, want the claude agent", got.Borrows)
	}
	if got.Env["IS_SANDBOX"] != "1" {
		t.Fatalf("env = %v, want the owner's IS_SANDBOX default", got.Env)
	}
	if got.Env["CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"] != "5" {
		t.Fatalf("env = %v, want the operator's tuning of the owner", got.Env)
	}
	if got.Preset != "opencode" || got.Command != agent.Command {
		t.Fatalf("the launch must stay an opencode launch: preset %q", got.Preset)
	}
}

func TestWithBorrowedAuth_TheAgentsOwnEnvWinsAndTheOriginalIsNeverMutated(t *testing.T) {
	cfg := &Config{}
	agent := Agent{Preset: "opencode", Model: "claude-agent/sonnet", Env: map[string]string{"IS_SANDBOX": "0"}}
	original := map[string]string{"IS_SANDBOX": "0"}

	got, err := cfg.WithBorrowedAuth(agent)
	if err != nil {
		t.Fatalf("WithBorrowedAuth: %v", err)
	}
	if got.Env["IS_SANDBOX"] != "0" {
		t.Fatalf("env = %v, want the agent's own value to win", got.Env)
	}
	if !reflect.DeepEqual(agent.Env, original) {
		t.Fatalf("the input agent's env was mutated: %v", agent.Env)
	}
	if len(agent.Borrows) != 0 {
		t.Fatalf("the input agent was mutated: %+v", agent.Borrows)
	}
	got.Env["IS_SANDBOX"] = "modified"
	if agent.Env["IS_SANDBOX"] != "0" || got.Borrows[0].Env["IS_SANDBOX"] != "1" {
		t.Fatal("the merged env aliases a source map")
	}
}

func TestWithBorrowedAuth_OtherLaunchesBorrowNothing(t *testing.T) {
	cfg := &Config{}
	for _, tt := range []struct {
		name  string
		agent Agent
	}{
		{"opencode with another provider", Agent{Preset: "opencode", Model: "opencode/big-pickle", Env: map[string]string{"A": "b"}}},
		{"opencode without a model", Agent{Preset: "opencode"}},
		{"claude with its own provider", Agent{Preset: "claude", Model: "claude-agent/sonnet"}},
		{"claude with a plain model", Agent{Preset: "claude", Model: "sonnet"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.WithBorrowedAuth(tt.agent)
			if err != nil {
				t.Fatalf("WithBorrowedAuth: %v", err)
			}
			if len(got.Borrows) != 0 {
				t.Fatalf("Borrows = %+v, want none", got.Borrows)
			}
			if !reflect.DeepEqual(got.Env, tt.agent.Env) {
				t.Fatalf("env = %v, want it untouched: %v", got.Env, tt.agent.Env)
			}
		})
	}
}
