package batch

import (
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

func TestRequiredDockerfileAgents_AreTheRunAgentAndTheOwnerOfItsModelProvider(t *testing.T) {
	cfg := &config.Config{
		DefaultAgent: "opencode",
		Agents:       map[string]config.Agent{"claude": {Model: "haiku"}},
	}
	for _, tt := range []struct {
		agent string
		model string
		want  []string
	}{
		{agent: "opencode", want: []string{"opencode"}},
		{agent: "claude", want: []string{"claude"}},
		{agent: "claude", model: "claude-agent/claude-haiku-4-5-20251001", want: []string{"claude"}},
		{agent: "opencode", model: "claude-agent/claude-haiku-4-5-20251001", want: []string{"opencode", "claude"}},
		{agent: "opencode", model: "opencode/big-pickle", want: []string{"opencode"}},
	} {
		t.Run(tt.agent+"/"+tt.model, func(t *testing.T) {
			agent, err := cfg.ResolveAgentProvider(tt.agent)
			if err != nil {
				t.Fatalf("resolve %q: %v", tt.agent, err)
			}
			if tt.model != "" {
				agent.Model = tt.model
			}
			if got := requiredDockerfileAgents(agent); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("required agents = %v, want %v", got, tt.want)
			}
		})
	}
	if got := requiredDockerfileAgents(config.Agent{}); got != nil {
		t.Fatalf("an agent without a preset requires nothing, got %v", got)
	}
}
