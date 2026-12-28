package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/socketpath"
)

// PollingInterval is the default interval at which the daemon scans open PRs
// for /sandman review comments. It is exported so tests and the CLI can
// reference the same constant.
const PollingInterval = 30 * time.Second

var errReviewDeferred = errors.New("review deferred until a slot is available")

// Clock returns the current time. Inject a custom clock in tests to avoid
// time-based dependencies.
type Clock func() time.Time

// Trigger receives tick signals to drive the polling loop. The default
// implementation uses time.NewTicker; tests can inject a manual channel.
type Trigger <-chan struct{}

// GitHubClient is the subset of github.Client used by the review daemon.
// It is exposed as a small interface so tests can substitute a fake.
// Every method takes a context.Context so a hung gh invocation can be
// cancelled by the daemon's loop or by an operator signal (issue #1780).
type GitHubClient interface {
	ListOpenPRs(ctx context.Context) ([]github.PR, error)
	ListPRComments(ctx context.Context, number int) ([]github.PRComment, error)
	AuthenticatedLogin(ctx context.Context) (string, error)
	FetchPR(ctx context.Context, number int) (*github.PR, error)
	RepoName(ctx context.Context) (string, error)
	AddCommentReaction(ctx context.Context, commentID, content string) (string, error)
	AddIssueReaction(ctx context.Context, issueNumber int, content string) (string, error)
	RemoveCommentReaction(ctx context.Context, commentID, reactionID string) error
	RemoveIssueReaction(ctx context.Context, issueNumber int, reactionID string) error
}

// BatchRunner is the subset of batch.Runner used by the review daemon.
type BatchRunner interface {
	RunBatch(ctx context.Context, req batch.Request) (*batch.Result, error)
}

// Renderer renders review prompts.
type Renderer interface {
	RenderReview(cfg prompt.RenderConfig, data prompt.PRData) (string, error)
}

// Daemon polls the repo for /sandman review comments and launches review
// agents up to the configured parallel_reviews limit.
type Daemon struct {
	BaseDir string
	Layout  paths.Layout
	// QuotaVocabulary loads the agent quota phrases for each usage-limit
	// classification; nil reads the daemon's own .sandman/agent-quota.md.
	QuotaVocabulary func() (agentquota.Vocabulary, error)
	GitHub          GitHubClient
	Prompts         Renderer
	Runner          BatchRunner
	Config          *config.Config
	Broadcaster     io.Writer
	// Console is the terminal running the daemon. Daemon log lines go to it
	// as well as to Broadcaster; agent transcripts do not, since agents
	// print to the process stdout themselves. It must accept concurrent
	// writes. When nil, log lines go to Broadcaster only (stderr when that
	// is nil too).
	Console              io.Writer
	Clock                Clock
	Trigger              Trigger
	PollInterval         time.Duration
	Sandbox              string
	ContainerCapacity    int
	ContainerCapacitySet bool
	MaxContainers        int
	MaxContainersSet     bool
	Agent                string
	Model                string
	Variant              string
	VariantSet           bool
	Parallel             int
	ParallelSet          bool
	CommentPoster        CommentPoster
	controlSocket        *daemon.ControlSocket
	busy                 chan struct{}
	reviewSeenCache
	reviewPollState
	reviewRetries
	launchSlots
	publicationOutbox
	inFlight sync.WaitGroup
	// persistDecision is the atomic run-folder decision writer. The
	// production default is atomicfs.WriteAtomic; the seam lets tests
	// exercise the cleanup contract when durable persistence fails.
	persistDecision func(path string, body []byte) error
	// persistPublication is the atomic publication-outbox writer. The
	// production default is writePendingPublicationMarker; the seam
	// lets tests exercise the no-post-before-durability contract.
	persistPublication func(path string, marker pendingPublicationMarker) error
	// postBackoffs is the per-attempt sleep schedule used by
	// postWithRetry. It defaults to the package-level
	// postStepBackoffs when nil; tests inject a zero-length slice
	// (or all-zero durations) so the retry loop completes in
	// milliseconds instead of sleeping through the real 31s
	// budget.
	postBackoffs       []time.Duration
	authenticatedLogin string
	// launchBackoff is the per-attempts sleep schedule used by
	// sleepLaunchFailureBackoff. It defaults to nextFailureBackoff
	// when nil; tests inject a zero-cost function
	// (func(int) time.Duration { return 0 }) so the launch
	// goroutine returns immediately after recording a failure
	// instead of sleeping through the real 10–60s budget. Issue
	// #2210.
	launchBackoff func(attempts int) time.Duration
	quotaPause
	// Guarded by the health-state advisory lock; reused for restart lifecycle
	// observation rather than opening a new event-log descriptor every tick.
	healthEvents *events.JSONLLogger
	// healthPausedLogged is the denied failure set this process last reported
	// as paused. Guarded by the health-state advisory lock.
	healthPausedLogged string
}

func (d *Daemon) reviewsDir() string {
	reviewsDir := d.Layout.ReviewsDir()
	if reviewsDir == "" || reviewsDir == "reviews" {
		return filepath.Join(d.BaseDir, "reviews")
	}
	return reviewsDir
}

// New returns a Daemon configured with the project defaults for the
// polling interval and clock. The seen cache is hydrated eagerly from
// the on-disk batches index (issue #1480), and the in-memory
// pendingPost map (issue #1847 S4) is rehydrated from the same index
// so an in-flight rehydrate post survives a daemon restart. A
// missing or unreadable index yields empty caches; the rename-loser
// trade-off from ADR-0034 §3 means a stale skip is acceptable.
//
// parallel and parallelSet thread the CLI --parallel override through to
// the slot-pool sizing: when parallelSet is true and parallel > 0, the
// slot pool is sized to parallel regardless of cfg.DefaultReviewParallel.
// When parallelSet is false, the slot pool falls back to
// cfg.EffectiveReviewParallel() (the historical behavior).
func New(baseDir string, gh GitHubClient, prompts Renderer, runner BatchRunner, cfg *config.Config, broadcaster io.Writer, parallel int, parallelSet bool, poster CommentPoster) *Daemon {
	// poster is required in production. The nil-to-nop fallback
	// exists only so the dozens of pre-#1846 test fixtures
	// (daemon_test.go, daemon_canonical_test.go, etc.) keep
	// compiling without each one adding an explicit CommentPoster
	// argument. The cmd layer (cmd/review.go) always wires a real
	// GH-backed poster; tests that exercise the post step
	// (daemon_seen_cache_invalidator_test.go) inject a fake at the seam.
	if poster == nil {
		poster = nopCommentPoster{}
	}
	parallelReviews := 1
	if parallelSet && parallel > 0 {
		parallelReviews = parallel
	} else if cfg != nil {
		parallelReviews = cfg.EffectiveReviewParallel()
		if parallelReviews < 1 {
			parallelReviews = 1
		}
	}
	d := &Daemon{
		BaseDir:       baseDir,
		GitHub:        gh,
		Prompts:       prompts,
		Runner:        runner,
		Config:        cfg,
		Broadcaster:   broadcaster,
		Clock:         time.Now,
		Trigger:       nil,
		PollInterval:  PollingInterval,
		Parallel:      parallel,
		ParallelSet:   parallelSet,
		CommentPoster: poster,
		busy:          make(chan struct{}, 1),
		reviewSeenCache: reviewSeenCache{
			seenCache:            map[int]map[string]bool{},
			reviewStateSnapshots: map[string]fileSnapshot{},
			commentStatePaths:    map[reviewStateKey]string{},
		},
		launchSlots: launchSlots{
			slotTable: map[int]struct{}{},
			slotPool:  make(chan struct{}, parallelReviews),
		},
		publicationOutbox: publicationOutbox{pendingPost: map[int]map[string]pendingPostEntry{}},
	}
	if err := d.loadQuotaPause(); err != nil {
		d.logf("load quota pause: %v", err)
	}
	if err := d.loadSeenCache(); err != nil {
		d.logf("load seen cache: %v", err)
	}
	// Issue #1847 (S4): rehydrate-on-startup. Walk every
	// review-kind batch and register one pendingPost entry per
	// `pending` review-state.json whose row folder has
	// decision.md on disk. The next tick's processPR consults
	// this map before the launch path so the daemon posts the
	// existing body instead of re-running the agent. See
	// loadPendingPosts for the full filter.
	if err := d.loadPendingPosts(); err != nil {
		d.logf("load pending posts: %v", err)
	}
	return d
}

// SocketPath returns the absolute path of the control socket this daemon
// binds. The socket lives under .sandman/reviews/ alongside the shared
// prompt template, so the daemon's on-disk footprint is just two files plus
// run folders under .sandman/batches/. Clients use the layout's
// ReviewSocketPath instead, which can also name a daemon that an older
// release started.
func (d *Daemon) SocketPath() string {
	return socketpath.Path(filepath.Join(d.reviewsDir(), "review.sock"))
}

// repoRoot is the host repository whose .sandman directory the daemon
// writes review Batches into: the layout's root, else the parent of a
// .sandman BaseDir. A legacy BaseDir outside any .sandman layout has none.
func (d *Daemon) repoRoot() string {
	if d.Layout.RepoRoot != "" {
		return d.Layout.RepoRoot
	}
	if filepath.Base(d.BaseDir) == ".sandman" {
		return filepath.Dir(d.BaseDir)
	}
	return ""
}

// installedAgents returns the agents the sandbox image installs for the
// daemon's sandbox mode. It is unenforced in worktree mode and when the image
// is unknown, so nothing is refused there.
func (d *Daemon) installedAgents() config.InstalledAgents {
	mode := strings.TrimSpace(d.Sandbox)
	if mode == "" && d.Config != nil {
		mode = strings.TrimSpace(d.Config.Sandbox)
	}
	if mode == "" {
		mode = config.DefaultSandbox
	}
	return scaffold.InstalledAgentsFor(d.repoRoot(), mode)
}

// validateInstalledAgents refuses the review agent, or a review model whose
// provider another agent owns, when the image does not install what it needs.
// The error names the missing agent and the `sandman init --install-agents`
// fix, and the flags when --agent or --model chose the pairing.
func (d *Daemon) validateInstalledAgents() error {
	if d.Config == nil {
		return nil
	}
	installed := d.installedAgents()
	if !installed.Enforced() {
		return nil
	}
	agentName := d.effectiveAgent()
	agentCfg, err := d.Config.ResolveAgentProvider(agentName)
	if err != nil {
		return err
	}
	keys := config.AgentModelKeys{Agent: "review_agent", Model: "review_model"}
	if strings.TrimSpace(d.Agent) != "" {
		keys.Agent = "--agent"
	}
	if strings.TrimSpace(d.Model) != "" {
		keys.Model = "--model"
	}
	return config.ValidateInstalled(keys, agentName, agentCfg, d.effectiveModel(), installed)
}

// ValidateInstalledAgents is the review daemon's installed-agents check for
// `sandman review --agent/--model`, run at startup before the daemon touches
// GitHub: the review agent, or the review model's owner, must be installed in
// the image unless the sandbox mode is worktree (see Daemon.Sandbox).
func ValidateInstalledAgents(cfg *config.Config, repoRoot, sandboxMode, agentFlag, modelFlag string) error {
	d := &Daemon{Config: cfg, Agent: agentFlag, Model: modelFlag, Sandbox: sandboxMode, Layout: paths.NewLayout(cfg, repoRoot)}
	return d.validateInstalledAgents()
}

// SocketAddr returns the address the daemon is listening on. The
// daemon's address always lives on the filesystem (the resolver maps
// overlong paths to a short path under /tmp), so SocketAddr is the same as
// SocketPath. It is preserved as a separate accessor because the e2e
// path-length test (cmd/run_pathlen_e2e_test.go) and any future
// "address" seam both need a stable handle.
func (d *Daemon) SocketAddr() string {
	return d.SocketPath()
}

// effectiveAgent returns the review agent name to use for this run.
// Precedence: the CLI override (Daemon.Agent, when non-empty after
// trimming) wins; otherwise d.Config.EffectiveReviewAgent(). Returns
// the empty string when both sources are unset.
func (d *Daemon) effectiveAgent() string {
	if v := strings.TrimSpace(d.Agent); v != "" {
		return v
	}
	if d.Config == nil {
		return ""
	}
	return d.Config.EffectiveReviewAgent()
}

// effectiveModel returns the review model name to use for this run.
// Precedence matches effectiveAgent: the CLI override (Daemon.Model)
// wins, otherwise d.Config.EffectiveReviewModel(). Returns the empty
// string when both sources are unset.
//
// A configured review model belongs to the configured review agent's
// preset. When a CLI agent override (Daemon.Agent) selects a different
// preset and no CLI model is given, the configured model is not handed to
// the other provider: the empty result makes the startup and launch checks
// fail with a clear configuration error instead of an agent-side "model not
// found".
func (d *Daemon) effectiveModel() string {
	if v := strings.TrimSpace(d.Model); v != "" {
		return v
	}
	if d.Config == nil {
		return ""
	}
	if d.agentOverrideChangesPreset() {
		return ""
	}
	return d.Config.EffectiveReviewModel()
}

// agentOverrideChangesPreset reports whether the CLI agent override selects
// a different built-in preset than the configured review agent.
func (d *Daemon) agentOverrideChangesPreset() bool {
	override := strings.TrimSpace(d.Agent)
	if override == "" || d.Config == nil {
		return false
	}
	return d.agentPreset(override) != d.agentPreset(d.Config.EffectiveReviewAgent())
}

func (d *Daemon) agentPreset(name string) string {
	agent, err := d.Config.ResolveAgentProvider(strings.TrimSpace(name))
	if err != nil {
		return ""
	}
	return agent.Preset
}

// effectiveVariant returns the review-specific model variant. An explicit
// CLI value, including an empty value, takes precedence over configuration.
func (d *Daemon) effectiveVariant() string {
	if d.VariantSet {
		return strings.TrimSpace(d.Variant)
	}
	if d.Config == nil {
		return ""
	}
	return d.Config.EffectiveReviewVariant()
}

// effectiveParallel returns the parallel value to use for this run.
// Precedence matches effectiveAgent/effectiveModel: the CLI override
// wins when positive (Daemon.ParallelSet && Daemon.Parallel > 0);
// otherwise d.Config.EffectiveReviewParallel(). Parallel <= 0 falls
// through because parallel=0 means "unlimited" in the orchestrator and
// must not be treated as an explicit override.
func (d *Daemon) effectiveParallel() int {
	if d.ParallelSet && d.Parallel > 0 {
		return d.Parallel
	}
	if d.Config == nil {
		return 1
	}
	return d.Config.EffectiveReviewParallel()
}

// PromptTemplatePath returns the absolute path of the shared review
// prompt template. The file is a static, PR-agnostic copy of the
// built-in template that doubles as the live render source: the daemon
// reads it back for every review run and applies the PR context through
// the per-run substitutions (issue #2501). PR context flows only
// through the per-run batch request.
//
// Acceptance criterion #2 from issue #1224: ".sandman/reviews/
// contains only review.sock, review-prompt.md, and the quality
// rules file materialised alongside it".
func (d *Daemon) PromptTemplatePath() string {
	if d.Layout.RepoRoot != "" {
		return d.Layout.ReviewPromptPath()
	}
	return filepath.Join(d.BaseDir, "reviews", "review-prompt.md")
}

// QualityRulesPath returns the absolute path of the quality rules file
// that the reviewer reads at runtime. It lives next to the review
// prompt so the two are materialised and edited together.
func (d *Daemon) QualityRulesPath() string {
	if d.Layout.RepoRoot != "" {
		return d.Layout.QualityRulesPath()
	}
	return filepath.Join(d.BaseDir, "reviews", "quality-rules.md")
}

// initPromptTemplate writes the static, PR-agnostic review prompt
// template to PromptTemplatePath() and the quality rules to
// .sandman/reviews/quality-rules.md when they are missing. It also upgrades
// the exact prior generated review prompt while preserving user edits. It is
// safe to call from multiple goroutines and from both StartSocket and
// launchReview, and it must run before launchReview renders so the persisted
// template exists on disk (issue #2501). The check runs on every call — not
// behind a sync.Once — so a template that is deleted while the daemon is
// live is re-materialized before the next render. Each render reads the file
// back, so user edits made between renders take effect on the next review run.
//
// Both writes go through atomicfs.WriteAtomic, which uses a unique
// temp-file suffix (".tmp.<random>") rather than a fixed "<path>.tmp",
// so two concurrent callers (across processes or goroutines) cannot
// collide on the same temp name. The pre-check os.Stat + os.IsNotExist
// guard is preserved so user-edited files are not clobbered. Concurrent
// callers may both observe a missing file and both write the identical
// embedded default; that write is idempotent and safe.
func (d *Daemon) initPromptTemplate() error {
	promptPath := d.PromptTemplatePath()
	promptData, readErr := os.ReadFile(promptPath)
	if os.IsNotExist(readErr) {
		if err := atomicfs.WriteAtomic(promptPath, []byte(prompt.DefaultPRReviewPrompt()), 0644); err != nil {
			return fmt.Errorf("write review prompt: %w", err)
		}
	} else if readErr != nil {
		return fmt.Errorf("read review prompt: %w", readErr)
	} else if prompt.IsLegacyDefaultPRReviewPrompt(promptData) {
		if err := atomicfs.WriteAtomic(promptPath, []byte(prompt.DefaultPRReviewPrompt()), 0644); err != nil {
			return fmt.Errorf("write review prompt: %w", err)
		}
	}
	qualityRulesPath := d.QualityRulesPath()
	if _, statErr := os.Stat(qualityRulesPath); os.IsNotExist(statErr) {
		if err := atomicfs.WriteAtomic(qualityRulesPath, []byte(prompt.DefaultQualityRules()), 0644); err != nil {
			return fmt.Errorf("write quality rules: %w", err)
		}
	}
	return nil
}

// ReviewStatePath returns the on-disk path of the per-run review-state
// file for a given run folder.
//
// Per ADR-0030 §Per-row RunID templates (issue #1551) review runs are
// first-class rows, so the review-state file lives next to its row's
// run.json under the canonical per-row folder:
// `<batch>/runs/<runID>/review-state.json` (see ReviewRunIDFor). The
// folder name is NOT the legacy `runs/review` alias. Callers pass the
// run folder path in; this helper joins the state filename.
func (d *Daemon) ReviewStatePath(runDir string) string {
	return filepath.Join(runDir, "review-state.json")
}

// SetSocket stores a pre-built ControlSocket on the daemon. The cmd layer
// uses this to share a Broadcaster-driven socket with attach; tests can
// also inject a custom socket.
func (d *Daemon) SetSocket(s *daemon.ControlSocket) {
	d.controlSocket = s
}

// StartSocket ensures the .sandman/reviews dir exists, writes the
// static shared prompt template, and starts the control socket. Safe
// to call multiple times.
func (d *Daemon) StartSocket() error {
	reviewsDir := d.reviewsDir()
	if err := os.MkdirAll(reviewsDir, 0755); err != nil {
		return fmt.Errorf("create reviews dir: %w", err)
	}
	if err := d.initPromptTemplate(); err != nil {
		return fmt.Errorf("init review prompt template: %w", err)
	}
	if d.controlSocket == nil {
		d.controlSocket = daemon.NewControlSocketWithName(reviewsDir, "review.sock", daemon.NewBroadcaster())
	}
	return d.controlSocket.Start()
}

// Stop closes the control socket. Idempotent.
func (d *Daemon) Stop() error {
	if d.controlSocket == nil {
		return nil
	}
	return d.controlSocket.Stop()
}

// Run drives the polling loop. It blocks until ctx is cancelled, then
// closes the control socket and returns. ctx cancellation also cancels
// any in-flight RunBatch call. When a Trigger channel is wired, the
// initial scan is skipped so tests can drive ticks explicitly.
func (d *Daemon) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		d.inFlight.Wait()
	}()
	login, err := d.GitHub.AuthenticatedLogin(ctx)
	if err != nil {
		if _, recoverable := d.Runner.(repairRunner); !recoverable {
			return fmt.Errorf("authenticated GitHub login: %w", err)
		}
		d.logf("authenticated GitHub login: %v", err)
		d.observeHealthFailure(ctx, "authentication", "authenticated GitHub login", 0, err)
	}
	d.authenticatedLogin = strings.TrimSpace(login)
	if d.authenticatedLogin == "" && err == nil {
		err = errors.New("authenticated GitHub login is empty")
		if _, recoverable := d.Runner.(repairRunner); !recoverable {
			return err
		}
		d.logf("%v", err)
		d.observeHealthFailure(ctx, "authentication", "authenticated GitHub login", 0, err)
	}
	if err == nil && d.authenticatedLogin != "" {
		d.resolveHealthOperation("authentication")
	}

	if err := d.StartSocket(); err != nil {
		return err
	}
	defer d.Stop()
	d.sweepStaleSnapshots(&events.JSONLLogger{Path: filepath.Join(d.BaseDir, "events.jsonl")})

	if d.Config != nil {
		effectiveAgent := d.effectiveAgent()
		if _, err := d.Config.ResolveAgentProvider(effectiveAgent); err != nil {
			d.logf("review agent validation failed: %v", err)
			return err
		}
		if strings.TrimSpace(d.effectiveModel()) == "" {
			if d.agentOverrideChangesPreset() {
				return fmt.Errorf("review model is not set for agent %q: the configured review_model belongs to review agent %q; pass --model or configure review_model for that agent", effectiveAgent, d.Config.EffectiveReviewAgent())
			}
			return fmt.Errorf("review model is not set; configure review_model or model in sandman config")
		}
		if err := d.validateInstalledAgents(); err != nil {
			d.logf("review agent validation failed: %v", err)
			return err
		}
	}

	if d.Trigger == nil {
		if err := d.tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
			d.logf("initial scan: %v", err)
		}
	}

	interval := d.PollInterval
	if interval <= 0 {
		interval = PollingInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		var ch <-chan time.Time
		if d.Trigger == nil {
			ch = ticker.C
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ch:
			if err := d.tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
				d.logf("scan: %v", err)
			}
		case <-d.Trigger:
			if err := d.tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
				d.logf("scan: %v", err)
			}
		}
	}
}

// tick performs one full scan over open PRs. It serializes via a single
// semaphore so concurrent trigger signals are dropped while a scan runs.
func (d *Daemon) tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.isRateLimited() {
		return nil
	}
	select {
	case d.busy <- struct{}{}:
		defer func() { <-d.busy }()
	default:
		d.logf("scan: previous tick still running, skipping")
		return nil
	}
	// Only comments written by the daemon's own GitHub account may trigger a
	// review, so no scan may start until that account is known. Every tick
	// re-checks, whatever the runner, so a daemon whose login was never
	// resolved fails closed instead of answering anyone's /sandman review.
	if d.authenticatedLogin == "" {
		_, recoverable := d.Runner.(repairRunner)
		login, err := d.GitHub.AuthenticatedLogin(ctx)
		if err == nil && strings.TrimSpace(login) == "" {
			err = errors.New("authenticated GitHub login is empty")
		}
		if err != nil {
			if recoverable {
				d.observeHealthFailure(ctx, "authentication", "authenticated GitHub login", 0, err)
			}
			return fmt.Errorf("authenticated GitHub login: %w", err)
		}
		d.authenticatedLogin = strings.TrimSpace(login)
		if recoverable {
			d.resolveHealthOperation("authentication")
		}
	}

	if d.isQuotaPaused() {
		if d.isQuotaProbeDue() {
			recovered, reset := d.quotaProbeRecovered(ctx)
			d.finishRestartProbe()
			if recovered {
				d.clearQuotaPause()
			} else {
				d.extendQuotaPauseForProbeFailure(reset)
			}
		}
		return nil
	}
	if err := d.refreshSeenCacheIfChanged(); err != nil {
		d.observeHealthFailure(ctx, "scan-cache", "refresh review state cache", 0, err)
		return fmt.Errorf("refresh review state cache: %w", err)
	}
	d.resolveHealthOperation("scan-cache")

	prs, err := d.GitHub.ListOpenPRs(ctx)
	if err != nil {
		if github.IsRateLimited(err) {
			d.deferForRateLimit()
		}
		d.observeHealthFailure(ctx, "scan-list", "list open PRs", 0, err)
		return fmt.Errorf("list open PRs: %w", err)
	}
	d.resolveHealthOperation("scan-list")

	var wg sync.WaitGroup
	for _, pr := range prs {
		if !d.shouldReadComments(pr) {
			continue
		}
		pr := pr
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := d.processPR(ctx, pr.Number); err != nil {
				if !errors.Is(err, errReviewDeferred) {
					d.logf("process PR #%d: %v", pr.Number, err)
				}
				return
			}
			d.markCommentsRead(pr)
		}()
	}
	wg.Wait()
	return nil
}

// reviewTriggerKey identifies one immutable revision of a GitHub comment.
// Raw IDs remain reserved for GitHub API calls such as reactions.
func reviewTriggerKey(comment github.PRComment) string {
	return reviewpub.TriggerKey(comment.ID, comment.UpdatedAt)
}

// processPR scans one PR's comments and launches a review agent for the
// newest unseen /sandman review trigger. The per-PR slot (issue #1481
// issue #1481 — see acquirePRSlot / releasePRSlot) preserves the trigger
// when the slot pool is full or a stale review is in flight; the deferred
// release runs after MarkSeen persists.
//
// The dedup state lives in the run folder's `review-state.json`, managed
// by ReviewStateStore. No per-PR directory is created under `.sandman/reviews/`.
//
// Acceptance criteria #1 and #3 from issue #1224:
//   - No code path creates `.sandman/reviews/<PR>/`
//   - `review-state.json` lives at `<batch>/runs/<run>/review-state.json`
func (d *Daemon) processPR(ctx context.Context, prNumber int) (operationErr error) {
	defer func() {
		key := fmt.Sprintf("comments:%d", prNumber)
		if operationErr != nil {
			d.observeHealthFailure(ctx, key, "observe review requests", prNumber, operationErr)
		} else {
			d.resolveHealthOperation(key)
		}
	}()
	comments, err := d.GitHub.ListPRComments(ctx, prNumber)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	if len(comments) == 0 {
		return nil
	}

	// Conversation comments do not include GitHub's formal reviews or inline
	// review comments. Supply those sources through optional client capabilities
	// so daemon reviewers can account for the complete authoritative history
	// without making pull-request API calls from the review worktree.
	var formalReviews []github.PRReview
	if lister, ok := d.GitHub.(github.PRReviewLister); ok {
		var listErr error
		formalReviews, listErr = lister.ListPRReviews(ctx, prNumber)
		if listErr != nil {
			return fmt.Errorf("list formal reviews for PR #%d: %w", prNumber, listErr)
		}
	}
	var inlineReviews []github.PRReviewComment
	if lister, ok := d.GitHub.(github.PRReviewCommentLister); ok {
		var listErr error
		inlineReviews, listErr = lister.ListPRReviewComments(ctx, prNumber)
		if listErr != nil {
			return fmt.Errorf("list inline reviews for PR #%d: %w", prNumber, listErr)
		}
	}

	permissions, _ := d.GitHub.(github.CollaboratorPermissionReader)
	selection, err := selectReviewTriggers(ctx, triggerSelectionInput{
		Comments:             comments,
		FormalReviews:        formalReviews,
		InlineReviewComments: inlineReviews,
		Permissions:          permissions,
		AuthenticatedLogin:   d.authenticatedLogin,
		Now:                  d.now(),
		ReconcileRevision: func(_ context.Context, comment github.PRComment, key string) error {
			return d.reconcileCommentRevision(prNumber, comment, key)
		},
		PendingPublicationSnapshot: func(candidates []reviewTrigger) map[string]bool {
			return d.pendingSnapshot(prNumber, candidates)
		},
		RehydratePublication: func(ctx context.Context, comment github.PRComment) bool {
			return d.tryRehydratePost(ctx, prNumber, comment)
		},
		DurableStateSnapshot: func(candidates []reviewTrigger) triggerDurableState {
			return d.durableSnapshot(prNumber, candidates, d.NextAttemptAt)
		},
		CurrentHead: func(ctx context.Context) (string, error) {
			pr, err := d.GitHub.FetchPR(ctx, prNumber)
			if err != nil {
				return "", err
			}
			if pr == nil || strings.TrimSpace(pr.HeadRefOid) == "" {
				return "", errors.New("missing current head")
			}
			return pr.HeadRefOid, nil
		},
	})
	if err != nil {
		return err
	}
	for _, trigger := range selection.Answered {
		d.logf("PR #%d request comment %s has a later daemon review response %s; skipping", prNumber, trigger.Trigger.comment.ID, trigger.Response.ID)
	}
	if selection.Launch == nil {
		return nil
	}
	newest := *selection.Launch

	comment := newest.comment
	focus := newest.focus

	// Acquire a per-PR slot before reactions / launch so a stale
	// in-flight review (or the parallel_reviews cross-PR cap) makes
	// the trigger wait for the next tick instead of dropping it.
	if !d.acquirePRSlot(prNumber) {
		return errReviewDeferred
	}

	reviewRunFolder, perRowRunID, rs, state, prepErr := d.prepareReviewRun(ctx, prNumber, newest.key)
	if prepErr != nil {
		d.logf("prepare review run for PR #%d comment %s: %v", prNumber, comment.ID, prepErr)
		d.observeHealthFailure(ctx, requestHealthKey(prNumber, newest.key), "prepare review run", prNumber, prepErr)
		d.releasePRSlot(prNumber)
		return nil
	}

	if !state.TryClaim(newest.key) {
		d.logf("comment %s already claimed or terminal-seen, skipping", newest.key)
		_ = rs.Close()
		d.releasePRSlot(prNumber)
		return nil
	}
	statePath := d.ReviewStatePath(reviewRunFolder)
	for _, trigger := range selection.Eligible {
		d.trackReviewStatePath(prNumber, trigger.key, statePath)
	}

	commentReactionID, commentErr := d.GitHub.AddCommentReaction(ctx, comment.ID, "eyes")
	if commentErr != nil {
		d.logf("add reaction to comment %s: %v", comment.ID, commentErr)
	}
	prReactionID, prErr := d.GitHub.AddIssueReaction(ctx, prNumber, "eyes")
	if prErr != nil {
		d.logf("add reaction to PR #%d: %v", prNumber, prErr)
	}

	// persisted must be captured before any MarkSeen call so it
	// reflects whether the state file pre-existed the launch path.
	persisted, _ := os.Stat(statePath)

	// Superseded marking is independent of RunBatch and stays
	// synchronous so the goroutine and the sync preamble never
	// touch the ReviewStateStore concurrently.
	for _, t := range selection.Superseded {
		if state.IsSeen(t.key) {
			continue
		}
		if err := state.MarkSeen(t.key, "superseded"); err != nil {
			d.logf("mark superseded comment %s: %v", t.key, err)
		} else {
			d.logf("skipping stale trigger comment %s (newer %s exists)", t.comment.ID, comment.ID)
		}
	}

	// Launch the review asynchronously so tick returns immediately.
	// The slot is held by the goroutine and released after MarkSeen
	// persists terminal-seen state on disk — this lets the slot pool
	// fill across ticks as ADR-0034 §Per-PR slot table intended.
	//
	// Issue #1846 (S3) and #1849 (S6): launchReview owns the state
	// transition on the launch path, and the lazy-verify multi-cycle
	// walker is gone. Cancellation before a decision exists releases
	// the claim so the next tick can launch again. Cancellation after
	// durable decision persistence records pending publication, which
	// keeps the trigger on the rehydrate path.
	d.inFlight.Add(1)
	go func() {
		defer d.inFlight.Done()
		defer d.releasePRSlot(prNumber)

		launchErr := d.launchReviewRevision(ctx, reviewLaunch{
			prNumber:           prNumber,
			focus:              focus,
			triggerKey:         newest.key,
			commentID:          comment.ID,
			commentReactionID:  commentReactionID,
			prReactionID:       prReactionID,
			reviewRunFolder:    reviewRunFolder,
			perRowRunID:        perRowRunID,
			rs:                 rs,
			state:              state,
			priorReviewExists:  selection.PriorReviewExists,
			priorReviewContext: selection.PriorReviewContext,
		})
		if launchErr != nil {
			var reported *reportedLaunchFailure
			if !errors.As(launchErr, &reported) {
				d.logf("launch review for PR #%d comment %s: %s", prNumber, comment.ID, summarizeOperationError(launchErr))
			}
			// Ctx-cancel before a decision exists: no publication recovery is
			// recorded, so release the claim and let the next tick re-launch.
			if errors.Is(launchErr, context.Canceled) || errors.Is(launchErr, context.DeadlineExceeded) {
				if persisted == nil {
					state.Release(newest.key)
				}
				return
			}
			// All other errors (post-step or pre-batch):
			// recordLaunchFailure / postDecision recorded
			// MarkSeen("failure") with the incremented
			// attempts counter AND the NextAttemptAt stamp
			// (issue #2211). The per-PR slot is released
			// immediately; the gate in processPR consults
			// the stamp on the next tick and skips the
			// trigger until the budget elapses. The seen
			// cache was NOT marked terminal — the S6
			// retryable contract holds. Issue #2210's
			// sleep-in-goroutine is no longer required
			// because the gate carries the timing forward.
			return
		}
	}()

	return nil
}

// reconcileCommentRevision updates persisted pre-revision state before the
// cache is consulted, then retires stale retry and pending entries in memory.
func (d *Daemon) reconcileCommentRevision(prNumber int, comment github.PRComment, key string) error {
	if key == comment.ID {
		return nil
	}
	idx, err := seenCacheLoader(d.BaseDir)
	if err != nil || idx == nil {
		return err
	}
	for _, entry := range idx.Batches {
		if entry.Kind != batchindex.KindReview || entry.PR != prNumber {
			continue
		}
		rowID, err := readReviewRowID(filepath.Join(entry.Path, "runs"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		store, err := NewReviewStateStore(filepath.Join(entry.Path, "runs", rowID, "review-state.json"), prNumber, nil)
		if err != nil {
			return err
		}
		if _, err := store.ReconcileCommentRevision(comment.ID, key); err != nil {
			return err
		}
	}
	d.reconcileCommentRevisionCache(prNumber, comment.ID, key)
	return nil
}

func (d *Daemon) reconcileCommentRevisionCache(prNumber int, commentID, key string) {
	d.reconcileSeen(prNumber, commentID, key)
	d.reconcileRetries(prNumber, commentID, key)
	d.reconcilePending(prNumber, commentID, key)
}

// now uses the injected clock when available.
func (d *Daemon) now() time.Time {
	if d.Clock != nil {
		return d.Clock()
	}
	return time.Now()
}

// logf writes a line to the console and the broadcaster (or stderr when
// neither is wired). The format is a single timestamped line.
func (d *Daemon) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if d.Console != nil {
		fmt.Fprintln(d.Console, msg)
	}
	if d.Broadcaster == nil {
		if d.Console == nil {
			fmt.Fprintln(os.Stderr, msg)
		}
		return
	}
	fmt.Fprintln(d.Broadcaster, msg)
}
