package batch

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// preparedExternalBlocker prepares issue 100, blocked by open external issue 7.
// The metadata snapshot cannot look up Implemented state; only the live client
// can, as in the command where the snapshot is a cache.
func preparedExternalBlocker(t *testing.T, live *implementedLookupClient, input Preparation) (*ResolvedBatch, error) {
	t.Helper()
	issues := func() map[int]*github.Issue {
		return map[int]*github.Issue{
			100: {Number: 100, Title: "Dependent", State: "open", BlockedBy: []int{7}},
			7:   {Number: 7, Title: "External blocker", State: "open"},
		}
	}
	metadata := &fakeGitHubClient{issues: issues()}
	live.fakeGitHubClient = &fakeGitHubClient{issues: issues()}
	input.Issues = []int{100}
	return NewPreparer(metadata, live, io.Discard).Prepare(context.Background(), input)
}

func TestPreparer_OpenExternalBlockerImplementedIntoTheExplicitBaseBranchIsReleased(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"release/1": {7: 70}}, defaultBranch: "main"}

	resolved, err := preparedExternalBlocker(t, live, Preparation{BaseBranch: "release/1"})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if len(resolved.Blocked) != 0 || !reflect.DeepEqual(resolved.Released, map[int][]int{100: {7}}) {
		t.Fatalf("Prepare() blocked %v released %v, want 7 released from 100", resolved.Blocked, resolved.Released)
	}
	if want := []implementedLookupCall{{base: "release/1", issues: []int{7}}}; !reflect.DeepEqual(live.lookups, want) {
		t.Fatalf("lookups = %+v, want %+v", live.lookups, want)
	}
	if live.defaultCalls != 0 {
		t.Fatalf("default branch reads = %d, want none when the Base branch is explicit", live.defaultCalls)
	}
}

func TestPreparer_AnUnsetBaseBranchIsTheRepositoryDefaultBranchOfTheLiveClient(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"trunk": {7: 70}}, defaultBranch: "trunk"}

	resolved, err := preparedExternalBlocker(t, live, Preparation{})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if len(resolved.Blocked) != 0 || !reflect.DeepEqual(resolved.Released, map[int][]int{100: {7}}) {
		t.Fatalf("Prepare() blocked %v released %v, want 7 released from 100", resolved.Blocked, resolved.Released)
	}
}

func TestPreparer_OpenExternalBlockerNotImplementedIntoTheBaseBranchStillBlocks(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"other": {7: 70}}, defaultBranch: "main"}

	resolved, err := preparedExternalBlocker(t, live, Preparation{BaseBranch: "main"})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if !reflect.DeepEqual(resolved.Blocked, map[int][]int{100: {7}}) || len(resolved.Released) != 0 {
		t.Fatalf("Prepare() blocked %v released %v, want 100 blocked by 7", resolved.Blocked, resolved.Released)
	}
}

func TestPreparer_FailsClosedWhenImplementedStateCannotBeRead(t *testing.T) {
	t.Run("lookup error", func(t *testing.T) {
		live := &implementedLookupClient{lookupErr: errors.New("graphql down")}
		_, err := preparedExternalBlocker(t, live, Preparation{BaseBranch: "main"})
		if err == nil || !strings.Contains(err.Error(), "resolve dependencies") || !strings.Contains(err.Error(), "graphql down") {
			t.Fatalf("Prepare() error = %v, want the lookup failure", err)
		}
	})

	t.Run("unknown default branch keeps the actionable hint", func(t *testing.T) {
		live := &implementedLookupClient{defaultErr: errors.New("no default")}
		_, err := preparedExternalBlocker(t, live, Preparation{})
		if err == nil || !strings.Contains(err.Error(), "repository default branch is unknown") || !strings.Contains(err.Error(), "set git.base_branch or pass --base-branch") {
			t.Fatalf("Prepare() error = %v, want the unknown default branch hint", err)
		}
	})
}

func TestResolvedBatchExternalBlockers_IsEveryOpenExternalBlockerTheLaunchMustVerify(t *testing.T) {
	resolved := &ResolvedBatch{
		Blocked:  map[int][]int{100: {9}, 102: {4}},
		Released: map[int][]int{100: {7, 8}, 101: {7}},
	}

	got := resolved.ExternalBlockers()

	want := map[int][]int{100: {7, 8, 9}, 101: {7}, 102: {4}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExternalBlockers() = %v, want %v", got, want)
	}
	if len(resolved.Blocked[100]) != 1 || len(resolved.Released[100]) != 2 {
		t.Fatal("ExternalBlockers() must not modify the resolved batch")
	}
}
