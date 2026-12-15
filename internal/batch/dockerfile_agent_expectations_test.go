package batch

import (
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

func TestRequiredDockerfileAgents_DependOnlyOnTheRunAgent(t *testing.T) {
	cfg := &config.Config{
		DefaultAgent: "opencode",
		Agents:       map[string]config.Agent{"claude": {Model: "haiku"}},
	}
	for _, tt := range []struct {
		agent string
		want  []string
	}{
		{agent: "opencode", want: []string{"opencode"}},
		{agent: "claude", want: []string{"claude"}},
	} {
		t.Run(tt.agent, func(t *testing.T) {
			agent, err := cfg.ResolveAgentProvider(tt.agent)
			if err != nil {
				t.Fatalf("resolve %q: %v", tt.agent, err)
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
