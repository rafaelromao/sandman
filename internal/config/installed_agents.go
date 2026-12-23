package config

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// AgentModelKeys name the config keys or command-line flags an agent and its
// model come from, so a refused pairing names what to change.
type AgentModelKeys struct {
	Agent string
	Model string
}

// InstalledAgents is the set of built-in agent presets a container image
// installs: the `# sandman installed-agents:` header of its Dockerfile.
//
// The zero value is unenforced and allows everything. It stands for worktree
// sandbox mode, where host tools and credentials are the user's responsibility,
// and for a Dockerfile that carries no Sandman header, which Sandman treats as
// an opaque custom file.
type InstalledAgents struct {
	presets  []string
	enforced bool
}

// EnforceInstalledAgents returns the enforced set of the given presets. Names
// are canonicalized and de-duplicated, keeping the first occurrence's order.
// An empty list is an enforced empty set that allows no agent.
func EnforceInstalledAgents(presets []string) InstalledAgents {
	set := InstalledAgents{enforced: true}
	for _, preset := range presets {
		preset = CanonicalAgentName(strings.TrimSpace(preset))
		if preset != "" && !slices.Contains(set.presets, preset) {
			set.presets = append(set.presets, preset)
		}
	}
	return set
}

// Enforced reports whether the set restricts anything.
func (i InstalledAgents) Enforced() bool { return i.enforced }

// Presets returns the installed presets in header order.
func (i InstalledAgents) Presets() []string { return slices.Clone(i.presets) }

// Has reports whether preset may be used: always for an unenforced set.
func (i InstalledAgents) Has(preset string) bool {
	return !i.enforced || slices.Contains(i.presets, CanonicalAgentName(strings.TrimSpace(preset)))
}

// ModelProviderOwner returns the built-in preset that owns the provider of
// model (the part before its first "/"): the preset whose CLI the provider
// starts, which a model of that provider needs installed.
func ModelProviderOwner(model string) (string, bool) {
	provider, _, ok := strings.Cut(strings.TrimSpace(model), "/")
	if !ok {
		return "", false
	}
	provider = strings.TrimSpace(provider)
	names := make([]string, 0, len(BuiltInAgentPresets))
	for name := range BuiltInAgentPresets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if slices.Contains(BuiltInAgentPresets[name].OwnedModelProviders, provider) {
			return name, true
		}
	}
	return "", false
}

// ValidateInstalled refuses an agent, or a model whose provider another preset
// owns, when the preset it needs is not among the installed agents. An agent
// may use an owned provider's model only when the owner is installed, because
// the launch borrows the owner's CLI and credentials. The error names the
// missing agent and the `sandman init --install-agents` fix. An unenforced set
// accepts everything. keys name what to change: flags or config keys.
func ValidateInstalled(keys AgentModelKeys, agentName string, agent Agent, model string, installed InstalledAgents) error {
	if !installed.Enforced() {
		return nil
	}
	if agent.Preset != "" && !installed.Has(agent.Preset) {
		label := keys.Agent
		if label == "" {
			label = "agent"
		}
		return fmt.Errorf("%s %q is not installed in the sandbox image (installed agents: %s); %s",
			label, agentName, installedList(installed), installHint(installed, agent.Preset))
	}
	model = strings.TrimSpace(model)
	owner, ok := ModelProviderOwner(model)
	if !ok || owner == agent.Preset || installed.Has(owner) {
		return nil
	}
	label := keys.Model
	if label == "" {
		label = "model"
	}
	provider, _, _ := strings.Cut(model, "/")
	return fmt.Errorf("%s %q on agent %q needs the %s agent in the sandbox image: the %s provider runs the %s CLI (installed agents: %s); %s",
		label, model, agentName, owner, provider, BuiltInAgentPresets[owner].DisplayName, installedList(installed), installHint(installed, owner))
}

func installedList(installed InstalledAgents) string {
	if len(installed.presets) == 0 {
		return "none"
	}
	return strings.Join(installed.presets, ", ")
}

// installHint is the fix for a missing agent: init with the installed agents
// plus the missing one.
func installHint(installed InstalledAgents, missing string) string {
	return fmt.Sprintf("re-run `sandman init --install-agents %s`", strings.Join(append(installed.Presets(), missing), ","))
}

// installedPairing is one agent and model pairing the config makes.
type installedPairing struct {
	keys         AgentModelKeys
	agent, model string
}

func (c *Config) installedPairings() (defaults, review installedPairing) {
	return installedPairing{AgentModelKeys{Agent: "agent", Model: "model"}, c.DefaultAgent, c.DefaultModel},
		installedPairing{AgentModelKeys{Agent: "review_agent", Model: "review_model"}, c.EffectiveReviewAgent(), c.DefaultReviewModel}
}

func (c *Config) validateInstalledPairing(pairing installedPairing, installed InstalledAgents) error {
	name := strings.TrimSpace(pairing.agent)
	agent, err := c.ResolveAgentProvider(name)
	if err != nil {
		agent = Agent{}
	}
	return ValidateInstalled(pairing.keys, name, agent, pairing.model, installed)
}

// ValidateInstalled checks the pairings the config makes against the installed
// agents: agent with model, and the review agent with review_model.
func (c *Config) ValidateInstalled(installed InstalledAgents) error {
	if !installed.Enforced() {
		return nil
	}
	defaults, review := c.installedPairings()
	if err := c.validateInstalledPairing(defaults, installed); err != nil {
		return err
	}
	return c.validateInstalledPairing(review, installed)
}

// ValidateInstalledKey checks only the pairing that setting key changes, so a
// refusal never blames a key the operator is not touching and the fix for one
// pairing is never blocked by the other. Keys that choose neither an agent nor
// a model check nothing.
func (c *Config) ValidateInstalledKey(key string, installed InstalledAgents) error {
	if !installed.Enforced() {
		return nil
	}
	defaults, review := c.installedPairings()
	switch strings.TrimSpace(key) {
	case "agent", "model":
		return c.validateInstalledPairing(defaults, installed)
	case "review_agent", "review_model":
		return c.validateInstalledPairing(review, installed)
	}
	return nil
}

// WithBorrowedAuth returns agent extended with the container auth of the
// preset that owns its model's provider, for a container launch. The launch
// stays the agent's own: only the owner's resolved agent is attached (as
// Borrows, so the start options can mount its config, live mounts and
// credentials) and its env and pass_env are merged in, the agent's own setting
// of a variable winning whichever of the two holds it.
// A launch whose model has no other owner borrows nothing. The input is never
// mutated, because resolved agents share state with the configuration.
func (c *Config) WithBorrowedAuth(agent Agent) (Agent, error) {
	owner, ok := ModelProviderOwner(agent.Model)
	if !ok || owner == CanonicalAgentName(agent.Preset) {
		return agent, nil
	}
	ownerAgent, err := c.ResolveAgentProvider(owner)
	if err != nil {
		return agent, err
	}
	borrowed := agent
	borrowed.Borrows = append(slices.Clone(agent.Borrows), ownerAgent)
	if len(ownerAgent.Env) > 0 {
		env := maps.Clone(ownerAgent.Env)
		for _, name := range agent.PassEnv {
			delete(env, name)
		}
		maps.Copy(env, agent.Env)
		borrowed.Env = env
	}
	borrowed.PassEnv = slices.Clone(agent.PassEnv)
	for _, name := range ownerAgent.PassEnv {
		if _, set := agent.Env[name]; !set && !slices.Contains(borrowed.PassEnv, name) {
			borrowed.PassEnv = append(borrowed.PassEnv, name)
		}
	}
	return borrowed, nil
}
