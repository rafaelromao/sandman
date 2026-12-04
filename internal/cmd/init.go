package cmd

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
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
	hostVersion    func(tool string) (string, error)
	assetAvailable func(url string) (bool, error)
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
			model, _ := cmd.Flags().GetString("model")
			variant, _ := cmd.Flags().GetString("variant")
			reviewModel, _ := cmd.Flags().GetString("review-model")
			reviewVariant, _ := cmd.Flags().GetString("review-variant")
			parallel, _ := cmd.Flags().GetInt("parallel")
			parallelReviews, _ := cmd.Flags().GetInt("parallel-reviews")
			reviewCommand, _ := cmd.Flags().GetString("review-command")
			baseBranch, _ := cmd.Flags().GetString("base-branch")
			caCerts, _ := cmd.Flags().GetStringArray("ca-cert")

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

			s := &scaffold.Scaffolder{HostVersion: cfg.hostVersion, AssetAvailable: cfg.assetAvailable}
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

			if err := s.Scaffold(wd, scaffold.Options{
				BuildTools:       buildTools,
				ToolVersion:      toolVersion,
				Agent:            agent,
				Model:            model,
				Variant:          variant,
				ReviewModel:      reviewModel,
				ReviewVariant:    reviewVariant,
				Parallel:         parallel,
				ParallelReviews:  parallelReviews,
				ReviewCommand:    reviewCommand,
				BaseBranch:       baseBranch,
				Retries:          retriesOverride,
				RunIdleTimeout:   runIdleTimeoutOverride,
				ReviewTimeout:    reviewTimeoutOverride,
				CACerts:          caCerts,
				Writer:           cmd.OutOrStdout(),
				DiagnosticWriter: diagnosticWriter,
			}, prompter); err != nil {
				return err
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
