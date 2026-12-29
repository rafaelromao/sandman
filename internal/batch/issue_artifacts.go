package batch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/hostgit"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

func Slugify(title string) string {
	var result []rune
	for _, r := range strings.ToLower(title) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			result = append(result, r)
		} else if r == ' ' || r == '-' || r == '_' {
			if len(result) > 0 && result[len(result)-1] != '-' {
				result = append(result, '-')
			}
		}
	}
	if len(result) > 0 && result[len(result)-1] == '-' {
		result = result[:len(result)-1]
	}
	return string(result)
}

// BranchName returns the standard git branch name for an issue.
//
// The branch name is always the issue-driven default shape
// "<n>-<slug>". The sourceBranch argument is accepted for
// future extensibility (e.g. namespaced issue branches), but the
// current convention keeps the branch name simple regardless of the
// configured base — git's ref-namespace model forbids encoding a
// feature branch (e.g. "feat/release-pipeline-2026q3") as a prefix
// of another branch (e.g. "feat/release-pipeline-2026q3/955-...")
// when the feature branch itself exists. The source branch is the
// orchestrator's `--base-branch` value, threaded through for that
// future extension; see ADR-0040 for the rationale.
func BranchName(issueNumber int, title string, sourceBranch string) string {
	_ = sourceBranch
	return fmt.Sprintf("%d-%s", issueNumber, Slugify(title))
}

// isMissingWorktreeError returns true when the git worktree remove error is
// caused by the worktree not existing — not a real failure.
func isMissingWorktreeError(err error, out []byte) bool {
	if err == nil {
		return false
	}
	return bytes.Contains(out, []byte("is not a working tree")) ||
		bytes.Contains(out, []byte("could not open worktree"))
}

// isPrunableWorktreeError returns true when the git worktree remove error is
// caused by a prunable worktree — a worktree whose .git gitlink points to a
// non-existent directory.
func isPrunableWorktreeError(err error, out []byte) bool {
	if err == nil {
		return false
	}
	return bytes.Contains(out, []byte("is not a .git file"))
}

// isMissingBranchError returns true when the git branch -D error is caused
// by the branch not existing — not a real failure.
func isMissingBranchError(err error, out []byte) bool {
	return err != nil && bytes.Contains(out, []byte("not found"))
}

// ClearIssueArtifacts removes worktree, branch, and event log entries
// for a given issue. It is idempotent — missing artifacts do not cause errors.
//
// When `git branch -D <branch>` from the main-repo cwd fails because the
// branch is currently checked out somewhere, and `strandedReconcile` is
// non-nil and true, the function runs the auto-recovery flow described in
// ADR-0023: (1) delete from inside a stranded worktree at the canonical
// path if present, (2) detach HEAD in a foreign worktree at a
// non-canonical path if present, (3) detach HEAD in the parent repo and
// `git branch -D` the branch only when the parent is the verified
// holder. The fallback branch is no longer used; the helper refuses
// to delete a held branch instead of force-checking out an arbitrary
// base branch underneath the operator.
//
// When `strandedReconcile` is nil, today's belt-and-suspenders behaviour
// is preserved (the failure is logged and the function continues);
// false is the explicit opt-out (`--no-reconcile-stranded`).
//
// closeOpenPRForBranch retires an open PR for branch before destructive
// override cleanup. It finds the PR via FindPRByBranch, closes it without
// merge if open, then refetches to verify it is no longer open. A nil
// github client, missing PR, or non-open state is a no-op success. A close
// error or a verification that still reports open (or a verification fetch
// error) is returned so the caller can preserve the worktree and branch.
func closeOpenPRForBranch(ctx context.Context, branch string, ghClient github.Client) error {
	if ghClient == nil {
		return nil
	}
	pr, err := ghClient.FindPRByBranch(ctx, branch)
	if err != nil {
		return fmt.Errorf("find PR for branch %s: %w", branch, err)
	}
	if pr == nil || !strings.EqualFold(strings.TrimSpace(pr.State), "open") {
		return nil
	}
	if err := ghClient.ClosePR(ctx, pr.Number); err != nil {
		return fmt.Errorf("close PR %d for branch %s: %w", pr.Number, branch, err)
	}
	verified, err := ghClient.FindPRByBranch(ctx, branch)
	if err != nil {
		return fmt.Errorf("verify PR closure for branch %s (pr %d): %w", branch, pr.Number, err)
	}
	if verified != nil && strings.EqualFold(strings.TrimSpace(verified.State), "open") {
		return fmt.Errorf("PR %d for branch %s still open after close", pr.Number, branch)
	}
	return nil
}

// `baseBranch` is accepted for API compatibility with prior call sites
// but is no longer used by the recovery flow.
func ClearIssueArtifacts(issueNumber int, branch string, worktreeDir string, eventLog events.EventLog, logWriter io.Writer, baseBranch string, strandedReconcile *bool, batchesIndexPath string, repoRoot string) {
	wtPath := filepath.Join(worktreeDir, branch)
	git := func(args ...string) *exec.Cmd {
		cmd := hostgit.Command(repoRoot, args...)
		return cmd
	}

	// Remove worktree (may fail if already removed — idempotent)
	if out, err := git("worktree", "remove", "--force", wtPath).CombinedOutput(); err != nil {
		if (isPrunableWorktreeError(err, out) || isMissingWorktreeError(err, out)) && strandedReconcile != nil && *strandedReconcile {
			if rmErr := os.RemoveAll(wtPath); rmErr != nil {
				fmt.Fprintf(logWriter, "error: remove worktree dir %s for issue %d: %v\n", wtPath, issueNumber, rmErr)
			}
			if rmErr := sandbox.RemoveWorktreeRegistration(repoRoot, wtPath); rmErr != nil {
				fmt.Fprintf(logWriter, "error: remove worktree registration %s for issue %d: %v\n", wtPath, issueNumber, rmErr)
			}
		} else if !isMissingWorktreeError(err, out) {
			fmt.Fprintf(logWriter, "error: remove worktree %s for issue %d: %v: %s\n", wtPath, issueNumber, err, out)
		}
	}
	// Delete branch (may fail if already deleted — idempotent)
	if out, err := git("branch", "-D", branch).CombinedOutput(); err != nil && !isMissingBranchError(err, out) {
		if strandedReconcile != nil && *strandedReconcile {
			recoverBranchDeleteFromMainRepo(logWriter, repoRoot, branch, worktreeDir)
			// Retry the delete from the main repo. If the recovery
			// succeeded the branch is already gone (and `git branch -D`
			// will report "not found", suppressed by
			// isMissingBranchError); if recovery failed, surface the
			// original failure.
			if retryOut, retryErr := git("branch", "-D", branch).CombinedOutput(); retryErr != nil && !isMissingBranchError(retryErr, retryOut) {
				fmt.Fprintf(logWriter, "error: delete branch %s for issue %d: %v: %s\n", branch, issueNumber, retryErr, retryOut)
			}
		} else {
			fmt.Fprintf(logWriter, "error: delete branch %s for issue %d: %v: %s\n", branch, issueNumber, err, out)
		}
	}

	// Belt-and-suspenders: if the worktree directory still exists on disk
	// (e.g. a previous run crashed mid-`git worktree add` and left an orphan
	// dir that git never registered), remove it directly. Idempotent.
	// Skip in override mode — worktrees persist until sandman clean.
	if strandedReconcile == nil || !*strandedReconcile {
		if err := os.RemoveAll(wtPath); err != nil {
			fmt.Fprintf(logWriter, "error: remove worktree dir %s for issue %d: %v\n", wtPath, issueNumber, err)
		}
	}

	// Override preserves prior AgentRun history: events are append-only
	// and batch/run artifacts (batches.json, batch.json, run.log) are
	// retained. Only the worktree and branch are replaced for the new
	// attempt so the earlier blocked event remains inspectable.
	_ = eventLog
	_ = batchesIndexPath
}

// recoverBranchDeleteFromMainRepo attempts to unstick `git branch -D <branch>`
// when the branch is checked out somewhere that blocks the delete. It
// mirrors the recovery strategy from WorktreeSandbox.Start (issue #937):
//  1. Detect a stranded worktree at <worktreeBase>/<branch>; if present,
//     delete the branch from inside that worktree's cwd (which bypasses
//     the main-repo guard).
//  2. Otherwise, detect a foreign live worktree at a non-canonical path
//     holding the branch; if found, detach its HEAD via
//     `git -C <path> checkout --detach`. This is the only step that
//     preserves a foreign worktree's directory, `.git` gitlink, and
//     `.git/worktrees/<dir>` registration — the foreign worktree is left
//     in detached HEAD state at the same commit (no data loss).
//  3. Otherwise, if the main repo itself holds the branch (its HEAD is
//     `refs/heads/<branch>`), detach HEAD in the main repo (working tree
//     untouched) and delete the branch via `git branch -D`. The
//     `git branch -D` form (rather than raw `git update-ref -d`) re-checks
//     worktree holders atomically with the ref-drop, closing the TOCTOU
//     window where a sibling worktree could check out the branch between
//     the parent's detach and the ref-drop. This keeps the operator's
//     working-tree contents intact instead of force-checking out the base
//     branch underneath them.
//
// The guard in step 3 is critical: without verifying that the parent HEAD
// actually points at the branch, a foreign-worktree holder race (or a
// `git branch -D` failure caused by something other than a checked-out
// branch) would silently detach the parent's HEAD even when the parent
// is on a different branch. The ref-drop is also refused if the parent
// HEAD is already detached — we cannot tell whether the parent or a
// foreign worktree holds the branch in that state.
//
// On failure at any step, a warning is logged. The caller retries the
// delete after this returns.
func recoverBranchDeleteFromMainRepo(logWriter io.Writer, repoRoot, branch, worktreeBase string) {
	absBase, err := filepath.Abs(worktreeBase)
	if err != nil {
		fmt.Fprintf(logWriter, "warning: resolve worktree base for stranded recovery: %v\n", err)
		return
	}
	if info, stranded := sandbox.StrandedWorktree(repoRoot, absBase, branch); stranded {
		delCmd := hostgit.Command(info.Path, "branch", "-D", branch)
		if out, err := delCmd.CombinedOutput(); err != nil {
			fmt.Fprintf(logWriter, "warning: delete branch %s from stranded worktree %s: %v: %s\n", branch, info.Path, err, out)
		}
		return
	}
	// Strategy 2: foreign worktree (non-canonical, non-main-repo path).
	// ForeignStrandedWorktree may also return the main repo as a
	// "foreign" entry when the main repo is on the branch and its
	// path differs from the canonical worktree path; in that case we
	// fall through to strategy 3 below.
	if info, foreign := sandbox.ForeignStrandedWorktree(repoRoot, absBase, branch); foreign && !sandbox.SamePath(info.Path, repoRoot) {
		if err := sandbox.ReleaseBranchInWorktree(info.Path); err != nil {
			fmt.Fprintf(logWriter, "warning: detach HEAD in foreign worktree %s: %v\n", info.Path, err)
		}
		return
	}
	// Strategy 3: main repo on branch. Detach HEAD and delete the branch
	// via `git branch -D`. The `git branch -D` form re-checks worktree
	// holders atomically with the ref-drop, closing the TOCTOU window
	// where a sibling worktree could check out the branch between the
	// parent's detach and the delete.
	headRef, headErr := sandbox.CurrentBranchRef(repoRoot)
	if headErr != nil {
		fmt.Fprintf(logWriter, "warning: drop refs/heads/%s: main repo HEAD is not a symbolic ref — refusing to detach (foreign worktree holder race?): %v\n", branch, headErr)
		return
	}
	if headRef != "refs/heads/"+branch {
		fmt.Fprintf(logWriter, "warning: drop refs/heads/%s: main repo HEAD is %q, not the target branch — refusing to detach (foreign worktree holder race?)\n", branch, headRef)
		return
	}
	detach := hostgit.Command(repoRoot, "checkout", "--detach")
	if out, err := detach.CombinedOutput(); err != nil {
		fmt.Fprintf(logWriter, "warning: detach HEAD in main repo: %v: %s\n", err, out)
		return
	}
	drop := hostgit.Command(repoRoot, "branch", "-D", branch)
	if out, err := drop.CombinedOutput(); err != nil {
		fmt.Fprintf(logWriter, "warning: drop branch refs/heads/%s in main repo via 'git branch -D': %v: %s\n", branch, err, out)
	}
}
