package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/rafaelromao/sandman/internal/github"
)

// Preparation selects the inputs to one validated graph. ReadyIssues are
// runtime-owned continuations: they join after discovery and closed filtering,
// but still participate in dependency validation.
type Preparation struct {
	Issues              []int
	ReadyIssues         []int
	IncludeDependencies bool
	// BaseBranch is the Base branch open external blockers must be Implemented
	// into to release their dependents. Empty means the repository's default
	// branch, read from the live client only when a blocker needs it.
	BaseBranch string
	// ResolveBase shares a lazy default-branch resolution with selection and launch.
	ResolveBase func(context.Context) (string, error)
	// BaseBranches overrides BaseBranch for preserved continuation rows.
	BaseBranches map[int]string
	// MergedContinuations identifies discovered rows that must reach lifecycle
	// verification even if their own pull request is already merged.
	MergedContinuations func(context.Context, []int) ([]int, error)
	// ExcludedIssues are candidates already rejected at selection; never
	// re-admit them if discovery finds them again.
	ExcludedIssues map[int]struct{}
	// ImplementedFilters preserve base-scoped answers across selection,
	// expansion and gate evaluation.
	ImplementedFilters map[string]*ImplementedFilter
}

// Preparer owns Specification discovery, closed-child filtering, and declared
// and parent completion gates. Its metadata snapshot is confined to Prepare;
// the live client is used for fresh filtering fallback, never that snapshot.
type Preparer struct {
	metadata github.Client
	live     github.Client
	warnings io.Writer
}

func NewPreparer(metadata, live github.Client, warnings io.Writer) *Preparer {
	if warnings == nil {
		warnings = os.Stderr
	}
	return &Preparer{metadata: metadata, live: live, warnings: warnings}
}

// Prepare finishes the whole graph before execution can start. Discovery
// provenance stays in ParentChildren; only children admitted to the executable
// batch contribute parent gates in Deps. Neither is persisted to GitHub.
func (p *Preparer) Prepare(ctx context.Context, input Preparation) (*ResolvedBatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (len(input.Issues) > 0 || len(input.ReadyIssues) > 0) && (p.metadata == nil || p.live == nil) {
		return nil, fmt.Errorf("github client is required")
	}
	if input.ImplementedFilters == nil {
		input.ImplementedFilters = make(map[string]*ImplementedFilter)
	}
	if input.ResolveBase == nil {
		input.ResolveBase = repositoryBaseBranch(input.BaseBranch, p.live)
	}
	resolveBase := input.ResolveBase
	var resolvedBase string
	input.ResolveBase = func(ctx context.Context) (string, error) {
		if resolvedBase != "" {
			return resolvedBase, nil
		}
		base, err := resolveBase(ctx)
		if err == nil {
			resolvedBase = base
		}
		return base, err
	}
	fetches := newIssueFetchGroup()
	specs := NewSpecificationResolver(p.metadata, p.warnings)
	issues, parents, err := specs.resolve(ctx, input.Issues, fetches)
	if err != nil {
		return nil, fmt.Errorf("resolve specifications: %w", err)
	}
	if input.MergedContinuations != nil {
		existing := make(map[int]struct{}, len(input.Issues)+len(input.ReadyIssues))
		for _, n := range append(append([]int(nil), input.Issues...), input.ReadyIssues...) {
			existing[n] = struct{}{}
		}
		var introduced []int
		for _, n := range issues {
			_, excluded := input.ExcludedIssues[n]
			if _, ok := existing[n]; !ok && !excluded {
				introduced = append(introduced, n)
			}
		}
		merged, classifyErr := input.MergedContinuations(ctx, introduced)
		if classifyErr != nil {
			return nil, classifyErr
		}
		input.ReadyIssues = append(input.ReadyIssues, merged...)
	}
	// A ready continuation can also be discovered as a child. Remove it from
	// both closure and Implemented filtering before joining it back below.
	ready := make(map[int]struct{}, len(input.ReadyIssues))
	for _, n := range input.ReadyIssues {
		ready[n] = struct{}{}
	}
	expanded := issues
	fresh := make([]int, 0, len(issues))
	for _, n := range issues {
		_, excluded := input.ExcludedIssues[n]
		if _, ok := ready[n]; !ok && !excluded {
			fresh = append(fresh, n)
		}
	}
	issues = fresh
	if len(issues) > 0 {
		// Implemented state is read live for the same reason as below, and one
		// filter serves every stage so a work item is looked up at most once.
		issues, err = p.filterExpansionByBase(ctx, issues, input)
		if err != nil {
			return nil, err
		}
	}
	admitted := make(map[int]struct{}, len(issues)+len(ready))
	for _, n := range issues {
		admitted[n] = struct{}{}
	}
	for n := range ready {
		admitted[n] = struct{}{}
	}
	issues = make([]int, 0, len(expanded)+len(input.ReadyIssues))
	for _, n := range expanded {
		if _, ok := admitted[n]; ok {
			issues = append(issues, n)
		}
	}
	issues = uniqueIssues(append(issues, input.ReadyIssues...))
	dependencies := NewDependencyResolver(p.metadata)
	dependencies.warningWriter = p.warnings
	// Implemented state is read live: the metadata snapshot only ever holds
	// what the command read earlier, and the default branch is not part of it.
	dependencies.lookupClient = p.live
	dependencies.resolveBase = input.ResolveBase
	dependencies.defaultBase = input.BaseBranch
	dependencies.baseBranches = input.BaseBranches
	dependencies.implementedFilters = input.ImplementedFilters
	dependencies.resolveFilteredChildren = true
	resolved, err := dependencies.resolve(ctx, issues, input.IncludeDependencies, parents, fetches)
	if err != nil {
		return nil, fmt.Errorf("resolve dependencies: %w", err)
	}
	resolved.ParentChildren = parents
	resolved.IssueTitles = make(map[int]string, len(resolved.Issues))
	for _, number := range resolved.Issues {
		resolved.IssueTitles[number] = fetches.cache[number].Title
	}
	return resolved, nil
}

func (p *Preparer) filterExpansionByBase(ctx context.Context, expanded []int, input Preparation) ([]int, error) {
	open, err := FilterClosedIssuesAfterExpansion(ctx, expanded, input.Issues, p.metadata.SearchIssues, p.live.FetchIssue, p.warnings)
	if err != nil {
		return nil, err
	}
	selected := make(map[int]struct{}, len(input.Issues))
	for _, n := range input.Issues {
		selected[n] = struct{}{}
	}
	groups := make(map[string][]int)
	var bases []string
	for _, n := range open {
		if _, ok := selected[n]; ok {
			continue
		}
		base := input.BaseBranches[n]
		if base == "" {
			base = input.BaseBranch
			if base == "" {
				if _, ok := p.live.(github.ImplementedPRFinder); ok {
					base, err = input.ResolveBase(ctx)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if _, ok := groups[base]; !ok {
			bases = append(bases, base)
		}
		groups[base] = append(groups[base], n)
	}
	for _, base := range bases {
		filter := input.ImplementedFilters[base]
		if filter == nil {
			filter = NewImplementedFilter(p.live, base, p.warnings)
			if input.ImplementedFilters != nil {
				input.ImplementedFilters[base] = filter
			}
		}
		kept, _, err := filter.Skip(ctx, groups[base])
		if err != nil {
			return nil, err
		}
		for _, n := range kept {
			selected[n] = struct{}{}
		}
	}
	var result []int
	for _, n := range open {
		if _, ok := selected[n]; ok {
			result = append(result, n)
		}
	}
	return result, nil
}

// ErrAllExplicitClosed reports a selection left empty by closed or Implemented
// work items, distinct from an expansion that produces no runnable children
// (which is a successful no-op).
var ErrAllExplicitClosed = errors.New("all explicit issues are closed or implemented")

// FilterClosedIssues prefers one open-issue search. A failed or truncated
// search falls back to the caller's live fetch, with per-issue warnings.
func FilterClosedIssues(ctx context.Context, numbers []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer) ([]int, error) {
	results, searchErr := search(ctx, "is:open")
	filtered := make([]int, 0, len(numbers))
	closedCount := 0
	if searchErr == nil && len(results) < 1000 {
		open := make(map[int]struct{}, len(results))
		for _, issue := range results {
			open[issue.Number] = struct{}{}
		}
		for _, n := range numbers {
			if _, ok := open[n]; !ok {
				fmt.Fprintf(warnings, "Issue #%d is closed, skipping\n", n)
				closedCount++
				continue
			}
			filtered = append(filtered, n)
		}
	} else {
		for _, n := range numbers {
			issue, err := fetch(ctx, n)
			if err != nil {
				fmt.Fprintf(warnings, "Warning: could not fetch issue #%d: %v\n", n, err)
				continue
			}
			if github.IsIssueClosed(issue) {
				fmt.Fprintf(warnings, "Issue #%d is closed, skipping\n", n)
				closedCount++
				continue
			}
			filtered = append(filtered, n)
		}
	}
	if len(filtered) == 0 && closedCount > 0 {
		return nil, ErrAllExplicitClosed
	}
	return filtered, nil
}

// FilterSatisfiedIssues drops every work item that no longer needs a Run: first
// the closed ones, with their own message and without ever looking them up,
// then the open ones that are already Implemented into the Base branch.
func FilterSatisfiedIssues(ctx context.Context, numbers []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), implemented *ImplementedFilter, warnings io.Writer) ([]int, error) {
	open, err := FilterClosedIssues(ctx, numbers, search, fetch, warnings)
	if err != nil {
		return nil, err
	}
	kept, skipped, err := implemented.Skip(ctx, open)
	if err != nil {
		return nil, err
	}
	if len(kept) == 0 && skipped > 0 {
		return nil, ErrAllExplicitClosed
	}
	return kept, nil
}

// FilterSatisfiedIssuesAfterExpansion drops, from a Specification expansion,
// every work item that no longer needs a Run. The closed filter keeps its
// whole-list behaviour; the Implemented lookup then judges only the work items
// discovery introduced, because a number the user typed was already judged when
// it was selected. A Specification left with no runnable children is a no-op
// rather than a selection error.
func FilterSatisfiedIssuesAfterExpansion(ctx context.Context, expanded, selected []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), implemented *ImplementedFilter, warnings io.Writer) ([]int, error) {
	open, err := FilterClosedIssuesAfterExpansion(ctx, expanded, selected, search, fetch, warnings)
	if err != nil {
		return nil, err
	}
	selectedSet := make(map[int]struct{}, len(selected))
	for _, n := range selected {
		selectedSet[n] = struct{}{}
	}
	var introduced []int
	for _, n := range open {
		if _, ok := selectedSet[n]; !ok {
			introduced = append(introduced, n)
		}
	}
	kept, skipped, err := implemented.Skip(ctx, introduced)
	if err != nil {
		return nil, err
	}
	if skipped == 0 {
		return open, nil
	}
	keptSet := make(map[int]struct{}, len(kept))
	for _, n := range kept {
		keptSet[n] = struct{}{}
	}
	filtered := make([]int, 0, len(open)-skipped)
	for _, n := range open {
		_, typed := selectedSet[n]
		if _, ok := keptSet[n]; typed || ok {
			filtered = append(filtered, n)
		}
	}
	return filtered, nil
}

// FilterClosedIssuesAfterExpansion filters only when discovery introduced new
// numbers. An entirely closed expansion is a no-op rather than a selection error.
func FilterClosedIssuesAfterExpansion(ctx context.Context, expanded, selected []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer) ([]int, error) {
	selectedSet := make(map[int]struct{}, len(selected))
	for _, n := range selected {
		selectedSet[n] = struct{}{}
	}
	for _, n := range expanded {
		if _, ok := selectedSet[n]; ok {
			continue
		}
		filtered, err := FilterClosedIssues(ctx, expanded, search, fetch, warnings)
		if errors.Is(err, ErrAllExplicitClosed) {
			return nil, nil
		}
		return filtered, err
	}
	return expanded, nil
}
