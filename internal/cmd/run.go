package cmd

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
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
// capabilities visible to the resolver (ADR-0044).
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
			return executeRun(cmd, args, deps)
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

func executeRun(cmd *cobra.Command, args []string, deps Dependencies) error {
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

	r := &runInvocation{cmd: cmd, deps: deps, cfg: cfg, repoRoot: repoRoot, layout: layout}
	if err := r.readRunMode(); err != nil {
		return err
	}
	var eventLogSnapshot []events.Event

	if r.runID == "" && !r.overrideFlag && deps.EventLog != nil {
		eventLogSnapshot, err = deps.EventLog.Read()
		if err != nil {
			return fmt.Errorf("read event log for ready continuations: %w", err)
		}
		r.readyContinuations = batch.FindReadyContinuations(eventLogSnapshot, layout)
	}
	if err := requireReviewDaemon(cfg.EffectiveReviewCommand(), sandmanDir); err != nil {
		return err
	}
	liveGitHubClient := deps.GitHubClient
	r.githubClient = newCachedGitHubClient(liveGitHubClient)
	if err := r.readRunInputs(args); err != nil {
		return err
	}
	baseBranchFlag, _ := cmd.Flags().GetString("base-branch")
	// One admission answers, for selection, Batch preparation and launch
	// alike, how each candidate would run, which Base it executes on, and
	// whether it is already satisfied there. The Implemented lookup goes to
	// the live client: the cached one wraps it without exposing the lookup.
	r.admission = newRunAdmission(liveGitHubClient, cmd.ErrOrStderr(), baseBranchFlag, cfg.Git.BaseBranch, r.continueFlag, eventLogSnapshot, r.readyContinuations, repoRoot, cfg.WorktreeDir)

	selection := &runCandidates{resultStates: make(map[int]string), readySet: make(map[int]struct{}, len(r.readyContinuations))}
	for _, continuation := range r.readyContinuations {
		selection.readySet[continuation.IssueNumber] = struct{}{}
	}
	if err := r.selectIssues(args, selection); err != nil {
		return err
	}
	prepared, err := r.prepareBatch(selection)
	if err != nil {
		return err
	}
	req, err := runRequestOptions(cmd, cfg)
	if err != nil {
		return err
	}
	r.sandboxMode = req.Sandbox
	if err := r.configureRequest(prepared, &req); err != nil {
		return err
	}
	return r.launchBatch(prepared, req)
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

// errAllExplicitClosed reports a selection whose every candidate is closed or
// Implemented. The name predates both the range-vs-explicit parity fix in #923
// and Implemented filtering, and is preserved for callers that match on it via
// errors.Is. Callers propagate it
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
// Implemented into the Base branch each would execute on are left out of the
// list, not picked and dropped afterwards. The request Base depends on what
// the operator picks, so the picked rows are judged again once it is pinned.
func pickIssues(ctx context.Context, client github.Client, admission *runAdmission, picker IssuePicker) ([]int, error) {
	ghIssues, err := client.SearchIssues(ctx, "is:open")
	if err != nil {
		return nil, fmt.Errorf("list open issues: %w", err)
	}
	kept, err := admission.prefilter(ctx, extractIssueNumbers(ghIssues))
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
	picked, err := picker.Select(offered)
	if err != nil {
		return nil, err
	}
	admission.pin(picked)
	picked, _, err = admission.admit(ctx, picked)
	return picked, err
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
