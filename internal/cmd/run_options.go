package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/spf13/cobra"
)

// runInvocation is local to a single Cobra execution. All selection and
// launch steps share the same admission decisions and GitHub read cache.
type runInvocation struct {
	cmd                *cobra.Command
	deps               Dependencies
	cfg                *config.Config
	repoRoot           string
	layout             paths.Layout
	githubClient       *cachedGitHubClient
	admission          *runAdmission
	readyContinuations []batch.ReadyContinuation

	overrideFlag, continueFlag, reuseSessionFlag, compactFlag bool
	runID, sandboxMode                                        string
	label, query                                              string
	includeDependencies, issueSelectionProvided               bool
	overridePrompt, promptNeedsIssueSelection                 bool
	promptConfig                                              prompt.RenderConfig
	agentName, modelFlag, variant                             string
	agentCfg                                                  config.Agent
	variantSet                                                bool
}

func (r *runInvocation) readRunMode() error {
	cmd := r.cmd
	r.overrideFlag, _ = cmd.Flags().GetBool("override")
	r.continueFlag, _ = cmd.Flags().GetBool("continue")
	r.reuseSessionFlag, _ = cmd.Flags().GetBool("reuse-session")
	r.compactFlag, _ = cmd.Flags().GetBool("compact")
	runIDFlag := cmd.Flags().Lookup("run-id")
	r.runID, _ = cmd.Flags().GetString("run-id")
	if runIDFlag.Changed {
		if err := runid.IsValidUserRunID(r.runID); err != nil {
			return MarkUsage(fmt.Errorf("--run-id %v", err))
		}
	}
	if r.overrideFlag && r.continueFlag {
		return MarkUsage(fmt.Errorf("--override cannot be combined with --continue"))
	}
	if r.reuseSessionFlag && !r.continueFlag {
		return MarkUsage(fmt.Errorf("--reuse-session requires --continue"))
	}
	if r.compactFlag && !r.continueFlag {
		return MarkUsage(fmt.Errorf("--compact requires --continue"))
	}
	if r.compactFlag && runIDFlag.Changed {
		return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations (--run-id)"))
	}
	return nil
}

func (r *runInvocation) readRunInputs(args []string) error {
	cmd, cfg, repoRoot := r.cmd, r.cfg, r.repoRoot
	promptFlag, _ := cmd.Flags().GetString("prompt")
	templateFlag, _ := cmd.Flags().GetString("template")
	branchFlag, _ := cmd.Flags().GetString("branch")
	modelFlag, _ := cmd.Flags().GetString("model")
	variantFlag, _ := cmd.Flags().GetString("variant")
	variantSet := cmd.Flags().Lookup("variant").Changed
	variant := strings.TrimSpace(variantFlag)
	if !variantSet {
		variant = strings.TrimSpace(cfg.Variant)
	}
	agentFlag, _ := cmd.Flags().GetString("agent")
	agentFlag = canonicalAgentFlag(cmd, agentFlag)
	promptArgsRaw, _ := cmd.Flags().GetStringArray("prompt-arg")
	promptArgs := make(map[string]string)
	for _, arg := range promptArgsRaw {
		parts := strings.SplitN(arg, "=", 2)
		if len(parts) != 2 {
			return MarkUsage(fmt.Errorf("invalid --prompt-arg format %q: expected KEY=VALUE", arg))
		}
		promptArgs[parts[0]] = parts[1]
	}

	reviewCommand := cfg.EffectiveReviewCommand()

	selectedPrompt := ""
	overridePrompt := false
	switch {
	case strings.TrimSpace(promptFlag) != "":
		selectedPrompt = promptFlag
		overridePrompt = true
	case strings.TrimSpace(templateFlag) != "":
		content, err := os.ReadFile(templateFlag)
		if err != nil {
			return fmt.Errorf("read template file: %w", err)
		}
		selectedPrompt = string(content)
		overridePrompt = true
	}
	promptNeedsIssueSelection := overridePrompt && promptRequiresIssueSelection(prompt.ApplySubstitutions(selectedPrompt, prompt.RenderConfig{ReviewCommand: reviewCommand, PromptArgs: promptArgs}))

	label, _ := cmd.Flags().GetString("label")
	query, _ := cmd.Flags().GetString("query")

	includeDependencies, _ := cmd.Flags().GetBool("include-dependencies")
	issueSelectionProvided := len(args) > 0 || label != "" || query != ""
	if r.compactFlag && overridePrompt && !issueSelectionProvided && !promptNeedsIssueSelection {
		return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
	}
	if overridePrompt && !issueSelectionProvided {
		r.readyContinuations = nil
	}
	if r.runID != "" && issueSelectionProvided {
		return MarkUsage(fmt.Errorf("--run-id cannot be combined with issue selection, --label, or --query"))
	}

	agentName := strings.TrimSpace(agentFlag)
	if agentName == "" {
		agentName = strings.TrimSpace(cfg.DefaultAgent)
	}
	if agentName == "" {
		agentName = strings.TrimSpace(cfg.Agent)
	}
	agentCfg, err := cfg.ResolveAgentProvider(agentName)
	if err != nil {
		return err
	}
	sandboxFlag, _ := cmd.Flags().GetString("sandbox")
	installed := scaffold.InstalledAgentsFor(repoRoot, effectiveSandboxMode(sandboxFlag, cfg))
	if err := validateRunAgentModel(cfg, agentName, agentFlag, modelFlag, agentCfg, installed); err != nil {
		return err
	}

	r.promptConfig = prompt.RenderConfig{
		Branch:           strings.TrimSpace(branchFlag),
		PromptFlag:       promptFlag,
		TemplateFlag:     templateFlag,
		ReviewCommand:    reviewCommand,
		ReviewCommandSet: true,
		PromptArgs:       promptArgs,
	}
	r.label, r.query = label, query
	r.includeDependencies, r.issueSelectionProvided = includeDependencies, issueSelectionProvided
	r.overridePrompt, r.promptNeedsIssueSelection = overridePrompt, promptNeedsIssueSelection
	r.agentName, r.agentCfg, r.modelFlag = agentName, agentCfg, modelFlag
	r.variant, r.variantSet = variant, variantSet
	return nil
}

func runRequestOptions(cmd *cobra.Command, cfg *config.Config) (batch.Request, error) {
	parallelFlag := cmd.Flags().Lookup("parallel")
	parallelSet := parallelFlag != nil && parallelFlag.Changed
	parallel, _ := cmd.Flags().GetInt("parallel")
	if !parallelSet && cfg != nil {
		parallel = cfg.DefaultParallel
	}
	if parallelSet && parallel < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("parallel must be 0 or greater"))
	}

	startDelayFlag := cmd.Flags().Lookup("start-delay")
	startDelaySet := startDelayFlag != nil && startDelayFlag.Changed
	startDelay, _ := cmd.Flags().GetInt("start-delay")
	if startDelaySet && startDelay < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("start_delay must be 0 or greater"))
	}

	runIdleTimeoutFlag := cmd.Flags().Lookup("run-idle-timeout")
	runIdleTimeoutSet := runIdleTimeoutFlag != nil && runIdleTimeoutFlag.Changed
	runIdleTimeout, _ := cmd.Flags().GetInt("run-idle-timeout")
	if runIdleTimeoutSet && runIdleTimeout < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("run_idle_timeout must be 0 or greater"))
	}

	reviewTimeoutFlag := cmd.Flags().Lookup("review-timeout")
	reviewTimeoutSet := reviewTimeoutFlag != nil && reviewTimeoutFlag.Changed
	reviewTimeout, _ := cmd.Flags().GetInt("review-timeout")
	if reviewTimeoutSet {
		if err := config.ValidateReviewTimeout(reviewTimeout); err != nil {
			return batch.Request{}, MarkUsage(err)
		}
	}

	sandboxMode, _ := cmd.Flags().GetString("sandbox")
	containerCapacityFlag := cmd.Flags().Lookup("container-capacity")
	containerCapacitySet := containerCapacityFlag != nil && containerCapacityFlag.Changed
	containerCapacity, _ := cmd.Flags().GetInt("container-capacity")
	maxContainersFlag := cmd.Flags().Lookup("max-containers")
	maxContainersSet := maxContainersFlag != nil && maxContainersFlag.Changed
	maxContainers, _ := cmd.Flags().GetInt("max-containers")
	if containerCapacitySet && containerCapacity < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("container_capacity must be 0 or greater"))
	}
	if maxContainersSet && maxContainers < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("max_containers must be 0 or greater"))
	}

	retriesFlag := cmd.Flags().Lookup("retries")
	retriesSet := retriesFlag != nil && retriesFlag.Changed
	retries, _ := cmd.Flags().GetInt("retries")
	if retriesSet && retries < 0 {
		return batch.Request{}, MarkUsage(fmt.Errorf("retries must be 0 or greater"))
	}
	if !retriesSet {
		retries = -1
	}

	dangerouslySkipPermFlag := cmd.Flags().Lookup("dangerously-skip-permissions")
	dangerouslySkipPermSet := dangerouslySkipPermFlag != nil && dangerouslySkipPermFlag.Changed
	var dangerouslySkipPerm *bool
	if dangerouslySkipPermSet {
		val, _ := cmd.Flags().GetBool("dangerously-skip-permissions")
		dangerouslySkipPerm = &val
	}

	reconcileStrandedFlag := cmd.Flags().Lookup("reconcile-stranded")
	noReconcileStrandedFlag := cmd.Flags().Lookup("no-reconcile-stranded")
	reconcileStrandedSet := reconcileStrandedFlag != nil && reconcileStrandedFlag.Changed
	noReconcileStrandedSet := noReconcileStrandedFlag != nil && noReconcileStrandedFlag.Changed
	var reconcileStranded *bool
	if reconcileStrandedSet {
		val, _ := cmd.Flags().GetBool("reconcile-stranded")
		reconcileStranded = &val
	} else if noReconcileStrandedSet {
		val, _ := cmd.Flags().GetBool("no-reconcile-stranded")
		val = !val
		reconcileStranded = &val
	}
	verbose, _ := cmd.Flags().GetBool("verbose")
	var phaseWriter io.Writer
	if verbose {
		phaseWriter = cmd.ErrOrStderr()
	}
	return batch.Request{
		Retries:                    retries,
		Parallel:                   parallel,
		StartDelay:                 time.Duration(startDelay) * time.Second,
		StartDelaySet:              startDelaySet,
		RunIdleTimeout:             runIdleTimeout,
		RunIdleTimeoutSet:          runIdleTimeoutSet,
		ReviewTimeout:              reviewTimeout,
		ReviewTimeoutSet:           reviewTimeoutSet,
		Sandbox:                    sandboxMode,
		RequireDockerfile:          true,
		ContainerCapacity:          containerCapacity,
		ContainerCapacitySet:       containerCapacitySet,
		MaxContainers:              maxContainers,
		MaxContainersSet:           maxContainersSet,
		DangerouslySkipPermissions: dangerouslySkipPerm,
		StrandedReconcile:          reconcileStranded,
		PhaseWriter:                phaseWriter,
	}, nil
}
