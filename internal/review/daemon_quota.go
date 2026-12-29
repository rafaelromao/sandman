package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewquota"
)

type quotaPause struct {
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
}

const quotaProbeIntervalDefault = 10 * time.Minute

func (d *quotaPause) effectiveQuotaProbeInterval() time.Duration {
	if d.quotaProbeInterval > 0 {
		return d.quotaProbeInterval
	}
	return quotaProbeIntervalDefault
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

func (d *quotaPause) isQuotaPaused() bool {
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
func (d *quotaPause) quotaPauseUntil(now, reset time.Time) (time.Time, time.Time) {
	if batch.TrustedProviderReset(reset, now) {
		return reset.UTC(), reset.UTC()
	}
	return now.Add(d.effectiveQuotaProbeInterval()), time.Time{}
}

// IsQuotaPaused reports whether the daemon is currently pausing review launches due to a review agent's usage-limit (quota) exhaustion. Exposed for tests. Issue #2699.
func (d *Daemon) IsQuotaPaused() bool { return d.isQuotaPaused() }

// QuotaPausedUntil returns the time until which quota-paused triggers are gated. Exposed for tests. Issue #2699.
func (d *Daemon) QuotaPausedUntil() time.Time {
	return d.pausedUntil()
}

func (d *quotaPause) pausedUntil() time.Time {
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

func (d *quotaPause) finishRestartProbe() {
	d.quotaMu.Lock()
	d.quotaRestartProbe = false
	d.quotaMu.Unlock()
}
