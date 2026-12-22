package batch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/hostgit"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

// buildRunID returns the per-row RunID for an issue-driven AgentRun.
// Both the run.queued placeholder (emitted in RunBatch's goroutine launch)
// and the run.started / run.continued events emitted inside
// (*runSession).execute go through this helper so every per-row RunID
// shares the batch's (ts, shortid) prefix.
func buildRunID(num int, ts, shortid string) string {
	return runid.NewRunID(runid.KindIssue, fmt.Sprintf("%d", num), ts, shortid)
}

// BatchIDForIssue returns the per-batch directory name (the public BatchId)
// for an issue-driven session, derived from the batch's first issue number,
// total issue count, and the (ts, shortid) pair.
//
// The returned value is the canonical public BatchId:
//   - single issue (n==1): "<ts>-<sid>-<num>" (no +N suffix)
//   - multi-issue (n>=2):   "<ts>-<sid>-<firstIssue>+<additionalCount>"
//
// This delegates the +N/omission rule to runid.NewBatchID(KindIssue, n, ...).
func BatchIDForIssue(firstIssueNum, n int, ts, shortid string) string {
	if shortid == "" && ts == "" {
		return ""
	}
	return runid.NewBatchID(runid.KindIssue, n, fmt.Sprintf("%d", firstIssueNum), ts, shortid)
}

// issueBatchLocation pairs the issue Batch's public identity with its frozen
// directory. A supplied RunDir is that frozen directory, so its identity comes
// from the index rather than its basename, which may be another Batch's
// public ID. A freshly minted identity uses its canonical directory.
func issueBatchLocation(layout paths.Layout, req Request) (paths.BatchLocation, error) {
	if runDir := strings.TrimSpace(req.RunDir); runDir != "" {
		return daemon.BatchLocationForDir(layout, layout.ResolvePath(filepath.Clean(runDir)))
	}
	id := issueBatchIDForRequest(req)
	if id == "" {
		return paths.BatchLocation{}, nil
	}
	return layout.LocateBatch(id, ""), nil
}

// rowWaitBatch is where a row's waiting ownership lives. Rows without an
// issue Batch fall back to the identity their RunID encodes, resolved to the
// frozen location the index records for it.
func rowWaitBatch(layout paths.Layout, issueBatch paths.BatchLocation, runID string) (paths.BatchLocation, error) {
	if issueBatch.ID != "" {
		return issueBatch, nil
	}
	id := batchIDFromRunID(runID)
	if id == "" {
		id = runID
	}
	return daemon.ResolveBatchLocation(layout, id)
}

// issueBatchIDForRequest mints the public ID of a new issue Batch. A
// supplied RunDir is resolved by issueBatchLocation instead.
func issueBatchIDForRequest(req Request) string {
	if len(req.Issues) > 0 {
		return BatchIDForIssue(req.Issues[0], len(req.Issues), req.RunTS, req.RunShortID)
	}
	if req.RunShortID == "" && req.RunTS == "" {
		return ""
	}
	return req.RunTS + "-" + req.RunShortID
}

// promptOnlyBatchLocation pairs a prompt-only or review Batch's public
// identity with its frozen directory. runDir is either that directory or one
// of its run folders (`<batch>/runs/<runID>`); the identity owning it comes
// from the index, never from the directory's basename, which may be another
// Batch's public ID. A directory of either shape that the index cannot read
// or attribute to one owner is an error, as for issue Batches. Any other
// shape yields the zero location, so run folders keep deriving their Batch
// from the RunID. Without runDir the identity is minted by
// batchIDForPromptOnly.
func promptOnlyBatchLocation(layout paths.Layout, ts, shortid, userRunID, runDir string) (paths.BatchLocation, error) {
	if runDir == "" {
		return paths.BatchLocation{ID: batchIDForPromptOnly(ts, shortid, userRunID)}, nil
	}
	batchDir := filepath.Clean(runDir)
	parent := filepath.Dir(batchDir)
	switch filepath.Base(parent) {
	case "runs":
		batchDir = filepath.Dir(parent)
	case "batches":
	default:
		return paths.BatchLocation{}, nil
	}
	return daemon.BatchLocationForDir(layout, layout.ResolvePath(batchDir))
}

// batchIDForPromptOnly mints the public batch ID of a prompt-only run without
// a RunDir: the user run ID, else the canonical `<ts>-<sid>-prompt` identity.
func batchIDForPromptOnly(ts, shortid, userRunID string) string {
	if userRunID != "" {
		return userRunID
	}
	if shortid == "" && ts == "" {
		return ""
	}
	return runid.NewBatchID(runid.KindPromptOnly, 1, "", ts, shortid)
}

func issueRef(num int) *int {
	n := num
	return &n
}

var branchExists = sandbox.BranchExists
var branchValidationEnabled = true

func resolveRetries(req Request, cfg *config.Config) int {
	if req.Retries >= 0 {
		return req.Retries
	}
	if cfg != nil && cfg.Retries >= 0 {
		return cfg.Retries
	}
	return 0
}

// resolveRunIdleTimeout picks the effective idle timeout in seconds for a
// batch. Precedence: explicit request flag > config value. A value of 0
// disables the heartbeat watchdog.
func resolveRunIdleTimeout(req Request, cfg *config.Config) int {
	if req.RunIdleTimeoutSet {
		return req.RunIdleTimeout
	}
	if cfg != nil {
		return cfg.RunIdleTimeout
	}
	return 0
}

// resolveReviewTimeout picks the effective delegated review response budget in
// seconds. Precedence: explicit request override > repository config > default.
func resolveReviewTimeout(req Request, cfg *config.Config) (int, error) {
	value := config.DefaultReviewTimeout
	if req.ReviewTimeoutSet {
		value = req.ReviewTimeout
	} else if cfg != nil {
		value = cfg.EffectiveReviewTimeout()
	}
	if err := config.ValidateReviewTimeout(value); err != nil {
		return 0, err
	}
	return value, nil
}

func readTailLines(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{}
	}
	parts := strings.Split(string(data), "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return []string{}
	}
	if len(parts) <= n {
		return parts
	}
	return parts[len(parts)-n:]
}

func readRetryLogLines(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{}
	}
	parts := strings.Split(string(data), "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	lines := make([]string, 0, len(parts))
	for _, line := range parts {
		if !isRetryMarker(line) {
			lines = append(lines, line)
		}
	}
	if len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

func isRetryMarker(line string) bool {
	const (
		prefix = "--- retry "
		suffix = " ---"
	)
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, suffix) {
		return false
	}
	attempt, maxAttempts, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(line, prefix), suffix), "/")
	if !ok || attempt == "" || maxAttempts == "" {
		return false
	}
	for _, value := range []string{attempt, maxAttempts} {
		for _, r := range value {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func gitTopLevel(repoPath string) (string, error) {
	cmd := hostgit.Command(repoPath, "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

type eventLogIndex struct {
	priorRunByIssue map[int]bool
	branchesByIssue map[int][]string
}

func readEventLogIndex(eventLog events.EventLog) eventLogIndex {
	index := eventLogIndex{
		priorRunByIssue: map[int]bool{},
		branchesByIssue: map[int][]string{},
	}
	if eventLog == nil {
		return index
	}
	logs, err := eventLog.Read()
	if err != nil {
		return index
	}
	seenBranches := make(map[int]map[string]struct{})
	for _, e := range logs {
		if e.Issue == 0 {
			continue
		}
		if e.Type == "run.started" || e.Type == "run.continued" {
			index.priorRunByIssue[e.Issue] = true
		}
		branch, ok := e.Payload["branch"].(string)
		if !ok || branch == "" {
			continue
		}
		if seenBranches[e.Issue] == nil {
			seenBranches[e.Issue] = make(map[string]struct{})
		}
		if _, seen := seenBranches[e.Issue][branch]; seen {
			continue
		}
		seenBranches[e.Issue][branch] = struct{}{}
		index.branchesByIssue[e.Issue] = append(index.branchesByIssue[e.Issue], branch)
	}
	return index
}

func collectIssueBranchesFromIndex(issueNumber int, title string, recordedBranch string, sourceBranch string, index eventLogIndex) []string {
	seen := map[string]bool{}
	branches := make([]string, 0, len(index.branchesByIssue[issueNumber])+2)
	add := func(branch string) {
		if branch != "" && !seen[branch] {
			seen[branch] = true
			branches = append(branches, branch)
		}
	}
	for _, branch := range index.branchesByIssue[issueNumber] {
		add(branch)
	}
	add(recordedBranch)
	add(BranchName(issueNumber, title, sourceBranch))
	return branches
}

// resolveRunBranches freezes each issue's branch before the immutable RunSpec
// crosses the executor seam. Fresh runs used to derive a missing branch later
// inside runSession.prepareInputs, which left await observations with no branch
// once they re-entered through the row driver.
func (o *Orchestrator) resolveRunBranches(ctx context.Context, req Request, baseBranch string) (Request, error) {
	branches := make(map[int]string, len(req.Branches)+len(req.Issues))
	for issue, branch := range req.Branches {
		branches[issue] = branch
	}
	req.Branches = branches

	titles := make(map[int]string, len(req.IssueTitles)+len(req.Issues))
	for issue, title := range req.IssueTitles {
		titles[issue] = title
	}
	req.IssueTitles = titles

	for _, issueNumber := range req.Issues {
		if req.Branches[issueNumber] != "" {
			continue
		}
		title := strings.TrimSpace(req.IssueTitles[issueNumber])
		if title == "" {
			if err := ctx.Err(); err != nil {
				return req, err
			}
			if o.githubClient == nil {
				return req, fmt.Errorf("resolve branch for issue %d: GitHub client is unavailable and no issue title was provided", issueNumber)
			}
			issue, err := o.githubClient.FetchIssue(ctx, issueNumber)
			if err != nil {
				if ctx.Err() != nil {
					return req, ctx.Err()
				}
				return req, fmt.Errorf("resolve branch for issue %d: fetch issue: %w", issueNumber, err)
			}
			if issue == nil {
				return req, fmt.Errorf("resolve branch for issue %d: fetch issue returned no issue", issueNumber)
			}
			title = strings.TrimSpace(issue.Title)
			if title == "" {
				return req, fmt.Errorf("resolve branch for issue %d: fetched issue has no title", issueNumber)
			}
			req.IssueTitles[issueNumber] = title
		}
		branchBase := strings.TrimSpace(req.BaseBranches[issueNumber])
		if branchBase == "" {
			branchBase = baseBranch
		}
		req.Branches[issueNumber] = BranchName(issueNumber, title, branchBase)
	}
	return req, nil
}

func (o *Orchestrator) validateBatchBranches(ctx context.Context, req Request, baseBranch string) error {
	return o.validateBatchBranchesWithIndex(ctx, req, baseBranch, readEventLogIndex(o.eventLog))
}

func (o *Orchestrator) validateBatchBranchesWithIndex(ctx context.Context, req Request, baseBranch string, index eventLogIndex) error {
	if !branchValidationEnabled || len(req.Issues) == 0 {
		return nil
	}

	repoRoot, err := gitTopLevel(o.requestRepoRoot(req))
	if err != nil {
		return fmt.Errorf("resolve repo root for branch validation: %w", err)
	}

	priorRunByIssue := index.priorRunByIssue

	var conflicts []branchConflict
	seenConflict := make(map[string]struct{}, len(req.Issues))
	for _, num := range req.Issues {
		if req.IssueMode(num) != ModeFresh {
			continue
		}
		title, ok := req.IssueTitles[num]
		if !ok || title == "" {
			issue, err := o.githubClient.FetchIssue(ctx, num)
			if err != nil {
				if o.errorLog != nil {
					fmt.Fprintf(o.errorLog, "error: fetch issue %d for branch validation: %v\n", num, err)
				}
				return fmt.Errorf("fetch issue %d for branch validation: %w", num, err)
			}
			title = issue.Title
		}

		for _, branch := range collectIssueBranchesFromIndex(num, title, req.Branches[num], baseBranch, index) {
			if !branchExists(repoRoot, branch) {
				continue
			}
			key := fmt.Sprintf("#%d (%s)", num, branch)
			if _, ok := seenConflict[key]; ok {
				continue
			}
			seenConflict[key] = struct{}{}
			conflicts = append(conflicts, branchConflict{
				issueNum: num,
				branch:   branch,
				hasPrior: priorRunByIssue[num],
			})
		}
	}

	if len(conflicts) == 0 {
		return nil
	}

	conflictLabels := make([]string, 0, len(conflicts))
	remediations := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		conflictLabels = append(conflictLabels, fmt.Sprintf("#%d (%s)", c.issueNum, c.branch))
		if c.hasPrior {
			remediations = append(remediations, fmt.Sprintf("#%d: prior run exists — use --continue", c.issueNum))
		} else {
			remediations = append(remediations, fmt.Sprintf("#%d: no prior run — use --override", c.issueNum))
		}
	}

	//lint:ignore ST1005 Preserve the existing operator-facing error text.
	return fmt.Errorf(
		"refusing to start batch: branches already exist from previous runs: %s. %s. Delete the branch with `git branch -D <branch>` or use --override to restart from scratch.",
		strings.Join(conflictLabels, ", "),
		strings.Join(remediations, ". "),
	)
}

// branchConflict is one issue/branch pair that the pre-flight branch
// validator rejected, paired with whether the event log already records a
// prior run.started/run.continued for that issue. The prior-run flag drives
// the per-issue remediation hint in the returned error.
type branchConflict struct {
	issueNum int
	branch   string
	hasPrior bool
}

// Orchestrator coordinates parallel AgentRun execution.
type Orchestrator struct {
	githubClient            github.Client
	renderer                prompt.IssueRenderer
	configStore             config.Store
	eventLog                events.EventLog
	runnableFactory         RunnableFactory
	sandboxFactory          SandboxFactory
	containerRuntimeFactory ContainerRuntimeFactory
	// layout owns the on-disk paths the orchestrator writes to (logs, worktrees,
	// event log, archive, runs). It is resolved once in NewOrchestrator from the
	// current working directory so the orchestrator is independent of subsequent
	// directory changes.
	layout paths.Layout
	// heartbeatTickInterval overrides the default 30s heartbeat tick for tests.
	// Zero means use the default tick interval.
	heartbeatTickInterval    time.Duration
	closingGuardTickInterval time.Duration
	errorLog                 io.Writer
	// githubStatus gates GitHub recovery attempts (WithGitHubStatus).
	githubStatus github.StatusChecker

	// lookupGHToken resolves the host GitHub auth token for hydrating the
	// copied gh hosts.yml in container config snapshots. It runs once per
	// batch from resolveSandboxExecutionPolicy, *before* any runSession is
	// built, so the dependency lives on the Orchestrator (per-batch
	// lifetime) rather than on runSessionOptions (per-session lifetime).
	// NewOrchestrator initialises it to defaultLookupGHToken; tests in
	// this package assign a fake to drive token-resolution paths without
	// shelling out to `gh auth token`. Takes a context so the spawned
	// `gh auth token` invocation honours the caller's cancellation
	// (issue #1780).
	lookupGHToken func(ctx context.Context) (string, error)

	// lookupEnv reads the host environment when building container start
	// options. NewOrchestrator initialises it to os.LookupEnv; nil reads the
	// process environment too.
	lookupEnv func(string) (string, bool)

	// runSessionOpts bundles the test-injection hooks consumed by
	// runSession (the function overrides and the test-tunable killTimeout)
	// together with the shared baseBranchSyncMu mutex that gates
	// syncBaseBranch. Production code leaves the function and timeout
	// fields at their zero values; NewOrchestrator initialises the mutex.
	// Tests in this package set fields on this struct directly to drive
	// injected behaviour.
	runSessionOpts runSessionOptions

	// verifyPath is the verify chain invoked by the alreadyResolved
	// short-circuit in runOnce. Production code leaves it nil; the
	// orchestrator builds a default chain (T2 / T4 / T1) when
	// verifyPath is unset. Tests inject a VerifyPathFunc to drive
	// outcomes without touching real git or GitHub.
	verifyPath     VerifyPathFunc
	coordinatorsMu sync.Mutex
	coordinators   map[*batchCoordinator]struct{}

	badgeHooker BadgeHooker
}

// batchCoordinator owns mutable state for exactly one RunBatch invocation.
// Its command server is run-scoped, so issue numbers need only be unique
// within this coordinator rather than across every concurrently running batch.
type batchCoordinator struct {
	mu                     sync.Mutex
	phaseWriter            io.Writer
	firstSandboxStartOnce  sync.Once
	activeRuns             map[int]sandbox.Sandbox
	issueCancels           map[int]context.CancelFunc
	commandServers         map[int]*daemon.CommandServer
	shutdownSupervisorDone []<-chan struct{}
}

func newBatchCoordinator(phaseWriter io.Writer) *batchCoordinator {
	return &batchCoordinator{
		phaseWriter:    phaseWriter,
		activeRuns:     make(map[int]sandbox.Sandbox),
		issueCancels:   make(map[int]context.CancelFunc),
		commandServers: make(map[int]*daemon.CommandServer),
	}
}

func (c *batchCoordinator) AbortIssue(issueNumber int) error {
	c.mu.Lock()
	cancel, ok := c.issueCancels[issueNumber]
	c.mu.Unlock()
	if !ok {
		return ErrNoSuchIssue
	}
	cancel()
	return nil
}

func (c *batchCoordinator) abortIfPresent(issueNumber int) bool {
	c.mu.Lock()
	cancel, ok := c.issueCancels[issueNumber]
	c.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (c *batchCoordinator) registerIssueCancel(issueNumber int, cancel context.CancelFunc) {
	c.mu.Lock()
	c.issueCancels[issueNumber] = cancel
	c.mu.Unlock()
}

func (c *batchCoordinator) unregisterIssueCancel(issueNumber int) {
	c.mu.Lock()
	delete(c.issueCancels, issueNumber)
	c.mu.Unlock()
}

func (c *batchCoordinator) registerActiveRun(key int, sb sandbox.Sandbox) {
	c.mu.Lock()
	c.activeRuns[key] = sb
	c.mu.Unlock()
}

func (c *batchCoordinator) unregisterActiveRun(key int) {
	c.mu.Lock()
	delete(c.activeRuns, key)
	c.mu.Unlock()
}

// startCommandServer keeps an awaited run's per-run endpoint alive across
// attempts, but creates it only after the session has passed its external gate.
func (c *batchCoordinator) startCommandServer(issueNumber int, dir string, commander daemon.IssueCommander) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.commandServers[issueNumber] != nil {
		return nil
	}
	server := daemon.NewCommandServerForIssue(dir, commander, issueNumber)
	if err := server.Start(); err != nil {
		return err
	}
	c.commandServers[issueNumber] = server
	return nil
}

func (c *batchCoordinator) stopCommandServer(issueNumber int) error {
	c.mu.Lock()
	server := c.commandServers[issueNumber]
	delete(c.commandServers, issueNumber)
	c.mu.Unlock()
	if server == nil {
		return nil
	}
	return server.Stop()
}

func (c *batchCoordinator) trackShutdownSupervisor(done <-chan struct{}) {
	c.mu.Lock()
	c.shutdownSupervisorDone = append(c.shutdownSupervisorDone, done)
	c.mu.Unlock()
}

func (c *batchCoordinator) snapshotShutdownSupervisors() []<-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]<-chan struct{}(nil), c.shutdownSupervisorDone...)
}

func (c *batchCoordinator) currentPhaseWriter() io.Writer { return c.phaseWriter }

func (c *batchCoordinator) firstSandboxStart(sandboxStarted time.Time) {
	c.firstSandboxStartOnce.Do(func() { writePhase(c.phaseWriter, "first-sandbox-start", sandboxStarted) })
}

// defaultLookupGHToken shells out to `gh auth token` and returns the
// trimmed token. An empty output is treated as an error so callers do not
// silently inject an empty oauth_token. The exec.ErrNotFound special-case
// for callers that want to skip token injection on minimal hosts lives
// in hydrateGHHostsFile, not here.
func defaultLookupGHToken(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	out, err := cmd.Output()
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", fmt.Errorf("gh auth token (context: %w): %w", cerr, err)
		}
		return "", err
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("gh auth token returned empty token")
	}
	return token, nil
}

type containerLease struct {
	container   sandbox.Container
	credentials *credentialSync
	release     func()
}

func (l *containerLease) Release() {
	if l != nil && l.release != nil {
		l.release()
	}
}

type containerAllocator interface {
	Acquire(context.Context) (*containerLease, error)
}

type sandboxExecutionPolicy struct {
	mode           string
	sandboxFactory SandboxFactory
	containerAlloc containerAllocator
	close          func()
}

func (p *sandboxExecutionPolicy) Close() {
	if p != nil && p.close != nil {
		p.close()
	}
}

type pooledContainer struct {
	container sandbox.Container
	active    int
	ready     bool
	startErr  error
	dead      bool
	stopping  bool
}

type containerAliveChecker interface {
	Alive() (bool, error)
}

type containerContextAliveChecker interface {
	AliveContext(context.Context) (bool, error)
}

type containerPool struct {
	starter       sandbox.ContainerStarter
	image         string
	repoPath      string
	startOpts     sandbox.StartOptions
	capacity      int
	maxContainers int

	// credentials reconciles the snapshot's rotating agent credentials with
	// the host around each launch in any of the pool's containers.
	credentials *credentialSync

	mu         sync.Mutex
	cond       *sync.Cond
	shared     []*pooledContainer
	cleanupErr error
}

type batchStartGate struct {
	mu               sync.Mutex
	parallel         int
	delay            time.Duration
	active           int
	nextAllowedStart time.Time
	wake             chan struct{}
	priorityWaiters  []*batchStartWaiter
	normalWaiters    []*batchStartWaiter
	onWaiterQueued   func(bool)
	ordinaryStarts   uint64
	nextWaiterOrder  uint64
	now              func() time.Time
}

type batchStartWaiter struct {
	priority               bool
	ordinary               bool
	awaiting               bool
	lastChance             time.Time
	ordinaryStartsAtChance uint64
	order                  uint64
}

type awaitOpportunity struct {
	lastChance     time.Time
	ordinaryStarts uint64
}

const awaitingPriorityCooldown = 10 * time.Minute

// awaitedRowMayUsePriority applies the fairness rule at one gate observation.
// A recent waiting-row chance may bypass ordinary work only when no ordinary
// waiter remains or ordinary progress has occurred since that chance.
func awaitedRowMayUsePriority(lastChance time.Time, ordinaryStartsAtChance, ordinaryStarts uint64, ordinaryQueued bool, now time.Time) bool {
	if lastChance.IsZero() || now.Sub(lastChance) >= awaitingPriorityCooldown {
		return true
	}
	if !ordinaryQueued {
		return true
	}
	return ordinaryStarts > ordinaryStartsAtChance
}

func newBatchStartGate(parallel int, delay time.Duration, onWaiterQueued ...func(bool)) *batchStartGate {
	var callback func(bool)
	if len(onWaiterQueued) > 0 {
		callback = onWaiterQueued[0]
	}
	return &batchStartGate{
		parallel:       parallel,
		delay:          delay,
		wake:           make(chan struct{}),
		onWaiterQueued: callback,
		now:            time.Now,
	}
}

// effectiveParallelCap returns the effective parallel concurrency after applying
// the container pool capacity cap. In auto mode (maxContainers == 0) the pool
// creates containers on demand, so the cap never throttles below the requested
// parallel: each concurrent run gets its own container (each hosting up to
// containerCapacity AgentRuns). In explicit-cap mode the budget is
// containerCapacity * maxContainers, and parallel is capped to that total.
// The parallel == 0 (unlimited) semantics are preserved: an unlimited parallel
// request is never capped down to a finite number.
func effectiveParallelCap(parallel, containerCapacity, maxContainers int) int {
	if parallel == 0 {
		return 0
	}
	if containerCapacity <= 0 {
		return parallel
	}
	var totalSlots int
	if maxContainers == 0 {
		totalSlots = parallel * containerCapacity
	} else {
		totalSlots = containerCapacity * maxContainers
	}
	if totalSlots < parallel {
		return totalSlots
	}
	return parallel
}

// Acquire waits for an execution slot. A priority waiter is selected before
// ordinary waiters, but only after capacity and start delay permit a start.
// The optional argument keeps the existing ordinary-start call sites concise.
func (g *batchStartGate) Acquire(ctx context.Context, priority ...bool) error {
	isPriority := len(priority) > 0 && priority[0]
	_, err := g.acquire(ctx, &batchStartWaiter{priority: isPriority, ordinary: !isPriority})
	return err
}

func (g *batchStartGate) AcquireWithOpportunity(ctx context.Context, priority bool) (awaitOpportunity, error) {
	return g.acquire(ctx, &batchStartWaiter{priority: priority, ordinary: !priority})
}

// AcquireAwaiting re-enters a row that previously returned to external wait.
// Its returned opportunity is the timestamp and ordinary-start marker for the
// newly acquired chance.
func (g *batchStartGate) AcquireAwaiting(ctx context.Context, opportunity awaitOpportunity) (awaitOpportunity, error) {
	return g.acquire(ctx, &batchStartWaiter{
		awaiting:               true,
		lastChance:             opportunity.lastChance,
		ordinaryStartsAtChance: opportunity.ordinaryStarts,
	})
}

func (g *batchStartGate) acquire(ctx context.Context, waiter *batchStartWaiter) (awaitOpportunity, error) {
	opportunity, _, err := g.acquireObserved(ctx, waiter, nil, 0)
	return opportunity, err
}

// Keep the same queued waiter while observing lifecycle changes; observations
// never claim execution capacity and do not change fairness opportunities.
// A selected lifecycle action is returned as typed data, separate from gate
// operation errors; callers do not smuggle observations through sentinels.
func (g *batchStartGate) acquireObserved(ctx context.Context, waiter *batchStartWaiter, observe func() (rowObservationOutcome, error), interval time.Duration) (awaitOpportunity, rowObservationOutcome, error) {
	return g.acquireObservedWithBlocked(ctx, waiter, observe, interval, nil)
}

func (g *batchStartGate) acquireObservedWithBlocked(ctx context.Context, waiter *batchStartWaiter, observe func() (rowObservationOutcome, error), interval time.Duration, blocked func() (rowObservationOutcome, error)) (awaitOpportunity, rowObservationOutcome, error) {
	acquired := false
	defer func() {
		if !acquired {
			g.cancelWaiter(waiter)
		}
	}()
	for {
		if observe != nil {
			outcome, err := observe()
			if err != nil {
				return awaitOpportunity{}, rowObservationOutcome{}, err
			}
			if outcome.Kind != rowObservationNone {
				return awaitOpportunity{}, outcome, nil
			}
		}
		wake, wait, opportunity, ok, err := g.tryAcquire(ctx, waiter)
		if err != nil {
			return awaitOpportunity{}, rowObservationOutcome{}, err
		}
		if ok {
			acquired = true
			return opportunity, rowObservationOutcome{}, nil
		}
		if blocked != nil {
			outcome, err := blocked()
			if err != nil {
				return awaitOpportunity{}, rowObservationOutcome{}, err
			}
			if outcome.Kind != rowObservationNone {
				return awaitOpportunity{}, outcome, nil
			}
		}
		if observe != nil && (wait <= 0 || wait > interval) {
			wait = interval
		}
		if err := waitForStartGate(ctx, wake, wait); err != nil {
			return awaitOpportunity{}, rowObservationOutcome{}, err
		}
	}
}

func (g *batchStartGate) tryAcquire(ctx context.Context, waiter *batchStartWaiter) (chan struct{}, time.Duration, awaitOpportunity, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, awaitOpportunity{}, false, err
	}
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, 0, awaitOpportunity{}, false, err
	}
	now := g.currentTime()
	g.refreshAwaitingWaitersLocked(now)
	if waiter.awaiting && !g.isQueuedLocked(waiter) {
		waiter.priority = awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		)
	}
	if g.canAcquireLocked(waiter, now) {
		opportunity := g.grantLocked(waiter, now)
		g.mu.Unlock()
		return nil, 0, opportunity, true, nil
	}
	queued := g.enqueueWaiterLocked(waiter)
	g.refreshAwaitingWaitersLocked(now)
	if g.canAcquireLocked(waiter, now) {
		opportunity := g.grantLocked(waiter, now)
		g.mu.Unlock()
		if queued && g.onWaiterQueued != nil {
			g.onWaiterQueued(waiter.priority)
		}
		return nil, 0, opportunity, true, nil
	}
	wake := g.wake
	wait := time.Duration(0)
	if g.delay > 0 && now.Before(g.nextAllowedStart) {
		wait = g.nextAllowedStart.Sub(now)
	}
	if waiter.awaiting && !waiter.priority {
		cooldownWait := waiter.lastChance.Add(awaitingPriorityCooldown).Sub(now)
		if cooldownWait > wait {
			wait = cooldownWait
		}
	}
	g.mu.Unlock()
	if queued && g.onWaiterQueued != nil {
		g.onWaiterQueued(waiter.priority)
	}
	return wake, wait, awaitOpportunity{}, false, nil
}

func (g *batchStartGate) grantLocked(waiter *batchStartWaiter, now time.Time) awaitOpportunity {
	if g.parallel > 0 {
		g.active++
	}
	if waiter.ordinary {
		g.ordinaryStarts++
	}
	opportunity := awaitOpportunity{lastChance: now, ordinaryStarts: g.ordinaryStarts}
	g.removeWaiterLocked(waiter)
	g.signalLocked()
	return opportunity
}

func (g *batchStartGate) enqueueWaiterLocked(waiter *batchStartWaiter) bool {
	if g.isQueuedLocked(waiter) {
		return false
	}
	if waiter.order == 0 {
		g.nextWaiterOrder++
		waiter.order = g.nextWaiterOrder
	}
	if waiter.priority {
		g.insertPriorityWaiterLocked(waiter)
	} else {
		g.insertNormalWaiterLocked(waiter)
	}
	return true
}

func (g *batchStartGate) insertPriorityWaiterLocked(waiter *batchStartWaiter) {
	index := len(g.priorityWaiters)
	for i, candidate := range g.priorityWaiters {
		if waiter.order < candidate.order {
			index = i
			break
		}
	}
	g.priorityWaiters = append(g.priorityWaiters, nil)
	copy(g.priorityWaiters[index+1:], g.priorityWaiters[index:])
	g.priorityWaiters[index] = waiter
}

func (g *batchStartGate) insertNormalWaiterLocked(waiter *batchStartWaiter) {
	if !waiter.ordinary {
		g.normalWaiters = append(g.normalWaiters, waiter)
		return
	}
	index := len(g.normalWaiters)
	for i, candidate := range g.normalWaiters {
		if !candidate.ordinary {
			index = i
			break
		}
	}
	g.normalWaiters = append(g.normalWaiters, nil)
	copy(g.normalWaiters[index+1:], g.normalWaiters[index:])
	g.normalWaiters[index] = waiter
}

func waitForStartGate(ctx context.Context, wake <-chan struct{}, wait time.Duration) error {
	if wait <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
			return nil
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
		return nil
	case <-timer.C:
		return nil
	}
}

func (g *batchStartGate) currentTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *batchStartGate) hasOrdinaryWaiterLocked() bool {
	for _, waiter := range g.normalWaiters {
		if waiter.ordinary {
			return true
		}
	}
	return false
}

func (g *batchStartGate) refreshAwaitingWaitersLocked(now time.Time) {
	for index := 0; index < len(g.priorityWaiters); {
		waiter := g.priorityWaiters[index]
		if !waiter.awaiting || awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		) {
			index++
			continue
		}
		g.priorityWaiters = append(g.priorityWaiters[:index], g.priorityWaiters[index+1:]...)
		waiter.priority = false
		g.insertNormalWaiterLocked(waiter)
	}
	for index := 0; index < len(g.normalWaiters); {
		waiter := g.normalWaiters[index]
		if !waiter.awaiting || !awaitedRowMayUsePriority(
			waiter.lastChance,
			waiter.ordinaryStartsAtChance,
			g.ordinaryStarts,
			g.hasOrdinaryWaiterLocked(),
			now,
		) {
			index++
			continue
		}
		g.normalWaiters = append(g.normalWaiters[:index], g.normalWaiters[index+1:]...)
		waiter.priority = true
		g.insertPriorityWaiterLocked(waiter)
	}
}

func (g *batchStartGate) canAcquireLocked(waiter *batchStartWaiter, now time.Time) bool {
	if g.parallel > 0 && g.active >= g.parallel {
		return false
	}
	if g.delay > 0 && now.Before(g.nextAllowedStart) {
		return false
	}
	if len(g.priorityWaiters) > 0 {
		return g.priorityWaiters[0] == waiter
	}
	if len(g.normalWaiters) > 0 {
		return g.normalWaiters[0] == waiter
	}
	return true
}

func (g *batchStartGate) isQueuedLocked(waiter *batchStartWaiter) bool {
	for _, candidate := range g.priorityWaiters {
		if candidate == waiter {
			return true
		}
	}
	for _, candidate := range g.normalWaiters {
		if candidate == waiter {
			return true
		}
	}
	return false
}

func (g *batchStartGate) removeWaiterLocked(waiter *batchStartWaiter) {
	for list := range [][]*batchStartWaiter{g.priorityWaiters, g.normalWaiters} {
		var waiters []*batchStartWaiter
		if list == 0 {
			waiters = g.priorityWaiters
		} else {
			waiters = g.normalWaiters
		}
		for index, candidate := range waiters {
			if candidate != waiter {
				continue
			}
			waiters = append(waiters[:index], waiters[index+1:]...)
			if list == 0 {
				g.priorityWaiters = waiters
			} else {
				g.normalWaiters = waiters
			}
			return
		}
	}
}

func (g *batchStartGate) cancelWaiter(waiter *batchStartWaiter) {
	g.mu.Lock()
	if g.isQueuedLocked(waiter) {
		g.removeWaiterLocked(waiter)
		g.refreshAwaitingWaitersLocked(g.currentTime())
		g.signalLocked()
	}
	g.mu.Unlock()
}

func (g *batchStartGate) signalLocked() {
	close(g.wake)
	g.wake = make(chan struct{})
}

func waitForAwaitPoll(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (g *batchStartGate) Release() { g.release(true) }

func (g *batchStartGate) ReleaseWithoutDelay() { g.release(false) }

func (g *batchStartGate) release(applyDelay bool) {
	g.mu.Lock()
	if g.parallel <= 0 {
		if applyDelay && g.delay > 0 {
			next := time.Now().Add(g.delay)
			if next.After(g.nextAllowedStart) {
				g.nextAllowedStart = next
			}
		}
		g.signalLocked()
		g.mu.Unlock()
		return
	}
	if applyDelay && g.delay > 0 {
		next := time.Now().Add(g.delay)
		if next.After(g.nextAllowedStart) {
			g.nextAllowedStart = next
		}
	}
	g.active--
	g.signalLocked()
	g.mu.Unlock()
}

func newContainerPool(starter sandbox.ContainerStarter, image, repoPath string, startOpts sandbox.StartOptions, capacity, maxContainers int) *containerPool {
	p := &containerPool{
		starter:       starter,
		image:         image,
		repoPath:      repoPath,
		startOpts:     startOpts,
		capacity:      capacity,
		maxContainers: maxContainers,
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *containerPool) Acquire(ctx context.Context) (*containerLease, error) {
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	p.mu.Lock()

	for {
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if p.pruneDeadLocked(ctx) {
			continue
		}
		// Inspection is an external command. Cancellation observed during it
		// cannot grant a lease or invalidate a live sibling's container.
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}

		if best := p.pickReadyLocked(); best != nil {
			best.active++
			container := best.container
			p.mu.Unlock()
			return &containerLease{container: container, credentials: p.credentials, release: func() { p.releaseShared(best) }}, nil
		}
		if p.cleanupErr != nil {
			err := p.cleanupErr
			p.mu.Unlock()
			return nil, err
		}

		if p.hasPendingCapacityLocked() {
			p.cond.Wait()
			continue
		}

		if p.maxContainers > 0 && len(p.shared) >= p.maxContainers {
			p.cond.Wait()
			continue
		}

		entry := &pooledContainer{active: 1}
		p.shared = append(p.shared, entry)
		p.mu.Unlock()

		container, err := p.starter.Start(ctx, p.image, p.repoPath, p.startOpts)
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		// Startup owns this reservation until its command and cleanup finish.
		// It has not yet published the container to any other row.
		if err != nil && container != nil {
			err = errors.Join(err, container.Stop())
		}

		p.mu.Lock()
		if err == nil && ctx.Err() != nil {
			p.mu.Unlock()
			err = errors.Join(ctx.Err(), container.Stop())
			p.mu.Lock()
		}
		if err != nil {
			entry.startErr = err
			entry.active--
			var unresolved *sandbox.ContainerCleanupError
			if errors.As(err, &unresolved) {
				// The daemon may still create this identity. Retain its counted
				// reservation and fail further provisioning rather than replacing
				// it unsafely or leaving live waiters blocked indefinitely.
				p.cleanupErr = errors.Join(p.cleanupErr, err)
			} else if entry.active == 0 {
				p.removeShared(entry)
			}
			p.cond.Broadcast()
			p.mu.Unlock()
			return nil, err
		}
		entry.container = container
		entry.ready = true
		p.cond.Broadcast()
		p.mu.Unlock()
		return &containerLease{container: container, credentials: p.credentials, release: func() { p.releaseShared(entry) }}, nil
	}
}

func (p *containerPool) pickReadyLocked() *pooledContainer {
	var best *pooledContainer
	for _, entry := range p.shared {
		if !entry.ready || entry.dead || entry.startErr != nil {
			continue
		}
		if p.capacity > 0 && entry.active >= p.capacity {
			continue
		}
		if best == nil || entry.active < best.active {
			best = entry
		}
	}
	return best
}

func (p *containerPool) hasPendingCapacityLocked() bool {
	for _, entry := range p.shared {
		if !entry.ready && !entry.dead && entry.startErr == nil && (p.capacity <= 0 || entry.active < p.capacity) {
			return true
		}
	}
	return false
}

func (p *containerPool) releaseShared(entry *pooledContainer) {
	p.mu.Lock()
	entry.active--
	if entry.dead && entry.active == 0 && !entry.stopping {
		p.stopDeadLocked(entry)
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *containerPool) pruneDeadLocked(ctx context.Context) bool {
	changed := false
	// Commands never hold the pool mutex: a caller must be able to cancel
	// independently of another row's inspection or cleanup. Entries remain
	// counted while cleanup runs, and dead is monotonic under the mutex.
	entries := append([]*pooledContainer(nil), p.shared...)
	for _, entry := range entries {
		if entry.ready && !entry.dead {
			p.mu.Unlock()
			alive := containerAliveContext(ctx, entry.container)
			p.mu.Lock()
			if ctx.Err() != nil {
				return changed
			}
			if !alive && !entry.dead {
				entry.dead = true
				changed = true
			}
		}
		if entry.dead && entry.active == 0 && !entry.stopping {
			p.stopDeadLocked(entry)
			changed = true
		}
	}
	if changed {
		p.cond.Broadcast()
	}
	return changed
}

// stopDeadLocked retains the counted entry until cleanup finishes. Exactly
// one caller owns Stop; callers enter and leave with the mutex held.
func (p *containerPool) stopDeadLocked(entry *pooledContainer) {
	entry.stopping = true
	p.mu.Unlock()
	var err error
	if entry.container != nil {
		err = entry.container.Stop()
	}
	p.mu.Lock()
	var unresolved *sandbox.ContainerCleanupError
	if errors.As(err, &unresolved) {
		// A failed inspection does not establish daemon-side removal. Keep
		// this reservation counted just like unresolved startup cleanup.
		p.cleanupErr = errors.Join(p.cleanupErr, err)
	} else {
		p.removeShared(entry)
	}
	p.cond.Broadcast()
}

func containerAlive(container sandbox.Container) bool {
	return containerAliveContext(context.Background(), container)
}

func containerAliveContext(ctx context.Context, container sandbox.Container) bool {
	if checker, ok := container.(containerContextAliveChecker); ok {
		alive, err := checker.AliveContext(ctx)
		return err == nil && alive
	}
	checker, ok := container.(containerAliveChecker)
	if !ok {
		return true
	}
	alive, err := checker.Alive()
	return err == nil && alive
}

func (p *containerPool) removeShared(entry *pooledContainer) {
	for i, candidate := range p.shared {
		if candidate == entry {
			p.shared = append(p.shared[:i], p.shared[i+1:]...)
			return
		}
	}
}

func (p *containerPool) Close() error {
	p.mu.Lock()
	containers := make([]sandbox.Container, 0, len(p.shared))
	for _, entry := range p.shared {
		if entry.container != nil {
			containers = append(containers, entry.container)
		}
	}
	p.shared = nil
	p.mu.Unlock()

	var err error
	for _, container := range containers {
		err = errors.Join(err, container.Stop())
	}
	return err
}

// NewOrchestrator creates an Orchestrator with the given dependencies.
// By default, BadgeHooker is a nop implementation. Pass WithBadgeHooker to
// use the real badge suggestion hook.
func NewOrchestrator(githubClient github.Client, renderer prompt.IssueRenderer, configStore config.Store, eventLog events.EventLog, opts ...OrchestratorOpt) *Orchestrator {
	root, err := filepath.Abs(".")
	if err != nil {
		root = "."
	}
	o := &Orchestrator{
		githubClient:  githubClient,
		renderer:      renderer,
		configStore:   configStore,
		eventLog:      eventLog,
		errorLog:      os.Stderr,
		layout:        paths.NewLayout(&config.Config{}, root),
		lookupGHToken: defaultLookupGHToken,
		lookupEnv:     os.LookupEnv,
		runSessionOpts: runSessionOptions{
			baseBranchSyncMu:     &sync.Mutex{},
			taskWriter:           atomicfs.WriteAtomic,
			foregroundLifecycle:  false,
			releaseAwaitCapacity: true,
		},
		badgeHooker:  nopBadgeHooker{},
		coordinators: make(map[*batchCoordinator]struct{}),
	}
	for _, opt := range opts {
		opt(o)
	}
	// Ensure the baseBranchSyncMu mutex survives option application —
	// WithRunSessionOpts replaces the whole runSessionOptions struct, so
	// the per-Orchestrator mutex must be re-established afterwards to
	// keep syncBaseBranch's lock serialisation intact (wayfinder #2231).
	if o.runSessionOpts.baseBranchSyncMu == nil {
		o.runSessionOpts.baseBranchSyncMu = &sync.Mutex{}
	}
	return o
}

type OrchestratorOpt func(*Orchestrator)

// WithBadgeHooker sets the BadgeHooker for the Orchestrator. Use this in
// production wiring; tests should leave BadgeHooker as nopBadgeHooker{}.
func WithBadgeHooker(h BadgeHooker) OrchestratorOpt {
	return func(o *Orchestrator) {
		o.badgeHooker = h
	}
}

// Test-injection options (wayfinder #2231). These are the public seam that
// replaces the historical pattern of post-construction assignment to
// Orchestrator private fields (`o.runnableFactory = ...`) and struct-literal
// construction (`&Orchestrator{runnableFactory: ...}`). They feed NewOrchestrator
// at construction time so tests stop reaching into unexported state.
//
// Every option below corresponds to a field the catalog (#2230) classified
// as load-bearing (tests drive meaningful behaviour through it) or test-tunable
// (tests adjust a production default). The 3 not-injected fields (lookupGHToken,
// phaseWriter, firstSandboxStartOnce) intentionally have no options.
//
// NewOrchestrator restores o.runSessionOpts.baseBranchSyncMu after applying
// options, so WithRunSessionOpts can safely replace the whole struct without
// losing the per-Orchestrator serialisation mutex.

func WithRunnableFactory(f RunnableFactory) OrchestratorOpt {
	return func(o *Orchestrator) { o.runnableFactory = f }
}

func WithSandboxFactory(f SandboxFactory) OrchestratorOpt {
	return func(o *Orchestrator) { o.sandboxFactory = f }
}

func WithContainerRuntimeFactory(f ContainerRuntimeFactory) OrchestratorOpt {
	return func(o *Orchestrator) { o.containerRuntimeFactory = f }
}

func WithErrorLog(w io.Writer) OrchestratorOpt {
	return func(o *Orchestrator) { o.errorLog = w }
}

// WithRunSessionOpts sets the whole runSessionOptions struct on the Orchestrator.
// Note: NewOrchestrator restores the per-Orchestrator baseBranchSyncMu mutex
// after this option is applied, so passing a fresh runSessionOptions{} is safe.
func WithRunSessionOpts(opts runSessionOptions) OrchestratorOpt {
	return func(o *Orchestrator) { o.runSessionOpts = opts }
}

// WithContextRolloverLiteralAdditions overrides the additive literal catalog
// for one orchestrator without mutating the process-wide default.
func WithContextRolloverLiteralAdditions(values []string) OrchestratorOpt {
	return func(o *Orchestrator) {
		o.runSessionOpts.contextRolloverLiterals = append([]string(nil), values...)
		o.runSessionOpts.contextRolloverLiteralsSet = true
	}
}

func WithHeartbeatTickInterval(d time.Duration) OrchestratorOpt {
	return func(o *Orchestrator) { o.heartbeatTickInterval = d }
}

func WithClosingGuardTickInterval(d time.Duration) OrchestratorOpt {
	return func(o *Orchestrator) { o.closingGuardTickInterval = d }
}

func WithVerifyPath(v VerifyPathFunc) OrchestratorOpt {
	return func(o *Orchestrator) { o.verifyPath = v }
}

// WithGitHubStatus sets the GitHub health check that gates recovery
// attempts after a failed pull-request lookup. Production wiring passes the
// githubstatus.com client; without it every attempt proceeds, so tests make
// no network calls.
func WithGitHubStatus(checker github.StatusChecker) OrchestratorOpt {
	return func(o *Orchestrator) { o.githubStatus = checker }
}

// NewBadgeHooker returns a BadgeHooker that suggests a Built with Sandman
// badge PR after a batch with merged Sandman-managed PRs. The hook is silent
// to the operator — it writes nothing to any user-visible stream and
// only persists a marker under <sandmanDir>/state/ to gate future
// batches (see issue #2195). It returns a nopBadgeHooker if the sandman
// binary cannot be resolved.
func NewBadgeHooker() BadgeHooker {
	sandmanRunner, err := newDefaultSandmanRunner()
	if err != nil {
		return nopBadgeHooker{}
	}
	root, err := filepath.Abs(".")
	if err != nil {
		root = "."
	}
	layout := paths.NewLayout(nil, root)
	return newDefaultBadgeHooker(
		&defaultPRLister{gh: realGhCommander{}},
		&defaultBadgeControlFileReader{layout: layout},
		&defaultBadgeControlFileWriter{layout: layout},
		sandmanRunner,
	)
}

// NewBadgeHookerWith returns a BadgeHooker that uses the provided
// SandmanRunner, PRLister, BadgeControlFileReader, and
// BadgeControlFileWriter implementations. It exists so e2e tests can
// drive the production defaultBadgeHooker end-to-end without shelling out
// to the sandman binary resolved from os.Executable() (which inside a test
// binary resolves to the test binary itself and is unusable as sandman).
//
// Production wiring continues to use NewBadgeHooker — its nop fallback
// when the sandman binary is unresolved is preserved.
func NewBadgeHookerWith(runner SandmanRunner, lister PRLister, controlReader BadgeControlFileReader, controlWriter BadgeControlFileWriter) BadgeHooker {
	return newDefaultBadgeHooker(lister, controlReader, controlWriter, runner)
}

// AbortIssue cancels a uniquely identified in-flight issue. The per-run command
// server uses its batch coordinator directly; this compatibility method returns
// ErrNoSuchIssue when concurrent batches make an issue number ambiguous.
func (o *Orchestrator) AbortIssue(issueNumber int) error {
	o.coordinatorsMu.Lock()
	coordinators := make([]*batchCoordinator, 0, len(o.coordinators))
	for coord := range o.coordinators {
		coordinators = append(coordinators, coord)
	}
	o.coordinatorsMu.Unlock()
	var target *batchCoordinator
	for _, coord := range coordinators {
		coord.mu.Lock()
		_, active := coord.issueCancels[issueNumber]
		coord.mu.Unlock()
		if !active {
			continue
		}
		if target != nil {
			return ErrNoSuchIssue
		}
		target = coord
	}
	if target != nil && target.abortIfPresent(issueNumber) {
		return nil
	}
	return ErrNoSuchIssue
}

func writePhase(w io.Writer, name string, started time.Time) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "phase %s duration=%s\n", name, time.Since(started))
}

// RunBatch executes the requested AgentRuns in parallel.
func (o *Orchestrator) RunBatch(ctx context.Context, req Request) (*Result, error) {
	cfg, err := o.configStore.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	coord := newBatchCoordinator(req.PhaseWriter)
	o.coordinatorsMu.Lock()
	o.coordinators[coord] = struct{}{}
	o.coordinatorsMu.Unlock()
	defer func() {
		o.coordinatorsMu.Lock()
		delete(o.coordinators, coord)
		o.coordinatorsMu.Unlock()
	}()
	layout := paths.NewLayout(cfg, o.requestRepoRoot(req))
	retries := resolveRetries(req, cfg)
	runIdleTimeout := resolveRunIdleTimeout(req, cfg)
	reviewTimeout, err := resolveReviewTimeout(req, cfg)
	if err != nil {
		return nil, err
	}
	req.PromptConfig.ReviewTimeout = reviewTimeout

	sandboxMode := req.Sandbox
	if sandboxMode == "" {
		sandboxMode = cfg.Sandbox
	}
	resolvedMode, err := sandbox.ResolveRuntime(sandboxMode)
	if err != nil {
		return nil, fmt.Errorf("resolve runtime: %w", err)
	}
	sandboxMode = resolvedMode
	// Refuse ports the resolved runtime cannot forward before any preflight,
	// image build or container start; the docker fallback lands here too.
	if len(cfg.SandboxHostPorts) > 0 && sandboxMode == "docker" {
		return nil, fmt.Errorf("sandbox_host_ports requires the podman sandbox; the resolved docker runtime cannot forward host loopback ports (use --sandbox podman, or remove sandbox_host_ports)")
	}

	agentName := strings.TrimSpace(req.Agent)
	if agentName == "" {
		agentName = cfg.DefaultAgent
	}
	if agentName == "" {
		agentName = cfg.Agent
	}
	agentCfg, err := cfg.ResolveAgentProvider(agentName)
	if err != nil {
		return nil, err
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		agentCfg.Model = model
	}
	variant := strings.TrimSpace(req.Variant)
	if !req.VariantSet && strings.TrimSpace(req.Variant) == "" {
		variant = strings.TrimSpace(cfg.Variant)
	}
	if err := sandbox.ValidateAgentConfig(agentName, agentCfg); err != nil {
		return nil, err
	}
	installed := scaffold.InstalledAgentsFor(o.requestRepoRoot(req), sandboxMode)
	if err := config.ValidateInstalled(config.AgentModelKeys{Agent: "agent", Model: "model"}, agentName, agentCfg, agentCfg.Model, installed); err != nil {
		return nil, err
	}
	if sandboxMode != "worktree" {
		// A model of a provider another agent owns borrows that agent's
		// container auth. The host runs it with the host's own tools.
		if agentCfg, err = cfg.WithBorrowedAuth(agentCfg); err != nil {
			return nil, err
		}
		for _, owner := range agentCfg.Borrows {
			if err := sandbox.ValidateAgentConfig(owner.Preset, owner); err != nil {
				return nil, err
			}
		}
	}

	baseBranch := strings.TrimSpace(req.BaseBranch)
	if baseBranch == "" {
		baseBranch = strings.TrimSpace(cfg.Git.BaseBranch)
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	phaseStarted := time.Now()
	policy, err := o.resolveSandboxExecutionPolicy(ctx, cfg, agentCfg, req, sandboxMode)
	if err != nil {
		return nil, err
	}
	writePhase(coord.currentPhaseWriter(), "sandbox-preflight", phaseStarted)
	defer policy.Close()

	isContainer := sandboxMode == "docker" || sandboxMode == "podman"

	parallel := req.Parallel
	if parallel < 0 {
		return nil, fmt.Errorf("parallel must be 0 or greater")
	}
	startDelay := time.Duration(cfg.StartDelay) * time.Second
	if req.StartDelaySet {
		if req.StartDelay < 0 {
			return nil, fmt.Errorf("start_delay must be 0 or greater")
		}
		startDelay = req.StartDelay
	}

	containerCapacityForLog := cfg.ContainerCapacity
	if req.ContainerCapacitySet {
		containerCapacityForLog = req.ContainerCapacity
	}
	maxContainersForLog := cfg.MaxContainers
	if req.MaxContainersSet {
		maxContainersForLog = req.MaxContainers
	}

	containerCapacity := 0
	maxContainers := 0
	if isContainer {
		containerCapacity = containerCapacityForLog
		maxContainers = maxContainersForLog
		if containerCapacity < 0 {
			return nil, fmt.Errorf("container_capacity must be 0 or greater")
		}
		if maxContainers < 0 {
			return nil, fmt.Errorf("max_containers must be 0 or greater")
		}
	}

	effectiveParallel := parallel
	if isContainer {
		effectiveParallel = effectiveParallelCap(parallel, containerCapacity, maxContainers)
	}

	dependencies := make(map[int][]int, len(req.Issues))
	order := make([]int, 0, len(req.Issues))
	for _, num := range req.Issues {
		dependencies[num] = uniqueIssues(req.Dependencies[num])
		order = append(order, num)
	}
	ordered, err := topologicalIssues(dependencies, order)
	if err != nil {
		return nil, err
	}
	inputIndex := make(map[int]int, len(req.Issues))
	for idx, num := range req.Issues {
		inputIndex[num] = idx
	}

	allContinue := len(req.Issues) > 0 && len(req.Mode) > 0
	for _, num := range req.Issues {
		if req.IssueMode(num) != ModeContinue {
			allContinue = false
			break
		}
	}
	if !allContinue && req.PromptConfig.PromptFile == "" {
		req.PromptConfig.PromptFile = filepath.Join(layout.RepoRoot, ".sandman", "prompt.md")
	}
	if req.PromptConfig.RenderedPromptFile == "" {
		req.PromptConfig.RenderedPromptFile = filepath.Join(".", ".sandman", "task.md")
	}
	if !allContinue {
		if err := prompt.MaterializePromptFile(req.PromptConfig); err != nil {
			return nil, fmt.Errorf("materialize prompt template: %w", err)
		}
	}

	overrideIndex := eventLogIndex{priorRunByIssue: map[int]bool{}, branchesByIssue: map[int][]string{}}
	hasOverride := false
	for _, num := range req.Issues {
		if req.IssueMode(num) == ModeOverride {
			hasOverride = true
			break
		}
	}
	if hasOverride {
		overrideIndex = readEventLogIndex(o.eventLog)
	}

	var overridePRCloseErrors []string
	var overrideBranches []struct {
		issueNumber int
		branch      string
	}
	for _, num := range req.Issues {
		if req.IssueMode(num) != ModeOverride {
			continue
		}
		issue, err := o.githubClient.FetchIssue(ctx, num)
		if err != nil {
			fmt.Fprintf(o.errorLog, "error: override: failed to inspect issue %d before retiring pull requests: %v; worktree and branch preserved\n", num, err)
			overridePRCloseErrors = append(overridePRCloseErrors, fmt.Sprintf("issue %d: %v", num, err))
			continue
		}
		branches := collectIssueBranchesFromIndex(num, issue.Title, req.Branches[num], baseBranch, overrideIndex)
		for _, branch := range branches {
			overrideBranches = append(overrideBranches, struct {
				issueNumber int
				branch      string
			}{issueNumber: num, branch: branch})
			if err := closeOpenPRForBranch(ctx, branch, o.githubClient); err != nil {
				fmt.Fprintf(o.errorLog, "error: override: failed to retire open PR for branch %s (issue %d): %v; worktree and branch preserved\n", branch, num, err)
				overridePRCloseErrors = append(overridePRCloseErrors, fmt.Sprintf("branch %s (issue %d): %v", branch, num, err))
			}
		}
	}
	if len(overridePRCloseErrors) > 0 {
		return nil, fmt.Errorf("override: failed to close open PR(s) before replacing branch(es): %s; worktree and branch preserved", strings.Join(overridePRCloseErrors, "; "))
	}
	for _, entry := range overrideBranches {
		ClearIssueArtifacts(entry.issueNumber, entry.branch, layout.WorktreeDir, o.eventLog, o.errorLog, baseBranch, req.StrandedReconcile, layout.BatchesIndexPath, layout.RepoRoot)
	}

	eventIndex := eventLogIndex{priorRunByIssue: map[int]bool{}, branchesByIssue: map[int][]string{}}
	if len(req.Issues) > 0 {
		eventIndex = readEventLogIndex(o.eventLog)
	}

	phaseStarted = time.Now()
	req, err = o.resolveRunBranches(ctx, req, baseBranch)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := o.validateBatchBranchesWithIndex(ctx, req, baseBranch, eventIndex); err != nil {
		return nil, err
	}
	writePhase(coord.currentPhaseWriter(), "branch-validation", phaseStarted)

	dangerouslySkipPermissions := req.DangerouslySkipPermissions
	if dangerouslySkipPermissions == nil {
		dangerouslySkipPermissions = &isContainer
	}

	strandedReconcile := true
	if req.StrandedReconcile != nil {
		strandedReconcile = *req.StrandedReconcile
	}

	if len(req.Issues) == 0 && (req.PromptConfig.PromptFlag != "" || req.PromptConfig.TemplateFlag != "" || req.PromptConfig.TaskPrompt != "") {
		return o.runPromptOnly(ctx, cfg, agentName, agentCfg, newBatchIdentityResolver(o, layout.RepoRoot), policy.sandboxFactory, policy.containerAlloc, req, baseBranch, startDelay, parallel, retries, runIdleTimeout, sandboxMode, containerCapacityForLog, req.ContainerCapacitySet, maxContainersForLog, req.MaxContainersSet, *dangerouslySkipPermissions, strandedReconcile, coord, layout)
	}

	startGate := newBatchStartGate(effectiveParallel, startDelay, o.runSessionOpts.startWaiterQueued)
	var wg sync.WaitGroup
	results := make([]AgentRunResult, len(req.Issues))
	var mu sync.Mutex
	// usageLimitGate pauses admission of not-yet-started rows once any row
	// reports provider usage-limit exhaustion. Quota is global per preset, so
	// launching another agent against the same exhausted quota only burns
	// retries. Paused rows emit run.capacity_queued and stay non-terminal
	// until resume via normal admission. RunBatch-local only.
	quotaGate := newBatchQuotaGate()
	failureCount := 0
	abortedCount := 0
	statuses := make(map[int]string, len(req.Issues))
	// returnedAborts holds, per row returned unfinished to the batch, the
	// selected abort application for its Run, so a later abort applies the
	// same terminal as the row's own fence. Guarded by mu.
	returnedAborts := make([]func(context.Context) AgentRunResult, len(req.Issues))
	// abortReturned aborts an unfinished row whose goroutine returned it to
	// the batch, applying the abort selected when it returned. Every path that
	// stores an unfinished result registers that abort. Callers hold mu.
	abortReturned := func(ctx context.Context, idx, issueNum int) {
		abort := returnedAborts[idx]
		if abort == nil {
			return
		}
		returnedAborts[idx] = nil
		results[idx] = abort(ctx)
		statuses[issueNum] = results[idx].Status
		abortedCount++
	}
	completed := make(map[int]chan struct{}, len(req.Issues))
	yielded := make(map[int]chan struct{}, len(req.Issues))
	for _, num := range req.Issues {
		completed[num] = make(chan struct{})
		yielded[num] = make(chan struct{})
	}

	batchIdentityResolver := newBatchIdentityResolver(o, layout.RepoRoot)
	issueBatch, err := issueBatchLocation(layout, req)
	if err != nil {
		return nil, fmt.Errorf("resolve batch location: %w", err)
	}
	issueBatchID := issueBatch.ID
	claims := make(map[int]*daemon.RunClaim, len(ordered))
	for _, num := range ordered {
		id := strings.TrimSpace(req.RunIDs[num])
		if id == "" {
			id = buildRunID(num, req.RunTS, req.RunShortID)
		}
		claim, err := daemon.ClaimRun(layout.SandmanDir, id)
		if err != nil {
			for _, held := range claims {
				_ = held.Close()
			}
			return nil, fmt.Errorf("claim run %s: %w", id, err)
		}
		claims[num] = claim
	}
	defer func() {
		for _, claim := range claims {
			_ = claim.Close()
		}
	}()
	claimedStates := map[string]events.RunState{}
	if o.eventLog != nil {
		var err error
		claimedStates, err = events.ReadRunStates(o.eventLog)
		if err != nil {
			return nil, fmt.Errorf("read lifecycle under run claims: %w", err)
		}
	}
	recoveryRejected := map[int]bool{}
	var waitOwnersMu sync.Mutex
	var waitOwners []*waitOwner
	trackWaitOwner := func(owner *waitOwner) {
		waitOwnersMu.Lock()
		waitOwners = append(waitOwners, owner)
		waitOwnersMu.Unlock()
	}
	ownerPulse := func(id string) <-chan time.Time {
		if o.runSessionOpts.waitOwnerPulse != nil {
			return o.runSessionOpts.waitOwnerPulse(id)
		}
		return nil
	}
	defer func() {
		for _, owner := range waitOwners {
			owner.close()
		}
	}()
	recoveryNow := func() time.Time {
		if o.runSessionOpts.now != nil {
			return o.runSessionOpts.now().UTC()
		}
		return time.Now().UTC()
	}
	for issue, recovery := range req.RecoveryWaits {
		if claimedStates[recovery.RunID].IsTerminal() {
			continue
		}
		state := claimedStates[recovery.RunID]
		if !state.IsActive() || state.HasStarted() && !state.IsAwaiting() && !state.IsCapacityQueued() {
			recoveryRejected[issue] = true
			continue
		}
		currentBatch, err := daemon.ResolveBatchLocation(layout, recovery.BatchID)
		if err != nil || currentBatch.ID == "" {
			recoveryRejected[issue] = true
			continue
		}
		current, err := daemon.ReadRunWaitAt(layout, currentBatch, recovery.RunID)
		if os.IsNotExist(err) && !recovery.RecoveryEventAt.IsZero() {
			if eventWait, valid := recoveryWaitFromEvent(claimedStates[recovery.RunID]); valid && eventWait.RecoveryEventAt.Equal(recovery.RecoveryEventAt) && eventWait.RecoverableAt(recoveryNow()) {
				current = eventWait
				currentBatch, err = daemon.ResolveBatchLocation(layout, current.BatchID)
				if err == nil {
					current.BatchID = currentBatch.ID
					err = daemon.RenewRunWait(layout, currentBatch, current, recoveryNow())
				}
			}
		}
		if err != nil || current.Issue != issue {
			recoveryRejected[issue] = true
			continue
		}
		reconciled, changed, valid := reconcileRecoveryWait(current, claimedStates[recovery.RunID])
		if !valid || !reconciled.RecoverableAt(recoveryNow()) {
			recoveryRejected[issue] = true
			continue
		}
		if changed {
			if err := daemon.RenewRunWait(layout, currentBatch, reconciled, recoveryNow()); err != nil {
				recoveryRejected[issue] = true
				continue
			}
			current = reconciled
		}
		newBatch, err := rowWaitBatch(layout, issueBatch, current.RunID)
		if err != nil {
			recoveryRejected[issue] = true
			continue
		}
		current, err = daemon.TransferRunWait(layout, currentBatch, newBatch, current.RunID, recoveryNow())
		if err != nil {
			recoveryRejected[issue] = true
			continue
		}
		req.RecoveryWaits[issue] = current
		if !current.InitialAdmission {
			if req.ReadyContinuations == nil {
				req.ReadyContinuations = map[int]bool{}
			}
			req.ReadyContinuations[issue] = current.Ready
		}
		if current.UsageLimitProbe && !claimedStates[current.RunID].IsTerminal() {
			quotaGate.report(issue, AgentRunResult{Status: "await", UsageLimitReached: true}, true)
		}
	}

	// Graceful shutdown: each per-session supervisor (spawned in
	// execute / executePromptOnly) owns the signal/kill of its own
	// process. This batch-wide goroutine only fans in: once ctx
	// fires, it waits for every supervisor's done channel to close,
	// so RunBatch returns as soon as every process is actually gone
	// instead of after a wall-clock sleep.
	shutdownDone := make(chan struct{})
	defer close(shutdownDone)

	go func() {
		select {
		case <-ctx.Done():
		case <-shutdownDone:
			return
		}

		for _, done := range coord.snapshotShutdownSupervisors() {
			<-done
		}
	}()

	// Start-order lock: serializes ready goroutines in spawn order when
	// effective start capacity is 1. Each goroutine receives a turn at spawn
	// time and waits for its turn before proceeding, so issue N+1 cannot start
	// before issue N has finished when only one AgentRun can run at a time.
	// Skipped goroutines (e.g. blocked dependents) record their turn as
	// completed on return; advanceTurn consumes consecutive completed turns so
	// a later return never strands an earlier outstanding turn.
	var turnMu sync.Mutex
	var turnCond = sync.NewCond(&turnMu)
	servingTurn := 0
	completedTurns := make(map[int]struct{})

	for turn, num := range ordered {
		wg.Add(1)
		runID := strings.TrimSpace(req.RunIDs[num])
		if runID == "" {
			runID = buildRunID(num, req.RunTS, req.RunShortID)
		}
		recoveredWait, recovering := req.RecoveryWaits[num]
		queueWriteFailed := false
		if o.eventLog != nil && !recoveryRejected[num] && !claimedStates[runID].IsTerminal() && !(recovering && !recoveredWait.InitialAdmission && !recoveredWait.Ready) && (recovering && recoveredWait.InitialAdmission || req.ReadyContinuations[num] || len(dependencies[num]) > 0 || (effectiveParallel > 0 && effectiveParallel < len(req.Issues))) {
			queuedPayload := map[string]any{"blocked_by": dependencies[num]}
			if title, ok := req.IssueTitles[num]; ok && title != "" {
				queuedPayload["issue_title"] = title
			} else if issue, err := o.githubClient.FetchIssue(ctx, num); err == nil && issue != nil {
				queuedPayload["issue_title"] = issue.Title
			}
			if issueBatchID != "" {
				queuedPayload["batch_id"] = issueBatchID
			}
			queuedType := "run.queued"
			queuedPayload["initial_admission"] = true
			if req.ReadyContinuations[num] {
				queuedType = "run.capacity_queued"
				queuedPayload["ready_continuation"] = true
				queuedPayload["branch"] = req.Branches[num]
				queuedPayload["base_branch"] = req.BaseBranches[num]
				queuedPayload["previous_run_id"] = req.PreviousRunIDs[num]
				queuedPayload["previous_run_batch_id"] = req.PreviousRunBatchIDs[num]
				// Restart admission republishes capacity readiness before the
				// row driver can observe the Run. Carry forward a selected retry
				// handoff so this ownership event does not erase its bound if the
				// admission observation encounters another GitHub outage.
				if retry, selected := selectedOrdinaryRetry(o.eventLog, runID); selected {
					queuedPayload[ordinaryRetryKey] = retry.payload()
				}
			}
			if err := o.eventLog.Log(events.Event{
				Type:      queuedType,
				Timestamp: time.Now(),
				RunID:     runID,
				Issue:     num,
				IssueRef:  issueRef(num),
				Payload:   queuedPayload,
			}); err != nil {
				queueWriteFailed = true
				fmt.Fprintf(o.errorLog, "persist admission ownership for run %s: %v\n", runID, err)
			}
		}
		go func(idx, issueNum int, blockers []int, turn int, runID string, queueWriteFailed bool) {
			defer wg.Done()
			defer close(completed[issueNum])
			defer func() {
				mu.Lock()
				terminal := events.RunStatusFromPayload(results[idx].Status).IsTerminal()
				mu.Unlock()
				// Returning an await leaves logical ownership alive. Only a
				// terminal owner or explicit batch cancellation releases its pause.
				if terminal || ctx.Err() != nil {
					quotaGate.retire(issueNum)
				}
			}()
			_, recoveringRow := req.RecoveryWaits[issueNum]
			mode := req.IssueMode(issueNum)
			renderCfg := req.PromptConfig
			if mode == ModeContinue {
				if taskPrompt, ok := req.TaskPrompts[issueNum]; ok {
					renderCfg.TaskPrompt = taskPrompt
				}
			}
			issueBaseBranch := baseBranch
			if mode == ModeContinue || recoveringRow {
				if perIssueBaseBranch, ok := req.BaseBranches[issueNum]; ok && strings.TrimSpace(perIssueBaseBranch) != "" {
					issueBaseBranch = perIssueBaseBranch
				}
			}

			row := RowSpec{
				IssueNumber:         issueNum,
				Mode:                mode,
				Branches:            req.Branches,
				PreviousRunIDs:      req.PreviousRunIDs,
				PreviousRunBatchIDs: req.PreviousRunBatchIDs,
				RunID:               runID,
				ReuseSession:        req.ReuseSession[issueNum],
				compactTask:         req.CompactTasks[issueNum],
				BaseBranch:          issueBaseBranch,
				ExternalBlockers:    req.Blocked[issueNum],
				RenderCfg:           renderCfg,
				OutputWriter:        req.OutputWriter,
				RunTS:               req.RunTS,
				RunShortID:          req.RunShortID,
				BatchID:             issueBatchID,
				BatchDir:            issueBatch.Dir,
				QualityRulesFile:    req.QualityRulesFile,
			}
			bc := BatchConfig{
				Cfg:                        cfg,
				AgentName:                  agentName,
				AgentCfg:                   agentCfg,
				Variant:                    variant,
				IdentityResolver:           batchIdentityResolver,
				Parallel:                   parallel,
				StartDelay:                 startDelay,
				Retries:                    retries,
				RunIdleTimeout:             runIdleTimeout,
				ContextRolloverLiterals:    cfg.ContextErrorPhrases,
				SandboxMode:                sandboxMode,
				ContainerCapacity:          containerCapacityForLog,
				ContainerCapacitySet:       req.ContainerCapacitySet,
				MaxContainers:              maxContainersForLog,
				MaxContainersSet:           req.MaxContainersSet,
				DangerouslySkipPermissions: *dangerouslySkipPermissions,
				StrandedReconcile:          strandedReconcile,
			}
			// The executor's parent context is the RunBatch ctx — it is only
			// cancelled by an external abort (e.g. parent ctx
			// cancellation), not by the per-issue abort or the
			// session's normal end. The supervisor in execute
			// uses it to decide whether to shut down the
			// process; a normal session end (no parent abort)
			// leaves the process alone.
			executor := o.newRunExecutorWith(ctx, bc, policy.sandboxFactory, policy.containerAlloc, coord, coord, layout)
			executor.deps.quotaProgress = quotaGate.modelProgress
			executor.deps.quotaLimit = quotaGate.limit
			// abortAdmission applies an explicit abort decided before the Run
			// reaches its execution loop through the same terminal application
			// as every other abort. A dependency cascade keeps its attribution.
			abortAdmission := func(abortedBy []int) {
				res := o.applyAbort(ctx, executor, row, AgentRunResult{}, abortedBy)
				mu.Lock()
				results[idx] = res
				statuses[issueNum] = res.Status
				abortedCount++
				mu.Unlock()
			}
			if claimedStates[runID].IsTerminal() {
				state := claimedStates[runID]
				mu.Lock()
				results[idx] = AgentRunResult{IssueNumber: issueNum, Issue: issueRef(issueNum), Status: state.Status(), Branch: state.Branch()}
				statuses[issueNum] = state.Status()
				mu.Unlock()
				return
			}
			if recoveryRejected[issueNum] || queueWriteFailed {
				abortAdmission(nil)
				return
			}
			issueCtx, issueCancel := context.WithCancel(ctx)
			coord.registerIssueCancel(issueNum, issueCancel)
			defer coord.unregisterIssueCancel(issueNum)
			defer issueCancel()
			leaseFailure := func(err error) {
				fmt.Fprintf(o.errorLog, "renew ownership for run %s: %v; aborting owned intent\n", runID, err)
				issueCancel()
				mu.Lock()
				defer mu.Unlock()
				// Active execution consumes cancellation through its ordinary abort
				// path. Returned unfinished rows still belong to this batch.
				if results[idx].Status != "" && !events.RunStatusFromPayload(results[idx].Status).IsTerminal() {
					abortReturned(issueCtx, idx, issueNum)
				}
			}
			leaseRetry := func(err error) {
				fmt.Fprintf(o.errorLog, "warning: renew ownership for run %s: %v; retrying while the last lease is valid\n", runID, err)
			}
			rowTerminal := func() bool {
				mu.Lock()
				defer mu.Unlock()
				return events.RunStatusFromPayload(results[idx].Status).IsTerminal()
			}

			turnControl := &rowTurnController{
				enabled: effectiveParallel == 1, turn: turn, mu: &turnMu, cond: turnCond,
				servingTurn: &servingTurn, completedTurns: completedTurns,
			}
			defer turnControl.Advance()
			if req.ReadyContinuations[issueNum] || recoveringRow && !req.RecoveryWaits[issueNum].InitialAdmission {
				// Observation is slot-free. Started waiting rows compete through
				// the start gate only when their selected action needs execution.
				turnControl.Advance()
			}
			var initialOwner *waitOwner
			if !claimedStates[runID].HasStarted() {
				initialBatch, err := rowWaitBatch(layout, issueBatch, runID)
				initialBaseBranch := req.BaseBranches[issueNum]
				if initialBaseBranch == "" {
					initialBaseBranch = baseBranch
				}
				record := daemon.RunWait{Protocol: "run-wait/v1", RunID: runID, BatchID: initialBatch.ID, Issue: issueNum, Branch: req.Branches[issueNum], BaseBranch: initialBaseBranch, InitialAdmission: true, AdmissionMode: int(req.IssueMode(issueNum)), Dependencies: append([]int(nil), blockers...), ReuseSession: req.ReuseSession[issueNum], Ready: true, OperationID: "admission", PreviousRunID: req.PreviousRunIDs[issueNum], PreviousBatchID: req.PreviousRunBatchIDs[issueNum]}
				if err == nil {
					initialOwner, err = newWaitOwnerWithFailure(layout, initialBatch, record, recoveryNow, o.eventLog, ownerPulse(runID), leaseFailure, leaseRetry)
				}
				if err != nil {
					abortAdmission(nil)
					return
				}
				trackWaitOwner(initialOwner)
				defer func() {
					if initialOwner != nil && rowTerminal() {
						initialOwner.close()
					}
				}()
			}

			abortedBy := make([]int, 0, len(blockers))
			stillBlockedBy := make([]int, 0, len(blockers))
			pendingBy := make([]int, 0, len(blockers))
			for _, blocker := range blockers {
				if err := issueCtx.Err(); err != nil {
					if ctx.Err() == nil {
						break
					}
					<-completed[blocker]
				} else {
					select {
					case <-completed[blocker]:
					case <-yielded[blocker]:
						// Keep the dependent registered until its prerequisite's
						// terminal transition. Only its serial turn is released;
						// yielding must not return the dependent as queued.
						turnControl.Advance()
						select {
						case <-completed[blocker]:
						case <-issueCtx.Done():
						}
					case <-issueCtx.Done():
					}
				}
				if issueCtx.Err() != nil {
					if ctx.Err() == nil {
						break
					}
					// Whole-batch abort also stops the prerequisite. Preserve its
					// settled abort identity for the dependent's cascade evidence.
					<-completed[blocker]
				}
				mu.Lock()
				status := statuses[blocker]
				mu.Unlock()
				blockerStatus := events.RunStatusFromPayload(status)
				switch {
				case blockerStatus.IsAborted():
					abortedBy = append(abortedBy, blocker)
				case blockerStatus.IsSuccess():
					// Terminal success means the blocker is Implemented into the Base
					// branch (ADR-0069). That is the whole evidence: the blocker's GitHub
					// issue state belongs to the team's delivery flow and is not read.
				case blockerStatus.IsTerminal() && !blockerStatus.IsSuccess():
					stillBlockedBy = append(stillBlockedBy, blocker)
				default:
					// Unfinished or unknown prerequisite evidence cannot authorize
					// execution. Keep this initial admission and its durable edges.
					pendingBy = append(pendingBy, blocker)
				}
			}
			if issueCtx.Err() != nil {
				abortAdmission(abortedBy)
				return
			}
			if len(abortedBy) > 0 {
				abortAdmission(abortedBy)
				return
			}
			if len(stillBlockedBy) > 0 {
				res := AgentRunResult{IssueNumber: issueNum, Issue: issueRef(issueNum), Status: "blocked", Branch: req.Branches[issueNum]}
				logBlocked(o.eventLog, issueNum, stillBlockedBy, runID, issueBatchID)
				executor.statusLabels().needsAttention(issueCtx, issueNum)

				mu.Lock()
				results[idx] = res
				statuses[issueNum] = res.Status
				mu.Unlock()
				return
			}
			if len(pendingBy) > 0 {
				mu.Lock()
				results[idx] = AgentRunResult{IssueNumber: issueNum, Issue: issueRef(issueNum), RunID: runID, Status: "queued", Branch: req.Branches[issueNum]}
				statuses[issueNum] = "queued"
				queuedRes := results[idx]
				returnedAborts[idx] = func(ctx context.Context) AgentRunResult {
					return o.applyAbort(ctx, executor, row, queuedRes, nil)
				}
				mu.Unlock()
				return
			}
			if err := issueCtx.Err(); err != nil {
				abortAdmission(nil)
				return
			}

			if !turnControl.Advanced() && !turnControl.Wait(issueCtx, func() { abortAdmission(nil) }) {
				return
			}

			recovery, recovering := req.RecoveryWaits[issueNum]
			if recovering && !recovery.InitialAdmission {
				row.quotaAllowance = row.quotaAllowance.withProbe(recovery.UsageLimitProbe)
				probeFirst := false
				if recovery.UsageLimitProbe {
					evidence := quotaPollingEvidence(claimedStates[runID])
					row.quotaAllowance, _ = row.quotaAllowance.restoreCheckpoint(evidence, recovery.UsageLimitAccountingUnavailable)
					row.ReuseSession = row.quotaAllowance.allowSessionReuse(row.ReuseSession)
					// A continuation that takes over another batch's quota
					// wait probes once before honoring its schedule; a
					// re-entry within the batch that already owns the wait
					// (its claim, its probe's outcome) does not.
					probeFirst = !recovery.Ready && claimedStates[runID].BatchID() != issueBatchID
					if probeFirst {
						row.quotaAllowance = row.quotaAllowance.withProbeFirst()
					}
					recovery.UsageLimitProbeFirst = probeFirst
				}
				if !recovery.Ready && claimedStates[runID].AwaitEvent != nil && o.eventLog != nil {
					payload := cloneLifecycleExtras(claimedStates[runID].AwaitEvent.Payload)
					payload["batch_id"], payload["recovered"] = issueBatchID, true
					delete(payload, "usage_limit_probe_first")
					if quotaPollingEvidence(claimedStates[runID]) != nil {
						payload["usage_limit_ownership_recovery"] = true
						payload["usage_limit_wait_started_at"] = quotaWaitScheduleStartedAt(claimedStates[runID].AwaitEvent).Format(time.RFC3339Nano)
						if probeFirst {
							// The durable claim: this batch probes before the
							// recorded schedule.
							payload["usage_limit_probe_first"] = true
						}
					}
					if err := o.eventLog.Log(events.Event{Type: "run.await", Timestamp: time.Now().UTC(), RunID: runID, Issue: issueNum, IssueRef: issueRef(issueNum), Payload: payload}); err != nil {
						fmt.Fprintf(o.errorLog, "persist recovered wait ownership for run %s: %v\n", runID, err)
						abortAdmission(nil)
						return
					}
				}
			}
			clock := func() time.Time {
				if o.runSessionOpts.now != nil {
					return o.runSessionOpts.now().UTC()
				}
				return time.Now().UTC()
			}
			waitBatch, waitBatchErr := rowWaitBatch(layout, issueBatch, runID)
			waitBranch := row.Branches[issueNum]
			if waitBranch == "" {
				waitBranch = claimedStates[runID].Branch()
			}
			ownerRecord := daemon.RunWait{
				Protocol: "run-wait/v1", RunID: runID, BatchID: waitBatch.ID, Issue: issueNum,
				Branch: waitBranch, BaseBranch: issueBaseBranch, InitialAdmission: !claimedStates[runID].HasStarted(), AdmissionMode: int(row.Mode), OperationID: "admission", Ready: true,
				PreviousRunID: row.PreviousRunIDs[issueNum], PreviousBatchID: row.PreviousRunBatchIDs[issueNum],
				Dependencies: append([]int(nil), blockers...),
				ReuseSession: row.ReuseSession,
			}
			if recovering {
				ownerRecord = recovery
				ownerRecord.BatchID = waitBatch.ID
			}
			var owner *waitOwner
			ownerErr := waitBatchErr
			if ownerErr == nil {
				owner, ownerErr = newWaitOwnerWithFailure(layout, waitBatch, ownerRecord, clock, o.eventLog, ownerPulse(runID), leaseFailure, leaseRetry)
			}
			if ownerErr != nil {
				abortAdmission(nil)
				return
			}
			trackWaitOwner(owner)
			defer func() {
				if rowTerminal() {
					owner.close()
				}
			}()
			if initialOwner != nil {
				initialOwner.close()
				initialOwner = nil
			}
			defer func() {
				if err := coord.stopCommandServer(issueNum); err != nil {
					fmt.Fprintf(o.errorLog, "error: stop command server for issue %d: %v\n", issueNum, err)
				}
			}()
			var res AgentRunResult
			driverClock := rowDriverClockFunc(clock)
			runSpec, cursor := runSpecFromRow(row)
			awaiting := req.ReadyContinuations[issueNum] || recovering && !recovery.InitialAdmission
			driver := newRowDriver(executor, &batchRowDriverGates{
				startGate: startGate, quotaGate: quotaGate, owner: owner, log: o.eventLog,
				title: req.IssueTitles[issueNum], issue: issueNum, batchID: issueBatchID,
				options: o.runSessionOpts, errorLog: o.errorLog,
			}, driverClock, batchRowDriverActions{orchestrator: o, executor: executor})
			driverOutcome := driver.Drive(issueCtx, runSpec, cursor, rowDriverOptions{
				Awaiting: awaiting, Ready: req.ReadyContinuations[issueNum],
				ReleaseAwaitCapacity: o.runSessionOpts.releaseAwaitCapacity,
				Recovering:           recovering, NextPollAt: recovery.NextPollAt,
				AdvanceTurn:  turnControl.Advance,
				OnYield:      func() { close(yielded[issueNum]) },
				PollInterval: func(poll int) time.Duration { return awaitPollInterval(o.runSessionOpts, poll) },
			})
			res = driverOutcome.Result
			row = runSpec.row(driverOutcome.Cursor)
			if driverOutcome.Err != nil {
				res = o.applyAbort(issueCtx, executor, row, res, nil)
			}
			mu.Lock()
			results[idx] = res
			statuses[issueNum] = res.Status
			resStatus := events.RunStatusFromPayload(res.Status)
			if !resStatus.IsTerminal() {
				abortRow, abortRes := row, res
				returnedAborts[idx] = func(ctx context.Context) AgentRunResult {
					return o.applyAbort(ctx, executor, abortRow, abortRes, nil)
				}
			}
			if resStatus.IsFailure() {
				failureCount++
			}
			if resStatus.IsAborted() {
				abortedCount++
			}
			mu.Unlock()
		}(inputIndex[num], num, dependencies[num], turn, runID, queueWriteFailed)
	}

	wg.Wait()
	if ctx.Err() != nil {
		// The batch retains RunID claims through this final cancellation fence.
		// A returned await/initial queue is still unfinished owned intent;
		// preserve terminal siblings and prevent later grace-based reclamation.
		// Wait owners still renew here, so a lease failure may race this fence.
		mu.Lock()
		for i := range results {
			if events.RunStatusFromPayload(results[i].Status).IsTerminal() {
				continue
			}
			abortReturned(ctx, i, req.Issues[i])
		}
		mu.Unlock()
	}

	if policy.mode == "docker" || policy.mode == "podman" {
		for _, result := range results {
			if strings.TrimSpace(result.Branch) == "" {
				continue
			}
			worktreePath := filepath.Join(layout.WorktreeDir, result.Branch)
			if err := sandbox.RestoreWorktreeGitPaths(layout.RepoRoot, worktreePath); err != nil && o.eventLog != nil {
				_ = o.eventLog.Log(events.Event{
					Type:      "run.warning",
					Timestamp: time.Now(),
					Issue:     result.IssueNumber,
					IssueRef:  result.Issue,
					Payload: map[string]any{
						"branch":  result.Branch,
						"message": err.Error(),
					},
				})
			}
		}
	}

	o.badgeHooker.MaybeSuggestBadge(ctx, results)

	if abortedCount > 0 {
		return &Result{Runs: results}, fmt.Errorf("%d of %d runs aborted: %w", abortedCount, len(req.Issues), ErrAborted)
	}
	if failureCount > 0 {
		return &Result{Runs: results}, fmt.Errorf("%d of %d runs failed", failureCount, len(req.Issues))
	}

	return &Result{Runs: results}, nil
}

func (o *Orchestrator) resolveSandboxExecutionPolicy(ctx context.Context, cfg *config.Config, agentCfg config.Agent, req Request, sandboxMode string) (*sandboxExecutionPolicy, error) {
	startOpts, err := buildStartOptions(agentCfg, o.lookupEnv)
	if err != nil {
		return nil, err
	}
	repoRoot := o.requestRepoRoot(req)
	rm := sandbox.DetectRemoteScheme(repoRoot)
	if rm == "ssh" {
		startOpts.SSH = true
	}
	startOpts.RemoteScheme = rm
	startOpts.WorktreeDir = paths.NewLayout(cfg, repoRoot).WorktreeDir
	if sandboxMode == "podman" {
		startOpts.HostPorts = slices.Clone(cfg.SandboxHostPorts)
	}

	sbFactory := o.sandboxFactory
	if sbFactory == nil {
		switch sandboxMode {
		case "docker", "podman":
			sbFactory = SharedContainerSandboxFactory{Binary: sandboxMode, RepoPath: repoRoot}
		default:
			sbFactory = defaultSandboxFactory{}
		}
	}

	if sandboxMode != "docker" && sandboxMode != "podman" {
		return &sandboxExecutionPolicy{mode: sandboxMode, sandboxFactory: sbFactory}, nil
	}

	if req.RequireDockerfile {
		dockerfilePath := filepath.Join(repoRoot, ".sandman", "Dockerfile")
		if _, err := os.Stat(dockerfilePath); err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf(".sandman/Dockerfile not found at %s; container mode requires a Dockerfile in the .sandman directory", dockerfilePath)
			}
			return nil, fmt.Errorf("check .sandman/Dockerfile: %w", err)
		}
	}

	if err := scaffold.ValidateDockerfileMetadata(repoRoot, cfg.BuildTools, requiredDockerfileAgents(agentCfg)); err != nil {
		return nil, err
	}

	containerCapacity := cfg.ContainerCapacity
	if containerCapacity < 0 {
		return nil, fmt.Errorf("container_capacity must be 0 or greater")
	}
	if req.ContainerCapacitySet {
		if req.ContainerCapacity < 0 {
			return nil, fmt.Errorf("container_capacity must be 0 or greater")
		}
		containerCapacity = req.ContainerCapacity
	}

	maxContainers := cfg.MaxContainers
	if req.MaxContainersSet {
		maxContainers = req.MaxContainers
	}
	if maxContainers < 0 {
		return nil, fmt.Errorf("max_containers must be 0 or greater")
	}

	cleanup, err := PrepareContainerConfigMounts(ctx, repoRoot, req.RunDir, &startOpts, o.lookupGHToken)
	if err != nil {
		return nil, fmt.Errorf("prepare container config mounts: %w", err)
	}

	containerFactory := o.containerRuntimeFactory
	if containerFactory == nil {
		containerFactory = defaultContainerRuntimeFactory{}
	}
	starter := containerFactory.New(sandboxMode)
	image, err := starter.BuildImage(ctx, repoRoot)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("build container image: %w", err)
	}
	pool := newContainerPool(starter, image, repoRoot, startOpts, containerCapacity, maxContainers)
	pool.credentials = newCredentialSync(startOpts.ConfigMounts, credentialFiles(agentCfg))
	return &sandboxExecutionPolicy{
		mode:           sandboxMode,
		sandboxFactory: sbFactory,
		containerAlloc: pool,
		close: func() {
			_ = pool.Close()
			// The final agreement must land before the snapshot is removed.
			_ = pool.credentials.Reconcile()
			cleanup()
		},
	}, nil
}

func logBlocked(eventLog events.EventLog, issueNum int, blockers []int, runID string, batchID string) {
	if eventLog == nil {
		return
	}
	payload := map[string]any{"blocked_by": blockers}
	if batchID != "" {
		payload["batch_id"] = batchID
	}
	_ = eventLog.Log(events.Event{
		Type:      "run.blocked",
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     issueNum,
		IssueRef:  issueRef(issueNum),
		Payload:   payload,
	})
}

func (o *Orchestrator) logAborted(issueNum int, runID string, abortedBy []int) {
	if o.eventLog == nil {
		return
	}
	payload := map[string]any{"status": "aborted"}
	if len(abortedBy) > 0 {
		payload["aborted_by"] = abortedBy
	}
	if err := o.eventLog.Log(events.Event{
		Type:      "run.aborted",
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     issueNum,
		IssueRef:  issueRef(issueNum),
		Payload:   payload,
	}); err != nil {
		fmt.Fprintf(o.errorLog, "event log write failed: run.aborted (issue=%d run=%s): %v\n", issueNum, runID, err)
	}
}

// applyAbort applies an explicit abort decision. A Run the event log shows as
// started receives the shared terminal application, so its event, artifact
// manifest and worktree evidence match every other terminal decision. The
// abort decision itself selects run.aborted, even when the phase that
// requested it failed without cancellation. A Run that never started records only the abort.
// An unreadable event log cannot prove the Run unstarted, so it receives the
// shared application too. A dependency cascade's abortedBy attribution is
// recorded either way.
func (o *Orchestrator) applyAbort(ctx context.Context, executor *runExecutor, row RowSpec, res AgentRunResult, abortedBy []int) AgentRunResult {
	started := true
	if o.eventLog != nil {
		states, err := events.ReadRunStates(o.eventLog)
		if err != nil {
			fmt.Fprintf(o.errorLog, "warning: read run state before aborting run %s: %v\n", row.RunID, err)
		} else {
			started = states[row.RunID].HasStarted()
		}
	}
	if started {
		var extras map[string]any
		if len(abortedBy) > 0 {
			extras = map[string]any{"aborted_by": abortedBy}
		}
		res = executor.abortObserved(ctx, row, extras)
		// An explicit abort is not a stall: it hands the work item back to its
		// operator, so needs-attention no longer holds. This runs after the
		// abort's event, started or not.
		executor.issueStatusLabels(row).clearAttention(ctx, row.IssueNumber)
		return res
	}
	o.logAborted(row.IssueNumber, row.RunID, abortedBy)
	res.IssueNumber, res.Issue, res.Status = row.IssueNumber, issueRef(row.IssueNumber), "aborted"
	if res.Branch == "" {
		res.Branch = row.Branches[row.IssueNumber]
	}
	executor.issueStatusLabels(row).clearAttention(ctx, row.IssueNumber)
	return res
}

// mapRetryReason picks the closed-vocabulary reason for a run.retry emit
// from the previous attempt's status, the heartbeat-trips signal, and the
// parent context. The vocabulary (agent-stalled, agent-failed,
// sandbox-timeout, kill-timeout, manual, context-exhausted) is locked in
// ADR-0030 and the context-rollover contract
// and must not be silently extended. If a future code path
// surfaces a status that does not map to a known arm, the function
// panics so the new condition is added to the ADR and the mapping
// explicitly, rather than collapsing to an empty string that violates
// the slice-3 contract "never null, never empty" (#1501 acceptance #3).
func mapRetryReason(previousStatus string, abortedByHeartbeat bool, parentCtx context.Context) string {
	switch previousStatus {
	case "failure":
		return "agent-failed"
	case "aborted":
		if abortedByHeartbeat {
			return "agent-stalled"
		}
		if parentCtx != nil && parentCtx.Err() != nil {
			return "kill-timeout"
		}
	}
	panic(fmt.Sprintf("mapRetryReason: unmapped previous_status=%q abortedByHeartbeat=%v; add a vocabulary arm via ADR-0035", previousStatus, abortedByHeartbeat))
}

// logRetry writes a run.retry event at the top of a retry iteration. It is
// called from runOnce for both the issue-driven and prompt-only loops, with
// attempt (1-indexed, the about-to-start attempt), maxAttempts, and the
// status of the previous iteration passed through verbatim. branch is the
// run's branch; logPath is the per-run log file the heartbeat and the retry
// event both tail. issueNumber == 0 denotes a prompt-only run, matching the
// existing prompt-only convention (issue: 0 in the JSON payload). No-op when
// the orchestrator has no event log.
func logRetry(eventLog events.EventLog, runID, branch string, attempt, maxAttempts int, previousStatus, reason, logPath string, issueNumber int) {
	if eventLog == nil {
		return
	}
	event := events.Event{
		Type:      "run.retry",
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     issueNumber,
		Payload: map[string]any{
			"attempt":         attempt,
			"max_attempts":    maxAttempts,
			"previous_status": previousStatus,
			"reason":          reason,
			"branch":          branch,
			"last_log_lines":  readRetryLogLines(logPath, 3),
		},
	}
	if issueNumber > 0 {
		event.IssueRef = issueRef(issueNumber)
	}
	_ = eventLog.Log(event)
}

// requiredDockerfileAgents returns the agent presets a container run needs the
// image to install: the preset of the run's agent, and the owner of the model's
// provider when another preset owns it, because that launch borrows the owner's
// CLI and credentials.
func requiredDockerfileAgents(runAgentCfg config.Agent) []string {
	var required []string
	if runAgentCfg.Preset != "" {
		required = append(required, runAgentCfg.Preset)
	}
	if owner, ok := config.ModelProviderOwner(runAgentCfg.Model); ok && owner != runAgentCfg.Preset {
		required = append(required, owner)
	}
	return required
}

// buildStartOptions resolves container start options for agentCfg.
// lookupEnv reads the host environment; it only decides whether a preset
// credential variable is present, and its value is never copied.
func buildStartOptions(agentCfg config.Agent, lookupEnv func(string) (string, bool)) (sandbox.StartOptions, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	opts := sandbox.StartOptions{}

	if uid := os.Getuid(); uid >= 0 {
		opts.UserID = fmt.Sprintf("%d", uid)
	}

	if home, err := os.UserHomeDir(); err == nil {
		gitConfig := filepath.Join(home, ".gitconfig")
		if _, err := os.Stat(gitConfig); err == nil {
			opts.GitConfigPath = gitConfig
		}

		gitConfigDir := filepath.Join(home, ".config", "git")
		if _, err := os.Stat(gitConfigDir); err == nil {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, gitConfigDir)
		}

		ghConfig := filepath.Join(home, ".config", "gh")
		if _, err := os.Stat(ghConfig); err == nil {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, ghConfig)
		}
	}

	for _, dir := range agentCfg.ConfigDirs {
		expanded, err := expandPath(dir)
		if err != nil {
			return sandbox.StartOptions{}, fmt.Errorf("expand config dir %q: %w", dir, err)
		}
		if expanded != "" {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, expanded)
		}
	}

	for _, file := range agentCfg.ConfigFiles {
		expanded, err := expandPath(file)
		if err != nil {
			return sandbox.StartOptions{}, fmt.Errorf("expand config file %q: %w", file, err)
		}
		if expanded != "" {
			opts.AgentConfigFiles = append(opts.AgentConfigFiles, expanded)
		}
	}

	if err := addPresetStartOptions(&opts, agentCfg.Preset, lookupEnv); err != nil {
		return sandbox.StartOptions{}, err
	}

	// A launch that borrows another agent's auth (a model of a provider that
	// agent owns) gets that agent's config, live mounts and credential
	// handling, exactly as its own launch would; nothing else does.
	for _, owner := range agentCfg.Borrows {
		if err := addBorrowedStartOptions(&opts, owner, lookupEnv); err != nil {
			return sandbox.StartOptions{}, err
		}
	}

	return opts, nil
}

// addPresetStartOptions adds what the built-in preset itself contributes to a
// container launch: snapshot excludes, live mounts, and the credential env by
// name with its credential files kept out of the snapshot. A name that is not
// a built-in preset adds nothing.
func addPresetStartOptions(opts *sandbox.StartOptions, presetName string, lookupEnv func(string) (string, bool)) error {
	preset, ok := config.BuiltInAgentPresets[presetName]
	if !ok {
		return nil
	}
	expanded, err := expandPaths(preset.SnapshotExcludes, "snapshot exclude")
	if err != nil {
		return err
	}
	opts.AgentConfigExcludes = append(opts.AgentConfigExcludes, expanded...)

	expanded, err = expandPaths(preset.LiveMounts, "live mount")
	if err != nil {
		return err
	}
	opts.LiveMounts = append(opts.LiveMounts, expanded...)

	expanded, err = expandPaths(preset.LiveMountDirs, "live mount directory")
	if err != nil {
		return err
	}
	opts.LiveMounts = append(opts.LiveMounts, expanded...)
	opts.LiveMountDirs = append(opts.LiveMountDirs, expanded...)

	if name := preset.CredentialEnv; name != "" {
		if value, ok := lookupEnv(name); ok && strings.TrimSpace(value) != "" {
			expanded, err = expandPaths(preset.CredentialFiles, "credential file")
			if err != nil {
				return err
			}
			opts.PassEnv = append(opts.PassEnv, name)
			opts.AgentConfigExcludes = append(opts.AgentConfigExcludes, expanded...)
		}
	}
	return nil
}

// addBorrowedStartOptions adds the container auth of an owner agent whose
// model provider the launch uses: its resolved config dirs and files, which
// the launch's own agent may already mount, and its preset's contribution.
func addBorrowedStartOptions(opts *sandbox.StartOptions, owner config.Agent, lookupEnv func(string) (string, bool)) error {
	dirs, err := expandPaths(owner.ConfigDirs, "config dir")
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if !slices.Contains(opts.AgentConfigDirs, dir) {
			opts.AgentConfigDirs = append(opts.AgentConfigDirs, dir)
		}
	}
	files, err := expandPaths(owner.ConfigFiles, "config file")
	if err != nil {
		return err
	}
	for _, file := range files {
		if !slices.Contains(opts.AgentConfigFiles, file) {
			opts.AgentConfigFiles = append(opts.AgentConfigFiles, file)
		}
	}
	return addPresetStartOptions(opts, owner.Preset, lookupEnv)
}

// credentialFiles returns the host credential files of agentCfg's preset, and
// of the agents whose auth the launch borrows, whose snapshot copies are
// reconciled with the host.
func credentialFiles(agentCfg config.Agent) []string {
	var files []string
	for _, presetName := range append([]string{agentCfg.Preset}, borrowedPresets(agentCfg)...) {
		preset, ok := config.BuiltInAgentPresets[presetName]
		if !ok {
			continue
		}
		expanded, err := expandPaths(preset.CredentialFiles, "credential file")
		if err != nil {
			continue
		}
		for _, file := range expanded {
			if !slices.Contains(files, file) {
				files = append(files, file)
			}
		}
	}
	return files
}

func borrowedPresets(agentCfg config.Agent) []string {
	presets := make([]string, 0, len(agentCfg.Borrows))
	for _, owner := range agentCfg.Borrows {
		presets = append(presets, owner.Preset)
	}
	return presets
}

func expandPaths(paths []string, label string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		expanded, err := expandPath(p)
		if err != nil {
			return nil, fmt.Errorf("expand %s %q: %w", label, p, err)
		}
		if expanded != "" {
			out = append(out, expanded)
		}
	}
	return out, nil
}

func expandPath(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}

// requestRepoRoot is the repository root a Request's relative RunDir and
// Batch locations resolve against: the root its caller resolved, else the
// orchestrator's own.
func (o *Orchestrator) requestRepoRoot(req Request) string {
	if root := strings.TrimSpace(req.RepoRoot); root != "" {
		return root
	}
	return o.layout.RepoRoot
}

// runSingleRow is the elevated seam for one issue-driven AgentRun. It builds a
// runExecutor (the E2-decoupled constructor/test seam) and delegates to
// Execute, which discriminates on IssueNumber>0 and runs the issue-driven
// lifecycle. parentCtx is the RunBatch ctx (the ctx that owns this whole
// batch); the supervisor uses it to distinguish external abort from normal
// session end. Retained as a thin wrapper so the test call sites that still
// cross the positional shim (#2231) keep compiling unchanged.
func (o *Orchestrator) runSingleRow(ctx context.Context, parentCtx context.Context, row RowSpec, bc BatchConfig, sbFactory SandboxFactory, containerAlloc containerAllocator) (AgentRunResult, bool) {
	coord := newBatchCoordinator(nil)
	run, cursor := runSpecFromRow(row)
	return o.newRunExecutorWith(parentCtx, bc, sbFactory, containerAlloc, coord, coord, o.layout).ExecuteRun(ctx, run, cursor)
}

// recheckBlockedBy returns the blockers that still hold a launch back, in the
// order they were given. Each state is read fresh, and the same predicate as
// dependency resolution decides which blockers are satisfied, judged against
// the row's own Base branch: a Run cut from another Base is not released by a
// blocker Implemented elsewhere. A failed read fails the launch rather than
// guessing a verdict.
func recheckBlockedBy(ctx context.Context, githubClient github.Client, blockers []int, baseBranch string) ([]int, error) {
	blockers = uniqueIssues(blockers)
	if len(blockers) == 0 {
		return nil, nil
	}

	states := make(map[int]string, len(blockers))
	for _, blocker := range blockers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		state, err := fetchIssueState(ctx, githubClient, blocker)
		if err != nil {
			return nil, fmt.Errorf("fetch blocker issue %d: %w", blocker, err)
		}
		states[blocker] = state
	}

	satisfied, err := newBlockerSatisfaction(githubClient, explicitBaseBranch(baseBranch)).satisfied(ctx, states)
	if err != nil {
		return nil, err
	}
	blockedBy := make([]int, 0, len(blockers))
	for _, blocker := range blockers {
		if !satisfied[blocker] {
			blockedBy = append(blockedBy, blocker)
		}
	}
	return blockedBy, nil
}

func fetchIssueContent(ctx context.Context, client github.Client, number int) (*github.Issue, error) {
	if contentClient, ok := client.(github.IssueContentFetcher); ok {
		return contentClient.FetchIssueContent(ctx, number)
	}
	return client.FetchIssue(ctx, number)
}

func fetchIssueState(ctx context.Context, client github.Client, number int) (string, error) {
	if stateClient, ok := client.(github.IssueStateFetcher); ok {
		return stateClient.FetchIssueState(ctx, number)
	}
	issue, err := client.FetchIssue(ctx, number)
	if err != nil {
		return "", err
	}
	if issue == nil {
		return "", nil
	}
	return issue.State, nil
}

func resetRetryBranch(opts runSessionOptions, ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error {
	if opts.retryReset != nil {
		return opts.retryReset(ctx, sb, branch, baseBranch)
	}

	var output bytes.Buffer
	command := fmt.Sprintf("git reset --hard && git checkout -f -B %s %s && git clean -fd", shellenv.Quote(branch), shellenv.Quote(baseBranch))
	if err := sb.Exec(ctx, command, &output, &output); err != nil {
		return fmt.Errorf("reset retry branch: %w\n%s", err, output.String())
	}
	return nil
}

func (o *Orchestrator) runPromptOnly(ctx context.Context, cfg *config.Config, agentName string, agentCfg config.Agent, identityResolver *gitIdentityResolver, sbFactory SandboxFactory, containerAlloc containerAllocator, req Request, baseBranch string, startDelay time.Duration, parallel int, retries int, runIdleTimeout int, sandboxMode string, containerCapacity int, containerCapacitySet bool, maxContainers int, maxContainersSet bool, dangerouslySkipPermissions bool, strandedReconcile bool, coord runCoordination, layout paths.Layout) (*Result, error) {
	branch := promptOnlyBranch(req.PromptConfig)
	variant := strings.TrimSpace(req.Variant)
	if !req.VariantSet && variant == "" {
		if req.Review {
			variant = cfg.EffectiveReviewVariant()
		} else {
			variant = strings.TrimSpace(cfg.Variant)
		}
	}
	promptOnlyBatch, err := promptOnlyBatchLocation(layout, req.BatchTS, req.BatchShortID, req.RunID, req.RunDir)
	if err != nil {
		return nil, fmt.Errorf("resolve prompt-only batch: %w", err)
	}
	row := RowSpec{
		IssueNumber:         req.IssueNumber,
		Mode:                req.IssueMode(0),
		Branches:            map[int]string{0: branch},
		PreviousRunIDs:      req.PreviousRunIDs,
		PreviousRunBatchIDs: req.PreviousRunBatchIDs,
		ReuseSession:        req.ReuseSession[0],
		BaseBranch:          baseBranch,
		RenderCfg:           req.PromptConfig,
		OutputWriter:        req.OutputWriter,
		BatchID:             promptOnlyBatch.ID,
		BatchDir:            promptOnlyBatch.Dir,
		BatchTS:             req.BatchTS,
		BatchShortID:        req.BatchShortID,
		RunID:               req.RunID,
		UserProvidedRunID:   req.RunID,
		Review:              req.Review,
		ReviewHeadSHA:       req.ReviewHeadSHA,
		PRNumber:            req.PRNumber,
		ReviewFocus:         req.ReviewFocus,
		PortalHidden:        req.PortalHidden,
		QualityRulesFile:    req.QualityRulesFile,
	}
	bc := BatchConfig{
		Cfg:                        cfg,
		AgentName:                  agentName,
		AgentCfg:                   agentCfg,
		Variant:                    variant,
		IdentityResolver:           identityResolver,
		Parallel:                   parallel,
		StartDelay:                 startDelay,
		Retries:                    retries,
		RunIdleTimeout:             runIdleTimeout,
		SandboxMode:                sandboxMode,
		ContainerCapacity:          containerCapacity,
		ContainerCapacitySet:       containerCapacitySet,
		MaxContainers:              maxContainers,
		MaxContainersSet:           maxContainersSet,
		DangerouslySkipPermissions: dangerouslySkipPermissions,
		StrandedReconcile:          strandedReconcile,
		ContextRolloverLiterals:    cfg.ContextErrorPhrases,
	}
	commander, ok := coord.(daemon.IssueCommander)
	if !ok {
		return nil, fmt.Errorf("batch coordination does not support commands")
	}
	run, cursor := runSpecFromRow(row)
	result, started := o.newRunExecutorWith(ctx, bc, sbFactory, containerAlloc, coord, commander, layout).ExecuteRun(ctx, run, cursor)
	if !started {
		if result.OperationalError != nil {
			return &Result{Runs: []AgentRunResult{result}}, fmt.Errorf("prompt-only run failed: %w", result.OperationalError)
		}
		return &Result{Runs: []AgentRunResult{result}}, fmt.Errorf("prompt-only run failed")
	}
	resultStatus := events.RunStatusFromPayload(result.Status)
	if resultStatus.IsAborted() {
		return &Result{Runs: []AgentRunResult{result}}, fmt.Errorf("prompt-only run aborted: %w", ErrAborted)
	}
	if !resultStatus.IsSuccess() {
		return &Result{Runs: []AgentRunResult{result}}, fmt.Errorf("prompt-only run failed")
	}
	return &Result{Runs: []AgentRunResult{result}}, nil
}

// runPromptOnlyRow is the elevated seam for one prompt-only AgentRun. It builds
// a runExecutor (the E2-decoupled constructor/test seam) and delegates to
// Execute. parentCtx is ctx itself for prompt-only runs (they share the
// RunBatch ctx — there is no per-issue fan-out), matching the prior
// newRunSession(..., ctx) wiring. Retained as a thin wrapper so the test call
// sites that still cross the positional shim (#2231) keep compiling unchanged.
func (o *Orchestrator) runPromptOnlyRow(ctx context.Context, row RowSpec, bc BatchConfig, sbFactory SandboxFactory, containerAlloc containerAllocator) (AgentRunResult, bool) {
	coord := newBatchCoordinator(nil)
	run, cursor := runSpecFromRow(row)
	return o.newRunExecutorWith(ctx, bc, sbFactory, containerAlloc, coord, coord, o.layout).ExecuteRun(ctx, run, cursor)
}

func promptOnlyBranch(cfg prompt.RenderConfig) string {
	if branch := strings.TrimSpace(cfg.Branch); branch != "" {
		return branch
	}
	source := strings.TrimSpace(cfg.PromptFlag)
	if source == "" && cfg.TemplateFlag != "" {
		if data, err := os.ReadFile(cfg.TemplateFlag); err == nil {
			source = string(data)
		} else {
			source = filepath.Base(cfg.TemplateFlag)
		}
	}
	slug := Slugify(source)
	if slug == "" {
		slug = "prompt-only"
	}
	return fmt.Sprintf("%s-%d", slug, time.Now().UnixNano())
}

func terminalRunEvent(ctx context.Context, status string) (string, string) {
	eventType := "run.finished"
	terminalStatus := status
	terminalCode := events.RunStatusFromPayload(terminalStatus)
	if terminalCode.String() == "" {
		terminalStatus = "failure"
		terminalCode = events.RunStatusFailure
	}
	if ctx.Err() != nil && !terminalCode.IsSuccess() {
		eventType = "run.aborted"
		terminalStatus = "aborted"
	}
	return eventType, terminalStatus
}

func syncBaseBranch(opts runSessionOptions, sandboxFactory SandboxFactory, repoPath, baseBranch string, warningLog ...io.Writer) error {
	baseBranch = strings.TrimSpace(baseBranch)
	if baseBranch == "" {
		return nil
	}
	mu := opts.baseBranchSyncMu
	if mu == nil {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	syncFn := opts.baseBranchSync
	if syncFn == nil {
		if sandboxFactory != nil {
			return nil
		}
		var log io.Writer
		if len(warningLog) > 0 {
			log = warningLog[0]
		}
		return sandbox.SyncBaseBranchWithLog(repoPath, baseBranch, log)
	}
	return syncFn(repoPath, baseBranch)
}

// Ensure Orchestrator implements Runner.
var _ Runner = (*Orchestrator)(nil)
