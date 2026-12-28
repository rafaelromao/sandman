package review

import (
	"context"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
)

type reviewRetries struct {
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
}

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

func (d *reviewRetries) setNextAttemptAtLocked(prNumber int, commentID string, stamp time.Time) {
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
func (d *reviewRetries) hydrateRetryLocked(prNumber int, sc batchindex.SeenComment) {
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

func (d *reviewRetries) setLaunchAttemptsLocked(prNumber int, commentID string, attempts int) {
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
func (d *reviewRetries) carriedLaunchAttempts(commentID string, state *ReviewStateStore) int {
	d.nextAttemptMu.RLock()
	defer d.nextAttemptMu.RUnlock()
	return max(d.launchAttempts[state.PR()][commentID], ReadFailureAttempts(state, commentID))
}

func (d *reviewRetries) hasRetryAttempt(prNumber int) bool {
	d.nextAttemptMu.RLock()
	defer d.nextAttemptMu.RUnlock()
	return len(d.nextAttempt[prNumber]) > 0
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

func (d *reviewRetries) reconcileRetries(prNumber int, commentID, key string) {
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
}
