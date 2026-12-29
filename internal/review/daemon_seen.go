package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
)

type reviewSeenCache struct {
	seenCache            map[int]map[string]bool
	seenCacheMu          sync.RWMutex
	seenFilesMu          sync.RWMutex
	batchIndexSnapshot   fileSnapshot
	reviewStateSnapshots map[string]fileSnapshot
	commentStatePaths    map[reviewStateKey]string
}

// IsTerminalSeen reports whether the daemon's seen cache currently
// records (prNumber, commentID) as terminal-seen. It is exposed for
// tests and for callers that need to check membership outside the
// per-tick short-circuit.
func (d *Daemon) IsTerminalSeen(prNumber int, commentID string) bool {
	return d.terminalSeen(prNumber, commentID)
}

func (d *reviewSeenCache) terminalSeen(prNumber int, commentID string) bool {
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
	d.markSeen(prNumber, commentID)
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
	d.forget(prNumber, commentID)
}

func (d *reviewSeenCache) forget(prNumber int, commentID string) {
	d.seenCacheMu.Lock()
	defer d.seenCacheMu.Unlock()
	if seen, ok := d.seenCache[prNumber]; ok {
		delete(seen, commentID)
	}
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

func (d *reviewSeenCache) replaceSeenFileSnapshots(indexSnapshot fileSnapshot, stateSnapshots map[string]fileSnapshot, commentPaths map[reviewStateKey]string) {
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

// InvalidateSeenCache forces a rebuild of the seen cache by re-running
// the on-disk scan. Callers use this when an out-of-band change to
// .sandman/batches.json or a review-state.json is observed (e.g. via
// fsnotify) or as a slow-tick recovery path.
func (d *Daemon) InvalidateSeenCache() error {
	return d.loadSeenCache()
}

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

func (d *reviewSeenCache) durableSnapshot(prNumber int, candidates []reviewTrigger, nextAttemptAt func(int, string) time.Time) triggerDurableState {
	d.seenCacheMu.RLock()
	defer d.seenCacheMu.RUnlock()
	state := triggerDurableState{
		TerminalSeen:  make(map[string]bool, len(candidates)),
		NextAttemptAt: make(map[string]time.Time, len(candidates)),
	}
	for _, candidate := range candidates {
		state.TerminalSeen[candidate.key] = d.seenCache[prNumber][candidate.key]
		state.NextAttemptAt[candidate.key] = nextAttemptAt(prNumber, candidate.key)
	}
	return state
}

func (d *reviewSeenCache) reconcileSeen(prNumber int, commentID, key string) {
	d.seenCacheMu.Lock()
	if seen := d.seenCache[prNumber]; seen != nil {
		if seen[commentID] {
			delete(seen, commentID)
			seen[key] = true
		}
	}
	d.seenCacheMu.Unlock()
}

func (d *reviewSeenCache) markSeen(prNumber int, commentID string) {
	d.seenCacheMu.Lock()
	if d.seenCache == nil {
		d.seenCache = map[int]map[string]bool{}
	}
	if _, ok := d.seenCache[prNumber]; !ok {
		d.seenCache[prNumber] = map[string]bool{}
	}
	d.seenCache[prNumber][commentID] = true
	d.seenCacheMu.Unlock()
}
