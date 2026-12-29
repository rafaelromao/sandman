package scaffold

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/opencode"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// probeOpencodeVersion is a package-level seam for the opencode
// host-version probe. Production wires it to opencode.VersionProbe,
// which shells `opencode --version` at init time; tests override it
// to assert the opencode host-pinning behavior without depending on
// the user's actual installed opencode.
var probeOpencodeVersion = opencode.VersionProbe

var sharedVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

var defaultHostVersionProbe = probeSharedToolVersion

// defaultHostAgentOnPath is the production PATH lookup behind
// Scaffolder.HostAgentOnPath. Tests replace it so ordinary runs never depend
// on the CLIs installed on the machine.
var defaultHostAgentOnPath = func(binary string) bool {
	_, err := exec.LookPath(binary)
	return err == nil
}

func (s *Scaffolder) hostAgentOnPath(binary string) bool {
	if s.HostAgentOnPath != nil {
		return s.HostAgentOnPath(binary)
	}
	return defaultHostAgentOnPath(binary)
}

func (s *Scaffolder) hostSharedVersion(tool, fallback string) string {
	probe := s.HostVersion
	if probe == nil {
		probe = defaultHostVersionProbe
	}
	version, err := probe(tool)
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if err != nil || !sharedVersionPattern.MatchString(version) {
		return fallback
	}
	if tool == "rtk" && !versionAtLeast(version, "1.3.0") {
		return fallback
	}
	// Every preset recipe installs its toolchain with mise, and the bundled mise
	// is the release they were validated with. An older host mise can lack a
	// backend a recipe uses: mise 2024.12.14 has no core dotnet backend, so
	// `mise use -g --pin dotnet@<any SDK>` fails with "asdf plugin dotnet is not
	// installed", whichever SDK was selected. A newer one is accepted.
	if tool == "mise" && !versionAtLeast(version, strings.TrimPrefix(fallback, "v")) {
		return fallback
	}
	return "v" + version
}

// Options configures the scaffolding behavior.
type Options struct {
	BuildTools  string // --build-tools override
	ToolVersion string // --tool-version override
	Agent       string // --agent override
	// InstallAgents is the --install-agents set: the built-in agents the image
	// installs. Empty derives the set from the existing Dockerfile header, the
	// host PATH and the configured agents. An explicit set must contain the
	// agent and the review agent.
	InstallAgents   []string
	Model           string // --model override
	Variant         string // --variant override
	ReviewModel     string // --review-model override
	ReviewVariant   string // --review-variant override
	Parallel        int    // --parallel override (-1 = use config default)
	ParallelReviews int    // --parallel-reviews override (-1 = use config default)
	ReviewCommand   string // --review-command override
	// BaseBranch is the --base-branch override. Empty uses the repository's
	// default branch (origin/HEAD), then main, for a new config and keeps a
	// preserved config's value.
	BaseBranch     string
	Retries        *int // --retries override; nil = use config.DefaultRetries
	RunIdleTimeout *int // --run-idle-timeout override; nil = use config.DefaultRunIdleTimeout
	ReviewTimeout  *int // --review-timeout override; nil = use config.DefaultReviewTimeout
	// CACerts holds the --ca-cert values: PEM paths, CACertAuto, or
	// CACertNone. Empty keeps the trusted certificates already in
	// .sandman/certs/.
	CACerts []string
	// OfferStatusLabels asks whether to enable the opt-in `status_labels`
	// setting. The scaffolder calls it at most once, after every other prompt,
	// and only when the config does not already set the key (a preserved
	// config that answers it either way is never re-asked). A true answer
	// writes `status_labels: true`; false, an error, or a nil function writes
	// nothing, so the default stays off.
	OfferStatusLabels func() (bool, error)
	Writer            io.Writer
	DiagnosticWriter  io.Writer
	// WarningWriter receives one-line warnings init always shows, such as an
	// unsupported host agent. Nil drops them.
	WarningWriter io.Writer
}

// Prompter asks the user for confirmation or selection interactively.
type Prompter interface {
	Confirm(msg string) (bool, error)
	Select(msg string, options []string) (string, error)
}

// Scaffolder creates the .sandman/ directory and its files.
//
// Gitignore and GitOps are optional collaborators that issue #2148 routes
// through. Zero values select the production defaults
// (NewDefaultGitignoreRuleWriter, NewDefaultGitOps). Tests can substitute
// fakes to assert behavior without touching disk or invoking a real git
// binary.
//
// HooksDir overrides the directory where Scaffold installs per-repo git
// hooks (e.g. pre-commit). Production zero-value wiring derives it from
// GitOps (when GitOps confirms the repo). Tests inject a tmp directory
// to assert hook content without an actual git worktree.
type Scaffolder struct {
	Gitignore GitignoreRuleWriter
	GitOps    GitOps
	HooksDir  string
	// TLSTrust is the host trust seam for `--ca-cert auto`; the zero value
	// probes the real download hosts with the host's trust store.
	TLSTrust TLSTrust
	// HostVersion returns a validated host tool version. Nil uses host probes.
	HostVersion func(tool string) (string, error)
	// HostAgentOnPath reports whether a built-in agent's CLI is on the host
	// PATH, which `init` without --install-agents installs into the image.
	// Nil looks the binary up on the real PATH.
	HostAgentOnPath func(binary string) bool
	// AssetAvailable reports whether a release asset exists at a URL. A host
	// Elixir/OTP pair is used only when the builds the Dockerfile would install
	// for it are confirmed; an error or false keeps the bundled pin. Nil asks
	// the real server with one bounded request.
	AssetAvailable func(url string) (bool, error)
	// ReleaseChecksums returns the SHA-256 checksum GitHub publishes for each of
	// the given files of one release. A host mise, RTK or PMD is used only when
	// every file the Dockerfile downloads for it has one; an error keeps the
	// bundled pin. Nil asks GitHub with one bounded request.
	ReleaseChecksums func(urls []string) ([]string, error)
}

// resolveGitignore returns the configured GitignoreRuleWriter, falling
// back to the production default.
func (s *Scaffolder) resolveGitignore() GitignoreRuleWriter {
	if s.Gitignore != nil {
		return s.Gitignore
	}
	return NewDefaultGitignoreRuleWriter()
}

// resolveGitOps returns the configured GitOps, falling back to the
// production default.
func (s *Scaffolder) resolveGitOps() GitOps {
	if s.GitOps != nil {
		return s.GitOps
	}
	return NewDefaultGitOps()
}

// resolveHooksDir returns the configured HooksDir, falling back to the
// production default of `<repoRoot>/.git/hooks`.
func (s *Scaffolder) resolveHooksDir(repoRoot string) string {
	if s.HooksDir != "" {
		return s.HooksDir
	}
	return filepath.Join(repoRoot, ".git", "hooks")
}

// Scaffold writes config.yaml, Dockerfile, and prompt.md into .sandman/.
func (s *Scaffolder) Scaffold(repoRoot string, opts Options, p Prompter) error {
	layout := paths.NewLayout(&config.Config{}, repoRoot)
	sandmanDir := layout.SandmanDir
	preserveConfig := false
	var preserved *config.Config
	configPath := layout.ConfigPath()
	if _, err := os.Stat(configPath); err == nil {
		if existing, err := config.Load(configPath); err == nil {
			preserveConfig = true
			preserved = existing
		} else if !errors.Is(err, config.ErrBreakingContract) {
			return fmt.Errorf("load config.yaml: %w", err)
		} else {
			ok, err := p.Confirm("Existing config.yaml is incompatible with the current config contract. Replace it?")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("init cancelled")
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat config.yaml: %w", err)
	}

	if info, err := os.Stat(sandmanDir); err == nil && info.IsDir() {
		ok, err := p.Confirm("Directory .sandman/ already exists. Overwrite?")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("init cancelled")
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("stat .sandman: %w", err)
	}

	// Resolve trusted CA certificates before the first write so invalid
	// input leaves an existing scaffold untouched.
	caCerts, err := s.resolveCACerts(sandmanDir, opts.CACerts)
	if err != nil {
		return err
	}

	defaultAgent, err := s.resolveDefaultAgent(opts, preserved)
	if err != nil {
		return err
	}
	reviewAgent := resolveReviewAgent(defaultAgent, preserved)
	installedAgents, err := s.resolveInstalledAgents(opts, defaultAgent, reviewAgent, layout.DockerfilePath())
	if err != nil {
		return err
	}
	if err := validateInitAgentModels(defaultAgent, reviewAgent, opts, preserved, installedAgents); err != nil {
		return err
	}
	installs := make([]agentInstall, 0, len(installedAgents))
	for _, agent := range installedAgents {
		install, err := s.resolveAgentInstall(agent, opts.WarningWriter)
		if err != nil {
			return err
		}
		installs = append(installs, install)
	}

	if err := os.MkdirAll(sandmanDir, 0755); err != nil {
		return fmt.Errorf("create .sandman: %w", err)
	}
	if caCerts.replace {
		if err := writeCACertDir(caCertsDir(sandmanDir), caCerts.certs); err != nil {
			return err
		}
	}

	preset, err := s.resolveBuildToolsPreset(repoRoot, opts, p)
	if err != nil {
		return err
	}
	preset.MiseVersion = s.hostSharedVersion("mise", DefaultMISEVersion)
	preset.RTKVersion = s.hostSharedVersion("rtk", DefaultRTKVersion)

	toolchain, err := s.resolveToolchainVersions(preset.Name, repoRoot, opts.ToolVersion, p)
	if err != nil {
		return err
	}
	goVersion, dotnetVersion, nodeVersion := toolchain.goVersion, toolchain.dotnetVersion, toolchain.nodeVersion
	pythonVersion, elixirVersion, erlangVersion := toolchain.pythonVersion, toolchain.elixirVersion, toolchain.erlangVersion
	rubyVersion, rustVersion, javaVersion := toolchain.rubyVersion, toolchain.rustVersion, toolchain.javaVersion

	parallel := config.DefaultParallel
	if opts.Parallel > 0 {
		parallel = opts.Parallel
	}
	reviewParallel := config.DefaultReviewParallel
	if opts.ParallelReviews > 0 {
		reviewParallel = opts.ParallelReviews
	}
	model := opts.Model
	if model == "" {
		model = config.DefaultModelForAgent(defaultAgent)
	}
	reviewModel := opts.ReviewModel
	if reviewModel == "" {
		reviewModel = config.DefaultModelForAgent(defaultAgent)
	}

	retries, err := resolveRetries(opts.Retries)
	if err != nil {
		return err
	}
	runIdleTimeout, err := resolveRunIdleTimeout(opts.RunIdleTimeout)
	if err != nil {
		return err
	}
	reviewTimeout, err := resolveReviewTimeout(opts.ReviewTimeout)
	if err != nil {
		return err
	}
	// Review runs default to the same agent as implementation runs, with that
	// agent's own default model.
	cfg := &config.Config{
		DefaultAgent:          defaultAgent,
		DefaultModel:          model,
		Variant:               strings.TrimSpace(opts.Variant),
		DefaultReviewAgent:    defaultAgent,
		DefaultReviewModel:    reviewModel,
		ReviewVariant:         strings.TrimSpace(opts.ReviewVariant),
		BuildTools:            preset.Name,
		ReviewCommand:         effectiveReviewCommand(opts.ReviewCommand),
		DefaultParallel:       parallel,
		DefaultReviewParallel: reviewParallel,
		StartDelay:            config.DefaultStartDelay,
		RunIdleTimeout:        runIdleTimeout,
		ReviewTimeout:         reviewTimeout,
		Retries:               retries,
		ContainerCapacity:     config.DefaultContainerCapacity,
		MaxContainers:         config.DefaultMaxContainers,
		WorktreeDir:           config.DefaultWorktreeDir,
		Sandbox:               config.DefaultSandbox,
		Git: config.GitConfig{
			BaseBranch: s.resolveBaseBranch(repoRoot, opts),
		},
	}

	// The opt-in is the last question init asks, so scripted answers to the
	// earlier prompts keep their meaning.
	enableStatusLabels := wantsStatusLabels(opts, preserved)
	if enableStatusLabels && !preserveConfig {
		enabled := true
		cfg.StatusLabels = &enabled
	}

	configUpdate := ""
	if !preserveConfig {
		if err := config.Save(configPath, cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	} else {
		if opts.Agent != "" {
			configUpdate, err = switchPreservedAgent(configPath, preserved, defaultAgent, opts.Model)
			if err != nil {
				return err
			}
		}
		var baseUpdate string
		baseUpdate, err = setPreservedBaseBranch(configPath, preserved, opts.BaseBranch)
		if err != nil {
			return err
		}
		configUpdate += baseUpdate
		if enableStatusLabels {
			var statusLabelsUpdate string
			statusLabelsUpdate, err = enablePreservedStatusLabels(configPath, preserved)
			if err != nil {
				return err
			}
			configUpdate += statusLabelsUpdate
		}
	}

	dockerfile := s.renderBuildToolsDockerfile(preset, installs, goVersion, dotnetVersion, nodeVersion, pythonVersion, elixirVersion, erlangVersion, rubyVersion, rustVersion, javaVersion, caCertFingerprints(caCerts.certs))
	dockerfilePath := layout.DockerfilePath()
	if err := atomicfs.WriteAtomic(dockerfilePath, []byte(dockerfile), 0644); err != nil {
		return fmt.Errorf("write Dockerfile: %w", err)
	}

	promptPath := layout.PromptPath()
	if err := atomicfs.WriteAtomic(promptPath, []byte(prompt.DefaultPrompt()), 0644); err != nil {
		return fmt.Errorf("write prompt.md: %w", err)
	}

	if err := s.materializeReviewPrompts(layout); err != nil {
		return err
	}
	if err := writeIfMissing(layout.AgentQuotaPath(), []byte(agentquota.DefaultMarkdown())); err != nil {
		return fmt.Errorf("write agent-quota.md: %w", err)
	}

	if err := s.resolveGitignore().EnsureRule(repoRoot, ".sandman/"); err != nil {
		return fmt.Errorf("ensure .sandman/ in .gitignore: %w", err)
	}

	if err := installPreCommitHook(s.resolveHooksDir(repoRoot), opts.DiagnosticWriter); err != nil {
		return fmt.Errorf("install pre-commit hook: %w", err)
	}

	gitOps := s.resolveGitOps()
	if gitOps.IsRepo(repoRoot) {
		if err := gitOps.Untrack(repoRoot, layout.SandmanDir); err != nil {
			return fmt.Errorf("untrack .sandman/ from index: %w", err)
		}
	}

	scaffoldedFiles := []string{
		".sandman/config.yaml",
		".sandman/Dockerfile",
		".sandman/prompt.md",
		".sandman/reviews/review-prompt.md",
		".sandman/reviews/quality-rules.md",
		".sandman/agent-quota.md",
	}
	if len(caCerts.certs) > 0 {
		scaffoldedFiles = append(scaffoldedFiles, ".sandman/certs/")
	}
	summary := s.formatInitSummary(
		preset.Name,
		installs,
		goVersion,
		dotnetVersion,
		nodeVersion,
		pythonVersion,
		elixirVersion,
		erlangVersion,
		rubyVersion,
		rustVersion,
		javaVersion,
		scaffoldedFiles,
		"~/.agents/skills/sandman/",
	)
	w := opts.Writer
	if w == nil {
		w = io.Discard
	}
	fmt.Fprint(w, caCerts.report+configUpdate+summary)
	// Generated review prompts were upgraded above; a customization that
	// lacks the review contract would make every review launch fail.
	if body, err := os.ReadFile(layout.ReviewPromptPath()); err == nil {
		if missing := prompt.ReviewPromptGaps(string(body)); len(missing) > 0 {
			fmt.Fprintf(w, "\nWarning: %v\n", &prompt.IncompatibleReviewPromptError{Path: layout.ReviewPromptPath(), Missing: missing})
		}
	}

	return nil
}

// materializeReviewPrompts writes the static PR review prompt and the
// quality rules to .sandman/reviews/. Both files are materialised at init
// time (not on first daemon use) so the user can edit them before any
// review runs. Existing files are left untouched to respect user edits,
// except for the exact prior generated review prompt which is upgraded.
func (s *Scaffolder) materializeReviewPrompts(layout paths.Layout) error {
	reviewsDir := layout.ReviewsDir()
	if err := os.MkdirAll(reviewsDir, 0755); err != nil {
		return fmt.Errorf("create reviews dir: %w", err)
	}
	if err := writeReviewPrompt(layout.ReviewPromptPath()); err != nil {
		return err
	}
	if err := writeIfMissing(layout.QualityRulesPath(), []byte(prompt.DefaultQualityRules())); err != nil {
		return err
	}
	return nil
}

func writeReviewPrompt(path string) error {
	return writeReviewPromptIfLegacy(path, prompt.IsLegacyDefaultPRReviewPrompt)
}

func writeReviewPromptIfLegacy(path string, isLegacy func([]byte) bool) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || isLegacy(data) {
		return atomicfs.WriteAtomic(path, []byte(prompt.DefaultPRReviewPrompt()), 0644)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

// writeIfMissing writes data to path via a temp file + rename only if no
// file already exists at path. If the file exists, the existing content
// is preserved so user edits survive re-inits.
func writeIfMissing(path string, data []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	return atomicfs.WriteAtomic(path, data, 0644)
}

func effectiveReviewCommand(value string) string {
	if strings.TrimSpace(value) == "" {
		return config.DefaultReviewCommand
	}
	return value
}

func resolveRetries(override *int) (int, error) {
	if override == nil {
		return config.DefaultRetries, nil
	}
	if *override < 0 {
		return 0, fmt.Errorf("retries must be 0 or greater")
	}
	return *override, nil
}

func resolveRunIdleTimeout(override *int) (int, error) {
	if override == nil {
		return config.DefaultRunIdleTimeout, nil
	}
	if *override < 0 {
		return 0, fmt.Errorf("run_idle_timeout must be 0 or greater")
	}
	return *override, nil
}

func resolveReviewTimeout(override *int) (int, error) {
	if override == nil {
		return config.DefaultReviewTimeout, nil
	}
	if err := config.ValidateReviewTimeout(*override); err != nil {
		return 0, err
	}
	return *override, nil
}

// resolveDefaultAgent returns the agent init installs and records as the
// default: the --agent flag, else the preserved config's built-in default
// agent (so a re-init keeps the Dockerfile in step with config.yaml), else
// OpenCode for new projects. The deprecated opencode-v2 name selects opencode.
func (s *Scaffolder) resolveDefaultAgent(opts Options, preserved *config.Config) (string, error) {
	opts.Agent = config.CanonicalAgentName(opts.Agent)
	if opts.Agent == "" {
		if preserved != nil {
			if _, ok := config.BuiltInAgentPresets[preserved.DefaultAgent]; ok {
				return preserved.DefaultAgent, nil
			}
		}
		return config.DefaultAgent, nil
	}
	if _, ok := config.BuiltInAgentPresets[opts.Agent]; !ok {
		return "", fmt.Errorf("unknown default agent: %q (supported: %s)", opts.Agent, strings.Join(KnownAgents, ", "))
	}
	return opts.Agent, nil
}

// resolveReviewAgent returns the agent init configures for reviews: the
// preserved config's review agent when it differs from the default agent,
// otherwise the default agent, which review runs follow.
func resolveReviewAgent(defaultAgent string, preserved *config.Config) string {
	if preserved == nil {
		return defaultAgent
	}
	review := config.CanonicalAgentName(strings.TrimSpace(preserved.DefaultReviewAgent))
	if _, ok := config.BuiltInAgentPresets[review]; !ok || review == config.CanonicalAgentName(strings.TrimSpace(preserved.DefaultAgent)) {
		return defaultAgent
	}
	return review
}

// resolveInstalledAgents returns the agents the image installs, in Dockerfile
// order. An explicit --install-agents set is used as given and must contain the
// agent and the review agent. Without it the set is the existing Dockerfile's
// installed-agents header, then the agent and the review agent, then the
// built-in agent CLIs found on the host PATH, so re-running init never drops an
// installed agent.
func (s *Scaffolder) resolveInstalledAgents(opts Options, agent, reviewAgent, dockerfilePath string) ([]string, error) {
	var set []string
	add := func(name string) {
		name = config.CanonicalAgentName(strings.TrimSpace(name))
		if _, ok := config.BuiltInAgentPresets[name]; ok && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(opts.InstallAgents) > 0 {
		for _, name := range opts.InstallAgents {
			name = config.CanonicalAgentName(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			if _, ok := config.BuiltInAgentPresets[name]; !ok {
				return nil, fmt.Errorf("unknown agent %q in --install-agents (supported: %s)", name, strings.Join(KnownAgents, ", "))
			}
			add(name)
		}
		for _, need := range []struct{ key, name string }{{"agent", agent}, {"review_agent", reviewAgent}} {
			if !slices.Contains(set, need.name) {
				return nil, fmt.Errorf("--install-agents %s does not include %s %q; add it, for example --install-agents %s",
					strings.Join(set, ","), need.key, need.name, strings.Join(append(slices.Clone(set), need.name), ","))
			}
		}
		return set, nil
	}
	if meta, found, err := readDockerfileMetadata(dockerfilePath); err == nil && found {
		for _, name := range meta.InstalledAgents {
			add(name)
		}
	}
	add(agent)
	add(reviewAgent)
	for _, name := range KnownAgents {
		if installer := agentInstallers[name]; installer.binary != "" && s.hostAgentOnPath(installer.binary) {
			add(name)
		}
	}
	return set, nil
}

// agentInstall is one agent the image installs and the version it pins.
type agentInstall struct {
	name    string
	version string
}

func installNames(installs []agentInstall) []string {
	names := make([]string, 0, len(installs))
	for _, install := range installs {
		names = append(names, install.name)
	}
	return names
}

// resolveAgentInstall chooses the version an installed agent pins: the host's
// when its installer follows host versions, else the catalog head, and
// validates it. A retired host generation warns and pins the catalog version.
func (s *Scaffolder) resolveAgentInstall(agent string, warnings io.Writer) (agentInstall, error) {
	version := resolveAgentVersion(agent)
	installer := agentInstallers[agent]
	if warn := installer.retiredHostWarning; warn != nil {
		if warning := warn(version); warning != "" {
			if warnings != nil {
				fmt.Fprintln(warnings, warning)
			}
			version = DefaultBuiltInAgentVersion(agent)
		}
	}
	if installer.hostTool != "" {
		hostVersion := strings.TrimPrefix(s.hostSharedVersion(installer.hostTool, "v"+version), "v")
		if strings.HasPrefix(hostVersion, installer.hostMajor) && versionAtLeast(hostVersion, installer.minHostVersion) {
			version = hostVersion
		}
	}
	if validate := installer.validateVersion; validate != nil {
		if err := validate(version); err != nil {
			return agentInstall{}, err
		}
	}
	return agentInstall{name: agent, version: version}, nil
}

// validateInitAgentModels refuses a --model or --review-model its agent may not
// run, before init writes anything: an owned-provider model needs its owner
// among the installed agents (config.ValidateInstalled). On a re-init the
// agent resolves through the preserved config, so its tuning applies.
func validateInitAgentModels(agent, reviewAgent string, opts Options, preserved *config.Config, installed []string) error {
	set := config.EnforceInstalledAgents(installed)
	resolve := func(name string) config.Agent {
		resolved := config.BuiltInAgentPresets[name].Agent(name)
		if preserved != nil {
			if fromConfig, err := preserved.ResolveAgentProvider(name); err == nil {
				resolved = fromConfig
			}
		}
		return resolved
	}
	for _, check := range []struct {
		keys  config.AgentModelKeys
		agent string
		model string
	}{
		{config.AgentModelKeys{Agent: "--agent", Model: "--model"}, agent, opts.Model},
		{config.AgentModelKeys{Agent: "review_agent", Model: "--review-model"}, reviewAgent, opts.ReviewModel},
	} {
		if err := config.ValidateInstalled(check.keys, check.agent, resolve(check.agent), check.model, set); err != nil {
			return err
		}
	}
	return nil
}

// resolveBaseBranch picks the base branch a new config records: the
// --base-branch value, then the repository's default branch, then main.
func (s *Scaffolder) resolveBaseBranch(repoRoot string, opts Options) string {
	if base := strings.TrimSpace(opts.BaseBranch); base != "" {
		return base
	}
	if base := strings.TrimSpace(s.resolveGitOps().DefaultBranch(repoRoot)); base != "" {
		return base
	}
	return "main"
}

// setPreservedBaseBranch applies an explicit `init --base-branch` to a
// preserved config.yaml. Without the flag the preserved value is kept. It
// returns a one-line description of the change, or "" when nothing changed.
func setPreservedBaseBranch(configPath string, cfg *config.Config, base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" || base == strings.TrimSpace(cfg.Git.BaseBranch) {
		return "", nil
	}
	if err := cfg.SetValue("git.base_branch", base); err != nil {
		return "", fmt.Errorf("update config git.base_branch: %w", err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: git.base_branch=" + base + "\n", nil
}

// wantsStatusLabels reports whether init should write `status_labels: true`.
// It asks only when someone can answer and the config does not already set the
// key; a failed or declined answer keeps the default (off), because the opt-in
// must never fail an init.
func wantsStatusLabels(opts Options, preserved *config.Config) bool {
	if opts.OfferStatusLabels == nil {
		return false
	}
	if preserved != nil && preserved.StatusLabels != nil {
		return false
	}
	enable, err := opts.OfferStatusLabels()
	return err == nil && enable
}

// enablePreservedStatusLabels records an opt-in in a preserved config.yaml and
// returns a one-line description of the change.
func enablePreservedStatusLabels(configPath string, cfg *config.Config) (string, error) {
	if err := cfg.SetValue("status_labels", "true"); err != nil {
		return "", fmt.Errorf("update config status_labels: %w", err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: status_labels=true\n", nil
}

// switchPreservedAgent applies an explicit `init --agent` to a preserved
// config.yaml: the default agent becomes agent, and the model becomes the
// --model value or the agent's preset default. A review agent that followed
// the previous default agent moves with it and gets the new agent's default
// review model; a separately chosen review agent is kept. It returns a
// one-line description of the change, or "" when nothing changed.
func switchPreservedAgent(configPath string, cfg *config.Config, agent, model string) (string, error) {
	previous := strings.TrimSpace(cfg.DefaultAgent)
	model = strings.TrimSpace(model)
	if previous == agent && model == "" {
		return "", nil
	}
	if model == "" {
		model = config.DefaultModelForAgent(agent)
	}
	updates := [][2]string{{"agent", agent}, {"model", model}}
	if review := strings.TrimSpace(cfg.DefaultReviewAgent); previous != agent && (review == "" || review == previous) {
		updates = append(updates, [2]string{"review_agent", agent}, [2]string{"review_model", config.DefaultModelForAgent(agent)})
	}
	var changed []string
	for _, update := range updates {
		if err := cfg.SetValue(update[0], update[1]); err != nil {
			return "", fmt.Errorf("update config %s: %w", update[0], err)
		}
		changed = append(changed, update[0]+"="+update[1])
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: " + strings.Join(changed, ", ") + "\n", nil
}

func (s *Scaffolder) formatInitSummary(presetName string, installs []agentInstall, goVersion, dotnetVersion, nodeVersion, pythonVersion, elixirVersion, erlangVersion, rubyVersion, rustVersion, javaVersion string, scaffoldedFiles []string, skillFolderPath string) string {
	var b strings.Builder
	b.WriteString("Scaffold complete.\n\n")
	b.WriteString(fmt.Sprintf("  Preset:   %s\n", presetName))
	b.WriteString("  Toolchain:\n")
	if goVersion != "" {
		b.WriteString(fmt.Sprintf("    go:      %s\n", goVersion))
	}
	if dotnetVersion != "" {
		b.WriteString(fmt.Sprintf("    dotnet:  %s\n", dotnetVersion))
	}
	if nodeVersion != "" {
		b.WriteString(fmt.Sprintf("    node:    %s\n", nodeVersion))
	}
	if pythonVersion != "" {
		b.WriteString(fmt.Sprintf("    python:  %s\n", pythonVersion))
	}
	if elixirVersion != "" {
		b.WriteString(fmt.Sprintf("    elixir:  %s\n", elixirVersion))
	}
	if erlangVersion != "" {
		b.WriteString(fmt.Sprintf("    erlang:  %s\n", erlangVersion))
	}
	if rubyVersion != "" {
		b.WriteString(fmt.Sprintf("    ruby:    %s\n", rubyVersion))
	}
	if rustVersion != "" {
		b.WriteString(fmt.Sprintf("    rust:    %s\n", rustVersion))
	}
	if javaVersion != "" {
		b.WriteString(fmt.Sprintf("    java:    %s\n", javaVersion))
	}
	packages := make([]string, 0, len(installs))
	for _, install := range installs {
		packages = append(packages, fmt.Sprintf("%s@%s", agentInstallName(install.name), install.version))
	}
	label := "Agent:   "
	if len(installs) > 1 {
		label = "Agents:  "
	}
	b.WriteString(fmt.Sprintf("  %s %s\n", label, strings.Join(packages, ", ")))
	b.WriteString(fmt.Sprintf("  Files:    %s\n", strings.Join(scaffoldedFiles, ", ")))
	b.WriteString(fmt.Sprintf("  Skills:   %s\n", skillFolderPath))
	b.WriteString("\n")
	b.WriteString("WARNING: .sandman/Dockerfile is a minimal BuildToolsPreset.\n")
	b.WriteString("Before starting work with Sandman, review and extend it with the\n")
	b.WriteString("project-specific tools, runtimes, and system packages needed.\n")
	return b.String()
}
