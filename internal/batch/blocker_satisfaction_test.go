package batch

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// implementedLookupClient adds the optional Implemented lookup and the
// repository default branch to the shared fake client. merged maps a Base
// branch to the pull request that implemented each work item into it.
type implementedLookupClient struct {
	*fakeGitHubClient
	merged        map[string]map[int]int
	lookupErr     error
	lookups       []implementedLookupCall
	defaultBranch string
	defaultErr    error
	defaultCalls  int
}

type implementedLookupCall struct {
	base   string
	issues []int
}

func (c *implementedLookupClient) FindImplementingPRs(_ context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
	c.lookups = append(c.lookups, implementedLookupCall{base: base, issues: append([]int(nil), issues...)})
	if c.lookupErr != nil {
		return nil, c.lookupErr
	}
	found := map[int]github.ImplementingPR{}
	for _, issue := range issues {
		if number, ok := c.merged[base][issue]; ok {
			found[issue] = github.ImplementingPR{Number: number, BaseRefName: base}
		}
	}
	return found, nil
}

func (c *implementedLookupClient) FetchDefaultBranch(context.Context) (string, error) {
	c.defaultCalls++
	return c.defaultBranch, c.defaultErr
}

func TestSatisfiedBlockers_ClosedBlockersNeedNoLookup(t *testing.T) {
	client := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}}
	satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, explicitBaseBranch("main"))

	got, err := satisfaction.satisfied(context.Background(), map[int]string{1: "closed", 2: "CLOSED", 3: " Closed "})
	if err != nil {
		t.Fatalf("satisfied() error = %v", err)
	}
	if want := (map[int]bool{1: true, 2: true, 3: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("satisfied() = %v, want %v", got, want)
	}
	if len(client.lookups) != 0 || client.defaultCalls != 0 {
		t.Fatalf("closed blockers triggered %d lookups and %d default-branch reads, want none", len(client.lookups), client.defaultCalls)
	}
}

func TestSatisfiedBlockers_OpenBlockerIsSatisfiedOnlyWhenImplementedIntoTheBaseBranch(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{},
		merged: map[string]map[int]int{
			"main":      {7: 70},
			"feature/x": {8: 80},
		},
	}
	satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, explicitBaseBranch("main"))

	got, err := satisfaction.satisfied(context.Background(), map[int]string{
		7:  "open",   // implemented into main
		8:  "open",   // implemented only into another base
		9:  "open",   // no merged implementation
		10: "closed", // closed, whatever the reason
	})
	if err != nil {
		t.Fatalf("satisfied() error = %v", err)
	}
	if want := (map[int]bool{7: true, 10: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("satisfied() = %v, want %v", got, want)
	}
	wantLookups := []implementedLookupCall{{base: "main", issues: []int{7, 8, 9}}}
	if !reflect.DeepEqual(client.lookups, wantLookups) {
		t.Fatalf("lookups = %+v, want one grouped lookup of the open blockers: %+v", client.lookups, wantLookups)
	}
}

func TestSatisfiedBlockers_AClientWithoutTheLookupSatisfiesOnlyClosedBlockers(t *testing.T) {
	client := &fakeGitHubClient{}
	satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, func(context.Context) (string, error) {
		t.Fatal("the Base branch must not be resolved when nothing can be looked up")
		return "", nil
	})

	got, err := satisfaction.satisfied(context.Background(), map[int]string{1: "open", 2: "closed"})
	if err != nil {
		t.Fatalf("satisfied() error = %v", err)
	}
	if want := (map[int]bool{2: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("satisfied() = %v, want %v", got, want)
	}
}

func TestSatisfiedBlockers_RemembersAnsweredLookups(t *testing.T) {
	client := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{},
		merged:           map[string]map[int]int{"main": {7: 70}},
	}
	satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, explicitBaseBranch("main"))

	for range 3 {
		got, err := satisfaction.satisfied(context.Background(), map[int]string{7: "open", 9: "open"})
		if err != nil {
			t.Fatalf("satisfied() error = %v", err)
		}
		if want := (map[int]bool{7: true}); !reflect.DeepEqual(got, want) {
			t.Fatalf("satisfied() = %v, want %v", got, want)
		}
	}
	if len(client.lookups) != 1 {
		t.Fatalf("lookups = %+v, want the same blockers answered once", client.lookups)
	}
}

func TestSatisfiedBlockers_ResolvesTheBaseBranchLazilyOnce(t *testing.T) {
	t.Run("an explicit base wins over the repository default", func(t *testing.T) {
		client := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, defaultBranch: "trunk"}
		satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, repositoryBaseBranch("feature/x", client))
		if _, err := satisfaction.satisfied(context.Background(), map[int]string{7: "open"}); err != nil {
			t.Fatalf("satisfied() error = %v", err)
		}
		if client.defaultCalls != 0 || client.lookups[0].base != "feature/x" {
			t.Fatalf("default reads = %d, lookups = %+v, want the explicit base used", client.defaultCalls, client.lookups)
		}
	})

	t.Run("an unset base is the repository default, read once", func(t *testing.T) {
		client := &implementedLookupClient{
			fakeGitHubClient: &fakeGitHubClient{},
			defaultBranch:    "trunk",
			merged:           map[string]map[int]int{"trunk": {7: 70}},
		}
		satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, repositoryBaseBranch("  ", client))
		for _, blocker := range []int{7, 8} {
			got, err := satisfaction.satisfied(context.Background(), map[int]string{blocker: "open"})
			if err != nil {
				t.Fatalf("satisfied() error = %v", err)
			}
			if got[blocker] != (blocker == 7) {
				t.Fatalf("satisfied(%d) = %v against trunk", blocker, got)
			}
		}
		if client.defaultCalls != 1 {
			t.Fatalf("default branch reads = %d, want one", client.defaultCalls)
		}
	})

	t.Run("an unset base is not read when no open blocker needs it", func(t *testing.T) {
		client := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, defaultErr: errors.New("boom")}
		satisfaction := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, repositoryBaseBranch("", client))
		got, err := satisfaction.satisfied(context.Background(), map[int]string{1: "closed"})
		if err != nil || !got[1] {
			t.Fatalf("satisfied() = %v, %v, want the closed blocker satisfied without a base", got, err)
		}
		if client.defaultCalls != 0 {
			t.Fatalf("default branch reads = %d, want none", client.defaultCalls)
		}
	})
}

func TestSatisfiedBlockers_FailsClosedWhenTheLookupOrTheBaseBranchCannotBeRead(t *testing.T) {
	open := map[int]string{7: "open"}

	t.Run("lookup error", func(t *testing.T) {
		client := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, lookupErr: errors.New("graphql down")}
		got, err := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, explicitBaseBranch("main")).satisfied(context.Background(), open)
		if err == nil || !strings.Contains(err.Error(), "graphql down") || got != nil {
			t.Fatalf("satisfied() = %v, %v, want the lookup error and no result", got, err)
		}
	})

	t.Run("unreadable default branch", func(t *testing.T) {
		client := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, defaultErr: errors.New("no default")}
		got, err := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, repositoryBaseBranch("", client)).satisfied(context.Background(), open)
		if err == nil || !strings.Contains(err.Error(), "no default") || got != nil {
			t.Fatalf("satisfied() = %v, %v, want the base branch error and no result", got, err)
		}
		if len(client.lookups) != 0 {
			t.Fatalf("lookups = %+v, want none without a Base branch", client.lookups)
		}
	})

	t.Run("client cannot report a default branch", func(t *testing.T) {
		client := &implementedLookupOnlyClient{fakeGitHubClient: &fakeGitHubClient{}}
		_, err := newBlockerSatisfaction(resolveGitHubRoles(client).implementedPRs, repositoryBaseBranch("", client)).satisfied(context.Background(), open)
		if err == nil {
			t.Fatal("satisfied() error = nil, want the unknown Base branch to fail closed")
		}
	})
}

// implementedLookupOnlyClient implements the lookup but cannot name the
// repository's default branch.
type implementedLookupOnlyClient struct {
	*fakeGitHubClient
}

func (c *implementedLookupOnlyClient) FindImplementingPRs(context.Context, string, []int) (map[int]github.ImplementingPR, error) {
	return nil, nil
}
