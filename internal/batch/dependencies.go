package batch

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/rafaelromao/sandman/internal/github"
)

const (
	dependencyWarningThreshold     = 50
	dependencyMaxConcurrentFetches = 8
)

// ResolvedBatch contains a dependency-validated batch ready for execution.
type ResolvedBatch struct {
	Issues  []int
	Deps    map[int][]int
	Blocked map[int][]int
	// Released holds, per issue, the external blockers that no longer hold it
	// back: open ones Implemented into the Base branch Prepare judged them
	// against, and closed ones whose answer depended on the Base, so a launch
	// must ask again on its own Base.
	Released map[int][]int
	// ParentChildren retains accepted discovery relationships, including
	// children removed by closed-state filtering. Deps holds executable gates.
	ParentChildren map[int][]int
	IssueTitles    map[int]string
}

// ExternalBlockers returns, per issue, every open external blocker its launch
// must verify against its own Base branch: those that still hold it back and
// those Prepare released because they are Implemented into the Base branch it
// judged them against. A Run on another Base, such as a continuation, must not
// inherit that release.
func (r *ResolvedBatch) ExternalBlockers() map[int][]int {
	union := make(map[int][]int, len(r.Blocked)+len(r.Released))
	for _, source := range []map[int][]int{r.Blocked, r.Released} {
		for issue, blockers := range source {
			union[issue] = append(union[issue], blockers...)
		}
	}
	for issue, blockers := range union {
		union[issue] = uniqueSortedIssues(blockers)
	}
	return union
}

// DependencyResolver fetches BlockedBy relationships and resolves execution order.
type DependencyResolver struct {
	githubClient         github.Client
	warningWriter        io.Writer
	maxConcurrentFetches int
	// lookupClient answers the Implemented lookup for open external blockers.
	// It is the live client when the resolver reads a snapshot, because
	// Implemented state must be fresh; nil means githubClient.
	lookupClient github.Client
	// resolveBase names the request Base branch, the one rows without a Base
	// of their own execute on; nil means the repository's default branch. It
	// is used only when evidence is nil.
	resolveBase baseBranchResolver
	// evidence is the satisfaction evidence the command already holds; nil
	// starts an empty one for this pass.
	evidence *SatisfactionEvidence
	// candidates says on which Base each row executes and whether a
	// dependency candidate must reach the Run lifecycle whatever its satisfied
	// state; nil puts every row on the request Base.
	candidates CandidateClassifier
	// excluded are work items selection already judged satisfied on the Base
	// they would execute on; dependency expansion never re-adds them.
	excluded map[int]struct{}
	// resolveFilteredChildren judges the Specification children Batch
	// preparation filtered out against each parent's Base instead of dropping
	// them from the Parent completion gate, because a child can be satisfied
	// on its own Base and not on its parent's.
	resolveFilteredChildren bool
}

func NewDependencyResolver(githubClient github.Client) *DependencyResolver {
	return &DependencyResolver{
		githubClient:         githubClient,
		warningWriter:        os.Stderr,
		maxConcurrentFetches: dependencyMaxConcurrentFetches,
	}
}

// Resolve produces a ResolvedBatch for the input issues. parentChildren
// is the in-memory parent-to-children mapping synthesised by the
// Specification resolver: each parent issue listed as a key is held
// back from starting until every accepted open child has succeeded in
// the batch. The edges are recorded in ResolvedBatch.Deps only — they
// are never persisted to GitHub. Pass nil when no parent-gate edges
// apply (e.g. tests that do not exercise Specification expansion).
func (r *DependencyResolver) Resolve(ctx context.Context, issues []int, includeDeps bool, parentChildren map[int][]int) (*ResolvedBatch, error) {
	return r.resolve(ctx, issues, includeDeps, parentChildren, newIssueFetchGroup())
}

func (r *DependencyResolver) resolve(ctx context.Context, issues []int, includeDeps bool, parentChildren map[int][]int, fetches *issueFetchGroup) (*ResolvedBatch, error) {
	requested := uniqueIssues(issues)
	if len(requested) == 0 {
		return &ResolvedBatch{Deps: map[int][]int{}, Blocked: map[int][]int{}, Released: map[int][]int{}}, nil
	}
	if r.githubClient == nil {
		return nil, fmt.Errorf("github client is required")
	}

	evidence := r.evidence
	if evidence == nil {
		lookup := r.lookupClient
		if lookup == nil {
			lookup = r.githubClient
		}
		evidence = NewSatisfactionEvidence(lookup, r.resolveBase)
	}
	candidates := r.candidates
	if candidates == nil {
		candidates = requestBaseCandidates{}
	}
	rowBase := func(number int) (string, error) {
		candidate, err := candidates.ClassifyCandidate(ctx, number)
		if err != nil {
			return "", err
		}
		return candidate.Base, nil
	}

	deps := make(map[int][]int, len(requested))
	blocked := make(map[int][]int)
	released := make(map[int][]int)
	known := make(map[int]struct{}, len(requested))
	order := make([]int, 0, len(requested))
	queue := append([]int(nil), requested...)
	for _, issue := range requested {
		known[issue] = struct{}{}
		order = append(order, issue)
	}

	missing := map[int]struct{}{}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		issueNum := queue[0]
		queue = queue[1:]
		if _, done := deps[issueNum]; done {
			continue
		}

		issue, err := fetches.fetch(ctx, r.githubClient, issueNum)
		if err != nil {
			return nil, fmt.Errorf("fetch issue #%d: %w", issueNum, err)
		}
		if issue == nil {
			return nil, fmt.Errorf("fetch issue #%d: not found", issueNum)
		}
		base, err := rowBase(issueNum)
		if err != nil {
			return nil, fmt.Errorf("classify issue #%d: %w", issueNum, err)
		}

		blockers := uniqueSortedIssues(issue.BlockedBy)
		// A Specification child stays an in-batch gate edge only while it runs
		// on its parent's Base: its terminal success is then the evidence. A
		// child that left the batch, or that runs on another Base, is judged
		// like an external blocker against the parent's Base (ADR-0069).
		externalChildren := map[int]struct{}{}
		for _, child := range uniqueSortedIssues(parentChildren[issueNum]) {
			if child == issueNum {
				continue
			}
			if _, present := known[child]; present {
				childBase, err := rowBase(child)
				if err != nil {
					return nil, fmt.Errorf("classify issue #%d: %w", child, err)
				}
				same, err := evidence.SameBase(ctx, base, childBase)
				if err != nil {
					return nil, fmt.Errorf("resolve parent gate Base: %w", err)
				}
				if same {
					continue
				}
			} else if !r.resolveFilteredChildren {
				continue
			}
			externalChildren[child] = struct{}{}
		}
		allBlockers := append([]int(nil), blockers...)
		for child := range externalChildren {
			allBlockers = append(allBlockers, child)
		}
		allBlockers = uniqueSortedIssues(allBlockers)
		blockerEntries := fetchBlockersParallel(ctx, fetches, r.githubClient, allBlockers, issueNum, r.maxConcurrentFetches)
		activeBlockers := make([]int, 0, len(blockers))

		// Blockers outside the batch are satisfied by closure or by being
		// Implemented into this row's Base branch; both are decided together so
		// one grouped lookup covers every open blocker of this issue. A state
		// confirmed earlier in the command replaces the snapshot.
		external := make(map[int]string, len(allBlockers))
		for _, blocker := range allBlockers {
			entry := blockerEntries[blocker]
			if blocker == issueNum || entry.err != nil || entry.issue == nil {
				continue
			}
			_, knownBlocker := known[blocker]
			if _, child := externalChildren[blocker]; !knownBlocker || child {
				external[blocker] = entry.issue.State
			}
		}
		satisfied, err := evidence.Satisfied(ctx, base, external)
		if err != nil {
			return nil, fmt.Errorf("check blockers of #%d: %w", issueNum, err)
		}
		rechecked := func(blocker int) bool {
			closed := github.IsClosedState(evidence.state(blocker, external[blocker]))
			return !closed || evidence.HeldByPR(blocker)
		}

		var candidatesToAdd []int
		for _, blocker := range blockers {
			if blocker == issueNum {
				continue
			}
			entry := blockerEntries[blocker]
			if entry.err != nil {
				if includeDeps {
					return nil, fmt.Errorf("fetch issue #%d: %w", blocker, entry.err)
				}
				missing[blocker] = struct{}{}
				continue
			}
			blockerIssue := entry.issue
			if blockerIssue == nil {
				missing[blocker] = struct{}{}
				continue
			}

			_, knownBlocker := known[blocker]
			_, child := externalChildren[blocker]
			if knownBlocker && !child {
				activeBlockers = append(activeBlockers, blocker)
				continue
			}
			if satisfied[blocker] {
				if rechecked(blocker) {
					released[issueNum] = append(released[issueNum], blocker)
				}
				continue
			}
			if !includeDeps || knownBlocker || github.IsClosedState(evidence.state(blocker, external[blocker])) {
				blocked[issueNum] = append(blocked[issueNum], blocker)
				continue
			}
			candidatesToAdd = append(candidatesToAdd, blocker)
		}

		// Run admission is decided apart from dependency satisfaction: a
		// blocker unsatisfied for this row joins the batch only when it still
		// needs a Run on the Base it would execute on. One that does not keeps
		// this row blocked without scheduling duplicate work.
		added, err := r.blockersNeedingRuns(ctx, evidence, candidates, candidatesToAdd, external)
		if err != nil {
			return nil, fmt.Errorf("check candidate blockers of #%d: %w", issueNum, err)
		}
		for _, blocker := range candidatesToAdd {
			if _, ok := added[blocker]; !ok {
				blocked[issueNum] = append(blocked[issueNum], blocker)
				continue
			}
			activeBlockers = append(activeBlockers, blocker)
			known[blocker] = struct{}{}
			queue = append(queue, blocker)
			order = append(order, blocker)
		}

		// Union the in-memory parent-gate edges supplied by the
		// Specification resolver with the declared BlockedBy.
		// Synthetic edges are deduplicated and merged into the
		// activeBlockers set so the topological sort naturally
		// sequences the parent after its open children. The edge
		// is never persisted to GitHub and only lives in
		// ResolvedBatch.Deps. See ADR-0047.
		if synthetic, ok := parentChildren[issueNum]; ok {
			var localChildren []int
			for _, child := range synthetic {
				if _, external := externalChildren[child]; !external {
					localChildren = append(localChildren, child)
					continue
				}
				entry := blockerEntries[child]
				if entry.err != nil || entry.issue == nil {
					missing[child] = struct{}{}
					continue
				}
				if satisfied[child] {
					if rechecked(child) {
						released[issueNum] = append(released[issueNum], child)
					}
				} else {
					blocked[issueNum] = append(blocked[issueNum], child)
				}
			}
			activeBlockers = mergeSyntheticBlockers(activeBlockers, localChildren, known)
		}

		if len(activeBlockers) == 0 {
			deps[issueNum] = nil
		} else {
			deps[issueNum] = activeBlockers
		}
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("missing blockers: %s", formatIssueList(issueNumbersFromSet(missing)))
	}

	if includeDeps && len(known) > dependencyWarningThreshold && len(known) > len(requested) {
		r.warnExpansion(len(known))
	}

	ordered, err := topologicalIssues(deps, order)
	if err != nil {
		return nil, err
	}

	for issue := range blocked {
		blocked[issue] = uniqueSortedIssues(blocked[issue])
	}
	for issue := range released {
		released[issue] = uniqueSortedIssues(released[issue])
	}
	return &ResolvedBatch{Issues: ordered, Deps: deps, Blocked: blocked, Released: released}, nil
}

// blockersNeedingRuns returns the dependency candidates that still need a Run
// of their own: a continuation the Run lifecycle must see, or a work item not
// satisfied on the Base it would execute on. Selection's own rejections never
// come back. Candidates sharing a Base are judged in one grouped lookup.
func (r *DependencyResolver) blockersNeedingRuns(ctx context.Context, evidence *SatisfactionEvidence, candidates CandidateClassifier, blockers []int, states map[int]string) (map[int]struct{}, error) {
	needed := make(map[int]struct{}, len(blockers))
	groups := map[string]map[int]string{}
	var bases []string
	for _, blocker := range blockers {
		if _, excluded := r.excluded[blocker]; excluded {
			continue
		}
		candidate, err := candidates.ClassifyCandidate(ctx, blocker)
		if err != nil {
			return nil, fmt.Errorf("classify issue #%d: %w", blocker, err)
		}
		if candidate.Continuation {
			needed[blocker] = struct{}{}
			continue
		}
		if groups[candidate.Base] == nil {
			groups[candidate.Base] = map[int]string{}
			bases = append(bases, candidate.Base)
		}
		groups[candidate.Base][blocker] = states[blocker]
	}
	for _, base := range bases {
		satisfied, err := evidence.Satisfied(ctx, base, groups[base])
		if err != nil {
			return nil, err
		}
		for blocker := range groups[base] {
			if !satisfied[blocker] {
				needed[blocker] = struct{}{}
			}
		}
	}
	return needed, nil
}

// mergeSyntheticBlockers unions the declared activeBlockers with the
// in-memory parent-gate children, dropping any child that is not in
// the `known` set (i.e. was filtered out of the requested batch, for
// example by a closed-issue filter). Output is deduplicated and
// sorted so the topological sort can compare it stably.
func mergeSyntheticBlockers(declared, synthetic []int, known map[int]struct{}) []int {
	seen := make(map[int]struct{}, len(declared)+len(synthetic))
	union := make([]int, 0, len(declared)+len(synthetic))
	for _, b := range declared {
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		union = append(union, b)
	}
	for _, b := range synthetic {
		if _, ok := known[b]; !ok {
			// Synthetic child that was filtered out of the
			// batch (e.g. closed before expansion). Skip
			// rather than introduce a missing-blocker error.
			continue
		}
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		union = append(union, b)
	}
	sort.Ints(union)
	return union
}

// fetchBlockersParallel fans out FetchIssue calls across a bounded
// pool sized by maxConcurrentFetches (capped at the work item count).
// It returns a map keyed by blocker number holding either the fetched
// issue, a per-blocker error, or both nil when the blocker was not
// found at all. Callers are responsible for translating a per-key error
// into a missing-blocker entry.
func fetchBlockersParallel(ctx context.Context, fetches *issueFetchGroup, client github.Client, blockers []int, exclude int, maxWorkers int) map[int]fetchedBlocker {
	results := make(map[int]fetchedBlocker, len(blockers))
	if len(blockers) == 0 {
		return results
	}
	jobs := make(chan int, len(blockers))
	for _, b := range blockers {
		if b == exclude {
			continue
		}
		results[b] = fetchedBlocker{}
		jobs <- b
	}
	close(jobs)
	workerCount := maxWorkers
	if workerCount <= 0 {
		workerCount = dependencyMaxConcurrentFetches
	}
	if workerCount > len(results) && len(results) > 0 {
		workerCount = len(results)
	}
	var wg sync.WaitGroup
	var resultsMu sync.Mutex
	for n := 0; n < workerCount; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case blocker, ok := <-jobs:
					if !ok {
						return
					}
					issue, err := fetches.fetch(ctx, client, blocker)
					resultsMu.Lock()
					results[blocker] = fetchedBlocker{issue: issue, err: err}
					resultsMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		for blocker := range results {
			entry := results[blocker]
			if entry.issue == nil && entry.err == nil {
				entry.err = err
				results[blocker] = entry
			}
		}
	}
	return results
}

type fetchedBlocker struct {
	issue *github.Issue
	err   error
}

func (r *DependencyResolver) warnExpansion(issueCount int) {
	if r.warningWriter == nil {
		return
	}
	_, _ = fmt.Fprintf(r.warningWriter, "warning: resolved batch expanded to %d issues\n", issueCount)
}

func topologicalIssues(deps map[int][]int, order []int) ([]int, error) {
	issues := uniqueIssues(order)

	const (
		unvisited = iota
		visiting
		visited
	)

	state := make(map[int]int, len(deps))
	stack := make([]int, 0, len(deps))
	stackIndex := make(map[int]int, len(deps))
	ordered := make([]int, 0, len(deps))

	var visit func(int) error
	visit = func(issue int) error {
		switch state[issue] {
		case visiting:
			cycle := append([]int(nil), stack[stackIndex[issue]:]...)
			cycle = append(cycle, issue)
			return fmt.Errorf("dependency cycle detected: %s", formatIssuePath(cycle))
		case visited:
			return nil
		}

		state[issue] = visiting
		stackIndex[issue] = len(stack)
		stack = append(stack, issue)

		for _, blocker := range deps[issue] {
			if _, ok := deps[blocker]; !ok {
				return fmt.Errorf("missing blockers: %s", formatIssueList([]int{blocker}))
			}
			if err := visit(blocker); err != nil {
				return err
			}
		}

		stack = stack[:len(stack)-1]
		delete(stackIndex, issue)
		state[issue] = visited
		ordered = append(ordered, issue)
		return nil
	}

	for _, issue := range issues {
		if state[issue] != unvisited {
			continue
		}
		if err := visit(issue); err != nil {
			return nil, err
		}
	}

	return ordered, nil
}

func uniqueIssues(issues []int) []int {
	if len(issues) == 0 {
		return nil
	}

	seen := make(map[int]struct{}, len(issues))
	unique := make([]int, 0, len(issues))
	for _, issue := range issues {
		if _, ok := seen[issue]; ok {
			continue
		}
		seen[issue] = struct{}{}
		unique = append(unique, issue)
	}

	return unique
}

func uniqueSortedIssues(issues []int) []int {
	unique := uniqueIssues(issues)
	sort.Ints(unique)
	return unique
}

func issueNumbersFromSet(issues map[int]struct{}) []int {
	if len(issues) == 0 {
		return nil
	}

	numbers := make([]int, 0, len(issues))
	for issue := range issues {
		numbers = append(numbers, issue)
	}
	sort.Ints(numbers)
	return numbers
}

func formatIssueList(issues []int) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, fmt.Sprintf("#%d", issue))
	}
	return strings.Join(parts, ", ")
}

func formatIssuePath(issues []int) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, fmt.Sprintf("#%d", issue))
	}
	return strings.Join(parts, " -> ")
}
