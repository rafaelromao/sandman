package review

import (
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
)

type reviewPollState struct {
	commentVersions   map[int]time.Time
	commentVersionsMu sync.Mutex
	rateLimitedUntil  time.Time
	rateLimitedMu     sync.Mutex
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

func (d *reviewPollState) markCommentsRead(pr github.PR) {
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
