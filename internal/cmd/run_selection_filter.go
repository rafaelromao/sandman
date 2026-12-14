package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

func filterSelectionSatisfied(ctx context.Context, numbers []int, metadata, live github.Client, filter *selectionFilter, warnings io.Writer) ([]int, error) {
	open, err := batch.FilterClosedIssues(ctx, numbers, metadata.SearchIssues, live.FetchIssue, warnings)
	openSet := make(map[int]struct{}, len(open))
	for _, n := range open {
		openSet[n] = struct{}{}
	}
	for _, n := range numbers {
		if _, ok := openSet[n]; !ok {
			filter.excluded[n] = struct{}{}
		}
	}
	if err != nil {
		return nil, err
	}
	kept, skipped, err := filter.Skip(ctx, open)
	if err != nil {
		return nil, err
	}
	if len(kept) == 0 && skipped > 0 {
		return nil, batch.ErrAllExplicitClosed
	}
	return kept, nil
}

// selectionFilter groups fresh and continued candidates by the Base each row
// will actually use. Merged continuations remain visible to the lifecycle.
type selectionFilter struct {
	client      github.Client
	warnings    io.Writer
	base        string
	bases       map[int]string
	merged      map[int]struct{}
	branches    map[int]string
	checked     map[int]bool
	filters     map[string]*batch.ImplementedFilter
	excluded    map[int]struct{}
	repoRoot    string
	worktreeDir string
}

func newSelectionFilter(client github.Client, warnings io.Writer, base string, log []events.Event, continuing bool, repoRoot, worktreeDir string) *selectionFilter {
	f := &selectionFilter{client: client, warnings: warnings, base: base, bases: map[int]string{}, merged: map[int]struct{}{}, branches: map[int]string{}, checked: map[int]bool{}, filters: map[string]*batch.ImplementedFilter{}, excluded: map[int]struct{}{}, repoRoot: repoRoot, worktreeDir: worktreeDir}
	if !continuing {
		return f
	}
	last := map[int]events.Event{}
	for _, event := range log {
		if (event.Type == "run.started" || event.Type == "run.continued") && event.Issue > 0 {
			last[event.Issue] = event
		}
	}
	if strings.TrimSpace(worktreeDir) == "" {
		worktreeDir = ".sandman/worktrees"
	}
	f.worktreeDir = worktreeDir
	for n, event := range last {
		branch, _ := payloadString(event.Payload, "branch")
		saved, _ := payloadString(event.Payload, "base_branch")
		if strings.TrimSpace(branch) != "" && strings.TrimSpace(saved) != "" {
			f.bases[n] = strings.TrimSpace(saved)
		}
		f.branches[n] = strings.TrimSpace(branch)
	}
	return f
}

func (f *selectionFilter) Skip(ctx context.Context, numbers []int) ([]int, int, error) {
	if _, err := f.Merged(ctx, numbers); err != nil {
		return nil, 0, err
	}
	if _, ok := f.client.(github.ImplementedPRFinder); !ok {
		return numbers, 0, nil
	}
	groups := map[string][]int{}
	var order []string
	for _, n := range numbers {
		if _, ok := f.merged[n]; ok {
			continue
		}
		base := f.bases[n]
		if base == "" {
			if f.base == "" {
				if err := f.resolveBase(ctx); err != nil {
					return nil, 0, err
				}
			}
			base = f.base
		}
		if _, ok := groups[base]; !ok {
			order = append(order, base)
		}
		groups[base] = append(groups[base], n)
	}
	allowed := map[int]struct{}{}
	for n := range f.merged {
		allowed[n] = struct{}{}
	}
	skipped := 0
	for _, base := range order {
		filter := f.filters[base]
		if filter == nil {
			filter = batch.NewImplementedFilter(f.client, base, f.warnings)
			f.filters[base] = filter
		}
		kept, count, err := filter.Skip(ctx, groups[base])
		if err != nil {
			return nil, 0, err
		}
		skipped += count
		for _, n := range kept {
			allowed[n] = struct{}{}
		}
	}
	var kept []int
	for _, n := range numbers {
		if _, ok := allowed[n]; ok {
			kept = append(kept, n)
		} else {
			f.excluded[n] = struct{}{}
		}
	}
	return kept, skipped, nil
}

func (f *selectionFilter) resolveBase(ctx context.Context) error {
	if f.base != "" {
		return nil
	}
	base, err := batch.RepositoryDefaultBranch(ctx, f.client)
	if err != nil {
		return batch.UnknownDefaultBranchError(err)
	}
	f.base = base
	return nil
}

func (f *selectionFilter) defaultBase(ctx context.Context) (string, error) {
	if err := f.resolveBase(ctx); err != nil {
		return "", err
	}
	return f.base, nil
}

// Merged classifies only candidates, without mutating their worktrees.
func (f *selectionFilter) Merged(ctx context.Context, numbers []int) ([]int, error) {
	var result []int
	for _, n := range numbers {
		if branch := f.branches[n]; branch != "" && !f.checked[n] {
			if continuesInPreservedWorktree(f.repoRoot, f.worktreeDir, branch) {
				merged, err := batch.CheckPRMergedAtHead(ctx, f.client, branch, "")
				if err != nil {
					return nil, fmt.Errorf("check merged status for issue #%d: %w", n, err)
				}
				if merged {
					f.merged[n] = struct{}{}
				}
			} else {
				// A promoted override runs on the batch Base, not its saved Base.
				delete(f.bases, n)
			}
			f.checked[n] = true
		}
		if _, ok := f.merged[n]; ok {
			result = append(result, n)
		}
	}
	return result, nil
}
