package batch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/rafaelromao/sandman/internal/github"
)

// baseBranchResolver yields the Base branch an external blocker is judged
// against. It is called lazily and at most once per blockerSatisfaction, so a
// batch whose external blockers are all closed never needs one.
type baseBranchResolver func(ctx context.Context) (string, error)

func explicitBaseBranch(base string) baseBranchResolver {
	return func(context.Context) (string, error) { return base, nil }
}

// repositoryBaseBranch resolves to the explicit Base branch when one is set and
// otherwise to the repository's default branch, which is what an unset Base
// branch means. A client that cannot report the default leaves the Base branch
// unknown, which is an error rather than a guess.
func repositoryBaseBranch(explicit string, client github.Client) baseBranchResolver {
	return func(ctx context.Context) (string, error) {
		if base := strings.TrimSpace(explicit); base != "" {
			return base, nil
		}
		base, err := RepositoryDefaultBranch(ctx, client)
		if err != nil {
			return "", UnknownDefaultBranchError(err)
		}
		return base, nil
	}
}

// RepositoryDefaultBranch reads the repository's default branch from a client
// that can report it.
func RepositoryDefaultBranch(ctx context.Context, client github.Client) (string, error) {
	base, err := resolveGitHubRoles(client).defaultBranch.FetchDefaultBranch(ctx)
	if err != nil {
		return "", err
	}
	if base = strings.TrimSpace(base); base == "" {
		return "", errors.New("GitHub reported none")
	}
	return base, nil
}

// UnknownDefaultBranchError explains an unreadable default branch and what to
// do about it: no Run may guess a Base, because a merge into another branch
// cannot be undone.
func UnknownDefaultBranchError(err error) error {
	return fmt.Errorf("repository default branch is unknown: %w; set git.base_branch or pass --base-branch", err)
}

// blockerSatisfaction is the one place that decides whether an external
// blocker no longer holds its dependent back: its code must be on the Base
// branch (ADR-0069). Closure is a shortcut, not a proof: a closed blocker is
// satisfied without a look at history when no merged pull request closes it,
// so there is no code to look for, or when one targeted the Base. Inside a
// Batch the terminal status stands in for this decision; a Run's own closed
// work item comes here too.
//
// A blockerSatisfaction remembers the Base branch and the Implemented
// answers it has read, so one DependencyResolver pass asks GitHub about each
// blocker once. Build a new one wherever a fresh read is required.
type blockerSatisfaction struct {
	finder optionalRole[github.ImplementedPRFinder]
	// closingPRs lists the pull requests that close a closed blocker. Without
	// it, closure alone settles one.
	closingPRs  optionalRole[github.MergedClosingPRFinder]
	resolveBase baseBranchResolver
	base        string
	baseKnown   bool
	// implemented holds every answer already read: true when the blocker is
	// Implemented into the Base branch, false when it is not.
	implemented map[int]bool
	// implementing holds the merged pull request behind every true answer, so a
	// caller can say which one made a work item satisfied.
	implementing map[int]github.ImplementingPR
	// closing holds every closed blocker's pull requests already read; nil
	// when it has none.
	closing map[int]*github.ClosingPRs
	// heldByPR marks the closed blockers whose answer depends on the Base,
	// because a pull request closes them or may do so.
	heldByPR map[int]bool
}

func newBlockerSatisfaction(finder optionalRole[github.ImplementedPRFinder], resolveBase baseBranchResolver) *blockerSatisfaction {
	return &blockerSatisfaction{finder: finder, resolveBase: resolveBase, implemented: map[int]bool{}, implementing: map[int]github.ImplementingPR{}, closing: map[int]*github.ClosingPRs{}, heldByPR: map[int]bool{}}
}

// newRoleSatisfaction builds the predicate from everything the client can do.
func newRoleSatisfaction(roles githubRoles, resolveBase baseBranchResolver) *blockerSatisfaction {
	s := newBlockerSatisfaction(roles.implementedPRs, resolveBase)
	s.closingPRs = roles.mergedClosingPRs
	return s
}

// implementingPR names the merged pull request that made a work item
// satisfied by being Implemented; one settled by closure has none.
func (s *blockerSatisfaction) implementingPR(blocker int) (github.ImplementingPR, bool) {
	pr, ok := s.implementing[blocker]
	return pr, ok
}

// satisfied returns the set of blockers in states (blocker number to its GitHub
// issue state) that are satisfied; an absent blocker still holds. Closed
// blockers are settled first by settleClosed. The open ones, and the closed
// ones it could not settle, are looked up in one grouped call to the client's
// Implemented lookup; a client without that capability keeps the closed-only
// behaviour. A read failure of a lookup or of the Base branch returns an error
// and no result, so callers fail closed exactly where their closure checks
// failed closed.
func (s *blockerSatisfaction) satisfied(ctx context.Context, states map[int]string) (map[int]bool, error) {
	result := make(map[int]bool, len(states))
	var open, closed []int
	for blocker, state := range states {
		if github.IsClosedState(state) {
			closed = append(closed, blocker)
			continue
		}
		open = append(open, blocker)
	}
	sort.Ints(closed)
	unsettled, err := s.settleClosed(ctx, closed, result)
	if err != nil {
		return nil, err
	}
	open = append(open, unsettled...)
	sort.Ints(open)

	var unknown []int
	for _, blocker := range open {
		if answer, ok := s.implemented[blocker]; ok {
			if answer {
				result[blocker] = true
			}
			continue
		}
		unknown = append(unknown, blocker)
	}
	finder, ok := s.finder.get()
	if !ok || len(unknown) == 0 {
		return result, nil
	}
	base, err := s.baseBranch(ctx)
	if err != nil {
		return nil, err
	}
	found, err := finder.FindImplementingPRs(ctx, base, unknown)
	if err != nil {
		return nil, fmt.Errorf("find implementing pull requests: %w", err)
	}
	for _, blocker := range unknown {
		pr, ok := found[blocker]
		s.implemented[blocker] = ok && pr.Number > 0
		if s.implemented[blocker] {
			s.implementing[blocker] = pr
			result[blocker] = true
		}
	}
	return result, nil
}

// settleClosed marks in result the closed blockers that need no code check and
// returns the others. A client that cannot list closing pull requests or
// cannot check the code settles every closed blocker.
func (s *blockerSatisfaction) settleClosed(ctx context.Context, closed []int, result map[int]bool) ([]int, error) {
	lookup, lists := s.closingPRs.get()
	if _, checks := s.finder.get(); !lists || !checks {
		for _, blocker := range closed {
			result[blocker] = true
		}
		return nil, nil
	}

	var unread []int
	for _, blocker := range closed {
		if _, known := s.closing[blocker]; !known {
			unread = append(unread, blocker)
		}
	}
	if len(unread) > 0 {
		found, err := lookup.FindMergedClosingPRs(ctx, unread)
		if err != nil {
			return nil, fmt.Errorf("find merged closing pull requests: %w", err)
		}
		for _, blocker := range unread {
			if prs, ok := found[blocker]; ok {
				s.closing[blocker] = &prs
			} else {
				s.closing[blocker] = nil
			}
		}
	}

	var unsettled []int
	for _, blocker := range closed {
		prs := s.closing[blocker]
		if prs == nil {
			result[blocker] = true
			continue
		}
		s.heldByPR[blocker] = true
		base, err := s.baseBranch(ctx)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(prs.Merged, func(pr github.ImplementingPR) bool { return pr.BaseRefName == base }) {
			result[blocker] = true
			continue
		}
		unsettled = append(unsettled, blocker)
	}
	return unsettled, nil
}

func (s *blockerSatisfaction) baseBranch(ctx context.Context) (string, error) {
	if s.baseKnown {
		return s.base, nil
	}
	base, err := s.resolveBase(ctx)
	if err != nil {
		return "", err
	}
	s.base, s.baseKnown = base, true
	return base, nil
}
