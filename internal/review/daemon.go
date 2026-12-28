package review

import (
	"context"
	"encoding/json"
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
	"github.com/rafaelromao/sandman/internal/reviewlaunch"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/reviewquota"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/socketpath"
)

// PollingInterval is the default interval at which the daemon scans open PRs
// for /sandman review comments. It is exported so tests and the CLI can
// reference the same constant.
const PollingInterval = 30 * time.Second

// PostStepMaxAttempts caps the number of gh pr comment invocations
// postDecision makes before falling back to the rehydrate path. A
// transient gh failure (network blip, rate limit, auth refresh) is
// retried in-process; only a sustained failure reaches the
// pending-rehydrate escape (issue #1847 S4).
const PostStepMaxAttempts = 5

// postStepBackoffs is the per-attempt sleep schedule postWithRetry
// honours between transient PostComment failures. Total worst case
// 1+2+4+8+16 = 31s. The slot is held for that window but the busy
// semaphore has already been released (tick returned when the
// goroutine launched), so the next tick runs unaffected. The
// per-PR slot table (issue #1481) keeps the trigger from
// being re-launched while the post retries are in flight.
var postStepBackoffs = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
}

var errReviewDeferred = errors.New("review deferred until a slot is available")

// failureBackoffBase is the floor of the launch-failure backoff
// schedule. Doubled each attempt, capped at failureBackoffCap. The
// schedule is exponential so a transient upstream failure (e.g. the
// opencode SDK returning HTTP 500) does not drive a tight
// re-launch loop that mints a new RunID every tick. Issue #2210.
const failureBackoffBase = 10 * time.Second

// failureBackoffCap is the ceiling of the launch-failure backoff
// schedule. Once an attempt's computed backoff exceeds the cap, the
// cap is used for that attempt and every subsequent attempt. There is
// no attempt limit, so the cap is what bounds the cost of a request
// that keeps failing.
const failureBackoffCap = 10 * time.Minute

// nextFailureBackoff returns the backoff duration to wait before the
// next launch attempt for a request revision that has failed
// `attempts` times, across Runs and daemon restarts. Schedule:
//
//	attempt 1 → 10s
//	attempt 2 → 20s, doubling up to
//	attempt 6 → 320s
//	attempt 7+ → 10m (cap)
//
// attempts < 1 returns 0 so callers can pass raw counters without
// pre-checking. The bit-shift overflow check (d <= 0) closes the
// failure mode where an extreme attempt count would wrap the
// int64-shifted duration to a non-positive value. Issue #2210.
func nextFailureBackoff(attempts int) time.Duration {
	if attempts < 1 {
		return 0
	}
	d := failureBackoffBase << (attempts - 1)
	if d <= 0 || d > failureBackoffCap {
		return failureBackoffCap
	}
	return d
}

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

// pendingPostEntry is the in-memory record the daemon keeps for a
// review whose agent-run has produced <runDir>/decision.md but
// whose daemon-side post step did not complete (e.g. the daemon
// was cancelled mid-post). The rehydrate-on-startup path (issue
// #1847 S4) walks every review-kind batch at construction; for
// every `pending` review-state.json whose row folder has a
// decision.md on disk, it registers one of these entries keyed by
// (prNumber, commentID).
//
// runDir is the absolute directory containing the decision source: the
// durable run folder for normal pending posts, or the review worktree
// when durable persistence failed. reviewState is the absolute path to
// the per-run ReviewStateStore. The rehydrate branch drops the entry on
// a successful post (MarkSeen("success") is the new terminal-seen
// status) and retains it on a failed post (the next tick retries). When
// decision.md is missing at tick time the entry is treated as stale and
// the daemon falls through to the existing launch path.
//
// since carries the original review-state.json Timestamp so future
// observability surfaces (operator queries, logs) can answer "how
// long has this rehydrate been waiting?" without re-reading the
// on-disk JSON.
type pendingPostEntry struct {
	commentID   string
	runDir      string    // absolute path to <batch>/runs/<rowID>
	reviewState string    // absolute path to <runDir>/review-state.json
	body        string    // exact redacted publication body, when outboxed
	since       time.Time // when the trigger entered `pending` on disk
}

const pendingPublicationMarkerName = "pending-publication.json"

type pendingPublicationMarker struct {
	Version   int       `json:"version"`
	PR        int       `json:"pr"`
	CommentID string    `json:"comment_id"`
	RunID     string    `json:"run_id"`
	Body      string    `json:"body"`
	Timestamp time.Time `json:"timestamp"`
}

// publicationBody keeps the rendered decision unchanged while adding the
// machine-readable verdict (when the decision carries a closed-set one) and an
// invisible request identity. Body equality alone cannot distinguish a new
// review from an older request with the same decision text during recovery.
func publicationBody(redacted, triggerKey, head string) string {
	return reviewpub.Body(redacted, triggerKey, head)
}

func publicationIdentity(triggerKey, head string) string {
	return reviewpub.Identity(triggerKey, head)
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
	seenCache            map[int]map[string]bool
	seenCacheMu          sync.RWMutex
	seenFilesMu          sync.RWMutex
	batchIndexSnapshot   fileSnapshot
	reviewStateSnapshots map[string]fileSnapshot
	commentStatePaths    map[reviewStateKey]string
	commentVersions      map[int]time.Time
	commentVersionsMu    sync.Mutex
	rateLimitedUntil     time.Time
	rateLimitedMu        sync.Mutex
	// nextAttempt is the per-(prNumber, commentID) retry-budget
	// stamp persisted in review-state.json (issue #2211). The
	// processPR dedup loop consults it on every tick and skips
	// triggers whose stamp is in the future — so a launch failure
	// gates re-launches without holding the per-PR slot. Hydrated
	// at construction by loadSeenCache alongside the seen cache;
	// updated by recordLaunchFailure (write) and by MarkSeen
	// "success" via the success-clears-stamp branch.
	nextAttempt map[int]map[string]time.Time
	// quotaRetry tracks which stamps are owned by the daemon-wide quota gate.
	// Keep them indexed after recovery so unchanged PRs are scanned again.
	quotaRetry map[reviewStateKey]bool
	// launchAttempts is the failed-launch count per (prNumber, commentID).
	// Every launch writes its own review-state.json, so the count that
	// drives the backoff is carried here, across Runs. nextAttemptMu
	// guards the retry maps.
	launchAttempts map[int]map[string]int
	nextAttemptMu  sync.RWMutex
	slotTable      map[int]struct{}
	slotPool       chan struct{}
	slotMu         sync.Mutex
	// pendingPost is the rehydrate-on-startup map (issue #1847 S4).
	// Outer key is PR number; inner key is the trigger comment ID.
	// Each entry remembers the absolute directory containing the
	// decision source (so the daemon can read <runDir>/decision.md at
	// tick time)
	// and the absolute path of the per-run review-state.json (so
	// the rehydrate post can MarkSeen on the right store). Entries
	// are written by loadPendingPosts at construction, read and
	// dropped by processPR's rehydrate branch on a successful
	// post, and read-and-retained on a failed post.
	//
	// The map is locked by a dedicated mutex (pendingPostMu) to
	// match the existing one-mutex-per-data-structure convention
	// (seenCacheMu guards seenCache). Sharing pendingPostMu between
	// this map and any future map would create ambiguous ownership
	// for future readers.
	pendingPostMu sync.Mutex
	pendingPost   map[int]map[string]pendingPostEntry
	inFlight      sync.WaitGroup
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
	// quotaProbeInterval overrides the default 10m quota-probe cadence.
	// Tests inject a short interval so the probe loop completes in
	// milliseconds instead of sleeping through the real 10m budget.
	// Production leaves it zero and effectiveQuotaProbeInterval falls
	// back to 10m. Issue #2699.
	quotaProbeInterval time.Duration
	quotaMu            sync.Mutex
	quota              reviewquota.State
	// quotaRestartProbe is set when this process loads a paused record: its
	// first scan probes once before honoring a future PausedUntil, because
	// quota may have been restored while no daemon was running.
	quotaRestartProbe bool
	// Guarded by the health-state advisory lock; reused for restart lifecycle
	// observation rather than opening a new event-log descriptor every tick.
	healthEvents *events.JSONLLogger
	// healthPausedLogged is the denied failure set this process last reported
	// as paused. Guarded by the health-state advisory lock.
	healthPausedLogged string
}

// effectiveLaunchBackoff returns the launch-failure backoff for
// `attempts` recorded failures. When d.launchBackoff is set (by
// tests), it wins; otherwise the package-level nextFailureBackoff
// is used. Issue #2210.
func (d *Daemon) effectiveLaunchBackoff(attempts int) time.Duration {
	if d.launchBackoff != nil {
		return d.launchBackoff(attempts)
	}
	return nextFailureBackoff(attempts)
}

const quotaProbeIntervalDefault = 10 * time.Minute

func (d *Daemon) effectiveQuotaProbeInterval() time.Duration {
	if d.quotaProbeInterval > 0 {
		return d.quotaProbeInterval
	}
	return quotaProbeIntervalDefault
}

func (d *Daemon) reviewsDir() string {
	reviewsDir := d.Layout.ReviewsDir()
	if reviewsDir == "" || reviewsDir == "reviews" {
		return filepath.Join(d.BaseDir, "reviews")
	}
	return reviewsDir
}

func (d *Daemon) quotaPauseStatePath() string {
	return reviewquota.Path(d.reviewsDir())
}

func (d *Daemon) saveQuotaPauseLocked() error {
	return atomicfs.WriteAtomicJSON(d.quotaPauseStatePath(), d.quota, 0644)
}

func (d *Daemon) loadQuotaPause() error {
	data, err := os.ReadFile(d.quotaPauseStatePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read quota pause: %w", err)
	}
	var persisted reviewquota.State
	if err := json.Unmarshal(data, &persisted); err != nil {
		// A damaged quota record must not reopen provider-wide review retries.
		d.quotaMu.Lock()
		d.quota = reviewquota.State{Paused: true, PausedUntil: d.now()}
		d.quotaMu.Unlock()
		return fmt.Errorf("decode quota pause: %w", err)
	}
	d.quotaMu.Lock()
	d.quota = persisted
	d.quotaRestartProbe = persisted.Paused
	d.quotaMu.Unlock()
	return nil
}

func (d *Daemon) isQuotaPaused() bool {
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	return d.quota.Paused
}

// isQuotaProbeDue reports whether a paused daemon probes now: once after a
// restart, then at PausedUntil. A record without PausedUntil probes ten
// minutes after its last probe.
func (d *Daemon) isQuotaProbeDue() bool {
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	if !d.quota.Paused {
		return false
	}
	if d.quotaRestartProbe {
		return true
	}
	if !d.quota.PausedUntil.IsZero() {
		return !d.now().Before(d.quota.PausedUntil)
	}
	if d.quota.LastProbeAt.IsZero() {
		return true
	}
	return !d.now().Before(d.quota.LastProbeAt.Add(d.effectiveQuotaProbeInterval()))
}

// quotaPauseUntil schedules the next quota probe at a trusted provider reset,
// else ten minutes from now. It also returns the reset to record, zero when
// it is not trusted.
func (d *Daemon) quotaPauseUntil(now, reset time.Time) (time.Time, time.Time) {
	if batch.TrustedProviderReset(reset, now) {
		return reset.UTC(), reset.UTC()
	}
	return now.Add(d.effectiveQuotaProbeInterval()), time.Time{}
}

// IsQuotaPaused reports whether the daemon is currently pausing review launches due to a review agent's usage-limit (quota) exhaustion. Exposed for tests. Issue #2699.
func (d *Daemon) IsQuotaPaused() bool { return d.isQuotaPaused() }

// QuotaPausedUntil returns the time until which quota-paused triggers are gated. Exposed for tests. Issue #2699.
func (d *Daemon) QuotaPausedUntil() time.Time {
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	return d.quota.PausedUntil
}

// enterQuotaPause pauses review launches until the review agent's quota
// resets: at the trusted provider reset when reset is one, else ten minutes
// from now. The request's own retry stamp is at most ten minutes out, so a
// long provider reset never outlives an earlier recovery.
func (d *Daemon) enterQuotaPause(prNumber int, commentID string, state *ReviewStateStore, reset time.Time) {
	now := d.now()
	until, trusted := d.quotaPauseUntil(now, reset)
	retryAt := until
	if fallback := now.Add(d.effectiveQuotaProbeInterval()); fallback.Before(retryAt) {
		retryAt = fallback
	}
	d.quotaMu.Lock()
	if !d.quota.Paused {
		d.quota.StartedAt = now
		// Clock rollback must not create overlapping credited intervals.
		// Only time past the last recorded recovery can be credited; a
		// probe that recovers before that boundary closes without credit.
		if n := len(d.quota.CompletedPauses); n > 0 {
			if lastRecovery := d.quota.CompletedPauses[n-1].RecoveredAt; lastRecovery.After(now) {
				d.quota.StartedAt = lastRecovery
			}
		}
	}
	d.quota.Paused = true
	d.quota.PausedUntil = until
	d.quota.ProviderReset = trusted
	d.quota.LastProbeAt = now
	if err := d.saveQuotaPauseLocked(); err != nil {
		d.logf("persist quota pause: %v", err)
	}
	d.quotaMu.Unlock()
	if state != nil {
		// A usage limit is not a launch failure of this request: it has its
		// own schedule and does not advance the backoff count.
		_ = state.markSeenWithBudget(commentID, "failure", d.carriedLaunchAttempts(commentID, state), retryAt, true)
	}
	d.nextAttemptMu.Lock()
	d.setNextAttemptAtLocked(prNumber, commentID, retryAt)
	if d.quotaRetry == nil {
		d.quotaRetry = map[reviewStateKey]bool{}
	}
	d.quotaRetry[reviewStateKey{prNumber: prNumber, commentID: commentID}] = true
	d.nextAttemptMu.Unlock()
}

func (d *Daemon) clearQuotaPause() {
	d.quotaMu.Lock()
	previous := d.quota
	d.quota = reviewquota.State{CompletedPauses: previous.CompletedPauses}
	if recoveredAt := d.now(); !previous.StartedAt.IsZero() && previous.StartedAt.Before(recoveredAt) {
		d.quota.CompletedPauses = append(d.quota.CompletedPauses, reviewquota.Pause{StartedAt: previous.StartedAt, RecoveredAt: recoveredAt})
	}
	if err := d.saveQuotaPauseLocked(); err != nil {
		d.quota = previous
		d.logf("persist cleared quota pause: %v", err)
		d.quotaMu.Unlock()
		return
	}
	d.quotaMu.Unlock()
	// NextAttemptAt now ignores quota-owned retry stamps. Keep the entries
	// indexed for the next scan, and leave ordinary backoff stamps untouched.
}

// extendQuotaPauseForProbeFailure re-arms the pause from the failed probe's
// trusted reset, else ten minutes from now.
func (d *Daemon) extendQuotaPauseForProbeFailure(reset time.Time) {
	now := d.now()
	until, trusted := d.quotaPauseUntil(now, reset)
	d.quotaMu.Lock()
	d.quota.Paused = true
	d.quota.PausedUntil = until
	d.quota.ProviderReset = trusted
	d.quota.LastProbeAt = now
	if err := d.saveQuotaPauseLocked(); err != nil {
		d.logf("persist quota probe pause: %v", err)
	}
	d.quotaMu.Unlock()
}

// resultUsageLimitResetAt returns the provider reset a usage-limited run of
// result reported, or the zero time.
func resultUsageLimitResetAt(result *batch.Result) time.Time {
	if result == nil {
		return time.Time{}
	}
	for _, run := range result.Runs {
		if run.UsageLimitReached && !run.UsageLimitResetAt.IsZero() {
			return run.UsageLimitResetAt
		}
	}
	return time.Time{}
}

func resultReachedUsageLimit(result *batch.Result) bool {
	if result == nil {
		return false
	}
	for _, run := range result.Runs {
		if run.UsageLimitReached {
			return true
		}
	}
	return false
}

// quotaProbeRecovered reports whether a prompt-only probe completed successfully
// without a usage-limit result. Errors are inconclusive, so callers retain the
// pause rather than reopening review launches. A probe that still hits the
// limit also returns the provider reset it reported.
func (d *Daemon) quotaProbeRecovered(ctx context.Context) (bool, time.Time) {
	req := batch.Request{
		Agent:   d.effectiveAgent(),
		Model:   d.effectiveModel(),
		Variant: d.effectiveVariant(),
		// The review variant is already resolved, even when it is empty. Quota
		// probes are ordinary prompt-only runs, so leaving this unset would
		// substitute the implementation variant during batch preparation.
		VariantSet: true,
		PromptConfig: prompt.RenderConfig{
			PromptFlag: "quota-probe",
		},
		PortalHidden: true,
	}
	result, err := d.Runner.RunBatch(ctx, req)
	return !resultReachedUsageLimit(result) && err == nil, resultUsageLimitResetAt(result)
}

// isQuotaError reports whether err carries the review agent's usage-limit
// response. An error that cannot be classified, because the phrase file does
// not load, is not a quota limit.
func (d *Daemon) isQuotaError(err error) bool {
	quota, _ := d.classifyQuotaError(err)
	return quota
}

// classifyQuotaError reads the phrase file and reports whether err carries
// the review agent's usage-limit response. It returns the file's error when
// the phrases do not load, so callers never guess.
func (d *Daemon) classifyQuotaError(err error) (bool, error) {
	if err == nil {
		return false, nil
	}
	quota, loadErr := d.quotaVocabulary()
	if loadErr != nil {
		return false, loadErr
	}
	return batch.IsUsageLimitOutput(d.reviewAgentPreset(), err.Error(), quota), nil
}

// quotaVocabulary loads the repository's agent quota phrases for one
// classification, so edits apply without restarting the daemon. The command
// layer wires QuotaVocabulary from the same layout it validates at startup;
// otherwise the daemon's own .sandman directory is used.
func (d *Daemon) quotaVocabulary() (agentquota.Vocabulary, error) {
	if d.QuotaVocabulary != nil {
		return d.QuotaVocabulary()
	}
	layout := d.Layout
	if layout.SandmanDir == "" {
		layout = paths.Layout{SandmanDir: d.BaseDir}
	}
	return batch.QuotaVocabularyLoader(layout)()
}

// reviewAwaitsUsageLimit reports whether the review agent's preset waits for
// recognised usage limits to reset, which is what enables the daemon-wide
// quota pause.
func (d *Daemon) reviewAwaitsUsageLimit() bool {
	return batch.AwaitsUsageLimit(d.reviewAgentPreset())
}

// reviewAgentPreset resolves the effective review agent to its built-in
// preset, so a custom provider such as `agents.reviewer.preset: claude` gets
// the same usage-limit handling as `claude` itself.
func (d *Daemon) reviewAgentPreset() string {
	name := strings.TrimSpace(d.effectiveAgent())
	if d.Config == nil {
		return name
	}
	return d.agentPreset(name)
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
		BaseDir:              baseDir,
		GitHub:               gh,
		Prompts:              prompts,
		Runner:               runner,
		Config:               cfg,
		Broadcaster:          broadcaster,
		Clock:                time.Now,
		Trigger:              nil,
		PollInterval:         PollingInterval,
		Parallel:             parallel,
		ParallelSet:          parallelSet,
		CommentPoster:        poster,
		busy:                 make(chan struct{}, 1),
		seenCache:            map[int]map[string]bool{},
		reviewStateSnapshots: map[string]fileSnapshot{},
		commentStatePaths:    map[reviewStateKey]string{},
		slotTable:            map[int]struct{}{},
		slotPool:             make(chan struct{}, parallelReviews),
		// S4 (issue #1847): initialise the rehydrate-on-startup
		// map; loadPendingPosts (Slice B) populates it from the
		// on-disk review-state.json files at construction.
		pendingPost: map[int]map[string]pendingPostEntry{},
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

// acquirePRSlot reserves one of the parallel_reviews slots for
// prNumber. Returns true if reserved; false if either (a) the slot
// pool is saturated (cap = parallel_reviews: M and N are in-flight
// and O returns early) or (b) prNumber already has an in-flight slot
// held (a new trigger on the same PR is held for the next tick, not
// dropped). The pool is shared across PRs; the per-PR ownership is
// tracked by slotTable so a new trigger on PR N does not bump
// another free PR's reservation. Slice B's TryClaim guarantees that
// two processPR calls for the same PR never enter launchReview
// simultaneously, so the slot's 1-of-1 reservation is correct.
func (d *Daemon) acquirePRSlot(prNumber int) bool {
	d.slotMu.Lock()
	defer d.slotMu.Unlock()
	if _, held := d.slotTable[prNumber]; held {
		return false
	}
	select {
	case d.slotPool <- struct{}{}:
		d.slotTable[prNumber] = struct{}{}
		return true
	default:
		return false
	}
}

// releasePRSlot frees the slot held by prNumber, returning it to the
// pool. Idempotent: a no-op when prNumber has no held slot. Called
// from a defer in processPR after MarkSeen persists so the slot is
// freed only after terminal-seen state is on disk.
func (d *Daemon) releasePRSlot(prNumber int) {
	d.slotMu.Lock()
	defer d.slotMu.Unlock()
	if _, held := d.slotTable[prNumber]; !held {
		return
	}
	delete(d.slotTable, prNumber)
	select {
	case <-d.slotPool:
	default:
	}
}

// IsSlotHeld reports whether prNumber currently holds a slot.
// Exposed for slice-C regression tests (cross-PR concurrency and
// no-leak invariants). Production code does not branch on it; the
// slot is acquired by processPR itself.
func (d *Daemon) IsSlotHeld(prNumber int) bool {
	d.slotMu.Lock()
	defer d.slotMu.Unlock()
	_, held := d.slotTable[prNumber]
	return held
}

// slotHeldCount returns the number of currently-held slots. Used by
// the slice-C no-leak regression test. Returns 0 on an idle daemon.
func (d *Daemon) slotHeldCount() int {
	d.slotMu.Lock()
	defer d.slotMu.Unlock()
	return len(d.slotTable)
}

// WaitForIdle blocks until all in-flight review goroutines have completed
// (slotHeldCount returns 0) or ctx is cancelled. It is intended for tests
// that need to wait for background reviews to settle after tick returns.
// It does NOT gate on the S4 rehydrate map — successful posts drop their
// entries inline in processPR; failed posts retain entries and are retried
// on the next tick (separate behaviour from in-flight goroutines).
func (d *Daemon) WaitForIdle(ctx context.Context) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if d.slotHeldCount() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// IsTerminalSeen reports whether the daemon's seen cache currently
// records (prNumber, commentID) as terminal-seen. It is exposed for
// tests and for callers that need to check membership outside the
// per-tick short-circuit.
func (d *Daemon) IsTerminalSeen(prNumber int, commentID string) bool {
	d.seenCacheMu.RLock()
	defer d.seenCacheMu.RUnlock()
	if seen, ok := d.seenCache[prNumber]; ok {
		return seen[commentID]
	}
	return false
}

// MarkTerminalSeen records (prNumber, commentID) as terminal-seen in
// the daemon's seen cache. It is invoked by ReviewStateStore via the
// SeenCacheInvalidator seam after a successful MarkSeen whose status
// passes shouldSkipDedupStatus. The per-trigger retry-budget stamp
// (issue #2211) is also cleared so the gate in processPR does not
// block a comment that has reached its terminal state.
func (d *Daemon) MarkTerminalSeen(prNumber int, commentID string) {
	d.seenCacheMu.Lock()
	if d.seenCache == nil {
		d.seenCache = map[int]map[string]bool{}
	}
	if _, ok := d.seenCache[prNumber]; !ok {
		d.seenCache[prNumber] = map[string]bool{}
	}
	d.seenCache[prNumber][commentID] = true
	d.seenCacheMu.Unlock()
	d.SetNextAttemptAt(prNumber, commentID, time.Time{})
	d.refreshReviewStateSnapshot(prNumber, commentID)
}

func (d *Daemon) trackReviewStatePath(prNumber int, commentID, path string) {
	snapshot, err := snapshotFile(path)
	if err != nil {
		d.logf("stat review state %s: %v", path, err)
		return
	}
	d.seenFilesMu.Lock()
	if d.commentStatePaths == nil {
		d.commentStatePaths = map[reviewStateKey]string{}
	}
	if d.reviewStateSnapshots == nil {
		d.reviewStateSnapshots = map[string]fileSnapshot{}
	}
	key := reviewStateKey{prNumber: prNumber, commentID: commentID}
	d.commentStatePaths[key] = path
	d.reviewStateSnapshots[path] = snapshot
	d.seenFilesMu.Unlock()
}

func (d *Daemon) refreshReviewStateSnapshot(prNumber int, commentID string) {
	key := reviewStateKey{prNumber: prNumber, commentID: commentID}
	d.seenFilesMu.RLock()
	path := d.commentStatePaths[key]
	d.seenFilesMu.RUnlock()
	if path == "" {
		return
	}
	snapshot, err := snapshotFile(path)
	if err != nil {
		d.logf("stat review state %s: %v", path, err)
		return
	}
	d.seenFilesMu.Lock()
	if d.commentStatePaths[key] == path {
		d.reviewStateSnapshots[path] = snapshot
	}
	d.seenFilesMu.Unlock()
}

// Forget removes (prNumber, commentID) from the daemon's seen cache.
// It is invoked by ReviewStateStore via the SeenCacheInvalidator seam
// when a claim is released, so a previously cached comment is
// reprocessed on the next tick.
func (d *Daemon) Forget(prNumber int, commentID string) {
	d.seenCacheMu.Lock()
	defer d.seenCacheMu.Unlock()
	if seen, ok := d.seenCache[prNumber]; ok {
		delete(seen, commentID)
	}
}

// NextAttemptAt reports the persisted retry-budget stamp for
// (prNumber, commentID). Returns the zero time.Time when no gate is
// set — callers compare against time.Now() and treat zero as
// "launch immediately". Issue #2211.
func (d *Daemon) NextAttemptAt(prNumber int, commentID string) time.Time {
	d.nextAttemptMu.RLock()
	defer d.nextAttemptMu.RUnlock()
	if m, ok := d.nextAttempt[prNumber]; ok {
		if d.quotaRetry[reviewStateKey{prNumber: prNumber, commentID: commentID}] && !d.isQuotaPaused() {
			return time.Time{}
		}
		return m[commentID]
	}
	return time.Time{}
}

// SetNextAttemptAt records the retry-budget stamp for
// (prNumber, commentID) in the daemon's in-memory map. Pass zero
// time to clear the stamp. The on-disk source of truth lives in
// review-state.json; this map is the per-process short-circuit the
// processPR dedup loop consults on every tick. Issue #2211.
func (d *Daemon) SetNextAttemptAt(prNumber int, commentID string, stamp time.Time) {
	d.nextAttemptMu.Lock()
	defer d.nextAttemptMu.Unlock()
	d.setNextAttemptAtLocked(prNumber, commentID, stamp)
}

func (d *Daemon) setNextAttemptAtLocked(prNumber int, commentID string, stamp time.Time) {
	delete(d.quotaRetry, reviewStateKey{prNumber: prNumber, commentID: commentID})
	if d.nextAttempt == nil {
		d.nextAttempt = map[int]map[string]time.Time{}
	}
	if _, ok := d.nextAttempt[prNumber]; !ok {
		d.nextAttempt[prNumber] = map[string]time.Time{}
	}
	if stamp.IsZero() {
		delete(d.nextAttempt[prNumber], commentID)
		return
	}
	d.nextAttempt[prNumber][commentID] = stamp
}

// hydrateRetryLocked folds one persisted record into the retry state of its
// request revision, which has a record in every Run that launched it. The
// record with the highest attempt count supplies the count and the
// next-attempt time, and equal counts keep the later time, so a record without
// a count (such as "pending") never resets either. Callers hold nextAttemptMu.
func (d *Daemon) hydrateRetryLocked(prNumber int, sc batchindex.SeenComment) {
	var stamp time.Time
	if sc.NextAttemptAt != nil {
		stamp = *sc.NextAttemptAt
	}
	carried := d.launchAttempts[prNumber][sc.CommentID]
	switch {
	case sc.Attempts < carried:
		return
	case sc.Attempts > carried:
		d.setLaunchAttemptsLocked(prNumber, sc.CommentID, sc.Attempts)
	case !stamp.After(d.nextAttempt[prNumber][sc.CommentID]):
		return
	}
	d.setNextAttemptAtLocked(prNumber, sc.CommentID, stamp)
	if sc.QuotaRetry && !stamp.IsZero() {
		if d.quotaRetry == nil {
			d.quotaRetry = map[reviewStateKey]bool{}
		}
		d.quotaRetry[reviewStateKey{prNumber: prNumber, commentID: sc.CommentID}] = true
	}
}

func (d *Daemon) setLaunchAttemptsLocked(prNumber int, commentID string, attempts int) {
	if d.launchAttempts == nil {
		d.launchAttempts = map[int]map[string]int{}
	}
	if d.launchAttempts[prNumber] == nil {
		d.launchAttempts[prNumber] = map[string]int{}
	}
	d.launchAttempts[prNumber][commentID] = attempts
}

// carriedLaunchAttempts is the failed-launch count of a request revision: the
// highest of the count carried across Runs and the one this Run's store holds.
func (d *Daemon) carriedLaunchAttempts(commentID string, state *ReviewStateStore) int {
	d.nextAttemptMu.RLock()
	defer d.nextAttemptMu.RUnlock()
	return max(d.launchAttempts[state.PR()][commentID], ReadFailureAttempts(state, commentID))
}

// peekPendingPost reports the rehydrate post entry for
// (prNumber, commentID), if any. The slice-A/B/C/D/E regression
// tests use this to observe the in-memory map without depending
// on processPR's launch/rehydrate internal wiring. Returns
// (entry, true) on a hit, (zero, false) on a miss. Reads the
// pendingPostMu lock under which the walker (Slice B) writes.
func (d *Daemon) peekPendingPost(prNumber int, commentID string) (pendingPostEntry, bool) {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	if m, ok := d.pendingPost[prNumber]; ok {
		if entry, ok := m[commentID]; ok {
			return entry, true
		}
	}
	return pendingPostEntry{}, false
}

// loadSeenCache rebuilds the seen cache from scratch by scanning the
// on-disk batches index and the canonical run folders for every
// review batch. Per ADR-0030 §Per-row RunID templates (issue #1551)
// review runs are first-class rows, so each batch's run.json lives
// under `<batch>/runs/<runID>/run.json` (see ReviewRunIDFor for the
// exact per-row shape) and its review-state.json lives one folder up
// next to it. Existing entries are replaced.
func (d *Daemon) loadSeenCache() error {
	d.seenCacheMu.Lock()
	defer d.seenCacheMu.Unlock()
	d.seenCache = map[int]map[string]bool{}

	d.nextAttemptMu.Lock()
	defer d.nextAttemptMu.Unlock()
	d.nextAttempt = map[int]map[string]time.Time{}
	d.quotaRetry = map[reviewStateKey]bool{}
	d.launchAttempts = map[int]map[string]int{}

	indexPath := daemon.BatchesIndexPath(d.BaseDir)
	indexBefore, err := snapshotFile(indexPath)
	if err != nil {
		return fmt.Errorf("stat batches index: %w", err)
	}
	idx, err := seenCacheLoader(d.BaseDir)
	if err != nil {
		return fmt.Errorf("load batches index: %w", err)
	}
	indexAfter, err := snapshotFile(indexPath)
	if err != nil {
		return fmt.Errorf("stat batches index: %w", err)
	}
	indexSnapshot := indexAfter
	if indexBefore != indexAfter {
		// Keep the pre-load snapshot so the next poll retries hydration if
		// another daemon changed the index while this cache was loading.
		indexSnapshot = indexBefore
	}
	stateSnapshots := map[string]fileSnapshot{}
	commentPaths := map[reviewStateKey]string{}
	if idx == nil {
		d.replaceSeenFileSnapshots(indexSnapshot, stateSnapshots, commentPaths)
		return nil
	}
	for _, entry := range idx.Batches {
		if entry.Kind != batchindex.KindReview {
			continue
		}
		// Resolve the canonical row RunID for this batch. The
		// canonical rowID is the value persisted on the
		// batch's run.json by prepareReviewRun — by reading it
		// here we are version-independent of the exact
		// `<ts>-<sid>-<linkedIssue?>-PR<pr>` shape.
		rowID, err := readReviewRowID(filepath.Join(entry.Path, "runs"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			d.logf("read review row id for %s: %v", entry.Path, err)
			continue
		}
		runDir := filepath.Join(entry.Path, "runs", rowID)
		statePath := filepath.Join(runDir, "review-state.json")
		stateBefore, statErr := snapshotFile(statePath)
		if statErr != nil {
			d.logf("stat review state %s: %v", statePath, statErr)
		}
		state, err := seenStateReader(runDir)
		stateAfter, afterErr := snapshotFile(statePath)
		if afterErr != nil {
			d.logf("stat review state %s: %v", statePath, afterErr)
		}
		stateSnapshot := stateAfter
		if statErr == nil && afterErr == nil && stateBefore != stateAfter {
			// Force a retry on the next poll if the atomic replacement raced
			// the read; the cached state may represent the prior version.
			stateSnapshot = stateBefore
		}
		stateSnapshots[statePath] = stateSnapshot
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			d.logf("read review state %s: %v", runDir, err)
			continue
		}
		for _, sc := range state.SeenComments {
			commentPaths[reviewStateKey{prNumber: entry.PR, commentID: sc.CommentID}] = statePath
			if shouldSkipDedupStatus(sc.Status) {
				if _, ok := d.seenCache[entry.PR]; !ok {
					d.seenCache[entry.PR] = map[string]bool{}
				}
				d.seenCache[entry.PR][sc.CommentID] = true
			}
			d.hydrateRetryLocked(entry.PR, sc)
		}
	}
	d.replaceSeenFileSnapshots(indexSnapshot, stateSnapshots, commentPaths)
	return nil
}

func (d *Daemon) replaceSeenFileSnapshots(indexSnapshot fileSnapshot, stateSnapshots map[string]fileSnapshot, commentPaths map[reviewStateKey]string) {
	d.seenFilesMu.Lock()
	d.batchIndexSnapshot = indexSnapshot
	d.reviewStateSnapshots = stateSnapshots
	d.commentStatePaths = commentPaths
	d.seenFilesMu.Unlock()
}

func (d *Daemon) refreshSeenCacheIfChanged() error {
	d.seenFilesMu.RLock()
	indexSnapshot := d.batchIndexSnapshot
	current, err := snapshotFile(daemon.BatchesIndexPath(d.BaseDir))
	if err != nil {
		d.seenFilesMu.RUnlock()
		return fmt.Errorf("stat batches index: %w", err)
	}
	changed := current != indexSnapshot
	if !changed {
		for path, previous := range d.reviewStateSnapshots {
			current, err := snapshotFile(path)
			if err != nil {
				d.seenFilesMu.RUnlock()
				return fmt.Errorf("stat review state %s: %w", path, err)
			}
			if current != previous {
				changed = true
				break
			}
		}
	}
	d.seenFilesMu.RUnlock()
	if !changed {
		return nil
	}
	if err := d.loadSeenCache(); err != nil {
		return err
	}
	if err := d.loadPendingPosts(); err != nil {
		return fmt.Errorf("reload pending review posts: %w", err)
	}
	return nil
}

// readReviewRowID returns the row RunID for a review batch's runs
// directory. It consults the first run.json under runs/ — review
// batches always launch a single row, so there is exactly one
// run.json — and returns its `RunID` field. The folder name matches
// the canonical per-row RunID from ADR-0030 §Per-row RunID templates
// (see ReviewRunIDFor for the exact shape). The legacy
// `runs/review/run.json` is intentionally NOT consulted: the daemon
// must not read the literal "review" alias as a run folder name.
func readReviewRowID(runsDir string) (string, error) {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return "", err
	}
	var pick string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "review" {
			continue
		}
		pick = e.Name()
		break
	}
	if pick == "" {
		return "", os.ErrNotExist
	}
	manifestPath := filepath.Join(runsDir, pick, "run.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", err
	}
	var manifest batchindex.RunManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("decode run manifest: %w", err)
	}
	return manifest.RunID, nil
}

func (d *Daemon) decisionSourceDir(prNumber int, commentID, runDir string) (string, bool) {
	decisionDir := runDir
	if info, statErr := os.Stat(filepath.Join(decisionDir, "decision.md")); statErr == nil && info.Mode().IsRegular() {
		return decisionDir, true
	}
	worktreePath := d.reviewWorktreePath(prNumber, commentID)
	info, err := os.Stat(filepath.Join(worktreePath, "decision.md"))
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return worktreePath, true
}

// InvalidateSeenCache forces a rebuild of the seen cache by re-running
// the on-disk scan. Callers use this when an out-of-band change to
// .sandman/batches.json or a review-state.json is observed (e.g. via
// fsnotify) or as a slow-tick recovery path.
func (d *Daemon) InvalidateSeenCache() error {
	return d.loadSeenCache()
}

// loadPendingPosts rehydrates the in-memory pendingPost map from the
// on-disk review-state.json files referenced by .sandman/batches.json.
//
// Issue #1847 (S4): a daemon restart between the agent-run finishing
// its write of <runDir>/decision.md and the daemon completing the
// post step (e.g. process killed during `gh pr comment`, ctx cancelled
// mid-post, network blip) leaves a review in the state "review is on
// disk but not on the PR". Rather than re-launch the agent on the
// next tick — which would produce a duplicate review the bot has no
// memory of writing — the next daemon reads the existing
// decision.md, redacts it via RedactBody, and posts it as part of
// the normal tick. The pendingPost map is the in-memory index of
// "review files waiting for the daemon to post".
//
// The walker is read-only and reuses the seenCacheLoader +
// readReviewRowID + seenStateReader seams so it observes the same
// on-disk shape the existing loadSeenCache walker already reads
// from. Per-row RunID resolution (ADR-0030 §Per-row RunID
// templates, issue #1551) is preserved.
//
// The walker's three filters are all required for an entry to be
// registered:
//
//  1. entry.Kind == batchindex.KindReview (so non-review batches
//     such as changes cannot register a pendingPost);
//  2. sc.Status == "pending" (matches the S3 lazy-verify contract:
//     terminal-seen statuses do not get reposted);
//  3. Either the durable <runDir>/decision.md or the legacy/fallback
//     worktree decision.md exists on disk (the source-of-truth gate: a
//     missing file means the bot never finished, so rehydrate has
//     nothing to post — the daemon launches a fresh agent instead).
//
// Issue #1849 (S6): the lazy-verify walker that previously
// coexisted with this one is gone. `pendingPost` is now the SOLE
// rehydrate mechanism. A row with decision.md on disk takes the
// rehydrate path; a row without decision.md (or with the rehydrate
// drop on a stale entry) falls through to the launch path which
// re-runs the agent.
//
// Existing entries are replaced (consistent with loadSeenCache).
// Best-effort on partial-failure: a single unreadable
// review-state.json is logged and skipped, never fatal, because the
// rename-loser trade-off from ADR-0034 §3 accepts a stale skip over
// a daemon-start failure.
func (d *Daemon) loadPendingPosts() error {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	d.pendingPost = map[int]map[string]pendingPostEntry{}

	idx, err := seenCacheLoader(d.BaseDir)
	if err != nil {
		return fmt.Errorf("load batches index: %w", err)
	}
	if idx == nil {
		return nil
	}
	for _, entry := range idx.Batches {
		if entry.Kind != batchindex.KindReview {
			continue
		}
		rowID, err := readReviewRowID(filepath.Join(entry.Path, "runs"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			d.logf("read review row id for %s: %v", entry.Path, err)
			continue
		}
		runDir := filepath.Join(entry.Path, "runs", rowID)
		if snapshot, err := readReviewSnapshot(runDir); err == nil && snapshot.Invalidated {
			if err := removePendingPublicationMarker(runDir); err != nil {
				d.logf("remove retired publication outbox %s: %v", runDir, err)
			}
			continue
		}
		reviewState := filepath.Join(runDir, "review-state.json")
		state, stateErr := seenStateReader(runDir)
		marker, markerErr := readPendingPublicationMarker(runDir)
		if markerErr == nil && marker.PR == entry.PR {
			var terminalState *batchindex.ReviewState
			if stateErr == nil {
				terminalState = &state
			}
			if d.reconcileStartupOutbox(runDir, marker, terminalState) {
				decisionDir := runDir
				if marker.Body == "" {
					var ok bool
					decisionDir, ok = d.decisionSourceDir(entry.PR, marker.CommentID, runDir)
					if !ok {
						continue
					}
				}
				if _, ok := d.pendingPost[entry.PR]; !ok {
					d.pendingPost[entry.PR] = map[string]pendingPostEntry{}
				}
				d.pendingPost[entry.PR][marker.CommentID] = pendingPostEntry{
					commentID:   marker.CommentID,
					runDir:      decisionDir,
					reviewState: reviewState,
					body:        marker.Body,
					since:       marker.Timestamp,
				}
			}
		}
		if stateErr != nil {
			if !os.IsNotExist(stateErr) && markerErr != nil {
				d.logf("read review state %s: %v", runDir, stateErr)
			}
			continue
		}
		for _, sc := range state.SeenComments {
			if sc.Status != "pending" {
				continue
			}
			// Prefer the run-folder copy because the review worktree is
			// cleaned after launchReview returns. Fall back to the
			// worktree for older pending rows and for rows whose durable
			// copy could not be written.
			decisionDir, ok := d.decisionSourceDir(entry.PR, sc.CommentID, runDir)
			if !ok {
				continue
			}
			if _, ok := d.pendingPost[entry.PR]; !ok {
				d.pendingPost[entry.PR] = map[string]pendingPostEntry{}
			}
			if _, ok := d.pendingPost[entry.PR][sc.CommentID]; ok {
				continue
			}
			d.pendingPost[entry.PR][sc.CommentID] = pendingPostEntry{
				commentID:   sc.CommentID,
				runDir:      decisionDir,
				reviewState: reviewState,
				since:       sc.Timestamp,
			}
		}
	}
	return nil
}

// InvalidatePendingPosts forces a rebuild of the in-memory
// pendingPost map by re-running the on-disk scan. Symmetric with
// InvalidateSeenCache.
func (d *Daemon) InvalidatePendingPosts() error {
	return d.loadPendingPosts()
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
			d.quotaMu.Lock()
			d.quotaRestartProbe = false
			d.quotaMu.Unlock()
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

func (d *Daemon) isRateLimited() bool {
	d.rateLimitedMu.Lock()
	defer d.rateLimitedMu.Unlock()
	return !d.rateLimitedUntil.IsZero() && d.now().Before(d.rateLimitedUntil)
}

func (d *Daemon) deferForRateLimit() {
	d.rateLimitedMu.Lock()
	defer d.rateLimitedMu.Unlock()
	d.rateLimitedUntil = d.now().Add(PollingInterval)
}

// shouldReadComments keeps an initial scan (and all compatibility clients
// that omit updatedAt) unchanged. GitHub updates a pull request's updatedAt
// when its conversation changes, so a stable token means the previous comment
// snapshot remains valid for trigger discovery.
func (d *Daemon) shouldReadComments(pr github.PR) bool {
	if d.hasHealthFailure(pr.Number) {
		return true
	}
	if pr.UpdatedAt.IsZero() {
		return true
	}
	if d.hasPendingPost(pr.Number) {
		return true
	}
	if d.hasRetryAttempt(pr.Number) {
		return true
	}
	d.commentVersionsMu.Lock()
	defer d.commentVersionsMu.Unlock()
	return d.commentVersions[pr.Number] != pr.UpdatedAt
}

func (d *Daemon) hasRetryAttempt(prNumber int) bool {
	d.nextAttemptMu.RLock()
	defer d.nextAttemptMu.RUnlock()
	return len(d.nextAttempt[prNumber]) > 0
}

func (d *Daemon) hasPendingPost(prNumber int) bool {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	return len(d.pendingPost[prNumber]) > 0
}

func (d *Daemon) markCommentsRead(pr github.PR) {
	if pr.UpdatedAt.IsZero() {
		return
	}
	d.commentVersionsMu.Lock()
	defer d.commentVersionsMu.Unlock()
	if d.commentVersions == nil {
		d.commentVersions = make(map[int]time.Time)
	}
	d.commentVersions[pr.Number] = pr.UpdatedAt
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
			d.pendingPostMu.Lock()
			defer d.pendingPostMu.Unlock()
			pending := make(map[string]bool, len(candidates))
			for _, candidate := range candidates {
				if _, ok := d.pendingPost[prNumber][candidate.key]; ok {
					pending[candidate.key] = true
				}
			}
			return pending
		},
		RehydratePublication: func(ctx context.Context, comment github.PRComment) bool {
			return d.tryRehydratePost(ctx, prNumber, comment)
		},
		DurableStateSnapshot: func(candidates []reviewTrigger) triggerDurableState {
			d.seenCacheMu.RLock()
			defer d.seenCacheMu.RUnlock()
			state := triggerDurableState{
				TerminalSeen:  make(map[string]bool, len(candidates)),
				NextAttemptAt: make(map[string]time.Time, len(candidates)),
			}
			for _, candidate := range candidates {
				state.TerminalSeen[candidate.key] = d.seenCache[prNumber][candidate.key]
				state.NextAttemptAt[candidate.key] = d.NextAttemptAt(prNumber, candidate.key)
			}
			return state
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

		launchErr := d.launchReviewRevision(ctx, prNumber, focus, newest.key, comment.ID, commentReactionID, prReactionID, reviewRunFolder, perRowRunID, rs, state, selection.PriorReviewExists, selection.PriorReviewContext)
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
	d.seenCacheMu.Lock()
	if seen := d.seenCache[prNumber]; seen != nil {
		if seen[commentID] {
			delete(seen, commentID)
			seen[key] = true
		}
	}
	d.seenCacheMu.Unlock()

	d.nextAttemptMu.Lock()
	if counts := d.launchAttempts[prNumber]; counts != nil {
		if count, ok := counts[commentID]; ok {
			delete(counts, commentID)
			counts[key] = max(counts[key], count)
		}
		for candidate := range counts {
			if candidate != key && isCommentRevision(commentID, candidate) {
				delete(counts, candidate)
			}
		}
	}
	if attempts := d.nextAttempt[prNumber]; attempts != nil {
		if stamp, ok := attempts[commentID]; ok {
			delete(attempts, commentID)
			attempts[key] = stamp
			oldKey := reviewStateKey{prNumber: prNumber, commentID: commentID}
			newKey := reviewStateKey{prNumber: prNumber, commentID: key}
			if d.quotaRetry[oldKey] {
				d.quotaRetry[newKey] = true
			} else {
				delete(d.quotaRetry, newKey)
			}
			delete(d.quotaRetry, oldKey)
		}
		for candidate := range attempts {
			if candidate != key && isCommentRevision(commentID, candidate) {
				delete(attempts, candidate)
				delete(d.quotaRetry, reviewStateKey{prNumber: prNumber, commentID: candidate})
			}
		}
	}
	d.nextAttemptMu.Unlock()

	d.pendingPostMu.Lock()
	if pending := d.pendingPost[prNumber]; pending != nil {
		if entry, ok := pending[commentID]; ok {
			delete(pending, commentID)
			entry.commentID = key
			pending[key] = entry
		}
		for candidate := range pending {
			if candidate != key && isCommentRevision(commentID, candidate) {
				delete(pending, candidate)
			}
		}
	}
	d.pendingPostMu.Unlock()
}

// loadGlobalSeenForPR was removed in issue #1480: cross-run
// dedup now reads from the daemon's seenCache (hydrated at
// construction), so the per-tick on-disk scan no longer exists. The
// on-disk source-of-truth construction lives in loadSeenCache.

// shouldSkipDedupStatus reports whether a recorded comment status means
// the comment should be skipped during global dedup.
//
// This intentionally deviates from PRD #1218's terminal run-status set
// {success, failure, aborted}:
//   - failure is treated as terminal-seen in the in-memory seen
//     cache (issue #1849 S6): the lazy-verify bounded-retry walker
//     is gone, so the bounded-retry contract is now expressed by
//     postDecision calling MarkTerminalSeen immediately after
//     MarkSeen("failure"). The on-disk status remains "failure"
//     (so operator-driven retry via re-post still works), but the
//     processPR loop drops the trigger before launch.
//   - aborted is retryable (the run was interrupted before publishing a
//     review, so the trigger should be retried)
//   - superseded is treated as terminal (obsolete trigger, not in the terminal-status set PRD #1218 specified)
//   - success is terminal (the review comment was published)
//   - pending is retryable: the S4 rehydrate walker (issue #1847)
//     observes pending entries from disk after interrupted publication.
func shouldSkipDedupStatus(status string) bool {
	return status == "success" || status == "superseded"
}

// newReviewBatchIdentity checks for collisions in the daemon's actual batch
// directory, not the process's default relative .sandman/batches directory.
func (d *Daemon) newReviewBatchIdentity() (ts, shortid string, err error) {
	return runid.NewBatchIn(filepath.Join(d.BaseDir, "batches"))
}

// prepareReviewRun creates the run folder and state store for a new review
// run. It is called by processPR before TryClaim so that the run folder,
// run session, and state store exist before TryClaim is called. The returned
// *daemon.RunSession must be passed to launchReview; processPR does not
// close it.
//
// The PR is fetched once (via the GitHub client) so the linked issue number
// can fold into the per-row RunID. The per-row RunID is minted by
// ReviewRunIDFor below per ADR-0030 §Per-row RunID templates; the run
// folder is named after that per-row RunID (not the legacy `runs/review`
// alias). This replaces the legacy literal `RunID: "review"` alias —
// issue #1551 makes the review run a first-class row like every other
// run kind.
func (d *Daemon) prepareReviewRun(ctx context.Context, prNumber int, commentID string) (string, string, *daemon.RunSession, *ReviewStateStore, error) {
	ts, shortid, err := d.newReviewBatchIdentity()
	if err != nil {
		return "", "", nil, nil, fmt.Errorf("generate batch ID: %w", err)
	}

	var linkedIssue int
	if pr, fetchErr := d.GitHub.FetchPR(ctx, prNumber); fetchErr == nil && pr != nil {
		linkedIssue = pr.LinkedIssueNumber()
	} else if fetchErr != nil {
		// Non-fatal: a transient GitHub API failure must not block
		// the launch path. The command layer calls
		// FetchPR anyway; if it failed once, it would fail again.
		// We surface the failure in the daemon log instead.
		d.logf("fetch PR #%d for linked issue resolution: %v", prNumber, fetchErr)
	}

	perRowRunID := ReviewRunIDFor(prNumber, linkedIssue, ts, shortid)

	rs := daemon.NewRunSession(d.BaseDir, perRowRunID)
	// Issue #1919: the on-disk batch directory name and the
	// per-row RunID MUST agree for both orphan and linked reviews.
	// For orphan reviews both are `<ts>-<sid>-PR<pr>`; for linked
	// reviews both are `<ts>-<sid>-<linkedIssue>-PR<pr>`. ADR-0030
	// pins the same invariant on batch.json.batchId, run.json.BatchID,
	// and the run.started payload's batch_id field.
	manifest := daemon.BatchManifest{BatchId: perRowRunID, CreatedAt: time.Now(), RunKind: "review", RunTS: ts, RunShortID: shortid, Issues: []int{}, PR: &prNumber}
	if err := rs.Prepare(manifest); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("prepare review run session: %w", err)
	}

	//lint:ignore SA1019 RunDir remains the compatibility accessor for this caller.
	runDir := rs.RunDir()
	reviewRunFolder := daemon.RunFolder(runDir, perRowRunID)
	if err := os.MkdirAll(reviewRunFolder, 0o700); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("create review run folder: %w", err)
	}

	runManifest := batchindex.RunManifest{
		RunID:   perRowRunID,
		BatchID: perRowRunID,
		PR:      prNumber,
		Kind:    batchindex.KindReview,
		// Issue #2220: WorktreePath must be stamped onto the
		// review manifest so the portal's verdict reader
		// (reviewVerdictFromDecisionFile) can locate decision.md at the
		// per-row worktree, which is the canonical artifact path since
		// #1953 made the worktree the agent's CWD. Without this field,
		// the verdict reader falls back to <runDir>/decision.md, which
		// no longer exists, and every review row surfaces as "Unclear"
		// in the portal even when the agent wrote a parseable verdict.
		// Implementation-run manifests (orchestrator.go:2557) already
		// carry WorktreePath; this brings review manifests into parity.
		WorktreePath: d.reviewWorktreePath(prNumber, commentID),
		CreatedAt:    time.Now(),
		Status:       batchindex.RunManifestStatusActive,
	}
	if err := daemon.WriteRunManifest(runDir, perRowRunID, runManifest); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("write run manifest: %w", err)
	}

	state, err := NewReviewStateStore(d.ReviewStatePath(reviewRunFolder), prNumber, d)
	if err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("open review state: %w", err)
	}

	return reviewRunFolder, perRowRunID, rs, state, nil
}

// reviewBranchName returns the git branch name the review daemon uses for
// a given (PR, commentID) pair. Centralized so launchReview, its batch
// request, and the cleanup defer all derive the same string and tests can
// reference it without re-encoding the format.
func reviewBranchName(prNumber int, commentID string) string {
	return fmt.Sprintf("review-%d-%s", prNumber, commentID)
}

// reviewWorktreeBase returns the host-absolute path of the
// per-row review worktree base directory. The worktree itself is
// <reviewWorktreeBase>/<reviewBranchName(pr, commentID)>.
//
// In production (cmd/review.go) the daemon's Layout is set by
// paths.NewLayout(cfg, repoRoot), which already resolves a
// relative cfg.WorktreeDir against repoRoot. We use that resolved
// path as the source of truth so the daemon and the orchestrator
// (which creates the worktree via NewSandbox) agree on the exact
// location. For the test fixture path (newDaemonForTest) where
// Layout is the zero value, we fall back to resolving
// cfg.WorktreeDir against d.BaseDir to keep the existing tests
// working.
func (d *Daemon) reviewWorktreeBase() string {
	if d.Layout.RepoRoot != "" {
		return d.Layout.WorktreeDir
	}
	worktreeDir := ""
	if d.Config != nil {
		worktreeDir = strings.TrimSpace(d.Config.WorktreeDir)
	}
	if worktreeDir != "" && !filepath.IsAbs(worktreeDir) {
		worktreeDir = filepath.Join(d.BaseDir, worktreeDir)
	}
	return worktreeDir
}

// reviewWorktreePath returns the host-absolute path of the per-row
// review worktree (issue #1953). The worktree layout is fixed:
// <reviewWorktreeBase>/<reviewBranchName(pr, commentID)>. The
// sandbox creation path in the container runtime creates the
// directory at this exact location; both the daemon and the agent
// can therefore compute the same path without coordination.
func (d *Daemon) reviewWorktreePath(prNumber int, commentID string) string {
	return filepath.Join(d.reviewWorktreeBase(), reviewBranchName(prNumber, commentID))
}

// reviewDecisionPath returns the host-absolute path of the
// decision.md file the agent writes. The worktree IS the canonical
// location for review artifacts (issue #1953); the run folder
// keeps run.json, run.log, and the per-row state files but
// decision.md belongs to the worktree.
func (d *Daemon) reviewDecisionPath(prNumber int, commentID string) string {
	return filepath.Join(d.reviewWorktreePath(prNumber, commentID), "decision.md")
}

// logWriterFor returns the io.Writer ClearReviewArtifacts should write
// cleanup logs to. Falls back to the daemon's Broadcaster when set,
// otherwise to stderr (matching d.logf's fallback). Using Broadcaster
// directly rather than d.logf lets ClearReviewArtifacts stay a free
// function that does not depend on *Daemon.
func logWriterFor(d *Daemon) io.Writer {
	if d != nil && d.Broadcaster != nil {
		return d.Broadcaster
	}
	return os.Stderr
}

// launchReview renders the review prompt and runs the batch. The PR
// metadata is re-fetched via the GitHub client so the prompt reflects
// the current title and body. The rendered prompt is passed to the
// agent through the per-run batch request; the shared
// .sandman/reviews/review-prompt.md file stays a static, PR-agnostic
// template. The run folder is pre-created by prepareReviewRun; this
// function skips folder creation and uses the provided reviewRunFolder
// and perRowRunID. The provided *daemon.RunSession is closed by this
// function's defer before returning. An error means the review was not
// launched but the run folder may have been created and must be cleaned
// up by the portal's stale recovery (issue #1024).
//
// On success this function records the trigger comment as `success`
// in the per-run review-state.json via the post step (issue #1846 S3).
// A publication failure records `pending` and leaves the trigger
// retryable until the exact decision is posted. The seen-cache hook
// fires only on `success`, short-circuiting subsequent ticks.
func (d *Daemon) launchReview(ctx context.Context, prNumber int, focus, commentID, commentReactionID, prReactionID, reviewRunFolder, perRowRunID string, rs *daemon.RunSession, state *ReviewStateStore, priorReviewExists bool) error {
	return d.launchReviewRevision(ctx, prNumber, focus, commentID, commentID, commentReactionID, prReactionID, reviewRunFolder, perRowRunID, rs, state, priorReviewExists, "")
}

func (d *Daemon) launchReviewRevision(ctx context.Context, prNumber int, focus, triggerKey, commentID, commentReactionID, prReactionID, reviewRunFolder, perRowRunID string, rs *daemon.RunSession, state *ReviewStateStore, priorReviewExists bool, priorReviewContext string) (operationErr error) {
	defer func() {
		key := requestHealthKey(prNumber, triggerKey)
		if operationErr != nil {
			d.observeHealthFailure(ctx, key, "launch review", prNumber, &healthEvidence{
				context: fmt.Sprintf("request %s run %s artifacts %s worktree %s", triggerKey, perRowRunID, reviewRunFolder, d.reviewWorktreePath(prNumber, triggerKey)),
				cause:   operationErr,
			})
		} else {
			d.resolveHealthOperation(key)
		}
	}()
	// We compute the review branch name up-front so the cleanup defer
	// has it available on every exit path, including early errors
	// before RunBatch runs. The same value is reused in the
	// batch.Request.PromptConfig.Branch below so cleanup and creation
	// always target the same branch.
	reviewBranch := reviewBranchName(prNumber, triggerKey)
	preserveWorktree := false
	var launchClaim *os.File
	var lookupClaim *os.File
	defer func() {
		if lookupClaim != nil {
			defer lookupClaim.Close()
		}
		if launchClaim != nil {
			defer launchClaim.Close()
		}
		if rs != nil {
			_ = rs.Close()
		}
		if commentReactionID != "" {
			if err := d.GitHub.RemoveCommentReaction(ctx, commentID, commentReactionID); err != nil {
				d.logf("remove reaction from comment %s: %v", commentID, err)
			}
		}
		if prReactionID != "" {
			if err := d.GitHub.RemoveIssueReaction(ctx, prNumber, prReactionID); err != nil {
				d.logf("remove reaction from PR #%d: %v", prNumber, err)
			}
		}
		// Best-effort cleanup of the review worktree + branch runs last
		// so any in-flight reaction removal or socket close above is not
		// racing a half-removed worktree directory.
		if d.Config != nil && !preserveWorktree {
			ClearReviewArtifacts(reviewBranch, d.Config.WorktreeDir, logWriterFor(d))
		}
	}()

	// Every batch checks the image first: it may have been re-initialized
	// since the daemon started, and a batch for an agent the image does not
	// install fails before any claim, GitHub lookup, worktree or container.
	if err := d.validateInstalledAgents(); err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, err)
	}

	// The request identity is known before a PR head can be observed. Keep
	// this head-independent claim through publication and cleanup: branches,
	// worktrees and decisions are request-scoped even when the PR head changes.
	// Lookup and launch retry counts are diagnostics, never claim eligibility.
	lookupClaim, err := reviewlaunch.ClaimLaunch(filepath.Join(d.BaseDir, "state"), prNumber, triggerKey, "")
	if err != nil {
		preserveWorktree = true
		state.Release(triggerKey)
		return fmt.Errorf("claim reviewer request: %w", err)
	}
	pr, err := d.GitHub.FetchPR(ctx, prNumber)
	if err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch PR: %w", err))
	}
	if pr == nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("fetch PR: empty response"))
	}
	if strings.TrimSpace(pr.HeadRefOid) == "" {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("fetch PR: missing review head"))
	}
	if pr != nil {
		if strings.TrimSpace(pr.HeadRefOid) == "" {
			launchClaim, lookupClaim = lookupClaim, nil
		} else {
			launchClaim, err = reviewlaunch.ClaimLaunch(filepath.Join(d.BaseDir, "state"), prNumber, triggerKey, pr.HeadRefOid)
		}
		if err != nil {
			// Another daemon owns this exact request/head. Its artifacts must
			// survive this losing worker's cleanup.
			preserveWorktree = true
			state.Release(triggerKey)
			return fmt.Errorf("claim reviewer launch: %w", err)
		}
	}

	// sandboxMode stays the effective resolution the rest of this
	// function relies on. Computed here (rather than at the original
	// site further down) so the prompt's {{RUN_DIR}} substitution below
	// can rebase reviewRunFolder onto the container mount when the
	// sandbox is container-style. The value is reused verbatim in
	// req.Sandbox a few dozen lines below; the only behaviour change
	// vs. the previous ordering is that sandboxMode is available here.
	sandboxMode := d.Sandbox
	if sandboxMode == "" && d.Config != nil {
		sandboxMode = d.Config.Sandbox
	}
	if sandboxMode == "" {
		sandboxMode = config.DefaultSandbox
	}

	// Issue #1902 + issue #1953: the prompt's {{RUN_DIR}} resolves
	// to the per-row worktree path (the agent's CWD), not the run
	// folder. The worktree path is deterministic from
	// (prNumber, commentID, d.Config.WorktreeDir) so the daemon
	// knows where the agent wrote decision.md before the orchestrator
	// reports back. Translate to the container-visible form so the
	// agent inside a podman/docker sandbox sees the same path the
	// daemon writes from on the host.
	//
	// The production wiring in cmd/review.go passes
	// filepath.Join(repoRoot, ".sandman") as the Daemon's BaseDir,
	// so filepath.Dir(d.BaseDir) is the host repo root; the
	// ".sandman"-suffix guard keeps the translation a no-op for
	// tests (newDaemonForTest passes a tmp dir directly, no
	// .sandman layout).
	agentRunDir := sandbox.ContainerVisiblePath(d.reviewWorktreePath(prNumber, triggerKey), d.repoRoot(), sandboxMode)

	var linkedWorkItem *github.Issue
	if linkedIssue := pr.LinkedIssueNumber(); linkedIssue > 0 {
		if fetcher, ok := d.GitHub.(interface {
			FetchIssue(context.Context, int) (*github.Issue, error)
		}); ok {
			issue, fetchErr := fetcher.FetchIssue(ctx, linkedIssue)
			if fetchErr != nil {
				return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: %w", linkedIssue, fetchErr))
			} else if issue != nil {
				linkedWorkItem = issue
			} else {
				return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: empty response", linkedIssue))
			}
		} else {
			return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: client does not support issue content", linkedIssue))
		}
	}

	// Materialize the shared review prompt template before rendering
	// (issue #2501): the daemon renders the persisted
	// .sandman/reviews/review-prompt.md for every review run, so a
	// missing template must be atomically written from the embedded
	// default first. initPromptTemplate preserves user edits, so a
	// user-edited template is read back verbatim by the render below.
	// A persistent materialization failure (e.g. an unwritable
	// .sandman/reviews/ dir) is recorded as a launch failure so the
	// trigger gets the bounded-retry budget instead of a full launch
	// attempt on every tick.
	if err := d.initPromptTemplate(); err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("init review prompt template: %w", err))
	}

	rendered, err := d.Prompts.RenderReview(prompt.RenderConfig{
		ReviewPromptFile: d.PromptTemplatePath(),
	}, ReviewPromptData(pr, linkedWorkItem, focus, agentRunDir, priorReviewExists, priorReviewContext))
	// A malformed persisted template (e.g. a stray {{UNKNOWN_KEY}}
	// introduced by a user edit) fails the render and is recorded as a
	// launch failure so the trigger gets the bounded-retry budget instead
	// of being re-rendered on every tick (issue #2501).
	if err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("render review prompt: %w", err))
	}

	agentName := ""
	modelName := ""
	if d.Config != nil {
		agentName = d.effectiveAgent()
		modelName = d.effectiveModel()
	}
	if agentName == "" {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("review agent is not set; configure review_agent or agent in sandman config"))
	}
	if modelName == "" {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("review model is not set; configure review_model or model in sandman config"))
	}

	repoName, err := d.GitHub.RepoName(ctx)
	if err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("get repo name: %w", err))
	}
	d.logf("repo=%s agent=%s model=%s pr=%d", repoName, agentName, modelName, prNumber)

	if err := writeReviewSnapshot(reviewRunFolder, reviewSnapshot{
		Version: 1, PR: prNumber, Request: triggerKey, Head: pr.HeadRefOid,
		PriorReview: priorReviewExists, Agent: agentName, Model: modelName,
		PromptTemplate: readReviewPromptIdentity(d.PromptTemplatePath()),
	}); err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("persist review snapshot: %w", err))
	}
	rendered = ReviewSnapshotHeader(pr.HeadRefOid, pr.BaseRefName) + rendered
	req := batch.Request{
		Agent:                agentName,
		BaseBranch:           pr.BaseRefName,
		ReviewHeadSHA:        pr.HeadRefOid,
		Model:                modelName,
		Variant:              d.effectiveVariant(),
		VariantSet:           d.VariantSet,
		Mode:                 map[int]batch.IssueMode{0: batch.ModeOverride},
		Sandbox:              sandboxMode,
		Parallel:             d.effectiveParallel(),
		ContainerCapacity:    d.ContainerCapacity,
		ContainerCapacitySet: d.ContainerCapacitySet,
		MaxContainers:        d.MaxContainers,
		MaxContainersSet:     d.MaxContainersSet,
		PromptConfig: prompt.RenderConfig{
			PromptFlag: rendered,
			Branch:     reviewBranch,
		},
		OutputWriter: rs.Broadcaster(),
		Review:       true,
		PRNumber:     prNumber,
		IssueNumber:  0,
		ReviewFocus:  focus,
		RunID:        perRowRunID,
		RunDir:       reviewRunFolder,
		RepoRoot:     d.repoRoot(),
		WorktreeDir:  d.reviewWorktreeBase(),
		// Issue #2367: the daemon has just materialised the rules file
		// (initPromptTemplate above) at d.QualityRulesPath(). The
		// orchestrator copies it into the per-row worktree after the
		// sandbox starts so the relative path the review prompt points at
		// (`.sandman/reviews/quality-rules.md`) resolves inside the
		// agent's CWD.
		QualityRulesFile: d.QualityRulesPath(),
	}
	result, err := d.Runner.RunBatch(ctx, req)
	quotaErr, classifyErr := d.classifyQuotaError(err)
	if d.reviewAwaitsUsageLimit() && classifyErr == nil && (resultReachedUsageLimit(result) || quotaErr) {
		d.enterQuotaPause(prNumber, triggerKey, state, resultUsageLimitResetAt(result))
		if err != nil {
			return fmt.Errorf("quota exhausted: %w", err)
		}
		return errors.New("quota exhausted: usage limit reached")
	}
	if classifyErr != nil {
		// The phrases needed to tell a usage limit from any other failure do
		// not load: report the file's error with the ordinary launch failure.
		if err == nil {
			err = classifyErr
		} else {
			err = fmt.Errorf("%w (%w)", err, classifyErr)
		}
	}
	if err != nil {
		if result != nil {
			for _, run := range result.Runs {
				if run.OperationalError != nil {
					err = fmt.Errorf("%w: %w", err, run.OperationalError)
				}
			}
		}
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("run batch: %w", err))
	}

	// S3 post step (issue #1846): the agent writes
	// <runDir>/decision.md; the daemon reads it, redacts it, and
	// posts via d.CommentPoster. The post step is the terminal
	// action of launchReview, so this function owns the
	// MarkSeen("success"/"failure") recording rather than the
	// launch goroutine doing it. The goroutine therefore no
	// longer makes MarkSeen calls on the launch path — its
	// `else` branch only Releases the claim so the bounded-retry
	// escape can re-process the comment if launchReview returned
	// an error before any decision.md existed.
	return d.postDecisionWithCleanup(ctx, prNumber, triggerKey, reviewRunFolder, state, &preserveWorktree)
}

// postDecision implements the S3 post step (issue #1846):
//
//   - If <worktree>/decision.md is missing: MarkSeen("pending") and
//     register a pendingPost entry (issue #1949) so the next tick's
//     rehydrate walker drops the stale entry (decision.md still
//     missing) and falls through to the launch path. The trigger is
//     NOT marked terminal-seen — failure here means "the agent did
//     not write a review", which the daemon treats as retryable:
//     the next tick re-launches the agent and re-runs the post step.
//   - If <worktree>/decision.md is a directory: same contract as the
//     missing branch (issue #1949).
//   - If present: read it, run RedactBody, call
//     d.CommentPoster.PostComment(ctx, prNumber, redacted).
//   - On successful post: MarkSeen("success"). The SeenCacheInvalidator
//     hook fires MarkTerminalSeen, short-circuiting subsequent ticks.
//   - On context cancellation before or during posting: record pending
//     publication and return the error so rehydration can retry.
//   - On a non-context post error after the transient retry budget:
//     persist `pending` and register the decision source for the next
//     tick or daemon restart without launching another reviewer.
//
// Issue #1953: decision.md lives in the per-row worktree (the
// agent's CWD), not the run folder. The run folder keeps run.json,
// run.log, run.sock, and the per-row state files. The worktree
// path is deterministic from (prNumber, commentID,
// d.Config.WorktreeDir), so the daemon computes it without waiting
// for the orchestrator to report back.
func (d *Daemon) postDecision(ctx context.Context, prNumber int, commentID, reviewRunFolder string, state *ReviewStateStore) error {
	return d.postDecisionWithCleanup(ctx, prNumber, commentID, reviewRunFolder, state, nil)
}

func (d *Daemon) postDecisionWithCleanup(ctx context.Context, prNumber int, commentID, reviewRunFolder string, state *ReviewStateStore, preserveWorktree *bool) (operationErr error) {
	defer func() {
		key := requestHealthKey(prNumber, commentID)
		if operationErr != nil {
			d.observeHealthFailure(ctx, key, "publish review decision", prNumber, operationErr)
		} else {
			d.resolveHealthOperation(key)
		}
	}()
	decisionPath := d.reviewDecisionPath(prNumber, commentID)
	info, err := os.Stat(decisionPath)
	if err != nil {
		if os.IsNotExist(err) {
			d.logf("PR #%d: missing %s after RunBatch; marking pending for retry (issue #1949)", prNumber, decisionPath)
			if state != nil {
				if markErr := state.MarkSeen(commentID, "pending"); markErr != nil {
					d.logf("PR #%d: mark %s pending: %v", prNumber, commentID, markErr)
				}
			}
			// Issue #1949: the missing-decision.md outcome is
			// retryable, not terminal. The next tick's rehydrate
			// walker drops the stale pendingPost entry (the
			// source-of-truth gate at daemon.go rehydrateStale
			// fails because decision.md is still missing) and
			// falls through to the launch path. The seen cache
			// is NOT marked terminal-seen so the trigger stays
			// visible to subsequent ticks.
			d.registerPendingPost(prNumber, commentID, d.reviewWorktreePath(prNumber, commentID), reviewRunFolder, "")
			return fmt.Errorf("missing %s: %w", decisionPath, err)
		}
		return fmt.Errorf("stat %s: %w", decisionPath, err)
	}
	if info.IsDir() {
		d.logf("PR #%d: %s is a directory, not a file; marking pending for retry (issue #1949)", prNumber, decisionPath)
		if state != nil {
			if markErr := state.MarkSeen(commentID, "pending"); markErr != nil {
				d.logf("PR #%d: mark %s pending: %v", prNumber, commentID, markErr)
			}
		}
		d.registerPendingPost(prNumber, commentID, d.reviewWorktreePath(prNumber, commentID), reviewRunFolder, "")
		return fmt.Errorf("%s is a directory", decisionPath)
	}

	body, err := os.ReadFile(decisionPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", decisionPath, err)
	}

	// Issue #2224: persist decision.md to the run folder
	// before the launchReview defer fires ClearReviewArtifacts and
	// removes the worktree (which deletes the only copy of
	// decision.md). The run folder copy is what the portal's verdict
	// reader falls back to after the worktree is gone (issue #2224).
	// Use atomicfs.WriteAtomic so the portal never observes a
	// partially written file. If the write fails, keep the worktree
	// as the only recoverable source instead of allowing cleanup to
	// destroy it.
	decisionDir := d.reviewWorktreePath(prNumber, commentID)
	if reviewRunFolder != "" {
		runDecisionPath := filepath.Join(reviewRunFolder, "decision.md")
		if writeErr := d.persistDecisionFile(runDecisionPath, body); writeErr != nil {
			d.logf("PR #%d: persist decision.md to %s failed: %v; preserving the review worktree", prNumber, runDecisionPath, writeErr)
			if preserveWorktree != nil {
				*preserveWorktree = true
			}
		} else {
			decisionDir = reviewRunFolder
		}
		d.recordReviewContract(prNumber, commentID, reviewRunFolder, body)
	} else if preserveWorktree != nil {
		*preserveWorktree = true
	}

	snapshot, snapshotErr := d.currentReviewSnapshot(ctx, prNumber, commentID, reviewRunFolder)
	if err := snapshotErr; err != nil {
		if errors.Is(err, errStaleReviewSnapshot) {
			return d.recordLaunchFailure(ctx, commentID, state, err)
		}
		d.recordPendingPublication(prNumber, commentID, decisionDir, reviewRunFolder, "", state, preserveWorktree)
		return err
	}
	redacted, err := d.stagePublication(prNumber, commentID, reviewRunFolder, body, snapshot.Head)
	if err != nil {
		d.logf("PR #%d: persist publication outbox failed: %v; preserving the review worktree", prNumber, err)
		if preserveWorktree != nil {
			*preserveWorktree = true
		}
		if state != nil {
			if markErr := state.MarkSeen(commentID, "pending"); markErr != nil {
				d.logf("PR #%d: mark %s pending after outbox failure: %v", prNumber, commentID, markErr)
			}
		}
		// Keep the entry body empty so rehydration must first commit the
		// outbox before it can make a later remote call.
		d.registerPendingPost(prNumber, commentID, decisionDir, reviewRunFolder, "")
		return fmt.Errorf("persist publication outbox: %w", err)
	}
	// Honour ctx cancellation observed between RunBatch returning
	// and the post step. The decision and exact publication body are
	// already durable, so retain them instead of allowing cleanup to
	// make the trigger eligible for a second reviewer run.
	if cerr := ctx.Err(); cerr != nil {
		d.logf("PR #%d: ctx cancelled before post; retaining durable decision for publication recovery", prNumber)
		d.recordPendingPublication(prNumber, commentID, decisionDir, reviewRunFolder, redacted, state, preserveWorktree)
		return cerr
	}
	postErr := postWithRetry(ctx, d, prNumber, commentID, snapshot.Head, redacted, func() error {
		_, err := d.currentReviewSnapshot(ctx, prNumber, commentID, reviewRunFolder)
		return err
	})
	if postErr != nil {
		if errors.Is(postErr, errStaleReviewSnapshot) {
			return d.recordLaunchFailure(ctx, commentID, state, postErr)
		}
		if cerr := ctx.Err(); cerr != nil {
			d.logf("PR #%d: ctx cancelled during post; retaining durable decision for publication recovery", prNumber)
			d.recordPendingPublication(prNumber, commentID, decisionDir, reviewRunFolder, redacted, state, preserveWorktree)
			return cerr
		}
		// Post failed after the retry budget. Fall back to the
		// rehydrate path: write `pending` on disk and register a
		// pendingPost entry so the same-process next tick (or
		// the S4 rehydrate walker after a daemon restart) picks
		// the trigger up and re-attempts the post. The trigger is
		// NOT marked terminal-seen — failure here means "post did
		// not land", not "review is permanently lost". This
		// supersedes the S6 single-shot escape (issue #1849) for
		// the post-failure branch only; the missing-decision.md
		// and directory branches above still apply
		// MarkTerminalSeen because those represent "the agent did
		// not produce a review", not "the post could not land".
		d.logf("PR #%d: post failed after %d attempts (last err: %v); registering as pending for rehydrate (issue #1891)", prNumber, PostStepMaxAttempts, postErr)
		d.recordPendingPublication(prNumber, commentID, decisionDir, reviewRunFolder, redacted, state, preserveWorktree)
		return fmt.Errorf("post decision: %w", postErr)
	}

	// A successful publication no longer needs the worktree as a
	// recovery source, even when durable persistence failed.
	if preserveWorktree != nil {
		*preserveWorktree = false
	}
	return d.acknowledgePublication(prNumber, commentID, decisionDir, reviewRunFolder, redacted, state)
}

// postWithRetry calls CommentPoster.PostComment up to
// PostStepMaxAttempts times. Between attempts it sleeps
// postStepBackoffs[attempt-1]. Returns the last error from
// PostComment on exhaustion, or ctx.Err() if the context is
// cancelled at any point. Issue #1891.
func postWithRetry(ctx context.Context, d *Daemon, prNumber int, triggerKey, head, body string, validate func() error) error {
	var lastErr error
	for attempt := 1; attempt <= PostStepMaxAttempts; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err := validate(); err != nil {
			return err
		}
		// The first post belongs to this decision and must not be
		// suppressed by an identical body from an older request. After
		// a failed post, the remote result is ambiguous, so exact-match
		// lookup protects retries from duplicating a comment.
		if attempt > 1 {
			alreadyPosted, err := d.publicationLanded(ctx, prNumber, triggerKey, head)
			if err != nil {
				lastErr = err
				if attempt < PostStepMaxAttempts {
					backoff := d.effectivePostBackoffs()[attempt-1]
					d.logf("PR #%d: publication lookup attempt %d/%d failed: %v; retrying in %v", prNumber, attempt, PostStepMaxAttempts, err, backoff)
					select {
					case <-time.After(backoff):
						continue
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				continue
			}
			if alreadyPosted {
				return validate()
			}
			if err := validate(); err != nil {
				return err
			}
		}
		if err := d.CommentPoster.PostComment(ctx, prNumber, body); err != nil {
			lastErr = err
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if attempt < PostStepMaxAttempts {
				backoff := d.effectivePostBackoffs()[attempt-1]
				d.logf("PR #%d: post attempt %d/%d failed: %v; retrying in %v", prNumber, attempt, PostStepMaxAttempts, err, backoff)
				select {
				case <-time.After(backoff):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			continue
		}
		if attempt > 1 {
			d.logf("PR #%d: post succeeded on attempt %d/%d", prNumber, attempt, PostStepMaxAttempts)
		}
		return validate()
	}
	return lastErr
}

// effectivePostBackoffs returns the backoff schedule used by
// postWithRetry. When d.postBackoffs is set (by tests), it wins;
// otherwise the package-level postStepBackoffs is used (production).
// Tests that want zero-cost retries must set a non-nil, non-empty
// slice (e.g. []time.Duration{0,0,0,0,0}) — a nil or empty slice
// falls back to the real 31s schedule.
func (d *Daemon) effectivePostBackoffs() []time.Duration {
	if len(d.postBackoffs) > 0 {
		return d.postBackoffs
	}
	return postStepBackoffs
}

func (d *Daemon) persistDecisionFile(path string, body []byte) error {
	if d.persistDecision != nil {
		return d.persistDecision(path, body)
	}
	return atomicfs.WriteAtomic(path, body, 0644)
}

func (d *Daemon) persistPublicationOutbox(reviewRunFolder string, marker pendingPublicationMarker) error {
	if strings.TrimSpace(reviewRunFolder) == "" {
		return errors.New("empty review run folder")
	}
	if d.persistPublication != nil {
		return d.persistPublication(pendingPublicationMarkerPath(reviewRunFolder), marker)
	}
	return writePendingPublicationMarker(reviewRunFolder, marker)
}

func pendingPublicationMarkerPath(reviewRunFolder string) string {
	return filepath.Join(reviewRunFolder, pendingPublicationMarkerName)
}

func writePendingPublicationMarker(reviewRunFolder string, marker pendingPublicationMarker) error {
	if strings.TrimSpace(reviewRunFolder) == "" {
		return errors.New("empty review run folder")
	}
	return atomicfs.WriteAtomicJSON(pendingPublicationMarkerPath(reviewRunFolder), marker, 0644)
}

func readPendingPublicationMarker(reviewRunFolder string) (pendingPublicationMarker, error) {
	data, err := os.ReadFile(pendingPublicationMarkerPath(reviewRunFolder))
	if err != nil {
		return pendingPublicationMarker{}, err
	}
	var marker pendingPublicationMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return pendingPublicationMarker{}, fmt.Errorf("decode pending publication marker: %w", err)
	}
	if marker.PR <= 0 || strings.TrimSpace(marker.CommentID) == "" {
		return pendingPublicationMarker{}, errors.New("invalid pending publication marker")
	}
	return marker, nil
}

func removePendingPublicationMarker(reviewRunFolder string) error {
	err := os.Remove(pendingPublicationMarkerPath(reviewRunFolder))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// recordPendingPublication persists the retryable review-state transition
// and registers the source for same-process rehydration. The caller invokes
// it only after decisionDir contains a durable decision. If state persistence
// fails, retain the worktree as an additional recovery source rather than
// allowing cleanup to remove it.
func (d *Daemon) recordPendingPublication(prNumber int, commentID, decisionDir, reviewRunFolder, body string, state *ReviewStateStore, preserveWorktree *bool) {
	if state != nil {
		if err := state.MarkSeen(commentID, "pending"); err != nil {
			d.logf("PR #%d: mark %s pending: %v", prNumber, commentID, err)
			if preserveWorktree != nil {
				*preserveWorktree = true
			}
		}
	}
	d.registerPendingPost(prNumber, commentID, decisionDir, reviewRunFolder, body)
}

// registerPendingPost registers (prNumber, commentID) in the
// in-memory pendingPost map so the same-process next tick re-runs
// tryRehydratePost (issue #1847 S4). The on-disk review-state.json
// must already carry status="pending" — postDecision writes it via
// state.MarkSeen just before calling this helper. Locking matches
// registerPendingPost records a rehydrate-eligible trigger under
// (prNumber, commentID). decisionDir is the directory containing the
// decision source (the durable run folder when persistence succeeded,
// otherwise the worktree); the run folder path is where
// review-state.json lives. Both are recorded so the next tick's
// processPR can pick the trigger up after a daemon restart.
func (d *Daemon) registerPendingPost(prNumber int, commentID, decisionDir, reviewRunFolder, body string) {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	if _, ok := d.pendingPost[prNumber]; !ok {
		d.pendingPost[prNumber] = map[string]pendingPostEntry{}
	}
	d.pendingPost[prNumber][commentID] = pendingPostEntry{
		commentID:   commentID,
		runDir:      decisionDir,
		reviewState: d.ReviewStatePath(reviewRunFolder),
		body:        body,
		since:       d.now(),
	}
}

// tryRehydratePost handles a rehydrate-eligible trigger discovered
// in pendingPost by processPR (issue #1847 S4). It returns true
// when the entry was registered AND decision.md is still on disk,
// signalling that processPR should NOT proceed to the launch path.
//
// Three branches:
//
//   - decision.md on disk, post succeeds: MarkSeen("success") is
//     persisted on the per-run ReviewStateStore (which fires the
//     seen-cache hook so the next tick's processPR short-circuits
//     the trigger), the pendingPost entry is dropped, and the
//     function returns true. No new agent run is launched.
//
//   - decision.md on disk, post fails (PostComment returns an
//     error): the entry is kept in pendingPost so the next tick
//     retries; MarkSeen is left untouched so the trigger stays
//     `pending` on disk. No new agent run is launched. Returns
//     true so processPR does not fall through to launch.
//
//   - decision.md missing at tick time (stale entry, e.g. an
//     operator removed the file or it was never written): the
//     entry is dropped from pendingPost and the function returns
//     false so processPR falls through to the existing launch
//     path. The launch path's prepareReviewRun / TryClaim /
//     launchReview cycle handles the trigger from scratch — the
//     rehydrate-on-startup walker has nothing to recover.
//
// tryRehydratePost holds the per-run ReviewStateStore open only
// for the MarkSeen call and never spawns a goroutine, so it can
// run inline in processPR.
func (d *Daemon) tryRehydratePost(ctx context.Context, prNumber int, comment github.PRComment) bool {
	triggerKey := reviewTriggerKey(comment)
	d.pendingPostMu.Lock()
	m, ok := d.pendingPost[prNumber]
	if !ok {
		d.pendingPostMu.Unlock()
		return false
	}
	entry, ok := m[triggerKey]
	if !ok {
		d.pendingPostMu.Unlock()
		return false
	}
	d.pendingPostMu.Unlock()

	snapshot, snapshotErr := d.currentReviewSnapshot(ctx, prNumber, triggerKey, filepath.Dir(entry.reviewState))
	if err := snapshotErr; err != nil {
		return d.handlePendingSnapshotFailure(ctx, prNumber, triggerKey, err)
	}
	body := []byte(entry.body)
	if entry.body == "" {
		decisionPath := filepath.Join(entry.runDir, "decision.md")
		info, statErr := os.Stat(decisionPath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				// Stale entry: drop and fall through to launch.
				d.logf("PR #%d comment %s: rehydrate entry stale, decision.md missing at tick time, falling through to launch (issue #1847)", prNumber, comment.ID)
				d.dropPendingPost(prNumber, triggerKey)
				return false
			}
			// Read failed for some other reason (perm denied, IO).
			// Keep the entry; the next tick retries. Do NOT proceed
			// to launch because the existing post is still better
			// than re-running the agent.
			d.logf("PR #%d comment %s: rehydrate post stat %s failed: %v; keeping entry for retry (issue #1847)", prNumber, comment.ID, decisionPath, statErr)
			d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "stat pending review decision", prNumber, statErr)
			return true
		}
		if !info.Mode().IsRegular() {
			// Issue #1949: a directory at decision.md is treated as
			// missing. The launch path's ClearReviewArtifacts defer
			// will remove the worktree directory and the next
			// postDecision observes a clean slate. Keep the entry
			// drop-and-fallthrough to launch, mirroring the missing
			// branch.
			d.logf("PR #%d comment %s: rehydrate entry stale, decision.md is not a regular file at tick time, falling through to launch (issue #1949)", prNumber, comment.ID)
			d.dropPendingPost(prNumber, triggerKey)
			return false
		}
		var err error
		body, err = os.ReadFile(decisionPath)
		if err != nil {
			// Read failed for some other reason (perm denied, IO).
			// Keep the entry; the next tick retries. Do NOT proceed
			// to launch because the existing post is still better
			// than re-running the agent.
			d.logf("PR #%d comment %s: rehydrate post read %s failed: %v; keeping entry for retry (issue #1847)", prNumber, comment.ID, decisionPath, err)
			d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "read pending review decision", prNumber, err)
			return true
		}
		staged, err := d.stagePublication(prNumber, triggerKey, filepath.Dir(entry.reviewState), body, snapshot.Head)
		if err != nil {
			d.logf("PR #%d comment %s: upgrade publication outbox: %v; keeping entry for retry", prNumber, comment.ID, err)
			d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "upgrade pending publication outbox", prNumber, err)
			return true
		}
		body = []byte(staged)
		d.pendingPostMu.Lock()
		if pending := d.pendingPost[prNumber]; pending != nil {
			if current, ok := pending[triggerKey]; ok {
				current.body = string(body)
				pending[triggerKey] = current
			}
		}
		d.pendingPostMu.Unlock()
	}
	if !publicationIdentified(string(body), triggerKey, snapshot.Head) {
		return d.handlePendingSnapshotFailure(ctx, prNumber, triggerKey, invalidateReviewSnapshot(filepath.Dir(entry.reviewState), snapshot))
	}

	// Honour ctx cancellation observed between ReadFile and the
	// post step: do NOT call MarkSeen so the trigger stays in
	// the prior on-disk state (the next daemon's rehydrate walker
	// picks the entry up again on restart).
	if cerr := ctx.Err(); cerr != nil {
		d.logf("PR #%d comment %s: ctx cancelled before rehydrate post; leaving entry untouched (issue #1847)", prNumber, comment.ID)
		return true
	}

	alreadyPosted, lookupErr := d.publicationLanded(ctx, prNumber, triggerKey, snapshot.Head)
	if lookupErr != nil {
		d.logf("PR #%d comment %s: rehydrate publication lookup failed: %v; keeping entry", prNumber, comment.ID, lookupErr)
		d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "observe pending review publication", prNumber, lookupErr)
		return true
	}
	if _, err := d.currentReviewSnapshot(ctx, prNumber, triggerKey, filepath.Dir(entry.reviewState)); err != nil {
		return d.handlePendingSnapshotFailure(ctx, prNumber, triggerKey, err)
	}
	if !alreadyPosted {
		lookupErr = d.CommentPoster.PostComment(ctx, prNumber, string(body))
	}
	if lookupErr != nil {
		d.logf("PR #%d comment %s: rehydrate post failed: %v; keeping entry for next-tick retry (issue #1847)", prNumber, comment.ID, lookupErr)
		d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "publish pending review decision", prNumber, lookupErr)
		return true
	}
	if _, err := d.currentReviewSnapshot(ctx, prNumber, triggerKey, filepath.Dir(entry.reviewState)); err != nil {
		return d.handlePendingSnapshotFailure(ctx, prNumber, triggerKey, err)
	}

	// Successful post. MarkSeen("success") on the per-run store
	// fires the SeenCacheInvalidator seam (production: d), which
	// MarkTerminalSeen's the (prNumber, commentID) pair in the
	// in-memory seenCache. The on-disk review-state.json gets
	// the success status updated atomically by ReviewStateStore.
	store, storeErr := NewReviewStateStore(entry.reviewState, prNumber, d)
	if storeErr != nil {
		// State store could not be opened: log and keep the entry
		// so the next tick retries — but DO call MarkTerminalSeen
		// on the seen cache so the trigger is not reprocessed as
		// a fresh launch in the interim (the entry acts as the
		// source of truth until the store can be opened).
		d.logf("PR #%d comment %s: open review-state for MarkSeen failed: %v; keeping entry and seen-cache untouched (issue #1847)", prNumber, comment.ID, storeErr)
		d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "open pending review state", prNumber, storeErr)
		return true
	}
	if err := d.acknowledgePublication(prNumber, triggerKey, entry.runDir, filepath.Dir(entry.reviewState), string(body), store); err != nil {
		d.logf("PR #%d comment %s: acknowledge publication failed in rehydrate branch: %v; keeping entry (issue #1847)", prNumber, comment.ID, err)
		d.observeHealthFailure(ctx, requestHealthKey(prNumber, triggerKey), "acknowledge pending review publication", prNumber, err)
		return true
	}
	d.resolveHealthOperation(requestHealthKey(prNumber, triggerKey))
	return true
}

// otherwise falls back to time.Now. Tests inject a custom clock.
func (d *Daemon) now() time.Time {
	if d.Clock != nil {
		return d.Clock()
	}
	return time.Now()
}

// recordLaunchFailure records the launch failure for commentID and
// returns the wrapped error so the caller can propagate it. The
// attempt counter from the foundation ticket (#2209) is read,
// incremented, and persisted alongside the per-trigger retry-budget
// stamp (issue #2211) via MarkSeenWithBudget so the gate in
// processPR can skip re-launches whose budget has not yet elapsed.
// The launch-failure backoff schedule (#2210) provides the
// duration; this ticket moves the gate from the launch goroutine
// to processPR so the per-PR slot is no longer held across the
// sleep. The seen-cache hook is NOT fired (failure is not in
// shouldSkipDedupStatus) so the S6 retryable contract is
// preserved — the next tick's processPR re-launches the trigger
// after the stamp elapses. Honours ctx cancellation observed
// before MarkSeen by leaving the status untouched (matching the
// "stays pending on cancellation" semantic pinned by issue
// #1846).
func (d *Daemon) recordLaunchFailure(ctx context.Context, commentID string, state *ReviewStateStore, cause error) error {
	if state == nil {
		return cause
	}
	if cerr := ctx.Err(); cerr != nil {
		d.logf("comment %s: ctx cancelled before launch failure recorded; leaving status untouched (issue #1846)", commentID)
		return cerr
	}
	attempts := d.carriedLaunchAttempts(commentID, state) + 1
	backoff := d.effectiveLaunchBackoff(attempts)
	stamp := d.now().Add(backoff)
	if err := state.MarkSeenWithBudget(commentID, "failure", attempts, stamp); err != nil {
		d.logf("mark %s failure (attempts=%d, nextAttemptAt=%v): %v", commentID, attempts, stamp, err)
	}
	d.nextAttemptMu.Lock()
	d.setLaunchAttemptsLocked(state.PR(), commentID, attempts)
	d.setNextAttemptAtLocked(state.PR(), commentID, stamp)
	d.nextAttemptMu.Unlock()
	d.logf("review launch failed for PR #%d request %s (attempt %d): %s; retrying at %s",
		state.PR(), commentID, attempts, summarizeOperationError(cause), stamp.UTC().Format(time.RFC3339))
	return &reportedLaunchFailure{cause: cause}
}

// reportedLaunchFailure marks a launch failure already logged with its retry
// time, so the launching goroutine does not log it again. Its text is the
// cause's, so health evidence is unchanged.
type reportedLaunchFailure struct{ cause error }

func (e *reportedLaunchFailure) Error() string { return e.cause.Error() }
func (e *reportedLaunchFailure) Unwrap() error { return e.cause }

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
