package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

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
