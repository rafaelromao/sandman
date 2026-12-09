package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// splitMergedContinuations separates the issues a --continue invocation must
// hand straight to the Run lifecycle from the ones the closed-issue filter may
// judge. GitHub closes an issue when its closing pull request merges, so a Run
// continued after the merge sees a closed issue; skipping it as closed would
// bypass the check that the merge targeted the Run's Base branch.
//
// An issue qualifies when its last Run left a worktree that still continues and
// its branch pull request is merged. Anything else, including an issue without
// a Run, stays in rest so today's closed and missing-worktree handling applies.
// A failed pull request lookup is an error: treating it as "not merged" would
// skip the verification the lifecycle owes the Run.
func splitMergedContinuations(ctx context.Context, client github.Client, eventLog events.EventLog, repoRoot, worktreeDir string, numbers []int) (merged, rest []int, err error) {
	if client == nil || eventLog == nil || len(numbers) == 0 {
		return nil, numbers, nil
	}
	eventsList, err := eventLog.Read()
	if err != nil {
		return nil, nil, fmt.Errorf("read event log: %w", err)
	}
	worktreeBase := strings.TrimSpace(worktreeDir)
	if worktreeBase == "" {
		worktreeBase = ".sandman/worktrees"
	}
	lastRuns := lastRunPerIssue(eventsList, numbers)
	for _, number := range numbers {
		branch, _ := payloadString(lastRuns[number].Payload, "branch")
		branch = strings.TrimSpace(branch)
		if branch == "" || !continuesInPreservedWorktree(repoRoot, worktreeBase, branch) {
			rest = append(rest, number)
			continue
		}
		isMerged, err := batch.CheckPRMergedAtHead(ctx, client, branch, "")
		if err != nil {
			return nil, nil, fmt.Errorf("check merged status for issue #%d: %w", number, err)
		}
		if isMerged {
			merged = append(merged, number)
		} else {
			rest = append(rest, number)
		}
	}
	return merged, rest, nil
}

// continuesInPreservedWorktree reports whether --continue would keep the row a
// continuation rather than fail on a missing worktree or promote it to
// --override, mirroring the checks the continuation routing makes.
func continuesInPreservedWorktree(repoRoot, worktreeBase, branch string) bool {
	worktreePath := filepath.Join(worktreeBase, branch)
	if info, err := os.Stat(worktreePath); err != nil || !info.IsDir() {
		return false
	}
	if err := sandbox.RestoreWorktreeGitPaths(repoRoot, worktreePath); err != nil {
		return false
	}
	state, actualRef := sandbox.ContinuationWorktreeStatus(repoRoot, worktreeBase, branch)
	return continuationPromotionReason(state, actualRef, branch) == ""
}
