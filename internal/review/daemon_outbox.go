package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

type publicationOutbox struct {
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

// peekPendingPost reports the rehydrate post entry for
// (prNumber, commentID), if any. The slice-A/B/C/D/E regression
// tests use this to observe the in-memory map without depending
// on processPR's launch/rehydrate internal wiring. Returns
// (entry, true) on a hit, (zero, false) on a miss. Reads the
// pendingPostMu lock under which the walker (Slice B) writes.
func (d *publicationOutbox) peekPendingPost(prNumber int, commentID string) (pendingPostEntry, bool) {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	if m, ok := d.pendingPost[prNumber]; ok {
		if entry, ok := m[commentID]; ok {
			return entry, true
		}
	}
	return pendingPostEntry{}, false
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

func (d *publicationOutbox) hasPendingPost(prNumber int) bool {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	return len(d.pendingPost[prNumber]) > 0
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

func (d *publicationOutbox) pendingSnapshot(prNumber int, candidates []reviewTrigger) map[string]bool {
	d.pendingPostMu.Lock()
	defer d.pendingPostMu.Unlock()
	pending := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if _, ok := d.pendingPost[prNumber][candidate.key]; ok {
			pending[candidate.key] = true
		}
	}
	return pending
}

func (d *publicationOutbox) reconcilePending(prNumber int, commentID, key string) {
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
