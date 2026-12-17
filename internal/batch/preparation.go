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
// runtime-owned continuations: they join after discovery and satisfied-item
// filtering, but still participate in dependency validation.
type Preparation struct {
	Issues              []int
	ReadyIssues         []int
	IncludeDependencies bool
	// BaseBranch is the request Base branch: the Base of every row that has
	// none of its own. Empty means the repository's default branch, read from
	// the live client only when a lookup needs it. It is used only when
	// Evidence is nil; otherwise Evidence already knows the request Base.
	BaseBranch string
	// Evidence is the satisfaction evidence selection gathered. Preparation
	// adds to it and never judges a work item from an older snapshot than the
	// one selection confirmed. Nil starts an empty one.
	Evidence *SatisfactionEvidence
	// Candidates says how each work item discovery or dependency expansion
	// introduces would run; nil makes every row fresh on the request Base.
	Candidates CandidateClassifier
	// ExcludedIssues are candidates selection already rejected as satisfied;
	// discovery never re-admits them and dependency expansion never re-adds
	// them.
	ExcludedIssues map[int]struct{}
}

// Candidate is how a work item would run if it were admitted to the batch,
// decided read-only before any Base-dependent admission.
type Candidate struct {
	// Continuation marks a row the Run lifecycle must see whatever its
	// satisfied state: a ready continuation, or a preserved continuation whose
	// own pull request already merged. Satisfied-item filtering never drops
	// one.
	Continuation bool
	// Base is the Base branch the row executes on. Empty means the request
	// Base branch.
	Base string
}

// CandidateClassifier is the seam through which Batch preparation learns how
// a work item it discovers would run. The command owns the answer, because
// only the command knows the earlier Runs, their worktrees and the request
// Base; preparation must agree with launch.
type CandidateClassifier interface {
	ClassifyCandidate(ctx context.Context, number int) (Candidate, error)
}

// requestBaseCandidates makes every row a fresh row on the request Base.
type requestBaseCandidates struct{}

func (requestBaseCandidates) ClassifyCandidate(context.Context, int) (Candidate, error) {
	return Candidate{}, nil
}

// Preparer owns Specification discovery, satisfied-child filtering, and
// declared and parent completion gates. Its metadata snapshot is confined to
// Prepare; the live client is used for fresh filtering fallback and the
// Implemented lookup, never that snapshot.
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
	evidence := input.Evidence
	if evidence == nil {
		evidence = NewSatisfactionEvidence(p.live, repositoryBaseBranch(input.BaseBranch, p.live))
	}
	candidates := input.Candidates
	if candidates == nil {
		candidates = requestBaseCandidates{}
	}
	fetches := newIssueFetchGroup()
	specs := NewSpecificationResolver(p.metadata, p.warnings)
	expanded, parents, err := specs.resolve(ctx, input.Issues, fetches)
	if err != nil {
		return nil, fmt.Errorf("resolve specifications: %w", err)
	}

	// Selection already placed the typed numbers and the ready rows. What
	// discovery introduces is classified the way selection classified its own
	// candidates: a continuation joins the ready rows unfiltered, anything else
	// is fresh work judged below. A candidate selection rejected never returns.
	ready := append([]int(nil), input.ReadyIssues...)
	readySet := make(map[int]struct{}, len(ready))
	placed := make(map[int]struct{}, len(input.Issues)+len(ready))
	for _, n := range ready {
		readySet[n] = struct{}{}
		placed[n] = struct{}{}
	}
	for _, n := range input.Issues {
		placed[n] = struct{}{}
	}
	introduced := map[int]Candidate{}
	for _, n := range expanded {
		_, excluded := input.ExcludedIssues[n]
		if _, ok := placed[n]; ok || excluded {
			continue
		}
		candidate, err := candidates.ClassifyCandidate(ctx, n)
		if err != nil {
			return nil, fmt.Errorf("classify issue #%d: %w", n, err)
		}
		if candidate.Continuation {
			ready = append(ready, n)
			readySet[n] = struct{}{}
			continue
		}
		introduced[n] = candidate
	}
	var fresh []int
	for _, n := range expanded {
		_, excluded := input.ExcludedIssues[n]
		if _, ok := readySet[n]; !ok && !excluded {
			fresh = append(fresh, n)
		}
	}
	if len(fresh) > 0 {
		fresh, err = p.filterExpansion(ctx, fresh, input.Issues, introduced, evidence)
		if err != nil {
			return nil, err
		}
	}
	admitted := make(map[int]struct{}, len(fresh)+len(ready))
	for _, n := range fresh {
		admitted[n] = struct{}{}
	}
	for _, n := range ready {
		admitted[n] = struct{}{}
	}
	issues := make([]int, 0, len(expanded)+len(ready))
	for _, n := range expanded {
		if _, ok := admitted[n]; ok {
			issues = append(issues, n)
		}
	}
	issues = uniqueIssues(append(issues, ready...))

	dependencies := NewDependencyResolver(p.metadata)
	dependencies.warningWriter = p.warnings
	// Implemented state is read live: the metadata snapshot only ever holds
	// what the command read earlier, and the default branch is not part of it.
	dependencies.lookupClient = p.live
	dependencies.evidence = evidence
	dependencies.candidates = candidates
	dependencies.excluded = input.ExcludedIssues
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

// filterExpansion drops satisfied work items from a Specification expansion.
// The closed filter keeps its whole-list behaviour and records what it
// confirms; the Implemented lookup then judges only the work items discovery
// introduced, each against the Base it would execute on, because the numbers
// the user typed were judged at selection. Answers selection already holds are
// reused.
func (p *Preparer) filterExpansion(ctx context.Context, expanded, selected []int, introduced map[int]Candidate, evidence *SatisfactionEvidence) ([]int, error) {
	open, err := filterClosedIssuesAfterExpansion(ctx, expanded, selected, p.metadata.SearchIssues, p.live.FetchIssue, p.warnings, evidence.RecordState)
	if err != nil {
		return nil, err
	}
	groups := make(map[string][]int)
	var bases []string
	keep := make(map[int]struct{}, len(open))
	for _, n := range open {
		candidate, ok := introduced[n]
		if !ok {
			keep[n] = struct{}{}
			continue
		}
		if _, seen := groups[candidate.Base]; !seen {
			bases = append(bases, candidate.Base)
		}
		groups[candidate.Base] = append(groups[candidate.Base], n)
	}
	for _, base := range bases {
		kept, _, err := evidence.SkipImplemented(ctx, base, groups[base], p.warnings)
		if err != nil {
			return nil, err
		}
		for _, n := range kept {
			keep[n] = struct{}{}
		}
	}
	var result []int
	for _, n := range open {
		if _, ok := keep[n]; ok {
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
	return filterClosedIssues(ctx, numbers, search, fetch, warnings, nil)
}

// filterClosedIssues is FilterClosedIssues reporting every state it confirms
// to record: open when the open search lists the work item, and whatever a
// live read says. Missing from the search is enough to skip a work item, but
// not to confirm its closure: a stale search index would otherwise release
// its dependents without the recheck an open blocker gets. A work item it
// could not read is not recorded.
func filterClosedIssues(ctx context.Context, numbers []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer, record func(int, string)) ([]int, error) {
	if record == nil {
		record = func(int, string) {}
	}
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
			record(n, "open")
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
				record(n, "closed")
				fmt.Fprintf(warnings, "Issue #%d is closed, skipping\n", n)
				closedCount++
				continue
			}
			record(n, "open")
			filtered = append(filtered, n)
		}
	}
	if len(filtered) == 0 && closedCount > 0 {
		return nil, ErrAllExplicitClosed
	}
	return filtered, nil
}

// FilterClosedIssuesAfterExpansion filters only when discovery introduced new
// numbers. An entirely closed expansion is a no-op rather than a selection error.
func FilterClosedIssuesAfterExpansion(ctx context.Context, expanded, selected []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer) ([]int, error) {
	return filterClosedIssuesAfterExpansion(ctx, expanded, selected, search, fetch, warnings, nil)
}

func filterClosedIssuesAfterExpansion(ctx context.Context, expanded, selected []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer, record func(int, string)) ([]int, error) {
	selectedSet := make(map[int]struct{}, len(selected))
	for _, n := range selected {
		selectedSet[n] = struct{}{}
	}
	for _, n := range expanded {
		if _, ok := selectedSet[n]; ok {
			continue
		}
		filtered, err := filterClosedIssues(ctx, expanded, search, fetch, warnings, record)
		if errors.Is(err, ErrAllExplicitClosed) {
			return nil, nil
		}
		return filtered, err
	}
	return expanded, nil
}
