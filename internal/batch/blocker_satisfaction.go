package batch

import (
	"context"
	"errors"
	"fmt"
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
	fetcher, ok := client.(github.DefaultBranchFetcher)
	if !ok {
		return "", errors.New("the GitHub client cannot report it")
	}
	base, err := fetcher.FetchDefaultBranch(ctx)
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
// blocker no longer holds its dependent back: it is satisfied when it is
// Implemented into the Base branch, or when it is closed, whatever its close
// reason (ADR-0069). Inside a Batch the terminal status stands in for this
// decision, so only blockers outside the batch come here.
//
// A blockerSatisfaction remembers the Base branch and the Implemented
// answers it has read, so one DependencyResolver pass asks GitHub about each
// blocker once. Build a new one wherever a fresh read is required.
type blockerSatisfaction struct {
	client      github.Client
	resolveBase baseBranchResolver
	base        string
	baseKnown   bool
	// implemented holds every answer already read: true when the blocker is
	// Implemented into the Base branch, false when it is not.
	implemented map[int]bool
	// implementing holds the merged pull request behind every true answer, so a
	// caller can say which one made a work item satisfied.
	implementing map[int]github.ImplementingPR
}

func newBlockerSatisfaction(client github.Client, resolveBase baseBranchResolver) *blockerSatisfaction {
	return &blockerSatisfaction{client: client, resolveBase: resolveBase, implemented: map[int]bool{}, implementing: map[int]github.ImplementingPR{}}
}

// implementingPR names the merged pull request that made a work item
// satisfied by being Implemented; a closed work item has none.
func (s *blockerSatisfaction) implementingPR(blocker int) (github.ImplementingPR, bool) {
	pr, ok := s.implementing[blocker]
	return pr, ok
}

// satisfied returns the set of blockers in states (blocker number to its GitHub
// issue state) that are satisfied; an absent blocker still holds. Closed
// blockers need no lookup. Open blockers are looked up in one grouped call to
// the client's Implemented lookup; a client without that capability keeps the
// closed-only behaviour. A read failure of the lookup or of the Base branch
// returns an error and no result, so callers fail closed exactly where their
// closure checks failed closed.
func (s *blockerSatisfaction) satisfied(ctx context.Context, states map[int]string) (map[int]bool, error) {
	result := make(map[int]bool, len(states))
	var open []int
	for blocker, state := range states {
		if github.IsClosedState(state) {
			result[blocker] = true
			continue
		}
		open = append(open, blocker)
	}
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
	finder, ok := s.client.(github.ImplementedPRFinder)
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
