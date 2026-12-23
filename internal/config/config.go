package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"gopkg.in/yaml.v3"
)

// ErrBreakingContract marks config errors that require an explicit migration
// decision before init may replace the file.
var ErrBreakingContract = errors.New("config contract migration required")

// Defaults for optional config fields.
const (
	DefaultAgent            = "opencode"
	DefaultModel            = "opencode/big-pickle"
	DefaultReviewAgent      = "opencode"
	DefaultBuildToolsPreset = "generic"
	DefaultReviewCommand    = ""
	DefaultParallel         = 1
	DefaultReviewParallel   = 1
	DefaultStartDelay       = 0
	DefaultRunIdleTimeout   = 3600
	// DefaultTaskCompactBytes is the Task size above which a continuation is
	// compacted: about 11k tokens, 4.5% of a 250k-token context window.
	DefaultTaskCompactBytes = 48 * 1024
	// MinTaskCompactBytes keeps compaction above the built-in template's own
	// size, so it does not run on every launch.
	MinTaskCompactBytes      = 32 * 1024
	DefaultReviewTimeout     = 1800
	MinReviewTimeout         = 240
	DefaultRetries           = 3
	DefaultContainerCapacity = 4
	DefaultMaxContainers     = 0
	DefaultWorktreeDir       = ".sandman/worktrees"
	DefaultSandbox           = "podman"
	DefaultCleanupWorktrees  = true
)

// Config holds the loaded Sandman configuration.
type Config struct {
	DefaultAgent       string `yaml:"agent"`
	DefaultModel       string `yaml:"model"`
	Variant            string `yaml:"variant"`
	DefaultReviewAgent string `yaml:"review_agent"`
	DefaultReviewModel string `yaml:"review_model"`
	ReviewVariant      string `yaml:"review_variant"`
	BuildTools         string `yaml:"build_tools"`
	ReviewCommand      string `yaml:"review_command"`
	// ReviewCommandSet records that review_command was configured, even as
	// an empty value. An empty configured command selects blind review.
	ReviewCommandSet      bool     `yaml:"-"`
	DefaultParallel       int      `yaml:"parallel"`
	DefaultReviewParallel int      `yaml:"parallel_reviews"`
	StartDelay            int      `yaml:"start_delay"`
	RunIdleTimeout        int      `yaml:"run_idle_timeout"`
	ReviewTimeout         int      `yaml:"review_timeout,omitempty"`
	ContextErrorPhrases   []string `yaml:"context_error_phrases,omitempty"`
	Retries               int      `yaml:"retries"`
	ContainerCapacity     int      `yaml:"container_capacity"`
	MaxContainers         int      `yaml:"max_containers"`
	WorktreeDir           string   `yaml:"worktree_dir"`
	Sandbox               string   `yaml:"sandbox"`
	SandboxHostPorts      []int    `yaml:"sandbox_host_ports,omitempty"`
	CleanupWorktrees      *bool    `yaml:"cleanup_worktrees,omitempty"`
	// StatusLabels opts in to the informational GitHub status labels the
	// runtime projects from Run outcomes; nil means off.
	StatusLabels *bool `yaml:"status_labels,omitempty"`
	// StandaloneMerge is the merge mode ("manual" or "auto") the standalone
	// skill applies when it reaches a mergeable pull request. Only the
	// standalone skill reads it; empty means "manual".
	StandaloneMerge string `yaml:"standalone_merge,omitempty"`
	// StandalonePRFooter opts in to the promotional "Built with Sandman"
	// footer the standalone skill appends to pull-request bodies. It is
	// opt-in, so nil means off.
	StandalonePRFooter *bool `yaml:"standalone_pr_footer,omitempty"`
	// TaskCompactBytes is the continuation Task size above which a launch
	// compacts it; nil means the default and 0 disables compaction.
	TaskCompactBytes *int             `yaml:"task_compact_bytes,omitempty"`
	Agents           map[string]Agent `yaml:"agents,omitempty"`
	Git              GitConfig        `yaml:"git"`
	Agent            string           `yaml:"-"`
	AgentProviders   map[string]Agent `yaml:"-"`
	// Warnings are the one-line notices Load collected about a config that
	// still loads, such as a deprecated agent name. Commands print them.
	Warnings []string `yaml:"-"`
}

// GitConfig holds git-specific settings.
type GitConfig struct {
	BaseBranch string `yaml:"base_branch"`
}

// Agent holds a configured agent provider or a custom override.
type Agent struct {
	// Name, Preset and Command are resolved at runtime from the built-in
	// preset. They are not configuration: no config file key sets them.
	Name          string            `yaml:"-"`
	Preset        string            `yaml:"-"`
	Command       string            `yaml:"-"`
	Model         string            `yaml:"model,omitempty"`
	ModelProvider string            `yaml:"-"`
	ModelName     string            `yaml:"-"`
	Env           map[string]string `yaml:"env,omitempty"`
	// PassEnv names host environment variables the launch receives. Only the
	// names are configuration: the values are read when a batch starts.
	PassEnv      []string `yaml:"pass_env,omitempty"`
	ConfigDirs   []string `yaml:"config_dirs,omitempty"`
	ConfigFiles  []string `yaml:"config_files,omitempty"`
	KeychainAuth bool     `yaml:"keychain_auth,omitempty"`
	// PermissionMode is the operator's permission mode for agents whose
	// command line takes one (the preset's PermissionModes). Unset keeps the
	// preset's built-in permission handling; set, it is the custom mode every
	// launch renders.
	PermissionMode string `yaml:"permission_mode,omitempty"`
	// Borrows are the agents whose container auth this launch borrows: the
	// owners of the model's provider (see WithBorrowedAuth). It is resolved per
	// launch in container modes and is never configuration.
	Borrows []Agent `yaml:"-"`
}

// AgentPreset defines the built-in defaults for a provider preset.
//
// Presets hold data only. Agent-specific run-loop behaviour (flags, session
// reuse, output parsing, failure classification) lives behind the agent
// strategy seam in the batch package, keyed by the same preset name.
type AgentPreset struct {
	DisplayName string
	// DefaultModel is the preset's default model: `sandman init` writes it,
	// review_model defaults to it, and a run on another preset than the
	// default agent falls back to it; see DefaultModelForAgent.
	DefaultModel string
	// DefaultModelWhenUnset makes a run of this preset use DefaultModel when
	// no model is configured anywhere. When false, such a run passes no model
	// flag and the agent CLI's own default applies.
	DefaultModelWhenUnset bool
	Command               string
	Env                   map[string]string
	ConfigDirs            []string
	ConfigFiles           []string
	SnapshotExcludes      []string
	LiveMounts            []string
	// LiveMountDirs are host directories that are live-mounted like
	// LiveMounts and created on the host first when missing, so the agent
	// never falls back to writing them into the throwaway snapshot.
	LiveMountDirs []string
	// CredentialEnv names a host environment variable holding a long-lived
	// agent credential. When it is set and the preset's own command runs,
	// containers receive it by name and CredentialFiles stay out of the
	// config snapshot.
	CredentialEnv string
	// CredentialFiles are agent credential files whose refresh tokens rotate
	// on use, so a snapshot copy and the host copy must not refresh
	// independently.
	CredentialFiles []string
	// SignInRemedy tells the operator how to restore the agent's credentials
	// on the host when a run stops because the agent cannot authenticate.
	SignInRemedy string
	KeychainAuth bool
	// PermissionModes are the modes an operator may set as permission_mode,
	// rendered on the preset's built-in command line. Empty means the agent
	// takes no permission mode from its command line.
	PermissionModes []string
	// ReadOnlyPermissionModes are the agent's own modes that cannot change
	// anything, which an unattended run must not be configured with.
	ReadOnlyPermissionModes []string
	// PermissionHint tells an operator where an agent without
	// PermissionModes takes its permissions from instead.
	PermissionHint string
	// OwnedModelProviders are model providers (the part of a model before its
	// first "/") that run this preset's own CLI, which other presets neither
	// install nor sign in. An agent on another preset may use their models only
	// when this preset is among the installed agents, and such a launch borrows
	// this preset's container auth. See ModelProviderOwner and ValidateInstalled.
	OwnedModelProviders []string
}

// BuiltInAgentPresets lists the provider presets Sandman knows about without repo-specific config.
var BuiltInAgentPresets = map[string]AgentPreset{
	// The opencode preset runs OpenCode v2 (@opencode/cli). Selecting the preset
	// selects the v2 command line, output protocol, and session protocol;
	// Sandman never infers them from the OpenCode version on the host.
	"opencode": {
		DisplayName:    "OpenCode",
		DefaultModel:   DefaultModel,
		Command:        `opencode run --format json{{if .ContinueFlag}} --continue{{end}}{{if .SessionFlag}} --session {{.SessionFlag}}{{end}}{{if .DangerouslySkipPermissions}} --auto{{end}}{{if .SessionName}} --title '{{.SessionName}}'{{end}}{{if .ModelFlag}} {{.ModelFlag}}{{end}} < "{{.PromptFile}}"`,
		PermissionHint: "configure permissions in OpenCode config instead",
		ConfigDirs:     []string{"~/.config/opencode", "~/.claude", "~/.agents"},
		// Credentials and sessions live in SQLite. Mount the entire data
		// directory so sidecars created after launch and database replacements
		// persist even when the host service is stopped or no database exists yet.
		LiveMountDirs: []string{"~/.local/share/opencode"},
	},

	// The claude preset runs the unmodified Claude Code CLI in print mode.
	// stream-json with --verbose is the only print-mode format that emits
	// output while the agent works, which the idle-timeout heartbeat needs.
	// --resume selects the exact session recorded in the Run's session.json
	// when Sandman selects session reuse, and --name puts the Run's session
	// name on the command line for the lingering-process check.
	"claude": {
		DisplayName:  "Claude Code",
		DefaultModel: "sonnet",
		// Without --model, Claude Code picks the account's default, which is
		// often the most expensive model; parallel AFK runs spend subscription
		// quota, so a minimal config still runs on the preset default.
		DefaultModelWhenUnset: true,
		Command:               `claude -p --output-format stream-json --verbose{{if .SessionFlag}} --resume {{.SessionFlag}}{{end}}{{if .DangerouslySkipPermissions}} --dangerously-skip-permissions{{end}}{{if .PermissionFlag}} {{.PermissionFlag}}{{end}}{{if .SessionName}} --name '{{.SessionName}}'{{end}}{{if .ModelFlag}} {{.ModelFlag}}{{end}}{{if .VariantFlag}} {{.VariantFlag}}{{end}} < "{{.PromptFile}}"`,
		Env: map[string]string{
			"DISABLE_AUTOUPDATER":                      "1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
			// Print mode otherwise kills background tasks still running 600s
			// after the main turn ends. Sandman's idle timeout and retries
			// already bound a run whose background work hangs.
			"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS": "0",
			// Containers run the agent as root under podman. Claude Code
			// refuses --dangerously-skip-permissions as root unless it runs
			// inside a recognized sandbox.
			"IS_SANDBOX": "1",
		},
		// The container runs with HOME=/, so Claude Code's default config
		// locations resolve to /.claude and /.claude.json, exactly where these
		// host paths are mounted. ~/.agents carries the shared Sandman skill.
		ConfigDirs:  []string{"~/.claude", "~/.agents"},
		ConfigFiles: []string{"~/.claude.json"},
		// Claude Code's --permission-mode choices. On the command line a mode
		// overrides a permissions.defaultMode from user or managed settings;
		// Claude Code still refuses a mode the administrator disabled.
		PermissionModes:         []string{"acceptEdits", "auto", "bypassPermissions", "dontAsk", "manual"},
		ReadOnlyPermissionModes: []string{"plan"},
		// Transcripts, caches, and logs stay out of the per-batch snapshot.
		// Credentials, settings, skills, agents, commands, plugins, and
		// CLAUDE.md are copied on purpose.
		SnapshotExcludes: []string{
			"~/.claude/projects",
			"~/.claude/debug",
			"~/.claude/shell-snapshots",
			"~/.claude/todos",
			"~/.claude/statsig",
			"~/.claude/cache",
			"~/.claude/backups",
			"~/.claude/file-history",
			"~/.claude/session-env",
			"~/.claude/local",
			"~/.claude/downloads",
			"~/.claude/telemetry",
			"~/.claude/paste-cache",
			"~/.claude/ide",
			"~/.claude/usage-data",
		},
		// Session transcripts are written straight into the host's
		// ~/.claude/projects, so `claude --resume <session-id>` on the host
		// finds a container Run's conversation by the ID in its Run details.
		// Every container worktree shares the /workspace path, so reuse
		// selects the exact recorded session, never the directory's latest.
		LiveMountDirs: []string{"~/.claude/projects"},
		// Subscription OAuth refresh tokens are single-use: whichever copy
		// refreshes first invalidates every other copy. A token from
		// `claude setup-token` needs no refresh at all.
		CredentialEnv:   "CLAUDE_CODE_OAUTH_TOKEN",
		CredentialFiles: []string{"~/.claude/.credentials.json"},
		SignInRemedy:    "run `claude /login` on the host, or export CLAUDE_CODE_OAUTH_TOKEN from `claude setup-token`",
		// OpenCode v2's claude-agent provider starts the Claude Code CLI as
		// a subprocess. Only this preset installs Claude Code in the image
		// and reconciles its credentials with the host, so an OpenCode run
		// of a claude-agent model needs claude among the installed agents
		// and borrows this preset's container auth.
		OwnedModelProviders: []string{"claude-agent"},
	},
}

// DeprecatedOpenCodeV2Agent is the name the OpenCode v2 preset had while
// OpenCode v1 was still built in. It remains accepted as an alias of
// OpenCodeAgent and is never listed to operators.
const (
	DeprecatedOpenCodeV2Agent = "opencode-v2"
	OpenCodeAgent             = "opencode"
)

// CanonicalAgentName maps a deprecated built-in agent name to the preset that
// replaced it and returns every other name unchanged.
func CanonicalAgentName(name string) string {
	if strings.TrimSpace(name) == DeprecatedOpenCodeV2Agent {
		return OpenCodeAgent
	}
	return name
}

// canonicalizeAgentNames rewrites deprecated agent names in the loaded config
// to their canonical names, records one deprecation warning when it did, and
// refuses a config whose agents map holds both spellings, because merging the
// two entries could silently drop settings.
func (c *Config) canonicalizeAgentNames() error {
	deprecated := false
	canonical := func(name string) string {
		renamed := CanonicalAgentName(name)
		if renamed != name {
			deprecated = true
		}
		return renamed
	}
	c.DefaultAgent = canonical(c.DefaultAgent)
	c.DefaultReviewAgent = canonical(c.DefaultReviewAgent)
	if entry, ok := c.Agents[DeprecatedOpenCodeV2Agent]; ok {
		if _, clash := c.Agents[OpenCodeAgent]; clash {
			return fmt.Errorf("agents.%s and agents.%s both configure the %s agent; %s is a deprecated alias, so move its settings into agents.%s",
				OpenCodeAgent, DeprecatedOpenCodeV2Agent, OpenCodeAgent, DeprecatedOpenCodeV2Agent, OpenCodeAgent)
		}
		delete(c.Agents, DeprecatedOpenCodeV2Agent)
		c.Agents[OpenCodeAgent] = entry
		deprecated = true
	}
	if deprecated {
		c.Warnings = append(c.Warnings, fmt.Sprintf("agent %q is deprecated and loaded as %q; saving the config rewrites it", DeprecatedOpenCodeV2Agent, OpenCodeAgent))
	}
	return nil
}

// DefaultModelForAgent returns the default model of the named built-in agent
// preset, or "" when the name is not a built-in preset.
func DefaultModelForAgent(agent string) string {
	return BuiltInAgentPresets[strings.TrimSpace(agent)].DefaultModel
}

// Store loads and saves Sandman configuration.
type Store interface {
	Load() (*Config, error)
	Save(cfg *Config) error
}

// SupportedKeys lists config keys exposed by GetValue/SetValue and config list.
func SupportedKeys() []string {
	return []string{
		"agent",
		"model",
		"variant",
		"review_agent",
		"review_model",
		"review_variant",
		"build_tools",
		"review_command",
		"parallel",
		"parallel_reviews",
		"start_delay",
		"run_idle_timeout",
		"review_timeout",
		"retries",
		"container_capacity",
		"max_containers",
		"worktree_dir",
		"sandbox",
		"sandbox_host_ports",
		"cleanup_worktrees",
		"status_labels",
		"standalone_merge",
		"standalone_pr_footer",
		"task_compact_bytes",
		"git.base_branch",
	}
}

// Load reads, parses, validates, and applies defaults to the config file at the given path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	type rawConfig struct {
		DefaultAgent          string               `yaml:"agent"`
		DefaultModel          string               `yaml:"model"`
		Variant               string               `yaml:"variant"`
		DefaultReviewAgent    string               `yaml:"review_agent"`
		DefaultReviewModel    string               `yaml:"review_model"`
		ReviewVariant         string               `yaml:"review_variant"`
		BuildTools            string               `yaml:"build_tools"`
		ReviewCommand         yaml.Node            `yaml:"review_command"`
		DefaultParallel       int                  `yaml:"parallel"`
		DefaultReviewParallel int                  `yaml:"parallel_reviews"`
		StartDelay            int                  `yaml:"start_delay"`
		RunIdleTimeout        *int                 `yaml:"run_idle_timeout"`
		ReviewTimeout         yaml.Node            `yaml:"review_timeout"`
		ContextErrorPhrases   []string             `yaml:"context_error_phrases"`
		Retries               *int                 `yaml:"retries"`
		ContainerCapacity     *int                 `yaml:"container_capacity"`
		MaxContainers         *int                 `yaml:"max_containers"`
		WorktreeDir           string               `yaml:"worktree_dir"`
		Sandbox               string               `yaml:"sandbox"`
		SandboxHostPorts      yaml.Node            `yaml:"sandbox_host_ports"`
		CleanupWorktrees      *bool                `yaml:"cleanup_worktrees"`
		StatusLabels          yaml.Node            `yaml:"status_labels"`
		StandaloneMerge       string               `yaml:"standalone_merge"`
		StandalonePRFooter    yaml.Node            `yaml:"standalone_pr_footer"`
		TaskCompactBytes      yaml.Node            `yaml:"task_compact_bytes"`
		Agents                map[string]yaml.Node `yaml:"agents"`
		Git                   struct {
			BaseBranch   string  `yaml:"base_branch"`
			LegacyBranch *string `yaml:"default_branch"`
		} `yaml:"git"`
	}

	var raw rawConfig
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if err := validateAgentVariables(raw.Agents); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	agents, err := parseAgents(raw.Agents)
	if err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	cfg := Config{
		DefaultAgent:          raw.DefaultAgent,
		DefaultModel:          raw.DefaultModel,
		Variant:               strings.TrimSpace(raw.Variant),
		DefaultReviewAgent:    raw.DefaultReviewAgent,
		DefaultReviewModel:    raw.DefaultReviewModel,
		ReviewVariant:         strings.TrimSpace(raw.ReviewVariant),
		BuildTools:            raw.BuildTools,
		ContextErrorPhrases:   raw.ContextErrorPhrases,
		DefaultParallel:       raw.DefaultParallel,
		DefaultReviewParallel: raw.DefaultReviewParallel,
		StartDelay:            raw.StartDelay,
		WorktreeDir:           raw.WorktreeDir,
		Sandbox:               raw.Sandbox,
		CleanupWorktrees:      raw.CleanupWorktrees,
		Agents:                agents,
		Git:                   GitConfig{BaseBranch: raw.Git.BaseBranch},
	}

	for name, agent := range cfg.Agents {
		agent.PermissionMode = strings.TrimSpace(agent.PermissionMode)
		cfg.Agents[name] = agent
	}
	if err := cfg.canonicalizeAgentNames(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	if raw.Git.LegacyBranch != nil {
		return nil, fmt.Errorf("validate config: %w: git.default_branch was renamed to git.base_branch", ErrBreakingContract)
	}

	if cfg.DefaultParallel <= 0 {
		cfg.DefaultParallel = DefaultParallel
	}
	if cfg.DefaultReviewParallel <= 0 {
		cfg.DefaultReviewParallel = DefaultReviewParallel
	}
	if cfg.StartDelay < 0 {
		return nil, fmt.Errorf("validate config: start_delay must be 0 or greater")
	}
	if node := raw.TaskCompactBytes; node.Kind != 0 && node.Tag != "!!null" {
		value, err := strconv.Atoi(node.Value)
		if node.Kind != yaml.ScalarNode || node.Tag != "!!int" || err != nil {
			return nil, fmt.Errorf("validate config: task_compact_bytes must be an integer")
		}
		if err := ValidateTaskCompactBytes(value); err != nil {
			return nil, fmt.Errorf("validate config: %w", err)
		}
		cfg.TaskCompactBytes = &value
	}
	if node := raw.StatusLabels; node.Kind != 0 && node.Tag != "!!null" {
		enabled, err := strconv.ParseBool(node.Value)
		if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" || err != nil {
			return nil, fmt.Errorf("validate config: status_labels must be a boolean")
		}
		cfg.StatusLabels = &enabled
	}
	cfg.StandaloneMerge = strings.TrimSpace(raw.StandaloneMerge)
	if cfg.StandaloneMerge != "" {
		if err := ValidateStandaloneMerge(cfg.StandaloneMerge); err != nil {
			return nil, fmt.Errorf("validate config: %w", err)
		}
	}
	if node := raw.StandalonePRFooter; node.Kind != 0 && node.Tag != "!!null" {
		enabled, err := strconv.ParseBool(node.Value)
		if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" || err != nil {
			return nil, fmt.Errorf("validate config: standalone_pr_footer must be a boolean")
		}
		cfg.StandalonePRFooter = &enabled
	}
	if raw.RunIdleTimeout == nil {
		cfg.RunIdleTimeout = DefaultRunIdleTimeout
	} else if *raw.RunIdleTimeout < 0 {
		return nil, fmt.Errorf("validate config: run_idle_timeout must be 0 or greater")
	} else {
		cfg.RunIdleTimeout = *raw.RunIdleTimeout
	}
	reviewTimeout, err := parseReviewTimeout(&raw.ReviewTimeout)
	if err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	cfg.ReviewTimeout = reviewTimeout
	if cfg.ContextErrorPhrases, err = normalizeContextErrorPhrases(cfg.ContextErrorPhrases); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if raw.Retries == nil {
		cfg.Retries = DefaultRetries
	} else if *raw.Retries < 0 {
		return nil, fmt.Errorf("validate config: retries must be 0 or greater")
	} else {
		cfg.Retries = *raw.Retries
	}
	if cfg.BuildTools == "" {
		cfg.BuildTools = DefaultBuildToolsPreset
	}
	if raw.ReviewCommand.Kind == 0 {
		cfg.ReviewCommand = DefaultReviewCommand
	} else {
		if raw.ReviewCommand.Tag != "!!null" {
			if err := raw.ReviewCommand.Decode(&cfg.ReviewCommand); err != nil {
				return nil, fmt.Errorf("validate config: review_command must be a string: %w", err)
			}
		}
		cfg.ReviewCommand = strings.TrimSpace(cfg.ReviewCommand)
		cfg.ReviewCommandSet = true
	}
	if raw.ContainerCapacity == nil {
		cfg.ContainerCapacity = DefaultContainerCapacity
	} else if *raw.ContainerCapacity < 0 {
		return nil, fmt.Errorf("validate config: container_capacity must be 0 or greater")
	} else {
		cfg.ContainerCapacity = *raw.ContainerCapacity
	}
	if raw.MaxContainers == nil {
		cfg.MaxContainers = DefaultMaxContainers
	} else if *raw.MaxContainers < 0 {
		return nil, fmt.Errorf("validate config: max_containers must be 0 or greater")
	} else {
		cfg.MaxContainers = *raw.MaxContainers
	}
	if cfg.WorktreeDir == "" {
		cfg.WorktreeDir = DefaultWorktreeDir
	}
	if cfg.Sandbox == "" {
		cfg.Sandbox = DefaultSandbox
	}
	if cfg.SandboxHostPorts, err = parseSandboxHostPortsNode(raw.SandboxHostPorts); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if err := validateSandboxHostPortsSandbox(cfg.Sandbox, cfg.SandboxHostPorts); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if strings.TrimSpace(cfg.DefaultAgent) == "" {
		cfg.DefaultAgent = DefaultAgent
	}
	if strings.TrimSpace(cfg.DefaultReviewAgent) == "" {
		cfg.DefaultReviewAgent = DefaultReviewAgent
	}
	if err := requireBuiltInAgent("agent", cfg.DefaultAgent); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if err := requireBuiltInAgent("review_agent", cfg.DefaultReviewAgent); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if strings.TrimSpace(cfg.DefaultReviewModel) == "" {
		cfg.DefaultReviewModel = DefaultModelForAgent(cfg.DefaultReviewAgent)
	}
	cfg.Agent = cfg.DefaultAgent
	cfg.AgentProviders = make(map[string]Agent, len(BuiltInAgentPresets))
	for name := range BuiltInAgentPresets {
		agent, err := cfg.ResolveAgentProvider(name)
		if err != nil {
			return nil, fmt.Errorf("validate config: %w", err)
		}
		cfg.AgentProviders[name] = agent
	}
	if _, err := cfg.ResolveAgentProvider(cfg.DefaultAgent); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if err := validatePermissionModes(cfg.Agents); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	return &cfg, nil
}

// parseAgents decodes the agents map. It accepts only built-in preset names
// (or the deprecated alias) and the tuning fields of Agent. A removed key is a
// config-contract error naming the key as written and the fix, because
// non-strict YAML would otherwise ignore it silently and run the built-in
// command instead of the operator's.
func parseAgents(nodes map[string]yaml.Node) (map[string]Agent, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	names := slices.Sorted(maps.Keys(nodes))
	agents := make(map[string]Agent, len(nodes))
	for _, name := range names {
		if _, ok := BuiltInAgentPresets[CanonicalAgentName(name)]; !ok {
			return nil, fmt.Errorf("%w: agents.%s is not a built-in agent: custom agent providers were removed; remove agents.%s, or tune %s instead",
				ErrBreakingContract, name, name, builtInAgentList())
		}
		node := nodes[name]
		var agent Agent
		if node.Kind != 0 && node.Tag != "!!null" {
			var keys map[string]yaml.Node
			if err := node.Decode(&keys); err != nil {
				return nil, fmt.Errorf("parse config: agents.%s: %w", name, err)
			}
			if err := rejectRemovedAgentKeys(name, keys); err != nil {
				return nil, err
			}
			if err := node.Decode(&agent); err != nil {
				return nil, fmt.Errorf("parse config: agents.%s: %w", name, err)
			}
		}
		agents[name] = agent
	}
	return agents, nil
}

// removedAgentKeys are the agents.<name> keys of the custom agent provider
// and custom command contract, with why each is gone.
var removedAgentKeys = map[string]string{
	"command": "custom agent commands were removed and the built-in command always runs",
	"preset":  "the agents key itself names the built-in preset",
	"name":    "agents entries no longer carry a display name",
}

func rejectRemovedAgentKeys(agent string, keys map[string]yaml.Node) error {
	names := slices.Sorted(maps.Keys(keys))
	for _, key := range names {
		if why, removed := removedAgentKeys[key]; removed {
			return fmt.Errorf("%w: agents.%s.%s was removed: %s; remove agents.%s.%s",
				ErrBreakingContract, agent, key, why, agent, key)
		}
	}
	return nil
}

// requireBuiltInAgent refuses an agent or review_agent value that is not a
// built-in preset.
func requireBuiltInAgent(key, name string) error {
	if _, ok := BuiltInAgentPresets[name]; ok {
		return nil
	}
	return fmt.Errorf("%w: %s %q is not a built-in agent: custom agent providers were removed; set %s to %s",
		ErrBreakingContract, key, name, key, builtInAgentList())
}

// builtInAgentList names the built-in presets for an error message.
func builtInAgentList() string {
	names := slices.Sorted(maps.Keys(BuiltInAgentPresets))
	return strings.Join(names, " or ")
}

// validatePermissionModes rejects a permission_mode that no launch of its
// agent would render: an agent whose command line takes no permission mode, an
// unknown mode, or a read-only one. Load has already restricted the agents map
// to built-in presets.
func validatePermissionModes(agents map[string]Agent) error {
	names := slices.Sorted(maps.Keys(agents))
	for _, name := range names {
		mode := agents[name].PermissionMode
		if mode == "" {
			continue
		}
		key := "agents." + name + ".permission_mode"
		preset := BuiltInAgentPresets[name]
		if len(preset.PermissionModes) == 0 {
			msg := fmt.Sprintf("%s: %s takes no permission mode on its command line", key, preset.DisplayName)
			if preset.PermissionHint != "" {
				msg += "; " + preset.PermissionHint
			}
			return errors.New(msg)
		}
		if slices.Contains(preset.ReadOnlyPermissionModes, mode) {
			return fmt.Errorf("%s: %q keeps %s read-only, so an unattended run cannot make changes; choose one of %s", key, mode, preset.DisplayName, strings.Join(preset.PermissionModes, ", "))
		}
		if !slices.Contains(preset.PermissionModes, mode) {
			return fmt.Errorf("%s: %q is not a %s permission mode; choose one of %s", key, mode, preset.DisplayName, strings.Join(preset.PermissionModes, ", "))
		}
	}
	return nil
}

// ValidateReviewTimeout validates the delegated review response budget in seconds.
func ValidateReviewTimeout(value int) error {
	if value < MinReviewTimeout {
		return fmt.Errorf("review_timeout must be at least %d seconds", MinReviewTimeout)
	}
	return nil
}

func parseReviewTimeout(node *yaml.Node) (int, error) {
	if node == nil || node.Kind == 0 {
		return DefaultReviewTimeout, nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!int" {
		return 0, fmt.Errorf("review_timeout must be an integer number of seconds (minimum %d)", MinReviewTimeout)
	}
	value, err := strconv.Atoi(node.Value)
	if err != nil {
		return 0, fmt.Errorf("review_timeout must be an integer number of seconds (minimum %d)", MinReviewTimeout)
	}
	if err := ValidateReviewTimeout(value); err != nil {
		return 0, err
	}
	return value, nil
}

func normalizeContextErrorPhrases(phrases []string) ([]string, error) {
	if len(phrases) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(phrases))
	seen := make(map[string]struct{}, len(phrases))
	for _, phrase := range phrases {
		phrase = strings.ToLower(strings.TrimSpace(phrase))
		if phrase == "" {
			return nil, fmt.Errorf("context_error_phrases cannot contain an empty phrase")
		}
		if _, ok := seen[phrase]; ok {
			return nil, fmt.Errorf("context_error_phrases cannot contain duplicate phrase %q", phrase)
		}
		seen[phrase] = struct{}{}
		normalized = append(normalized, phrase)
	}
	return normalized, nil
}

// Save writes the config to the given path as YAML.
//
// The write goes through a unique temp file (atomicfs.WriteAtomicJSON
// with a random suffix) and is committed via os.Rename. A process
// crash or interrupted write leaves the destination untouched — readers
// either see the previous-good file or the new file, never a torn mix.
// The temp file is chmod'd to 0600 so the persisted config keeps its
// owner-only mode.
func Save(path string, cfg *Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return atomicfs.WriteAtomic(path, data, 0600)
}

// ResolveAgentProvider returns the built-in agent of the given name with the
// agents.<name> tuning fields applied.
//
// AgentProviders is the already-resolved runtime cache that Load fills with the
// built-in presets only; an entry in it is returned as resolved, so a caller
// that assembles a Config in memory chooses the agent it launches. Nothing
// read from a config file can reach it with anything but a built-in command.
func (c *Config) ResolveAgentProvider(name string) (Agent, error) {
	name = CanonicalAgentName(name)
	if c != nil && c.AgentProviders != nil {
		if agent, ok := c.AgentProviders[name]; ok {
			return resolveCachedAgent(name, agent), nil
		}
	}

	if preset, ok := BuiltInAgentPresets[name]; ok {
		if c != nil {
			if tuning, ok := c.Agents[name]; ok {
				return preset.AgentWithOverrides(name, tuning), nil
			}
		}
		return preset.Agent(name), nil
	}

	return Agent{}, fmt.Errorf("agent %q is not a built-in agent: choose %s", name, builtInAgentList())
}

// resolveCachedAgent completes an AgentProviders entry with the defaults of
// its built-in preset while keeping the command, name and preset it resolved
// to. An entry of no built-in preset is returned as it is.
func resolveCachedAgent(name string, agent Agent) Agent {
	preset := CanonicalAgentName(agent.Preset)
	if preset == "" {
		preset = name
	}
	builtin, ok := BuiltInAgentPresets[preset]
	if !ok {
		return agent
	}
	resolved := builtin.AgentWithOverrides(preset, agent)
	resolved.Name = agent.Name
	if agent.Command != "" {
		resolved.Command = agent.Command
	}
	return resolved
}

func (p AgentPreset) Agent(preset string) Agent {
	agent := Agent{
		Preset:       preset,
		Command:      p.Command,
		Env:          copyStringMap(p.Env),
		ConfigDirs:   append([]string(nil), p.ConfigDirs...),
		ConfigFiles:  append([]string(nil), p.ConfigFiles...),
		KeychainAuth: p.KeychainAuth,
	}
	return agent
}

// AgentWithOverrides returns the preset's agent with the tuning fields of
// override applied: model, env, pass_env, config_dirs, config_files,
// keychain_auth and permission_mode. The command always stays the preset's
// built-in command.
func (p AgentPreset) AgentWithOverrides(preset string, override Agent) Agent {
	agent := p.Agent(preset)
	if override.Model != "" {
		agent.Model = override.Model
	}
	if len(override.Env) > 0 {
		if agent.Env == nil {
			agent.Env = maps.Clone(override.Env)
		} else {
			maps.Copy(agent.Env, override.Env)
		}
	}
	if len(override.PassEnv) > 0 {
		agent.PassEnv = slices.Clone(override.PassEnv)
	}
	if len(override.ConfigDirs) > 0 {
		agent.ConfigDirs = append([]string(nil), override.ConfigDirs...)
	}
	if len(override.ConfigFiles) > 0 {
		agent.ConfigFiles = append([]string(nil), override.ConfigFiles...)
	}
	if override.KeychainAuth {
		agent.KeychainAuth = true
	}
	if override.PermissionMode != "" {
		agent.PermissionMode = override.PermissionMode
	}
	return agent
}

func copyStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}

// GetValue returns the string representation of a config field by its dot-notation key.
func (c *Config) GetValue(key string) (string, error) {
	switch strings.ToLower(key) {
	case "agent":
		return c.DefaultAgent, nil
	case "model":
		return c.DefaultModel, nil
	case "variant":
		return strings.TrimSpace(c.Variant), nil
	case "review_agent":
		return c.EffectiveReviewAgent(), nil
	case "review_model":
		return c.EffectiveReviewModel(), nil
	case "review_variant":
		return c.EffectiveReviewVariant(), nil
	case "build_tools":
		return c.EffectiveBuildTools(), nil
	case "review_command":
		return c.EffectiveReviewCommand(), nil
	case "parallel":
		return fmt.Sprintf("%d", c.DefaultParallel), nil
	case "parallel_reviews":
		return fmt.Sprintf("%d", c.EffectiveReviewParallel()), nil
	case "start_delay":
		return fmt.Sprintf("%d", c.StartDelay), nil
	case "run_idle_timeout":
		return fmt.Sprintf("%d", c.RunIdleTimeout), nil
	case "review_timeout":
		return fmt.Sprintf("%d", c.EffectiveReviewTimeout()), nil
	case "retries":
		return fmt.Sprintf("%d", c.Retries), nil
	case "container_capacity":
		return fmt.Sprintf("%d", c.ContainerCapacity), nil
	case "max_containers":
		return fmt.Sprintf("%d", c.MaxContainers), nil
	case "worktree_dir":
		return c.WorktreeDir, nil
	case "sandbox":
		return c.Sandbox, nil
	case "sandbox_host_ports":
		return formatSandboxHostPorts(c.SandboxHostPorts), nil
	case "cleanup_worktrees":
		return strconv.FormatBool(c.EffectiveCleanupWorktrees()), nil
	case "status_labels":
		return strconv.FormatBool(c.EffectiveStatusLabels()), nil
	case "standalone_merge":
		return c.EffectiveStandaloneMerge(), nil
	case "standalone_pr_footer":
		return strconv.FormatBool(c.EffectiveStandalonePRFooter()), nil
	case "task_compact_bytes":
		return strconv.Itoa(c.EffectiveTaskCompactBytes()), nil
	case "git.base_branch":
		return c.Git.BaseBranch, nil
	case "git.default_branch":
		return "", fmt.Errorf("git.default_branch was renamed to git.base_branch")
	default:
		return "", fmt.Errorf("unknown config key: %s", key)
	}
}

type intSetField struct {
	name      string
	allowZero bool
	minimum   int
	target    func(*Config) *int
}

var intSetFields = []intSetField{
	{name: "parallel", allowZero: false, target: func(c *Config) *int { return &c.DefaultParallel }},
	{name: "parallel_reviews", allowZero: false, target: func(c *Config) *int { return &c.DefaultReviewParallel }},
	{name: "start_delay", allowZero: true, target: func(c *Config) *int { return &c.StartDelay }},
	{name: "run_idle_timeout", allowZero: true, target: func(c *Config) *int { return &c.RunIdleTimeout }},
	{name: "review_timeout", minimum: MinReviewTimeout, target: func(c *Config) *int { return &c.ReviewTimeout }},
	{name: "retries", allowZero: true, target: func(c *Config) *int { return &c.Retries }},
	{name: "container_capacity", allowZero: true, target: func(c *Config) *int { return &c.ContainerCapacity }},
	{name: "max_containers", allowZero: true, target: func(c *Config) *int { return &c.MaxContainers }},
}

// SetValue updates a config field by its dot-notation key.
func (c *Config) SetValue(key, value string) error {
	normalized := strings.ToLower(key)
	for _, field := range intSetFields {
		if normalized != field.name {
			continue
		}
		return setIntField(c, field, value)
	}
	switch normalized {
	case "agent":
		value = CanonicalAgentName(strings.TrimSpace(value))
		if _, err := c.ResolveAgentProvider(value); err != nil {
			return err
		}
		c.DefaultAgent = value
		c.Agent = c.DefaultAgent
	case "model":
		c.DefaultModel = value
	case "variant":
		c.Variant = strings.TrimSpace(value)
	case "review_agent":
		value = CanonicalAgentName(strings.TrimSpace(value))
		if _, err := c.ResolveAgentProvider(value); err != nil {
			return err
		}
		c.DefaultReviewAgent = value
	case "review_model":
		c.DefaultReviewModel = value
	case "review_variant":
		c.ReviewVariant = strings.TrimSpace(value)
	case "build_tools":
		c.BuildTools = value
	case "review_command":
		c.ReviewCommand = strings.TrimSpace(value)
		c.ReviewCommandSet = true
	case "worktree_dir":
		c.WorktreeDir = value
	case "sandbox":
		if err := validateSandboxHostPortsSandbox(value, c.SandboxHostPorts); err != nil {
			return err
		}
		c.Sandbox = value
	case "sandbox_host_ports":
		ports, err := parseSandboxHostPortsValue(value)
		if err != nil {
			return err
		}
		if err := validateSandboxHostPortsSandbox(c.Sandbox, ports); err != nil {
			return err
		}
		c.SandboxHostPorts = ports
	case "cleanup_worktrees":
		cleanup, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid value for cleanup_worktrees: %w", err)
		}
		c.CleanupWorktrees = &cleanup
	case "status_labels":
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid value for status_labels: %w", err)
		}
		c.StatusLabels = &enabled
	case "standalone_merge":
		mode := strings.TrimSpace(value)
		if err := ValidateStandaloneMerge(mode); err != nil {
			return err
		}
		c.StandaloneMerge = mode
	case "standalone_pr_footer":
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid value for standalone_pr_footer: %w", err)
		}
		c.StandalonePRFooter = &enabled
	case "task_compact_bytes":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid value for task_compact_bytes: %w", err)
		}
		if err := ValidateTaskCompactBytes(n); err != nil {
			return err
		}
		c.TaskCompactBytes = &n
	case "git.base_branch":
		c.Git.BaseBranch = value
	case "git.default_branch":
		return fmt.Errorf("git.default_branch was renamed to git.base_branch")
	default:
		return fmt.Errorf("unknown config key: %s", key)
	}
	return nil
}

// ValidateTaskCompactBytes accepts 0, which disables Task compaction, or a
// size of at least MinTaskCompactBytes.
func ValidateTaskCompactBytes(n int) error {
	if n != 0 && n < MinTaskCompactBytes {
		return fmt.Errorf("task_compact_bytes must be 0 or at least %d", MinTaskCompactBytes)
	}
	return nil
}

// EffectiveTaskCompactBytes returns the continuation Task size above which a
// launch compacts it, or 0 when compaction is disabled.
func (c *Config) EffectiveTaskCompactBytes() int {
	if c == nil || c.TaskCompactBytes == nil {
		return DefaultTaskCompactBytes
	}
	return *c.TaskCompactBytes
}

// EffectiveStatusLabels reports whether the runtime writes the informational
// status labels. They are opt-in, so an unset key means off.
func (c *Config) EffectiveStatusLabels() bool {
	return c != nil && c.StatusLabels != nil && *c.StatusLabels
}

// ValidateStandaloneMerge accepts only the two standalone merge modes,
// "manual" and "auto".
func ValidateStandaloneMerge(mode string) error {
	if trimmed := strings.TrimSpace(mode); trimmed != "manual" && trimmed != "auto" {
		return fmt.Errorf("standalone_merge must be manual or auto")
	}
	return nil
}

// EffectiveStandaloneMerge reports the merge mode the standalone skill
// applies at a mergeable pull request. An unset key means "manual", the
// mode that leaves the merge to a person.
func (c *Config) EffectiveStandaloneMerge() string {
	if c == nil || c.StandaloneMerge == "" {
		return "manual"
	}
	return c.StandaloneMerge
}

// EffectiveStandalonePRFooter reports whether the standalone skill appends the
// promotional "Built with Sandman" footer to pull-request bodies. It is
// opt-in, so an unset key means off.
func (c *Config) EffectiveStandalonePRFooter() bool {
	return c != nil && c.StandalonePRFooter != nil && *c.StandalonePRFooter
}

// EffectiveCleanupWorktrees returns whether successful implementation worktrees
// are removed after a run. The default preserves the historical behavior.
func (c *Config) EffectiveCleanupWorktrees() bool {
	if c == nil || c.CleanupWorktrees == nil {
		return DefaultCleanupWorktrees
	}
	return *c.CleanupWorktrees
}

func setIntField(c *Config, field intSetField, value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("invalid value for %s: %w", field.name, err)
	}
	if field.minimum > 0 && n < field.minimum {
		return fmt.Errorf("%s must be at least %d seconds", field.name, field.minimum)
	}
	if field.allowZero {
		if n < 0 {
			return fmt.Errorf("%s must be 0 or greater", field.name)
		}
	} else if n <= 0 {
		return fmt.Errorf("%s must be greater than 0", field.name)
	}
	*field.target(c) = n
	return nil
}

// EffectiveBuildTools returns the configured BuildTools preset, defaulting to generic.
func (c *Config) EffectiveBuildTools() string {
	if c == nil || strings.TrimSpace(c.BuildTools) == "" {
		return DefaultBuildToolsPreset
	}
	return c.BuildTools
}

// EffectiveReviewCommand returns the configured review command. A configured
// empty command is returned as "" and selects blind review; an unconfigured
// command falls back to DefaultReviewCommand.
func (c *Config) EffectiveReviewCommand() string {
	if c == nil {
		return DefaultReviewCommand
	}
	if c.ReviewCommandSet {
		return strings.TrimSpace(c.ReviewCommand)
	}
	if strings.TrimSpace(c.ReviewCommand) == "" {
		return DefaultReviewCommand
	}
	return c.ReviewCommand
}

// EffectiveReviewAgent returns the configured review agent, falling back to
// DefaultAgent and finally the DefaultAgent constant.
func (c *Config) EffectiveReviewAgent() string {
	if c == nil {
		return DefaultAgent
	}
	if name := strings.TrimSpace(c.DefaultReviewAgent); name != "" {
		return name
	}
	if name := strings.TrimSpace(c.DefaultAgent); name != "" {
		return name
	}
	return DefaultAgent
}

// EffectiveReviewParallel returns the effective parallel_reviews value.
func (c *Config) EffectiveReviewParallel() int {
	if c == nil || c.DefaultReviewParallel <= 0 {
		return DefaultReviewParallel
	}
	return c.DefaultReviewParallel
}

// EffectiveReviewTimeout returns the delegated review response budget in seconds.
func (c *Config) EffectiveReviewTimeout() int {
	if c == nil || c.ReviewTimeout < MinReviewTimeout {
		return DefaultReviewTimeout
	}
	return c.ReviewTimeout
}

// EffectiveReviewModel returns the configured review model, falling back to
// DefaultModel (which itself stays empty unless configured to preserve the
// per-agent default).
func (c *Config) EffectiveReviewModel() string {
	if c == nil {
		return ""
	}
	if model := strings.TrimSpace(c.DefaultReviewModel); model != "" {
		return model
	}
	return strings.TrimSpace(c.DefaultModel)
}

// EffectiveReviewVariant returns the configured review model variant, or an
// empty string when no review-specific variant is configured.
func (c *Config) EffectiveReviewVariant() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.ReviewVariant)
}
