package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/spf13/cobra"
)

type cachedGitHubClient struct {
	github.Client
	mu        sync.Mutex
	issues    map[int]*github.Issue
	comments  map[int][]github.IssueComment
	subIssues map[int][]int
	searches  map[string][]github.Issue
}

// The command cache must keep the optional Specification discovery
// capabilities visible to the resolver's type assertions (ADR-0044).
var (
	_ github.OpenIssueLister    = (*cachedGitHubClient)(nil)
	_ github.IssueCommentPoster = (*cachedGitHubClient)(nil)
)

func newCachedGitHubClient(client github.Client) *cachedGitHubClient {
	return &cachedGitHubClient{
		Client:    client,
		issues:    make(map[int]*github.Issue),
		comments:  make(map[int][]github.IssueComment),
		subIssues: make(map[int][]int),
		searches:  make(map[string][]github.Issue),
	}
}

func (c *cachedGitHubClient) FetchIssue(ctx context.Context, number int) (*github.Issue, error) {
	return getOrFill(&c.mu, c.issues, number, func() (*github.Issue, error) {
		return c.Client.FetchIssue(ctx, number)
	})
}

// FetchIssueContent preserves the optional narrow-read capability through the
// command cache. Fresh content intentionally bypasses the preparation snapshot.
func (c *cachedGitHubClient) FetchIssueContent(ctx context.Context, number int) (*github.Issue, error) {
	if contentClient, ok := c.Client.(github.IssueContentFetcher); ok {
		return contentClient.FetchIssueContent(ctx, number)
	}
	return c.FetchIssue(ctx, number)
}

// FetchIssueState preserves the optional fresh-state capability through the
// command cache. Blocker rechecks must not use a stale preparation snapshot.
func (c *cachedGitHubClient) FetchIssueState(ctx context.Context, number int) (string, error) {
	if stateClient, ok := c.Client.(github.IssueStateFetcher); ok {
		return stateClient.FetchIssueState(ctx, number)
	}
	issue, err := c.FetchIssue(ctx, number)
	if err != nil || issue == nil {
		return "", err
	}
	return issue.State, nil
}

// ListOpenIssues preserves the optional open-issue scan capability through
// the command cache. A delegate without the capability lists nothing, which
// keeps the scan the no-op the resolver makes it for such clients.
func (c *cachedGitHubClient) ListOpenIssues(ctx context.Context) ([]github.Issue, error) {
	lister, ok := c.Client.(github.OpenIssueLister)
	if !ok {
		return nil, nil
	}
	return lister.ListOpenIssues(ctx)
}

// PostIssueComment preserves the optional Issue comment capability that
// persists discovered children through the command cache. Every delegated
// attempt drops the Issue's cached comments, since even a failed post may have
// been stored, so later reads in the same command see the marker instead of
// posting it again. A delegate without the capability posts nothing, matching
// the resolver's skip for such clients.
func (c *cachedGitHubClient) PostIssueComment(ctx context.Context, issueNumber int, body string) error {
	poster, ok := c.Client.(github.IssueCommentPoster)
	if !ok {
		return nil
	}
	err := poster.PostIssueComment(ctx, issueNumber, body)
	c.mu.Lock()
	delete(c.comments, issueNumber)
	c.mu.Unlock()
	return err
}

func (c *cachedGitHubClient) SearchIssues(ctx context.Context, query string) ([]github.Issue, error) {
	c.mu.Lock()
	if issues, ok := c.searches[query]; ok {
		out := append([]github.Issue(nil), issues...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	issues, err := c.Client.SearchIssues(ctx, query)
	if err != nil {
		return nil, err
	}
	cached := append([]github.Issue(nil), issues...)
	c.mu.Lock()
	c.searches[query] = cached
	c.mu.Unlock()
	return append([]github.Issue(nil), cached...), nil
}

func (c *cachedGitHubClient) ListIssueComments(ctx context.Context, number int) ([]github.IssueComment, error) {
	return getOrFill(&c.mu, c.comments, number, func() ([]github.IssueComment, error) {
		comments, err := c.Client.ListIssueComments(ctx, number)
		if err != nil {
			return nil, err
		}
		if comments == nil {
			comments = []github.IssueComment{}
		}
		return comments, nil
	})
}

func (c *cachedGitHubClient) ListSubIssues(ctx context.Context, parent int) ([]int, error) {
	return getOrFill(&c.mu, c.subIssues, parent, func() ([]int, error) {
		nums, err := c.Client.ListSubIssues(ctx, parent)
		if err != nil {
			return nil, err
		}
		if nums == nil {
			nums = []int{}
		}
		return nums, nil
	})
}

func getOrFill[K comparable, V any](mu *sync.Mutex, cache map[K]V, key K, fill func() (V, error)) (V, error) {
	mu.Lock()
	if v, ok := cache[key]; ok {
		mu.Unlock()
		return v, nil
	}
	mu.Unlock()

	v, err := fill()
	if err != nil {
		var zero V
		return zero, err
	}
	mu.Lock()
	cache[key] = v
	mu.Unlock()
	return v, nil
}

// NewRunCmd creates the run command.
func NewRunCmd(deps Dependencies) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run [issue...]",
		Short: "Run an AFK agent for specific issues",
		Long:  "Run an AFK agent for selected issues. Succeeded runs auto-clean their worktrees; failed/aborted/blocked runs leave worktrees on disk for inspection and --continue. Prompt or template overrides that omit {{ISSUE_NUMBER}} run without issue lookup. Use --continue to resume the latest AgentRun for each selected issue with its prior handoff; tunables come from current flags/config and the worktree identity (branch, base branch, task prompt) is replayed. Use --base-branch to fetch a different origin branch before each run starts. Use \"sandman clean\" to delete remaining preserved worktrees.",
		Example: `  sandman run 42 43
  sandman run 42:45
  sandman run :45
  sandman run 42:45 --label bug
  sandman run 42:45 --query "label:bug is:open"
  sandman run --base-branch main 42 43
  sandman run --continue 42
  sandman run --prompt "Return only OK."
  sandman run --template ./prompt.md`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd, deps.ConfigStore)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			repoRoot := deps.RepoRoot
			if repoRoot == "" {
				var err error
				repoRoot, err = resolveRepoRoot()
				if err != nil {
					return fmt.Errorf("resolve repo root: %w", err)
				}
			}
			layout := paths.NewLayout(cfg, repoRoot)
			sandmanDir := layout.SandmanDir
			// Every launch reads the phrase file again; failing here reports
			// an invalid file before any Run starts.
			if _, err := batch.QuotaVocabularyLoader(layout)(); err != nil {
				return err
			}

			overrideFlag, _ := cmd.Flags().GetBool("override")
			continueFlag, _ := cmd.Flags().GetBool("continue")
			reuseSessionFlag, _ := cmd.Flags().GetBool("reuse-session")
			compactFlag, _ := cmd.Flags().GetBool("compact")
			runIDFlag := cmd.Flags().Lookup("run-id")
			runID, _ := cmd.Flags().GetString("run-id")
			if runIDFlag.Changed {
				if err := runid.IsValidUserRunID(runID); err != nil {
					return MarkUsage(fmt.Errorf("--run-id %v", err))
				}
			}
			if overrideFlag && continueFlag {
				return MarkUsage(fmt.Errorf("--override cannot be combined with --continue"))
			}
			if reuseSessionFlag && !continueFlag {
				return MarkUsage(fmt.Errorf("--reuse-session requires --continue"))
			}
			if compactFlag && !continueFlag {
				return MarkUsage(fmt.Errorf("--compact requires --continue"))
			}
			if compactFlag && runIDFlag.Changed {
				return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations (--run-id)"))
			}
			var eventLogSnapshot []events.Event
			var readyContinuations []batch.ReadyContinuation
			if runID == "" && !overrideFlag && deps.EventLog != nil {
				eventLogSnapshot, err = deps.EventLog.Read()
				if err != nil {
					return fmt.Errorf("read event log for ready continuations: %w", err)
				}
				readyContinuations = batch.FindReadyContinuations(eventLogSnapshot, layout)
			}
			if err := requireReviewDaemon(cfg.EffectiveReviewCommand(), sandmanDir); err != nil {
				return err
			}
			liveGitHubClient := deps.GitHubClient
			githubClient := newCachedGitHubClient(liveGitHubClient)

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
			if compactFlag && overridePrompt && !issueSelectionProvided && !promptNeedsIssueSelection {
				return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
			}
			if overridePrompt && !issueSelectionProvided {
				readyContinuations = nil
			}
			readySet := make(map[int]struct{}, len(readyContinuations))
			for _, continuation := range readyContinuations {
				readySet[continuation.IssueNumber] = struct{}{}
			}

			if runID != "" && issueSelectionProvided {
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
			if err := validateRunAgentModel(cfg, agentName, agentFlag, modelFlag, agentCfg); err != nil {
				return err
			}

			baseBranchFlag, _ := cmd.Flags().GetString("base-branch")
			baseBranch := strings.TrimSpace(baseBranchFlag)
			if baseBranch == "" && !continueFlag {
				baseBranch = strings.TrimSpace(cfg.Git.BaseBranch)
			}
			selectionBase := baseBranch
			if selectionBase == "" {
				selectionBase = strings.TrimSpace(cfg.Git.BaseBranch)
			}
			// Selection drops work items already Implemented into the Base branch,
			// so the Base branch is settled first. One filter serves every stage of
			// selection and remembers what it learned, so a work item is looked up
			// at most once. The lookup goes to the live client: the cached one wraps
			// it without exposing the lookup.
			implemented := newSelectionFilter(liveGitHubClient, cmd.ErrOrStderr(), selectionBase, eventLogSnapshot, continueFlag, repoRoot, cfg.WorktreeDir)
			for _, continuation := range readyContinuations {
				implemented.bases[continuation.IssueNumber] = continuation.BaseBranch
			}

			var issues []int
			resultStates := make(map[int]string)
			// Explicit --continue issues whose preserved Run already merged: the
			// lifecycle verifies that merge even after GitHub closed the issue.
			var mergedContinuations []int
			if overridePrompt && !issueSelectionProvided {
				if promptNeedsIssueSelection {
					return MarkUsage(fmt.Errorf("prompt requires issue selection but no issue selection was provided"))
				}
			} else {
				if len(args) > 0 {
					selection, orderedIssues, _, hasUnboundedEnd, err := parseIssueSelection(args)
					if err != nil {
						return MarkUsage(err)
					}

					if label == "" && query == "" {
						numbersForFilter := orderedIssues
						if hasUnboundedEnd {
							numbersForFilter = explicitIssueNumbers(selection)
						}
						var selectedReady []int
						for _, n := range numbersForFilter {
							if _, ok := readySet[n]; ok {
								selectedReady = append(selectedReady, n)
							}
						}
						numbersForFilter = withoutReadyIssues(numbersForFilter, readySet)
						if continueFlag {
							mergedContinuations, numbersForFilter, err = splitMergedContinuations(cmd.Context(), githubClient, deps.EventLog, repoRoot, cfg.WorktreeDir, numbersForFilter)
							if err != nil {
								return err
							}
						}
						issues, err = filterSelectionSatisfied(cmd.Context(), numbersForFilter, githubClient, liveGitHubClient, implemented, cmd.ErrOrStderr())
						if err != nil {
							// A fully closed remainder is not an error while an unbounded
							// range or a merged continuation still carries the selection.
							if (hasUnboundedEnd || len(mergedContinuations) > 0 || len(selectedReady) > 0) && errors.Is(err, errAllExplicitClosed) {
								issues = nil
							} else {
								return err
							}
						}
						issues = append(issues, selectedReady...)
						if hasUnboundedEnd {
							seen := make(map[int]struct{}, len(issues))
							for _, number := range issues {
								seen[number] = struct{}{}
							}
							searchResults, err := searchIssues(cmd.Context(), githubClient, "is:open")
							if err != nil {
								return err
							}
							if len(searchResults) >= 1000 {
								return MarkUsage(fmt.Errorf("issue selection exceeds search result limit"))
							}
							// The explicit numbers were judged above, and the merged
							// continuations are ready ones: neither is judged again.
							judged := make(map[int]struct{}, len(numbersForFilter)+len(mergedContinuations))
							for _, number := range slices.Concat(numbersForFilter, mergedContinuations) {
								judged[number] = struct{}{}
							}
							var extension []int
							for _, issue := range searchResults {
								if !selection.matches(issue.Number) {
									continue
								}
								if _, ok := seen[issue.Number]; ok {
									continue
								}
								seen[issue.Number] = struct{}{}
								if _, ok := judged[issue.Number]; ok {
									continue
								}
								extension = append(extension, issue.Number)
							}
							extension, err = skipImplementedExceptReady(cmd.Context(), implemented, extension, readySet)
							if err != nil {
								return err
							}
							issues = append(issues, extension...)
						}
					} else if querySupportsLocalFiltering(query) {
						resolved, err := resolveIssuesLocally(cmd.Context(), githubClient, orderedIssues, label, query)
						if err != nil {
							return err
						}
						issues = append(issues, resolved...)
						if hasUnboundedEnd {
							searchResults, err := searchIssues(cmd.Context(), githubClient, buildIssueQuery(label, query))
							if err != nil {
								return err
							}
							if len(searchResults) >= 1000 {
								return MarkUsage(fmt.Errorf("issue selection exceeds search result limit"))
							}
							recordIssueStates(resultStates, searchResults)
							for _, issue := range searchResults {
								if !selection.matches(issue.Number) || !issueMatchesFilters(&issue, label, query) {
									continue
								}
								if !containsIssue(issues, issue.Number) {
									issues = append(issues, issue.Number)
								}
							}
						}
					} else {
						searchQuery := buildIssueQuery(label, query)
						if label == "" && query == "" {
							searchQuery = "is:open"
						}
						searchResults, err := searchIssues(cmd.Context(), githubClient, searchQuery)
						if err != nil {
							return err
						}
						if len(searchResults) >= 1000 {
							return MarkUsage(fmt.Errorf("issue selection exceeds search result limit"))
						}
						recordIssueStates(resultStates, searchResults)
						issues = filterIssuesBySelection(searchResults, selection, orderedIssues, hasUnboundedEnd)
					}
				} else if label != "" || query != "" {
					searchQuery := buildIssueQuery(label, query)
					searchResults, err := searchIssues(cmd.Context(), githubClient, searchQuery)
					if err != nil {
						return err
					}
					recordIssueStates(resultStates, searchResults)
					issues = extractIssueNumbers(searchResults)
				} else {
					if !(runID != "" && continueFlag) {
						if runID != "" {
							return MarkUsage(fmt.Errorf("--run-id requires --prompt or --template for prompt-only mode"))
						}
						if deps.IsTTY != nil && deps.IsTTY() {
							issues, err = pickIssues(cmd.Context(), githubClient, implemented, deps.IssuePicker, readySet)
							if err != nil {
								return err
							}
						} else if len(readyContinuations) == 0 {
							return MarkUsage(fmt.Errorf("no issues provided"))
						}
					}
				}
			}

			// Closed results of an explicit state query remain selectable, but
			// quoted query text can contain a misleading is:closed token.
			if label != "" || query != "" {
				if continueFlag {
					var merged []int
					merged, _, err = splitMergedContinuations(cmd.Context(), githubClient, deps.EventLog, repoRoot, cfg.WorktreeDir, withoutReadyIssues(issues, readySet))
					if err != nil {
						return err
					}
					mergedContinuations = append(mergedContinuations, merged...)
				}
				exempt := make(map[int]struct{}, len(readySet))
				for n := range readySet {
					exempt[n] = struct{}{}
				}
				for _, n := range mergedContinuations {
					exempt[n] = struct{}{}
				}
				var eligible []int
				for _, n := range issues {
					if _, ready := readySet[n]; ready {
						eligible = append(eligible, n)
						continue
					}
					state, ok := resultStates[n]
					if queryAsksForClosed(query) && (!ok || strings.TrimSpace(state) == "") {
						issue, fetchErr := githubClient.FetchIssue(cmd.Context(), n)
						if fetchErr != nil {
							return fmt.Errorf("fetch issue #%d: %w", n, fetchErr)
						}
						if issue == nil || strings.TrimSpace(issue.State) == "" {
							return fmt.Errorf("fetch issue #%d: missing issue state", n)
						}
						state = issue.State
					}
					if strings.EqualFold(strings.TrimSpace(state), "closed") {
						if !queryAsksForClosed(query) {
							continue
						}
						exempt[n] = struct{}{}
					}
					eligible = append(eligible, n)
				}
				issues, err = skipImplementedExceptReady(cmd.Context(), implemented, eligible, exempt)
				if err != nil {
					return err
				}
			}

			for _, n := range issues {
				if _, ok := implemented.merged[n]; ok && !containsIssue(mergedContinuations, n) {
					mergedContinuations = append(mergedContinuations, n)
				}
			}
			// A selection that found nothing still resumes ready continuations;
			// the final batch is checked once it is resolved.
			if compactFlag && overridePrompt && len(issues) == 0 && !(runID == "" && issueSelectionProvided && len(readyContinuations) > 0) {
				return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
			}
			if len(issues) == 0 && (issueSelectionProvided || !overridePrompt || promptNeedsIssueSelection) && !(continueFlag && runID != "") && len(readyContinuations) == 0 && len(mergedContinuations) == 0 {
				return MarkUsage(fmt.Errorf("no issues selected"))
			}

			var readyIssues []int
			if runID == "" && (!overridePrompt || issueSelectionProvided) {
				for _, continuation := range readyContinuations {
					readyIssues = append(readyIssues, continuation.IssueNumber)
				}
			}
			readyIssues = append(readyIssues, mergedContinuations...)
			selectedBeforeReady := slices.Clone(issues)

			selectionBase = implemented.base
			resolvedBatch, err := batch.NewPreparer(githubClient, liveGitHubClient, cmd.ErrOrStderr()).Prepare(cmd.Context(), batch.Preparation{
				Issues: issues, ReadyIssues: readyIssues, IncludeDependencies: includeDependencies,
				BaseBranch: selectionBase, BaseBranches: implemented.bases, MergedContinuations: implemented.Merged,
				ExcludedIssues: implemented.excluded, ImplementedFilters: implemented.filters, ResolveBase: implemented.defaultBase,
			})
			if err != nil {
				return err
			}
			selectionBase = implemented.base
			if issueSelectionProvided && len(resolvedBatch.Issues) == 0 {
				return MarkUsage(fmt.Errorf("no issues selected"))
			}

			parallelFlag := cmd.Flags().Lookup("parallel")
			parallelSet := parallelFlag != nil && parallelFlag.Changed
			parallel, _ := cmd.Flags().GetInt("parallel")
			if !parallelSet && cfg != nil {
				parallel = cfg.DefaultParallel
			}
			if parallelSet && parallel < 0 {
				return MarkUsage(fmt.Errorf("parallel must be 0 or greater"))
			}

			startDelayFlag := cmd.Flags().Lookup("start-delay")
			startDelaySet := startDelayFlag != nil && startDelayFlag.Changed
			startDelay, _ := cmd.Flags().GetInt("start-delay")
			if startDelaySet && startDelay < 0 {
				return MarkUsage(fmt.Errorf("start_delay must be 0 or greater"))
			}

			runIdleTimeoutFlag := cmd.Flags().Lookup("run-idle-timeout")
			runIdleTimeoutSet := runIdleTimeoutFlag != nil && runIdleTimeoutFlag.Changed
			runIdleTimeout, _ := cmd.Flags().GetInt("run-idle-timeout")
			if runIdleTimeoutSet && runIdleTimeout < 0 {
				return MarkUsage(fmt.Errorf("run_idle_timeout must be 0 or greater"))
			}

			reviewTimeoutFlag := cmd.Flags().Lookup("review-timeout")
			reviewTimeoutSet := reviewTimeoutFlag != nil && reviewTimeoutFlag.Changed
			reviewTimeout, _ := cmd.Flags().GetInt("review-timeout")
			if reviewTimeoutSet {
				if err := config.ValidateReviewTimeout(reviewTimeout); err != nil {
					return MarkUsage(err)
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
				return MarkUsage(fmt.Errorf("container_capacity must be 0 or greater"))
			}
			if maxContainersSet && maxContainers < 0 {
				return MarkUsage(fmt.Errorf("max_containers must be 0 or greater"))
			}

			retriesFlag := cmd.Flags().Lookup("retries")
			retriesSet := retriesFlag != nil && retriesFlag.Changed
			retries, _ := cmd.Flags().GetInt("retries")
			if retriesSet && retries < 0 {
				return MarkUsage(fmt.Errorf("retries must be 0 or greater"))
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
			modes := make(map[int]batch.IssueMode)
			previousRunIDs := make(map[int]string)
			previousRunBatchIDs := make(map[int]string)
			reuseSessions := make(map[int]bool)
			branches := make(map[int]string)
			baseBranches := make(map[int]string)
			taskPrompts := make(map[int]string)
			continueIssues := make([]int, 0, len(resolvedBatch.Issues))
			continuationTimeout := cfg.EffectiveReviewTimeout()
			if reviewTimeoutSet {
				continuationTimeout = reviewTimeout
			}
			composeContinuation := func(content string) string {
				return prompt.ContinuationTaskPromptWithReviewSettings(content, reviewCommand, true, continuationTimeout)
			}
			if continueFlag {
				modeEvents := []events.Event{}
				if deps.EventLog != nil {
					modeEvents, err = deps.EventLog.Read()
					if err != nil {
						return fmt.Errorf("read event log: %w", err)
					}
				}
				lastRuns := lastRunPerIssue(modeEvents, resolvedBatch.Issues)
				worktreeBase := cfg.WorktreeDir
				if strings.TrimSpace(worktreeBase) == "" {
					worktreeBase = ".sandman/worktrees"
				}
				for _, num := range resolvedBatch.Issues {
					lastRun := lastRuns[num]
					if lastRun.RunID == "" {
						modes[num] = batch.ModeOverride
						fmt.Fprintf(cmd.ErrOrStderr(), "[--continue] promoting #%d to --override (no prior started/continued run)\n", num)
						continue
					}
					branch, ok := payloadString(lastRun.Payload, "branch")
					if !ok || strings.TrimSpace(branch) == "" {
						return fmt.Errorf("missing branch in previous run for issue #%d", num)
					}
					baseBranchValue, ok := payloadString(lastRun.Payload, "base_branch")
					if !ok || strings.TrimSpace(baseBranchValue) == "" {
						return fmt.Errorf("missing base branch in previous run for issue #%d", num)
					}
					branch = strings.TrimSpace(branch)
					baseBranchValue = strings.TrimSpace(baseBranchValue)
					branches[num] = branch
					baseBranches[num] = baseBranchValue
					worktreePath := filepath.Join(worktreeBase, branch)
					if info, err := os.Stat(worktreePath); err != nil {
						if os.IsNotExist(err) {
							return fmt.Errorf("worktree %q is missing; use \"sandman run\" instead", worktreePath)
						}
						return fmt.Errorf("check worktree %q: %w", worktreePath, err)
					} else if !info.IsDir() {
						return fmt.Errorf("worktree %q is missing; use \"sandman run\" instead", worktreePath)
					}
					if err := sandbox.RestoreWorktreeGitPaths(repoRoot, worktreePath); err != nil {
						return fmt.Errorf("normalize preserved worktree git paths for issue #%d: %w", num, err)
					}
					state, actualRef := sandbox.ContinuationWorktreeStatus(repoRoot, worktreeBase, branch)
					if reason := continuationPromotionReason(state, actualRef, branch); reason != "" {
						modes[num] = batch.ModeOverride
						fmt.Fprintf(cmd.ErrOrStderr(), "[--continue] promoting #%d to --override (%s; override will reconcile it)\n", num, reason)
						continue
					}
					continueIssues = append(continueIssues, num)
					taskPath := filepath.Join(worktreePath, ".sandman", "task.md")
					content, err := readTaskPrompt(cmd, taskPath)
					if err != nil {
						return fmt.Errorf("read task %q for issue #%d: %w", taskPath, num, err)
					}
					modes[num] = batch.ModeContinue
					previousRunIDs[num] = lastRun.RunID
					previousRunBatchIDs[num] = previousRunBatchID(lastRun)
					reuseSessions[num] = reuseSessionFlag
					taskPrompts[num] = composeContinuation(content)
				}
			}
			var continuationReq batch.Request
			var hasContinuationReq bool
			if continueFlag && (len(continueIssues) > 0 || runID != "") {
				continuationReq, err = buildContinuationRequest(cmd.Context(), cmd, deps, cfg, continueIssues, runID)
				if err != nil {
					return err
				}
				hasContinuationReq = true
			}
			if overrideFlag {
				modes = make(map[int]batch.IssueMode, len(resolvedBatch.Issues))
				for _, num := range resolvedBatch.Issues {
					modes[num] = batch.ModeOverride
				}
			}

			req := batch.Request{
				Issues:                     resolvedBatch.Issues,
				IssueTitles:                resolvedBatch.IssueTitles,
				Dependencies:               resolvedBatch.Deps,
				Blocked:                    resolvedBatch.ExternalBlockers(),
				Agent:                      agentName,
				Model:                      resolveModel(modelFlag, cfg, agentCfg),
				Variant:                    variant,
				VariantSet:                 variantSet,
				BaseBranch:                 selectionBase,
				Mode:                       modes,
				PreviousRunIDs:             previousRunIDs,
				PreviousRunBatchIDs:        previousRunBatchIDs,
				ReuseSession:               reuseSessions,
				Branches:                   branches,
				BaseBranches:               baseBranches,
				TaskPrompts:                taskPrompts,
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
				PromptConfig: prompt.RenderConfig{
					Branch:           strings.TrimSpace(branchFlag),
					PromptFlag:       promptFlag,
					TemplateFlag:     templateFlag,
					ReviewCommand:    reviewCommand,
					ReviewCommandSet: true,
					PromptArgs:       promptArgs,
				},
			}
			if hasContinuationReq {
				if runID != "" && len(resolvedBatch.Issues) == 0 {
					req = continuationReq
				} else if len(continueIssues) == len(resolvedBatch.Issues) {
					// baseBranch stays pinned to the prior run's stored
					// value — the worktree was cut from it. Other tunables
					// come from current flags/config on both sides, so
					// they don't need a merge here.
					req.BaseBranch = continuationReq.BaseBranch
				}
				for k, v := range continuationReq.PreviousRunIDs {
					req.PreviousRunIDs[k] = v
				}
				for k, v := range continuationReq.PreviousRunBatchIDs {
					req.PreviousRunBatchIDs[k] = v
				}
				for k, v := range continuationReq.ReuseSession {
					req.ReuseSession[k] = v
				}
				for k, v := range continuationReq.Branches {
					req.Branches[k] = v
				}
				for k, v := range continuationReq.BaseBranches {
					req.BaseBranches[k] = v
				}
				for k, v := range continuationReq.TaskPrompts {
					req.TaskPrompts[k] = v
				}
				if continuationReq.PromptConfig.TaskPrompt != "" {
					req.PromptConfig.TaskPrompt = continuationReq.PromptConfig.TaskPrompt
				}
				if continuationReq.PromptConfig.PromptFlag != "" {
					req.PromptConfig.PromptFlag = continuationReq.PromptConfig.PromptFlag
				}
			}
			if runID == "" && (!overridePrompt || issueSelectionProvided) && len(readyContinuations) > 0 {
				continuationTimeout := cfg.EffectiveReviewTimeout()
				if reviewTimeoutSet {
					continuationTimeout = reviewTimeout
				}
				if err := batch.ApplyReadyContinuations(&req, readyContinuations, layout, continuationTimeout); err != nil {
					return err
				}
			}
			if err := resolveRequestBase(cmd.Context(), &req, cfg.Git.BaseBranch, liveGitHubClient); err != nil {
				return err
			}
			// Specification expansion and closed-issue filtering can leave no
			// issue, which the batch runner would launch as prompt-only.
			if compactFlag && len(req.Issues) == 0 &&
				(req.PromptConfig.PromptFlag != "" || req.PromptConfig.TemplateFlag != "" || req.PromptConfig.TaskPrompt != "") {
				return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
			}
			req.PhaseWriter = phaseWriter
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			go func() {
				select {
				case <-sigCh:
					cancel()
				case <-ctx.Done():
				}
			}()

			if staleRemoved, err := daemon.CleanupStaleRunSnapshots(sandmanDir); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: cleanup stale run snapshots: %v\n", err)
			} else if staleRemoved > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Cleaned %d stale run-owned config snapshots from previous runs\n", staleRemoved)
			}

			sessionRunID := runID
			if len(req.Issues) > 0 {
				ts, shortid, err := runid.NewBatch()
				if err != nil {
					return fmt.Errorf("generate batch id: %w", err)
				}
				req.RunTS = ts
				req.RunShortID = shortid
				firstIssueNum := req.Issues[0]
				// sessionRunID is the public BatchId (== batch folder basename):
				// single issue omits +N; multi uses +<additionalCount> (issue #1917).
				// For single-issue this equals the per-row RunID for the first
				// issue; for multi-issue it carries the +<n-1> suffix.
				sessionRunID = batch.BatchIDForIssue(firstIssueNum, len(req.Issues), ts, shortid)
			} else if overridePrompt {
				ts, shortid, err := runid.NewBatch()
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to generate unique batch ID: %v; falling back to timestamp-based name\n", err)
				} else {
					req.RunID = runID
					req.BatchTS = ts
					req.BatchShortID = shortid
					// Prompt-only batches: per issue #1920 (#1916),
					// the public BatchId, the batch folder basename, and the
					// per-row RunID all carry the same `prompt` segment so the
					// on-disk folder name, batch.json.batchId, run.json.BatchID,
					// event payload batch_id, and the batches index entry id
					// agree. runid.NewBatchID(KindPromptOnly, …) hard-codes the
					// `prompt` literal internally — passing the user-supplied
					// runID as firstSubject (or "" for the no-userid case) is
					// sufficient to mint the canonical public BatchId.
					sessionRunID = runid.NewBatchID(runid.KindPromptOnly, 1, runID, ts, shortid)
				}
			}

			// Boot the run session: MkdirAll → WriteManifest →
			// ControlSocket.Start → CommandServer.Start, in that fixed
			// order. The daemon.RunSession helper collapses the four
			// steps into a single call so the ordering is structural
			// (issue #1024). A run.started event is only emitted after
			// Prepare returns nil, so the orchestrator can never see a
			// half-bootstrapped run. Close is deferred first so it runs
			// last: the listener stops before the run dir is removed.
			rs := daemon.NewRunSession(sandmanDir, sessionRunID)
			// The comma-ok form matters: a typed-nil interface
			// (`var c IssueCommander = (*concrete)(nil)`) is
			// non-nil but unusable. The `--continue` flag
			// already suppresses the cmd.sock server; per-run
			// CommandServer creation is handled by the orchestrator.
			//
			// Per issue #1917 and #1920 (#1916):
			// manifest.BatchId holds the PUBLIC BatchId (== batch folder
			// basename), so the on-disk batch.json.batchId agrees with
			// run.json.BatchID, the event payload batch_id, and the
			// portal Batch label. For prompt-only batches the public
			// BatchId carries the `prompt` segment so it can never be
			// confused with an issue batch. The per-row RunID is no
			// longer stamped into batch.json; it lives in run.json.RunID
			// and the per-run folder name.
			batchIDForManifest := sessionRunID
			manifestRunKind := string(batchindex.KindIssue)
			if len(req.Issues) == 0 {
				manifestRunKind = string(batchindex.KindPromptOnly)
			}
			manifest := daemon.BatchManifest{Issues: append([]int(nil), req.Issues...), CreatedAt: time.Now(), BatchId: batchIDForManifest, RunKind: manifestRunKind, RunTS: req.RunTS, RunShortID: req.RunShortID}
			if err := rs.Prepare(manifest); err != nil {
				_ = rs.Close()
				// A daemon without a control socket is invisible
				// to the portal and cannot be aborted by the user,
				// so it must not run (issue #1024 acceptance
				// criterion: "logs a fatal error and aborts before
				// emitting any event"). Surface the failure
				// loudly on stderr so operators see it in their
				// CI logs and shell history.
				fmt.Fprintf(cmd.ErrOrStderr(), "fatal: cannot bootstrap run session: %v\n", err)
				return err
			}
			defer rs.Close()

			//lint:ignore SA1019 RunDir remains the compatibility accessor for this caller.
			relRunDir, err := filepath.Rel(repoRoot, rs.RunDir())
			if err != nil {
				return fmt.Errorf("rel run dir: %w", err)
			}
			absRepoRoot, err := filepath.Abs(repoRoot)
			if err != nil {
				return fmt.Errorf("resolve repo root: %w", err)
			}
			req.OutputWriter = rs.Broadcaster()
			req.RunDir = relRunDir
			req.RepoRoot = absRepoRoot

			warnOpencodeVersionMismatch(cmd, agentName, sandboxMode, repoRoot, cfg)

			if compactFlag {
				// The first launch of each row compacts its Task, after the
				// batch has admitted it, so a refused start changes no Task.
				// Only continued issues the operator selected; never rows
				// added as ready continuations or dependencies.
				req.CompactTasks = requestTaskCompaction(cmd, selectedIssues(continueIssues, selectedBeforeReady, resolvedBatch.ParentChildren))
			}

			result, err := deps.BatchRunner.RunBatch(ctx, req)
			if result != nil {
				printSummary(cmd, result)
				for _, run := range result.Runs {
					if strings.TrimSpace(run.WorktreePath) != "" {
						fmt.Fprintf(cmd.OutOrStdout(), "worktree: %s\n", run.WorktreePath)
					}
				}
			}
			if err != nil {
				if errors.Is(err, batch.ErrAborted) {
					return &ExitCodedError{Code: 130, Msg: "batch aborted by operator", Err: err}
				}
				return fmt.Errorf("run batch: %w", err)
			}

			return nil
		},
	}
	cmd.Flags().Int("parallel", 0, "Limit parallel execution")
	cmd.Flags().Int("retries", 0, "Retry failed AgentRuns up to N times")
	cmd.Flags().Int("start-delay", 0, "Wait N seconds after any AgentRun finishes before starting the next one; 0 disables the delay")
	cmd.Flags().Int("run-idle-timeout", 0, "Treat an AgentRun as stuck if it produces no output for N seconds; 0 disables the timeout")
	cmd.Flags().Int("review-timeout", 0, fmt.Sprintf("Delegated review response budget in seconds; omit for config/default (%d), minimum %d", config.DefaultReviewTimeout, config.MinReviewTimeout))
	cmd.Flags().String("sandbox", "", "Sandbox mode: podman (default), docker, or worktree")
	cmd.Flags().Int("container-capacity", 0, "Maximum concurrent agent runs per container; 0 means unlimited")
	cmd.Flags().Int("max-containers", 0, "Maximum number of containers to run at once; 0 means no cap")
	cmd.Flags().Bool("include-dependencies", false, "Expand the batch to include transitive blockers")
	cmd.Flags().String("label", "", "Select issues by label")
	cmd.Flags().String("query", "", "Select issues by GitHub search query")
	cmd.Flags().String("prompt", "", "Inline prompt template (overrides --template and .sandman/prompt.md). Omit {{ISSUE_NUMBER}} for prompt-only mode.")
	cmd.Flags().String("template", "", "Path to prompt template file (overrides .sandman/prompt.md). Omit {{ISSUE_NUMBER}} for prompt-only mode.")
	cmd.Flags().String("branch", "", "Branch name for prompt-only runs; overrides the default <slug>-<timestamp> shape (prompt-only mode only)")
	cmd.Flags().String("model", "", "Override agent model for built-in presets")
	cmd.Flags().String("variant", "", "Override implementation model variant")
	cmd.Flags().String("run-id", "", "Batch-level identifier for prompt-only runs; must start with a letter and contain only alphanumeric characters, hyphens, and underscores (max 64 chars); cannot be combined with issue selection")
	cmd.Flags().String("agent", "", "Agent to run: a built-in preset ("+strings.Join(scaffold.KnownAgents, ", ")+")")
	cmd.Flags().String("base-branch", "", "Base branch to fetch from origin before each AgentRun starts")
	cmd.Flags().StringArray("prompt-arg", nil, "Custom template substitution KEY=VALUE (repeatable)")

	cmd.Flags().Bool("dangerously-skip-permissions", false, "Skip agent permission prompts (auto-approves non-denied actions); default is true for container runs, false for worktree runs")

	cmd.Flags().Bool("override", false, "Clear existing artifacts (worktree, branch, logs, events) before running; force-checkout worktree to expected branch on mismatch or detached HEAD")
	cmd.Flags().Bool("reconcile-stranded", true, "Auto-recover stranded worktrees when the main repo is checked out on a <n>-<slug> branch (use --no-reconcile-stranded to disable)")
	cmd.Flags().Bool("no-reconcile-stranded", false, "Opt out of stranded-worktree auto-recovery (negative form of --reconcile-stranded)")
	cmd.Flags().Bool("continue", false, "Continue the latest AgentRun for each selected issue by reusing the prior handoff; tunables come from current flags/config and the worktree identity is replayed")
	cmd.Flags().Bool("reuse-session", false, "With --continue, resume each prior agent session when the agent supports it")
	cmd.Flags().Bool("compact", false, "With --continue, compact each continued issue's Task before it starts, archiving the original under .sandman/task-history")
	cmd.Flags().BoolP("verbose", "v", false, "Print diagnostic phase timing to stderr")

	return cmd
}

func continuationPromotionReason(state sandbox.ContinuationWorktreeState, actualRef, branch string) string {
	switch state {
	case sandbox.ContinuationWorktreeMissing:
		return "preserved worktree has no live registration in the parent repo"
	case sandbox.ContinuationWorktreeDetached:
		return "preserved worktree has detached HEAD"
	case sandbox.ContinuationWorktreeWrongBranch:
		return fmt.Sprintf("preserved worktree is on branch %q, expected %q", strings.TrimPrefix(actualRef, "refs/heads/"), branch)
	default:
		return ""
	}
}

func buildIssueQuery(label, query string) string {
	var groups []string

	if label != "" {
		groups = append(groups, "label:"+label)
	}

	if query != "" {
		groups = append(groups, query)
	}

	if !queryHasExplicitState(query) {
		groups = append(groups, "is:open")
	}

	return strings.Join(groups, " ")
}

// queryAsksForClosed reports whether the query has an is:closed or state:closed
// token of its own. A negation such as -is:closed, or a label that merely
// contains the text, does not ask for closed work items.
func queryAsksForClosed(query string) bool {
	for _, token := range queryStateTokens(query) {
		if token == "is:closed" || token == "state:closed" {
			return true
		}
	}
	return false
}

func queryHasOpenState(query string) bool {
	for _, token := range queryStateTokens(query) {
		if token == "is:open" || token == "state:open" {
			return true
		}
	}
	return false
}

func queryHasExplicitState(query string) bool {
	for _, token := range queryStateTokens(query) {
		switch token {
		case "is:open", "state:open", "is:closed", "state:closed":
			return true
		}
	}
	return false
}

// queryStateTokens splits on whitespace outside quotes, preserving quotes so
// text inside a quoted search term is never treated as a state qualifier.
func queryStateTokens(query string) []string {
	var tokens []string
	start := -1
	quoted, escaped := false, false
	for i, r := range query {
		if start < 0 {
			if unicode.IsSpace(r) {
				continue
			}
			start = i
		}
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && quoted {
			escaped = true
		} else if r == '"' {
			quoted = !quoted
		} else if unicode.IsSpace(r) && !quoted {
			tokens = append(tokens, query[start:i])
			start = -1
		}
	}
	if start >= 0 {
		tokens = append(tokens, query[start:])
	}
	return tokens
}

func requiresOpenDefault(label, query string) bool {
	return (label != "" || strings.TrimSpace(query) != "") && !queryHasExplicitState(query)
}

type issueSelection struct {
	exact  map[int]struct{}
	ranges []issueRangeSelection
}

type issueRangeSelection struct {
	start int
	end   int
}

func parseIssueSelection(args []string) (issueSelection, []int, bool, bool, error) {
	selection := issueSelection{exact: make(map[int]struct{}, len(args))}
	orderedIssues := make([]int, 0, len(args))
	hasRanges := false
	hasUnboundedEnd := false

	for _, arg := range args {
		start, end, isRange, err := parseIssueRange(arg)
		if err != nil {
			return issueSelection{}, nil, false, false, fmt.Errorf("invalid issue number %q: %w", arg, err)
		}
		if isRange {
			hasRanges = true
			selection.ranges = append(selection.ranges, issueRangeSelection{start: start, end: end})
			if end == 0 {
				hasUnboundedEnd = true
				continue
			}
			if end-start >= 1000 {
				return issueSelection{}, nil, false, false, fmt.Errorf("range %q expands to more than 1000 issues", arg)
			}
			for n := start; ; n++ {
				orderedIssues = append(orderedIssues, n)
				if n >= end {
					break
				}
			}
			continue
		}

		selection.exact[start] = struct{}{}
		orderedIssues = append(orderedIssues, start)
	}

	return selection, orderedIssues, hasRanges, hasUnboundedEnd, nil
}

func (s issueSelection) matches(number int) bool {
	if _, ok := s.exact[number]; ok {
		return true
	}
	for _, r := range s.ranges {
		if number < r.start {
			continue
		}
		if r.end == 0 || number <= r.end {
			return true
		}
	}
	return false
}

func filterIssuesBySelection(searchResults []github.Issue, selection issueSelection, orderedIssues []int, hasUnboundedEnd bool) []int {
	if hasUnboundedEnd {
		issues := make([]int, 0, len(searchResults))
		for _, issue := range searchResults {
			if selection.matches(issue.Number) {
				issues = append(issues, issue.Number)
			}
		}
		return issues
	}

	found := make(map[int]struct{}, len(searchResults))
	for _, issue := range searchResults {
		found[issue.Number] = struct{}{}
	}

	issues := make([]int, 0, len(orderedIssues))
	for _, number := range orderedIssues {
		if _, ok := found[number]; ok {
			issues = append(issues, number)
		}
	}
	return issues
}

func containsIssue(numbers []int, target int) bool {
	for _, number := range numbers {
		if number == target {
			return true
		}
	}
	return false
}

func querySupportsLocalFiltering(query string) bool {
	query = strings.TrimSpace(query)
	if query == "" {
		return true
	}
	if strings.Contains(query, ",") {
		return false
	}
	for _, token := range strings.Fields(query) {
		switch {
		case strings.HasPrefix(token, "label:"):
		case token == "is:open", token == "state:open", token == "is:closed", token == "state:closed":
		default:
			return false
		}
	}
	return true
}

func issueMatchesFilters(issue *github.Issue, label, query string) bool {
	if issue == nil {
		return false
	}
	if requiresOpenDefault(label, query) && !strings.EqualFold(strings.TrimSpace(issue.State), "open") {
		return false
	}
	if label != "" && !issueHasLabel(issue.Labels, label) {
		return false
	}

	for _, token := range strings.Fields(strings.TrimSpace(query)) {
		switch {
		case strings.HasPrefix(token, "label:"):
			if !issueHasLabel(issue.Labels, strings.Trim(strings.TrimPrefix(token, "label:"), "\"")) {
				return false
			}
		case token == "is:open" || token == "state:open":
			if strings.ToLower(strings.TrimSpace(issue.State)) != "open" {
				return false
			}
		case token == "is:closed" || token == "state:closed":
			if strings.ToLower(strings.TrimSpace(issue.State)) != "closed" {
				return false
			}
		}
	}

	return true
}

func issueHasLabel(labels []string, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	for _, label := range labels {
		if strings.ToLower(strings.TrimSpace(label)) == target {
			return true
		}
	}
	return false
}

func resolveIssuesLocally(ctx context.Context, client github.Client, numbers []int, label, query string) ([]int, error) {
	issues := make([]int, 0, len(numbers))
	seen := make(map[int]struct{}, len(numbers))
	for _, number := range numbers {
		issue, err := client.FetchIssue(ctx, number)
		if err != nil {
			return nil, fmt.Errorf("fetch issue #%d: %w", number, err)
		}
		if !issueMatchesFilters(issue, label, query) {
			continue
		}
		if _, ok := seen[number]; ok {
			continue
		}
		seen[number] = struct{}{}
		issues = append(issues, number)
	}
	return issues, nil
}

// explicitIssueNumbers returns the explicitly-listed numbers from a
// selection in their original (unordered) form. Used by unbounded-range
// callers that want the filter to only classify explicit numbers,
// leaving the range extension to the is:open search that follows.
func explicitIssueNumbers(selection issueSelection) []int {
	numbers := make([]int, 0, len(selection.exact))
	for n := range selection.exact {
		numbers = append(numbers, n)
	}
	return numbers
}

// errAllExplicitClosed is returned by batch.FilterSatisfiedIssues when every
// input issue is closed or Implemented. The name predates both the
// range-vs-explicit parity fix in #923 and the Implemented filter, and is
// preserved for callers that match on it via errors.Is. Callers propagate it
// as a plain runtime error so the usage banner is suppressed in executeRoot.
var errAllExplicitClosed = batch.ErrAllExplicitClosed

func extractIssueNumbers(ghIssues []github.Issue) []int {
	numbers := make([]int, len(ghIssues))
	for i, issue := range ghIssues {
		numbers[i] = issue.Number
	}
	return numbers
}

func searchIssues(ctx context.Context, client github.Client, query string) ([]github.Issue, error) {
	ghIssues, err := client.SearchIssues(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("search issues: %w", err)
	}
	return ghIssues, nil
}

func resolveIssues(ctx context.Context, client github.Client, query string) ([]int, error) {
	ghIssues, err := searchIssues(ctx, client, query)
	if err != nil {
		return nil, err
	}
	return extractIssueNumbers(ghIssues), nil
}

// pickIssues offers the open issues that still need a Run: the ones already
// Implemented into the Base branch are left out of the list, not picked and
// dropped afterwards.
func pickIssues(ctx context.Context, client github.Client, implemented *selectionFilter, picker IssuePicker, ready map[int]struct{}) ([]int, error) {
	ghIssues, err := client.SearchIssues(ctx, "is:open")
	if err != nil {
		return nil, fmt.Errorf("list open issues: %w", err)
	}
	kept, err := skipImplementedExceptReady(ctx, implemented, extractIssueNumbers(ghIssues), ready)
	if err != nil {
		return nil, err
	}
	notImplemented := make(map[int]struct{}, len(kept))
	for _, number := range kept {
		notImplemented[number] = struct{}{}
	}
	offered := make([]github.Issue, 0, len(kept))
	for _, issue := range ghIssues {
		if _, ok := notImplemented[issue.Number]; ok {
			offered = append(offered, issue)
		}
	}
	return picker.Select(offered)
}

func recordIssueStates(states map[int]string, issues []github.Issue) {
	for _, issue := range issues {
		states[issue.Number] = issue.State
	}
}

func withoutReadyIssues(numbers []int, ready map[int]struct{}) []int {
	result := make([]int, 0, len(numbers))
	for _, n := range numbers {
		if _, ok := ready[n]; !ok {
			result = append(result, n)
		}
	}
	return result
}

// skipImplementedExceptReady preserves input order while keeping continuations
// (and explicitly selected closed results) out of the Implemented lookup.
func skipImplementedExceptReady(ctx context.Context, filter *selectionFilter, numbers []int, exempt map[int]struct{}) ([]int, error) {
	candidates := withoutReadyIssues(numbers, exempt)
	kept, _, err := filter.Skip(ctx, candidates)
	if err != nil {
		return nil, err
	}
	allowed := make(map[int]struct{}, len(kept)+len(exempt))
	for _, n := range kept {
		allowed[n] = struct{}{}
	}
	for n := range exempt {
		allowed[n] = struct{}{}
	}
	result := make([]int, 0, len(numbers))
	for _, n := range numbers {
		if _, ok := allowed[n]; ok {
			result = append(result, n)
		}
	}
	return result, nil
}

func printSummary(cmd *cobra.Command, result *batch.Result) {
	var successCount, failureCount, abortedCount, blockedCount int
	for _, run := range result.Runs {
		switch run.Status {
		case "success":
			successCount++
		case "blocked":
			blockedCount++
		case "aborted":
			abortedCount++
		default:
			failureCount++
		}
	}

	parts := []string{}
	if successCount > 0 {
		parts = append(parts, fmt.Sprintf("%d succeeded", successCount))
	}
	if failureCount > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failureCount))
	}
	if abortedCount > 0 {
		parts = append(parts, fmt.Sprintf("%d aborted", abortedCount))
	}
	if blockedCount > 0 {
		parts = append(parts, fmt.Sprintf("%d blocked", blockedCount))
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Summary: %s\n", strings.Join(parts, ", "))
	for _, run := range result.Runs {
		status := run.Status
		if run.RetriesTotal > 1 {
			status = fmt.Sprintf("%s (%d retries)", status, run.RetriesTotal-1)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "  %s  %s  %s\n", formatIssueLabel(run.IssueNumber, run.Issue, run.Review, run.RunID), status, run.Branch)
	}
}

func formatIssueLabel(issueNumber int, issue *int, review bool, runID string) string {
	if review && runID != "" {
		return runID
	}
	if issue == nil && issueNumber == 0 {
		return "prompt-only"
	}
	return fmt.Sprintf("#%d", issueNumber)
}

func promptRequiresIssueSelection(promptText string) bool {
	return strings.Contains(promptText, "{{ISSUE_NUMBER}}") || strings.Contains(promptText, "{{ISSUE_TITLE}}") || strings.Contains(promptText, "{{ISSUE_BODY}}")
}
