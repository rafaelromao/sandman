package batch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/hostgit"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

const gatePRHeadChanged = "pull-request-head-changed"

func (s *runSession) livePRHeadForLifecycle(ctx context.Context, workDir, branch string, pr *github.PR, currentHead string, currentHeadErr error) (string, string, error) {
	if pr == nil {
		return currentHead, currentHead, nil
	}
	prHead := strings.TrimSpace(pr.HeadRefOid)
	if prHead == "" {
		return currentHead, currentHead, nil
	}
	if currentHeadErr != nil {
		return prHead, "", fmt.Errorf("read implementation worktree head: %w", currentHeadErr)
	}
	if s.opts.currentHead != nil {
		// Tests may inject a symbolic head without constructing a Git worktree.
		// The injected value remains the test's local-head authority; without a
		// real Git worktree, a mismatch must stay a stale-head pending decision.
		if strings.TrimSpace(currentHead) == "" {
			return currentHead, currentHead, nil
		}
		if !strings.EqualFold(currentHead, prHead) {
			return currentHead, currentHead, nil
		}
		return prHead, currentHead, nil
	}
	if strings.TrimSpace(currentHead) == "" {
		return prHead, "", fmt.Errorf("implementation worktree head is unavailable")
	}
	if strings.EqualFold(currentHead, prHead) {
		return prHead, currentHead, nil
	}
	updatedHead, _, err := reconcileWorktreeToPRHead(ctx, workDir, branch, pr.Number, prHead)
	if err != nil {
		return prHead, currentHead, err
	}
	return prHead, updatedHead, nil
}

// reconcileWorktreeToPRHead advances a clean issue worktree to the exact live
// PR head. It refuses branch changes, dirty trees, overwritten submodules,
// non-matching remote heads, and non-fast-forward updates so a lifecycle
// re-entry never overwrites agent work or silently switches to a different
// revision.
func reconcileWorktreeToPRHead(ctx context.Context, workDir, branch string, prNumber int, prHead string) (string, bool, error) {
	workDir = strings.TrimSpace(workDir)
	branch = strings.TrimSpace(branch)
	prHead = strings.TrimSpace(prHead)
	if workDir == "" || branch == "" || prNumber <= 0 || !isGitObjectID(prHead) {
		return "", false, fmt.Errorf("pull-request head reconciliation identity is incomplete")
	}

	currentRef, err := runGitAt(ctx, workDir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("inspect worktree branch: %w", err)
	}
	expectedRef := "refs/heads/" + branch
	if currentRef != expectedRef {
		return "", false, fmt.Errorf("worktree branch is %q, want %q", strings.TrimPrefix(currentRef, "refs/heads/"), branch)
	}
	currentHead, err := currentBranchHead(workDir)
	if err != nil {
		return "", false, fmt.Errorf("inspect worktree head: %w", err)
	}
	if strings.EqualFold(currentHead, prHead) {
		return currentHead, false, nil
	}

	status, err := runGitAt(ctx, workDir, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return currentHead, false, fmt.Errorf("inspect worktree changes: %w", err)
	}
	if status != "" {
		return currentHead, false, fmt.Errorf("worktree has uncommitted changes")
	}

	temporaryRef := fmt.Sprintf("refs/sandman/pr-head-reconcile/%d/%s", prNumber, prHead)
	refspec := "+refs/heads/" + branch + ":" + temporaryRef
	if _, err := runGitAt(ctx, workDir, "fetch", "--no-tags", "origin", refspec); err != nil {
		return currentHead, false, fmt.Errorf("fetch pull-request branch: %w", err)
	}
	defer removeTemporaryRef(ctx, workDir, temporaryRef)

	fetchedHead, err := runGitAt(ctx, workDir, "rev-parse", "--verify", temporaryRef+"^{commit}")
	if err != nil {
		return currentHead, false, fmt.Errorf("verify fetched pull-request head: %w", err)
	}
	if !strings.EqualFold(fetchedHead, prHead) {
		return currentHead, false, fmt.Errorf("fetched branch head %s does not match live pull-request head %s", fetchedHead, prHead)
	}
	submodule, err := sandbox.OverwrittenSubmodule(ctx, workDir, prHead)
	if err != nil {
		return currentHead, false, fmt.Errorf("check for overwritten submodules: %w", err)
	}
	if submodule != "" {
		return currentHead, false, fmt.Errorf("pull-request head would overwrite the submodule %q", submodule)
	}
	if _, err := runGitAt(ctx, workDir, "merge", "--ff-only", "--no-edit", prHead); err != nil {
		return currentHead, false, fmt.Errorf("fast-forward worktree to pull-request head: %w", err)
	}
	updatedHead, err := currentBranchHead(workDir)
	if err != nil {
		return currentHead, false, fmt.Errorf("verify reconciled worktree head: %w", err)
	}
	if !strings.EqualFold(updatedHead, prHead) {
		return updatedHead, false, fmt.Errorf("worktree head %s does not match live pull-request head %s after fast-forward", updatedHead, prHead)
	}
	return updatedHead, true, nil
}

// temporaryRefCleanupTimeout bounds deleting the reconciliation ref, which
// must still run after the caller is cancelled but must not hang on Git.
const temporaryRefCleanupTimeout = 10 * time.Second

func removeTemporaryRef(ctx context.Context, workDir, ref string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), temporaryRefCleanupTimeout)
	defer cancel()
	_, _ = runGitAt(cleanupCtx, workDir, "update-ref", "-d", ref)
}

func isGitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
}

func runGitAt(ctx context.Context, workDir string, args ...string) (string, error) {
	cmdArgs := append([]string{"-C", workDir}, args...)
	cmd := hostgit.CommandContext(ctx, "", cmdArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}
