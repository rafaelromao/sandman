package batch

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// closedBlockerClient gives a test client both optional lookups: the
// Implemented lookup that judges open blockers by their change reaching a
// Base branch, and the closing lookup that lists the merged pull requests
// closing each work item.
type closedBlockerClient struct {
	*githubtest.Client
	githubtest.ImplementedPRFinder
	githubtest.MergedClosingPRFinder
}

// TestClosedBlockerCodeNoClosingPullRequest covers a closed blocker whose
// closing lookup lists no merged pull request: it is satisfied without any
// Base branch read and without an Implemented lookup.
func TestClosedBlockerCodeNoClosingPullRequest(t *testing.T) {
	client := closedBlockerClient{
		Client: &githubtest.Client{},
		ImplementedPRFinder: githubtest.ImplementedPRFinder(func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
			t.Error("the Implemented lookup must not run for a closed blocker with no merged closing pull request")
			return nil, nil
		}),
		MergedClosingPRFinder: githubtest.MergedClosingPRFinder(func(context.Context, []int) (map[int]github.ClosingPRs, error) {
			return map[int]github.ClosingPRs{}, nil
		}),
	}
	unreadable := errors.New("the Base branch must not be read")
	evidence := NewSatisfactionEvidence(client, func(context.Context) (string, error) {
		t.Error(unreadable.Error())
		return "", unreadable
	})
	got, err := evidence.Satisfied(t.Context(), "", map[int]string{7: "closed"})
	if err != nil || !reflect.DeepEqual(got, map[int]bool{7: true}) {
		t.Errorf("satisfied = %v, %v, want only the closed blocker and no read", got, err)
	}
	if evidence.HeldByPR(7) {
		t.Error("HeldByPR(7) = true, want false when the closing lookup lists nothing")
	}
}

// TestClosedBlockerCodeClosingPullRequestTargetsBase covers a closed blocker
// whose merged closing pull request targets the Base branch itself: the Base
// branch comparison settles it and no Implemented lookup runs.
func TestClosedBlockerCodeClosingPullRequestTargetsBase(t *testing.T) {
	client := closedBlockerClient{
		Client: &githubtest.Client{},
		ImplementedPRFinder: githubtest.ImplementedPRFinder(func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
			t.Error("the Implemented lookup must not run when a merged closing pull request targets the Base")
			return nil, nil
		}),
		MergedClosingPRFinder: githubtest.MergedClosingPRFinder(func(context.Context, []int) (map[int]github.ClosingPRs, error) {
			return map[int]github.ClosingPRs{7: {Merged: []github.ImplementingPR{{Number: 90, BaseRefName: "main"}}}}, nil
		}),
	}
	evidence := NewSatisfactionEvidence(client, func(context.Context) (string, error) {
		t.Error("the Base branch must not be read for an explicit Base")
		return "", errors.New("the Base branch must not be read")
	})
	got, err := evidence.Satisfied(t.Context(), "main", map[int]string{7: "closed"})
	if err != nil || !reflect.DeepEqual(got, map[int]bool{7: true}) {
		t.Errorf("satisfied = %v, %v, want the closed blocker settled by its closing pull request", got, err)
	}
	if !evidence.HeldByPR(7) {
		t.Error("HeldByPR(7) = false, want true when the closing lookup lists a merged pull request")
	}
}

// TestClosedBlockerCodeClosingPullRequestElsewhere covers a closed blocker
// whose merged closing pull request targets another branch: only the
// Implemented lookup into the Base can satisfy it, and the evidence remembers
// that a pull request held it.
func TestClosedBlockerCodeClosingPullRequestElsewhere(t *testing.T) {
	for _, test := range []struct {
		name        string
		implemented bool
	}{
		{"implemented", true},
		{"not implemented", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := closedBlockerClient{
				Client: &githubtest.Client{},
				ImplementedPRFinder: githubtest.ImplementedPRFinder(func(_ context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
					if !test.implemented {
						return map[int]github.ImplementingPR{}, nil
					}
					found := map[int]github.ImplementingPR{}
					for _, issue := range issues {
						found[issue] = github.ImplementingPR{Number: 90, BaseRefName: "main"}
					}
					return found, nil
				}),
				MergedClosingPRFinder: githubtest.MergedClosingPRFinder(func(context.Context, []int) (map[int]github.ClosingPRs, error) {
					return map[int]github.ClosingPRs{7: {Merged: []github.ImplementingPR{{Number: 90, BaseRefName: "feature/x"}}}}, nil
				}),
			}
			evidence := NewSatisfactionEvidence(client, func(context.Context) (string, error) {
				t.Error("the Base branch must not be read for an explicit Base")
				return "", errors.New("the Base branch must not be read")
			})
			want := map[int]bool{}
			if test.implemented {
				want = map[int]bool{7: true}
			}
			got, err := evidence.Satisfied(t.Context(), "main", map[int]string{7: "closed"})
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("satisfied = %v, %v, want %v", got, err, want)
			}
			if !evidence.HeldByPR(7) {
				t.Error("HeldByPR(7) = false, want true when the closing lookup lists a merged pull request")
			}
		})
	}
}

// TestClosedBlockerCodeTruncatedWithoutPR covers a truncated closing answer
// that lists no merged pull request: the empty page proves nothing, so only
// the Implemented lookup can satisfy the blocker.
func TestClosedBlockerCodeTruncatedWithoutPR(t *testing.T) {
	client := closedBlockerClient{
		Client: &githubtest.Client{},
		ImplementedPRFinder: githubtest.ImplementedPRFinder(func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
			return map[int]github.ImplementingPR{}, nil
		}),
		MergedClosingPRFinder: githubtest.MergedClosingPRFinder(func(context.Context, []int) (map[int]github.ClosingPRs, error) {
			return map[int]github.ClosingPRs{7: {Merged: nil, Truncated: true}}, nil
		}),
	}
	evidence := NewSatisfactionEvidence(client, func(context.Context) (string, error) {
		t.Error("the Base branch must not be read for an explicit Base")
		return "", errors.New("the Base branch must not be read")
	})
	got, err := evidence.Satisfied(t.Context(), "main", map[int]string{7: "closed"})
	if err != nil || len(got) != 0 {
		t.Errorf("satisfied = %v, %v, want nothing satisfied by a truncated empty page", got, err)
	}
	if !evidence.HeldByPR(7) {
		t.Error("HeldByPR(7) = false, want true even for a truncated empty page")
	}
}

// TestClosedBlockerCodeClosingLookupError covers a failed closing lookup: it
// returns an error and no result, exactly where the closure check failed closed.
func TestClosedBlockerCodeClosingLookupError(t *testing.T) {
	lookupFailed := errors.New("closing lookup failed")
	client := closedBlockerClient{
		Client: &githubtest.Client{},
		ImplementedPRFinder: githubtest.ImplementedPRFinder(func(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
			t.Error("the Implemented lookup must not run when the closing lookup fails")
			return nil, nil
		}),
		MergedClosingPRFinder: githubtest.MergedClosingPRFinder(func(context.Context, []int) (map[int]github.ClosingPRs, error) {
			return nil, lookupFailed
		}),
	}
	evidence := NewSatisfactionEvidence(client, func(context.Context) (string, error) {
		t.Error("the Base branch must not be read when the closing lookup fails")
		return "", errors.New("the Base branch must not be read")
	})
	got, err := evidence.Satisfied(t.Context(), "main", map[int]string{7: "closed"})
	if got != nil || !errors.Is(err, lookupFailed) {
		t.Errorf("satisfied = %v, %v, want no result and the failed closing lookup", got, err)
	}
}
