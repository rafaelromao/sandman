package batch

import (
	"context"
	"fmt"
	"io"

	"github.com/rafaelromao/sandman/internal/github"
)

// ImplementedFilter drops work items that are already Implemented into the
// Base branch from a selection. It asks the same question as dependency
// resolution (blockerSatisfaction) and remembers its answers, so one filter
// shared across the stages of a selection asks GitHub about each work item at
// most once.
type ImplementedFilter struct {
	satisfaction *blockerSatisfaction
	warnings     io.Writer
}

// NewImplementedFilter builds a filter over live, the client that can answer
// the Implemented lookup. An empty baseBranch means the repository's default
// branch, read from live only when a lookup needs it.
func NewImplementedFilter(live github.Client, baseBranch string, warnings io.Writer) *ImplementedFilter {
	return &ImplementedFilter{
		satisfaction: newBlockerSatisfaction(live, repositoryBaseBranch(baseBranch, live)),
		warnings:     warnings,
	}
}

// Skip returns the candidates that are not Implemented, in their given order,
// and how many it dropped, reporting each dropped one on the warnings writer.
// Candidates are treated as open: a closed work item is the caller's to drop
// first, so it never reaches the lookup. All candidates go to the lookup in
// one grouped call. A read failure returns an error and no selection, so a
// work item whose state is unknown is never selected.
func (f *ImplementedFilter) Skip(ctx context.Context, candidates []int) ([]int, int, error) {
	if len(candidates) == 0 {
		return nil, 0, nil
	}
	states := make(map[int]string, len(candidates))
	for _, number := range candidates {
		states[number] = "open"
	}
	implemented, err := f.satisfaction.satisfied(ctx, states)
	if err != nil {
		return nil, 0, fmt.Errorf("check implemented work items: %w", err)
	}
	kept := make([]int, 0, len(candidates))
	skipped := 0
	for _, number := range candidates {
		if !implemented[number] {
			kept = append(kept, number)
			continue
		}
		pr, _ := f.satisfaction.implementingPR(number)
		fmt.Fprintf(f.warnings, "Issue #%d is implemented (PR #%d merged into %s), skipping\n", number, pr.Number, pr.BaseRefName)
		skipped++
	}
	return kept, skipped, nil
}
