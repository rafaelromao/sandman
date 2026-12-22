package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/spf13/cobra"
)

type cliPrompter struct {
	in  *bufio.Reader
	out io.Writer
}

func (c *cliPrompter) Confirm(msg string) (bool, error) {
	fmt.Fprintf(c.out, "%s [y/N]: ", msg)
	line, err := c.in.ReadString('\n')
	if err != nil {
		return false, err
	}
	line = strings.TrimSpace(strings.ToLower(line))
	return line == "y" || line == "yes", nil
}

func (c *cliPrompter) Select(msg string, options []string) (string, error) {
	fmt.Fprintln(c.out, msg)
	for i, opt := range options {
		fmt.Fprintf(c.out, "  %d) %s\n", i+1, opt)
	}
	fmt.Fprint(c.out, "Enter number: ")
	line, err := c.in.ReadString('\n')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(options) {
		return "", fmt.Errorf("invalid selection")
	}
	return options[n-1], nil
}

// InitOption customizes the init command.
type InitOption func(*initConfig)

type initConfig struct {
	hostVersion      func(tool string) (string, error)
	assetAvailable   func(url string) (bool, error)
	releaseChecksums func(urls []string) ([]string, error)
	hostAgentOnPath  func(binary string) bool
	labelEnsurer     labelEnsurer
}

// labelEnsurer is the only GitHub capability init needs: creating a missing
// status label. It cannot touch issues.
type labelEnsurer interface {
	EnsureLabel(ctx context.Context, label github.StatusLabel) error
}

// WithLabelEnsurer lets init create the two status labels when the operator
// opts in to `status_labels`. Nil (or never set) keeps init off GitHub; the
// runtime then creates a missing label on first use.
func WithLabelEnsurer(ensurer labelEnsurer) InitOption {
	return func(c *initConfig) { c.labelEnsurer = ensurer }
}

// WithHostVersion replaces how init reads host tool versions (see
// Dependencies.HostVersion). A nil probe keeps the scaffold's real probes.
func WithHostVersion(probe func(tool string) (string, error)) InitOption {
	return func(c *initConfig) { c.hostVersion = probe }
}

// WithAssetAvailable replaces how init confirms that a release asset exists
// (see Dependencies.AssetAvailable). A nil probe keeps the real lookup.
func WithAssetAvailable(probe func(url string) (bool, error)) InitOption {
	return func(c *initConfig) { c.assetAvailable = probe }
}

// WithReleaseChecksums replaces how init reads the checksums published for a
// release (see Dependencies.ReleaseChecksums). A nil lookup keeps the real one.
func WithReleaseChecksums(lookup func(urls []string) ([]string, error)) InitOption {
	return func(c *initConfig) { c.releaseChecksums = lookup }
}

// WithHostAgentOnPath replaces how init looks for built-in agent CLIs on the
// host PATH (see Dependencies.HostAgentOnPath). A nil probe keeps the real
// PATH lookup.
func WithHostAgentOnPath(probe func(binary string) bool) InitOption {
	return func(c *initConfig) { c.hostAgentOnPath = probe }
}

// NewInitCmd creates the init command.
func NewInitCmd(opts ...InitOption) *cobra.Command {
	var cfg initConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new Sandman project in the current directory",
		RunE: func(cmd *cobra.Command, args []string) error {
			verbose, _ := cmd.Flags().GetBool("verbose")
			buildTools, _ := cmd.Flags().GetString("build-tools")
			toolVersion, _ := cmd.Flags().GetString("tool-version")
			agent, _ := cmd.Flags().GetString("agent")
			agent = canonicalAgentFlag(cmd, agent)
			model, _ := cmd.Flags().GetString("model")
			variant, _ := cmd.Flags().GetString("variant")
			reviewModel, _ := cmd.Flags().GetString("review-model")
			reviewVariant, _ := cmd.Flags().GetString("review-variant")
			parallel, _ := cmd.Flags().GetInt("parallel")
			parallelReviews, _ := cmd.Flags().GetInt("parallel-reviews")
			reviewCommand, _ := cmd.Flags().GetString("review-command")
			baseBranch, _ := cmd.Flags().GetString("base-branch")
			caCerts, _ := cmd.Flags().GetStringArray("ca-cert")
			installAgents, _ := cmd.Flags().GetStringSlice("install-agents")

			retriesOverride, err := resolveInitInt(cmd, "retries")
			if err != nil {
				return err
			}
			runIdleTimeoutOverride, err := resolveInitInt(cmd, "run-idle-timeout")
			if err != nil {
				return err
			}
			reviewTimeoutOverride, err := resolveInitReviewTimeout(cmd)
			if err != nil {
				return err
			}

			s := &scaffold.Scaffolder{HostVersion: cfg.hostVersion, AssetAvailable: cfg.assetAvailable, ReleaseChecksums: cfg.releaseChecksums, HostAgentOnPath: cfg.hostAgentOnPath}
			prompter := &cliPrompter{
				in:  bufio.NewReader(cmd.InOrStdin()),
				out: cmd.OutOrStdout(),
			}

			wd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}

			var diagnosticWriter io.Writer
			if verbose {
				diagnosticWriter = cmd.OutOrStdout()
			}

			optedIntoStatusLabels := false
			offerStatusLabels := func() (bool, error) {
				ok, err := prompter.Confirm(statusLabelsOffer())
				if err != nil {
					// An unreadable answer is "no": the opt-in never fails init.
					return false, nil
				}
				optedIntoStatusLabels = ok
				return ok, nil
			}

			if err := s.Scaffold(wd, scaffold.Options{
				BuildTools:        buildTools,
				ToolVersion:       toolVersion,
				Agent:             agent,
				InstallAgents:     installAgents,
				Model:             model,
				Variant:           variant,
				ReviewModel:       reviewModel,
				ReviewVariant:     reviewVariant,
				Parallel:          parallel,
				ParallelReviews:   parallelReviews,
				ReviewCommand:     reviewCommand,
				BaseBranch:        baseBranch,
				Retries:           retriesOverride,
				RunIdleTimeout:    runIdleTimeoutOverride,
				ReviewTimeout:     reviewTimeoutOverride,
				CACerts:           caCerts,
				OfferStatusLabels: offerStatusLabels,
				Writer:            cmd.OutOrStdout(),
				DiagnosticWriter:  diagnosticWriter,
				WarningWriter:     cmd.ErrOrStderr(),
			}, prompter); err != nil {
				return err
			}
			if optedIntoStatusLabels && cfg.labelEnsurer != nil {
				ensureStatusLabels(cmd, cfg.labelEnsurer)
			}
			syncOpts, err := sandmanSkillSyncOptions(cmd)
			if err != nil {
				return fmt.Errorf("resolve skill sync options: %w", err)
			}
			if err := syncSandmanSkill(syncOpts); err != nil {
				return fmt.Errorf("install sandman skill: %w", err)
			}

			return nil
		},
	}

	cmd.Flags().String("build-tools", "", fmt.Sprintf("Build tools preset (%s)", strings.Join(scaffold.KnownBuildToolsPresets, ", ")))
	cmd.Flags().BoolP("verbose", "v", false, "Print diagnostic output")
	cmd.Flags().String("tool-version", "", "Logical version selector (repo, latest, lts, or semver shorthand)")
	cmd.Flags().String("agent", "", "Default built-in agent preset ("+strings.Join(scaffold.KnownAgents, ", ")+")")
	cmd.Flags().StringSlice("install-agents", nil, "Agents to install in the sandbox image, repeatable or comma-separated ("+strings.Join(scaffold.KnownAgents, ", ")+"); must include the agent and the review agent (default: the Dockerfile's current agents, the agent CLIs found on this host's PATH, and the configured agents)")
	cmd.Flags().String("model", "", "Default model for the agent")
	cmd.Flags().String("variant", "", "Default implementation model variant")
	cmd.Flags().String("review-model", "", "Default model for the review agent")
	cmd.Flags().String("review-variant", "", "Default review model variant")
	cmd.Flags().Int("parallel", -1, fmt.Sprintf("Default parallel container count (-1 = use config default %d)", config.DefaultParallel))
	cmd.Flags().Int("parallel-reviews", -1, fmt.Sprintf("Default parallel reviews count (-1 = use built-in default of %d)", config.DefaultReviewParallel))
	cmd.Flags().String("review-command", "", "Review command to store as review_command in project config")
	cmd.Flags().String("base-branch", "", "Base branch to store as git.base_branch in project config (default: the repository's default branch, else main)")
	cmd.Flags().Int("retries", -1, fmt.Sprintf("Persist `retries` in scaffolded config (-1 = use built-in default of %d)", config.DefaultRetries))
	cmd.Flags().Int("run-idle-timeout", -1, fmt.Sprintf("Persist `run_idle_timeout` in scaffolded config (-1 = use built-in default of %d)", config.DefaultRunIdleTimeout))
	cmd.Flags().StringArray("ca-cert", nil, "Trust a CA certificate in the sandbox image: a PEM file path, \"auto\" to capture a TLS-inspection proxy's root from this host, or \"none\" to remove trusted certificates (repeatable)")
	cmd.Flags().Int("review-timeout", 0, fmt.Sprintf("Persist `review_timeout` in scaffolded config (seconds; default %d, minimum %d; 0 is invalid)", config.DefaultReviewTimeout, config.MinReviewTimeout))

	return cmd
}

// statusLabelsOffer is the opt-in question. The label names come from the
// github package, the single home of the two definitions.
func statusLabelsOffer() string {
	return fmt.Sprintf("Enable status_labels? Sandman will then label issue-driven work items %s and %s",
		github.ImplementedLabel.Name, github.NeedsAttentionLabel.Name)
}

// ensureStatusLabels creates the two status labels after an opt-in. It is a
// convenience, not a requirement: the runtime creates a missing label on first
// use, so a failure only warns and never fails init.
func ensureStatusLabels(cmd *cobra.Command, ensurer labelEnsurer) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var created []string
	for _, label := range github.StatusLabels() {
		if err := ensurer.EnsureLabel(ctx, label); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not create GitHub label %s: %v (Sandman creates it on first use)\n", label.Name, err)
			continue
		}
		created = append(created, label.Name)
	}
	if len(created) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Ensured GitHub labels: %s\n", strings.Join(created, ", "))
	}
}

// resolveInitInt reads an `init` int flag and returns nil when unset or set to
// the sentinel `-1`, a pointer to the user-supplied value when `>= 0`, or an
// error when the flag value is `< -1` (invalid).
func resolveInitInt(cmd *cobra.Command, name string) (*int, error) {
	flag := cmd.Flags().Lookup(name)
	if flag == nil || !flag.Changed {
		return nil, nil
	}
	value, _ := cmd.Flags().GetInt(name)
	if value == -1 {
		return nil, nil
	}
	if value < 0 {
		return nil, fmt.Errorf("%s must be 0 or greater", strings.ReplaceAll(name, "-", "_"))
	}
	return &value, nil
}

func resolveInitReviewTimeout(cmd *cobra.Command) (*int, error) {
	flag := cmd.Flags().Lookup("review-timeout")
	if flag == nil || !flag.Changed {
		return nil, nil
	}
	value, _ := cmd.Flags().GetInt("review-timeout")
	if err := config.ValidateReviewTimeout(value); err != nil {
		return nil, err
	}
	return &value, nil
}
