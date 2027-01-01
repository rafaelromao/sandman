package batch

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/rafaelromao/sandman/internal/github"
)

// SatisfactionEvidence is everything one command has learned about whether
// work items are satisfied (ADR-0069), shared by issue selection,
// Specification expansion and dependency resolution so that no stage judges a
// work item from older or different information than another stage did.
//
// It keeps two kinds of evidence apart:
//
//   - the issue state confirmed during this command (closed or open), which is
//     the same for every Base branch and always wins over the issue snapshot
//     read earlier for discovery;
//   - Implemented answers, which hold for one named Base branch each, together
//     with the merged pull request behind every positive answer.
//
// A work item without evidence is unknown: reading it fails closed exactly
// where the closure checks fail closed. An unnamed Base ("") is the request
// Base branch, resolved at most once and only when a lookup needs it, so a Base
// reached through its name and through the request Base shares one set of
// answers. One exception: when every work item asked about is closed, the
// unnamed Base is read only if an answer needs it and keeps its own Implemented
// answers; closing pull requests are shared. Evidence lives for one command and
// never replaces the live pre-launch recheck of external blockers.
type SatisfactionEvidence struct {
	live        githubRoles
	requestBase baseBranchResolver
	resolved    string
	known       bool
	// closed holds every confirmed issue state: true when closed, false when
	// open.
	closed map[int]bool
	byBase map[string]*blockerSatisfaction
	// closing holds the merged pull requests that close each closed work item,
	// and heldByPR marks the closed work items whose answer depends on the
	// Base. Closing pull requests do not depend on a Base, so both are shared
	// by every Base's answers.
	closing  map[int]*github.ClosingPRs
	heldByPR map[int]bool
}

// NewSatisfactionEvidence starts an empty ledger over live, the client that
// answers the Implemented lookup. requestBase names the Base branch an unnamed
// Base stands for; nil means the repository's default branch.
func NewSatisfactionEvidence(live github.Client, requestBase func(context.Context) (string, error)) *SatisfactionEvidence {
	resolve := baseBranchResolver(requestBase)
	if resolve == nil {
		resolve = repositoryBaseBranch("", live)
	}
	return &SatisfactionEvidence{live: resolveGitHubRoles(live), requestBase: resolve, closed: map[int]bool{}, byBase: map[string]*blockerSatisfaction{}, closing: map[int]*github.ClosingPRs{}, heldByPR: map[int]bool{}}
}

// newAnswers builds the predicate for one Base, sharing the closing pull
// request answers across Bases because they do not depend on one.
func (e *SatisfactionEvidence) newAnswers(resolve baseBranchResolver) *blockerSatisfaction {
	s := newRoleSatisfaction(e.live, resolve)
	s.closing, s.heldByPR = e.closing, e.heldByPR
	return s
}

// RecordState records an issue state confirmed during this command. An empty
// state is no evidence.
func (e *SatisfactionEvidence) RecordState(number int, state string) {
	if strings.TrimSpace(state) == "" {
		return
	}
	e.closed[number] = github.IsClosedState(state)
}

// Closed reports whether the work item was confirmed closed during this
// command.
func (e *SatisfactionEvidence) Closed(number int) bool {
	return e.closed[number]
}

// state returns the confirmed state of a work item, or snapshot when this
// command confirmed none.
func (e *SatisfactionEvidence) state(number int, snapshot string) string {
	closed, ok := e.closed[number]
	switch {
	case !ok:
		return snapshot
	case closed:
		return "closed"
	default:
		return "open"
	}
}

// RequestBase resolves, once, the Base branch an unnamed Base stands for.
func (e *SatisfactionEvidence) RequestBase(ctx context.Context) (string, error) {
	if e.known {
		return e.resolved, nil
	}
	base, err := e.requestBase(ctx)
	if err != nil {
		return "", err
	}
	base = strings.TrimSpace(base)
	e.resolved, e.known = base, true
	return base, nil
}

// SameBase reports whether two Bases name the same branch. The request Base is
// resolved only when exactly one of them is unnamed.
func (e *SatisfactionEvidence) SameBase(ctx context.Context, a, b string) (bool, error) {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return true, nil
	}
	if a != "" && b != "" {
		return false, nil
	}
	resolved, err := e.RequestBase(ctx)
	if err != nil {
		return false, err
	}
	if a == "" {
		a = resolved
	}
	if b == "" {
		b = resolved
	}
	return a == b, nil
}

func (e *SatisfactionEvidence) forBase(ctx context.Context, base string) (*blockerSatisfaction, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		resolved, err := e.RequestBase(ctx)
		if err != nil {
			return nil, err
		}
		base = resolved
	}
	if e.byBase[base] == nil {
		e.byBase[base] = e.newAnswers(explicitBaseBranch(base))
	}
	return e.byBase[base], nil
}

// Satisfied returns the work items in states (number to the issue state read
// for discovery) that are satisfied relative to base, by the rule of
// blockerSatisfaction. A state confirmed during this command replaces the
// snapshot. A client without the lookups keeps the closed-only behaviour and
// needs no Base. The default branch is read only when an answer needs it. A
// read failure returns an error and no result.
func (e *SatisfactionEvidence) Satisfied(ctx context.Context, base string, states map[int]string) (map[int]bool, error) {
	current := make(map[int]string, len(states))
	open := false
	for number, snapshot := range states {
		state := e.state(number, snapshot)
		current[number] = state
		if !github.IsClosedState(state) {
			open = true
		}
	}
	_, ok := e.live.implementedPRs.get()
	_, readsClosing := e.live.mergedClosingPRs.get()
	if !ok || (!open && !readsClosing) {
		return newBlockerSatisfaction(e.live.implementedPRs, nil).satisfied(ctx, current)
	}
	// With every work item closed, an unnamed Base is read only if a pull
	// request makes an answer depend on it.
	if !open && strings.TrimSpace(base) == "" {
		if e.byBase[""] == nil {
			e.byBase[""] = e.newAnswers(e.RequestBase)
		}
		return e.byBase[""].satisfied(ctx, current)
	}
	answers, err := e.forBase(ctx, base)
	if err != nil {
		return nil, err
	}
	return answers.satisfied(ctx, current)
}

// HeldByPR reports whether a closed work item's answer depended on the Base it
// was judged against, so a launch has to ask again on its own Base.
func (e *SatisfactionEvidence) HeldByPR(number int) bool {
	return e.heldByPR[number]
}

// SkipImplemented returns the candidates that are not Implemented into base,
// in their given order, and how many it dropped, reporting each dropped one on
// warnings. Candidates are judged open: dropping closed work items, with their
// own message, is the caller's first step. All candidates go to one grouped
// lookup; answers already read are reused.
func (e *SatisfactionEvidence) SkipImplemented(ctx context.Context, base string, candidates []int, warnings io.Writer) ([]int, int, error) {
	if len(candidates) == 0 {
		return nil, 0, nil
	}
	if _, ok := e.live.implementedPRs.get(); !ok {
		return append([]int(nil), candidates...), 0, nil
	}
	states := make(map[int]string, len(candidates))
	for _, number := range candidates {
		states[number] = "open"
	}
	answers, err := e.forBase(ctx, base)
	if err != nil {
		return nil, 0, fmt.Errorf("check implemented work items: %w", err)
	}
	implemented, err := answers.satisfied(ctx, states)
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
		pr, _ := answers.implementingPR(number)
		checkedBase, err := answers.baseBranch(ctx)
		if err != nil {
			return nil, 0, err
		}
		evidence := fmt.Sprintf("PR #%d merged into %s", pr.Number, pr.BaseRefName)
		if pr.BaseRefName != checkedBase {
			evidence += "; change present on " + checkedBase
		}
		fmt.Fprintf(warnings, "Issue #%d is implemented (%s), skipping\n", number, evidence)
		skipped++
	}
	return kept, skipped, nil
}

// FilterClosedIssues is the closure filter of selection and expansion. It
// records every state a live read confirms, so a later stage that reads a
// stale snapshot still sees the closure that dropped a work item. A work item
// skipped only because the open search did not list it stays unknown.
func (e *SatisfactionEvidence) FilterClosedIssues(ctx context.Context, numbers []int, search func(context.Context, string) ([]github.Issue, error), fetch func(context.Context, int) (*github.Issue, error), warnings io.Writer) ([]int, error) {
	return filterClosedIssues(ctx, numbers, search, fetch, warnings, e.RecordState)
}
