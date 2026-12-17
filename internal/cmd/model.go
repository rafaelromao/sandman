package cmd

import (
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
)

// resolveModel picks the model a run forwards to the orchestrator. An
// explicit flag wins. Otherwise the global `model` key applies only to agents
// that share the default agent's built-in preset, so a model written for one
// provider (for example `opencode/big-pickle`) never reaches another. An agent
// on a different built-in preset keeps its own configured model, or falls
// back to its preset's default model. A preset that sets DefaultModelWhenUnset
// (claude) also uses its default model when nothing is configured at all.
func resolveModel(model string, cfg *config.Config, agent config.Agent) string {
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		return trimmed
	}
	if defaultPreset := defaultAgentPreset(cfg); defaultPreset == "" || defaultPreset == agent.Preset {
		if cfg != nil {
			if global := strings.TrimSpace(cfg.DefaultModel); global != "" {
				return global
			}
		}
		if strings.TrimSpace(agent.Model) != "" || !config.BuiltInAgentPresets[agent.Preset].DefaultModelWhenUnset {
			// Keep the agent's own configured model, or leave the choice to
			// the agent CLI for presets that do not force their default.
			return ""
		}
		return config.DefaultModelForAgent(agent.Preset)
	}
	if strings.TrimSpace(agent.Model) != "" {
		// The orchestrator keeps the agent's own configured model when the
		// request carries none.
		return ""
	}
	return config.DefaultModelForAgent(agent.Preset)
}

// validateRunAgentModel refuses, before a run does any work, an agent or a
// model its image does not support (config.ValidateInstalled): an agent that
// is not installed, or a model whose provider another agent owns when that
// owner is not installed. The model is the one the run would launch:
// resolveModel's choice, else the agent's own configured model. When either
// flag is given the error names the flags, since the fix is on the command
// line; otherwise it names the config keys.
func validateRunAgentModel(cfg *config.Config, agentName, agentFlag, modelFlag string, agent config.Agent, installed config.InstalledAgents) error {
	model := resolveModel(modelFlag, cfg, agent)
	if model == "" {
		model = agent.Model
	}
	keys := config.AgentModelKeys{Agent: "agent", Model: "model"}
	if strings.TrimSpace(agentFlag) != "" {
		keys.Agent = "--agent"
	}
	if strings.TrimSpace(modelFlag) != "" {
		keys.Model = "--model"
	}
	return config.ValidateInstalled(keys, agentName, agent, model, installed)
}

// effectiveSandboxMode is the sandbox mode a command runs in: its --sandbox
// flag, else the config's sandbox, else the default.
func effectiveSandboxMode(flag string, cfg *config.Config) string {
	if mode := strings.TrimSpace(flag); mode != "" {
		return mode
	}
	if cfg != nil && strings.TrimSpace(cfg.Sandbox) != "" {
		return strings.TrimSpace(cfg.Sandbox)
	}
	return config.DefaultSandbox
}

// defaultAgentPreset returns the built-in preset of the config default agent,
// or "" when the config names no resolvable default agent.
func defaultAgentPreset(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	name := strings.TrimSpace(cfg.DefaultAgent)
	if name == "" {
		name = strings.TrimSpace(cfg.Agent)
	}
	if name == "" {
		return ""
	}
	agent, err := cfg.ResolveAgentProvider(name)
	if err != nil {
		return ""
	}
	return agent.Preset
}
