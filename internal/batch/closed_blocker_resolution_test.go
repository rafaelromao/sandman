package batch

import (
	"context"
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// closedResolutionClient closes blocker 2 with a pull request into closingBase
// ("" for none) whose change the Base does not hold.
func closedResolutionClient(closingBase string) github.Client {
	core := &githubtest.Client{Issues: map[int]*github.Issue{
		1: {Number: 1, Title: "Dependent", BlockedBy: []int{2}},
		2: {Number: 2, Title: "Closed blocker", State: "closed"},
		3: {Number: 3, Title: "Open child"},
		4: {Number: 4, Title: "Parent"},
	}}
	return struct {
		*githubtest.Client
		githubtest.ImplementedPRFinder
		githubtest.MergedClosingPRFinder
		githubtest.DefaultBranchFetcher
	}{
		core,
		func(context.Context, string, []int) (map[int]github.ImplementingPR, error) { return nil, nil },
		func(context.Context, []int) (map[int]github.ClosingPRs, error) {
			if closingBase == "" {
				return nil, nil
			}
			return map[int]github.ClosingPRs{2: {Merged: []github.ImplementingPR{{Number: 90, BaseRefName: closingBase}}}}, nil
		},
		func(context.Context) (string, error) { return "main", nil },
	}
}

func TestDependencyResolver_ClosedBlockerFollowsItsCode(t *testing.T) {
	for _, tc := range []struct {
		name, closingBase     string
		wantBlocked, wantSeen []int
	}{
		{name: "code absent", closingBase: "release", wantBlocked: []int{2}},
		{name: "pull request targets the base", closingBase: "main", wantSeen: []int{2}},
		{name: "no pull request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewDependencyResolver(closedResolutionClient(tc.closingBase)).Resolve(t.Context(), []int{1}, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Issues, []int{1}) {
				t.Errorf("Issues = %v, want the closed blocker never run", got.Issues)
			}
			if !reflect.DeepEqual(got.Blocked[1], tc.wantBlocked) || !reflect.DeepEqual(got.Released[1], tc.wantSeen) {
				t.Errorf("Blocked = %v, Released = %v; want %v and %v", got.Blocked[1], got.Released[1], tc.wantBlocked, tc.wantSeen)
			}
		})
	}
}

func TestDependencyResolver_ClosedBlockerChildGatesItsParent(t *testing.T) {
	resolver := NewDependencyResolver(closedResolutionClient("release"))
	resolver.resolveFilteredChildren = true
	got, err := resolver.Resolve(t.Context(), []int{3, 4}, false, map[int][]int{4: {2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Blocked[4], []int{2}) {
		t.Errorf("Blocked = %v, want the parent held by closed child 2", got.Blocked)
	}
}
