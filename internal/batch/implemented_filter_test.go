package batch

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func newImplementedFilterClient(merged map[string]map[int]int) *implementedLookupClient {
	return &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, merged: merged, defaultBranch: "main"}
}

func TestImplementedFilter_SkipDropsAnImplementedIssueAndNamesItsPullRequest(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})
	var warnings bytes.Buffer
	filter := NewImplementedFilter(client, "main", &warnings)

	kept, skipped, err := filter.Skip(context.Background(), []int{42, 43})
	if err != nil {
		t.Fatalf("Skip() error = %v", err)
	}

	if want := []int{43}; !reflect.DeepEqual(kept, want) || skipped != 1 {
		t.Fatalf("Skip() = %v skipped %d, want %v skipped 1", kept, skipped, want)
	}
	if want := "Issue #42 is implemented (PR #70 merged into main), skipping\n"; warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
	if want := []implementedLookupCall{{base: "main", issues: []int{42, 43}}}; !reflect.DeepEqual(client.lookups, want) {
		t.Fatalf("lookups = %+v, want one grouped call %+v", client.lookups, want)
	}
	if client.defaultCalls != 0 {
		t.Fatalf("default branch reads = %d, want none when the Base branch is explicit", client.defaultCalls)
	}
}

func TestImplementedFilter_SkipKeepsAnIssueImplementedOnlyIntoAnotherBase(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"release/1": {42: 70}})
	var warnings bytes.Buffer

	kept, skipped, err := NewImplementedFilter(client, "main", &warnings).Skip(context.Background(), []int{42})
	if err != nil {
		t.Fatalf("Skip() error = %v", err)
	}

	if want := []int{42}; !reflect.DeepEqual(kept, want) || skipped != 0 || warnings.Len() != 0 {
		t.Fatalf("Skip() = %v skipped %d warnings %q, want %v kept silently", kept, skipped, warnings.String(), want)
	}
}

func TestImplementedFilter_AnUnsetBaseBranchIsTheDefaultBranchReadOnce(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})
	client.defaultBranch = "main"
	var warnings bytes.Buffer
	filter := NewImplementedFilter(client, "", &warnings)

	if _, _, err := filter.Skip(context.Background(), []int{42}); err != nil {
		t.Fatalf("first Skip() error = %v", err)
	}
	if _, _, err := filter.Skip(context.Background(), []int{43}); err != nil {
		t.Fatalf("second Skip() error = %v", err)
	}

	if client.defaultCalls != 1 {
		t.Fatalf("default branch reads = %d, want 1", client.defaultCalls)
	}
}

func TestImplementedFilter_SkipMakesNoCallWithoutCandidates(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})

	kept, skipped, err := NewImplementedFilter(client, "", &bytes.Buffer{}).Skip(context.Background(), nil)
	if err != nil {
		t.Fatalf("Skip() error = %v", err)
	}

	if len(kept) != 0 || skipped != 0 || len(client.lookups) != 0 || client.defaultCalls != 0 {
		t.Fatalf("Skip(nil) = %v/%d with %d lookups and %d default reads, want nothing at all", kept, skipped, len(client.lookups), client.defaultCalls)
	}
}

func TestImplementedFilter_AClientWithoutTheLookupKeepsEverything(t *testing.T) {
	client := &fakeGitHubClient{}

	kept, skipped, err := NewImplementedFilter(client, "main", &bytes.Buffer{}).Skip(context.Background(), []int{42, 43})
	if err != nil {
		t.Fatalf("Skip() error = %v", err)
	}

	if want := []int{42, 43}; !reflect.DeepEqual(kept, want) || skipped != 0 {
		t.Fatalf("Skip() = %v skipped %d, want %v kept", kept, skipped, want)
	}
}

func TestImplementedFilter_SkipFailsClosedWhenTheStateCannotBeRead(t *testing.T) {
	t.Run("lookup error", func(t *testing.T) {
		client := newImplementedFilterClient(nil)
		client.lookupErr = errors.New("graphql down")

		kept, _, err := NewImplementedFilter(client, "main", &bytes.Buffer{}).Skip(context.Background(), []int{42})

		if err == nil || !strings.Contains(err.Error(), "graphql down") || len(kept) != 0 {
			t.Fatalf("Skip() = %v, %v, want an error naming the cause and no selection", kept, err)
		}
	})
	t.Run("unreadable default branch", func(t *testing.T) {
		client := newImplementedFilterClient(nil)
		client.defaultErr = errors.New("no default")

		kept, _, err := NewImplementedFilter(client, "", &bytes.Buffer{}).Skip(context.Background(), []int{42})

		if err == nil || !strings.Contains(err.Error(), "git.base_branch") || len(kept) != 0 {
			t.Fatalf("Skip() = %v, %v, want an error naming git.base_branch and no selection", kept, err)
		}
	})
}

func TestImplementedFilter_ARepeatedSkipAsksGitHubOnlyOnceAndReportsTheSameAnswer(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})
	var warnings bytes.Buffer
	filter := NewImplementedFilter(client, "main", &warnings)

	for i := 0; i < 2; i++ {
		kept, skipped, err := filter.Skip(context.Background(), []int{42, 43})
		if err != nil {
			t.Fatalf("Skip() #%d error = %v", i+1, err)
		}
		if want := []int{43}; !reflect.DeepEqual(kept, want) || skipped != 1 {
			t.Fatalf("Skip() #%d = %v skipped %d, want %v skipped 1", i+1, kept, skipped, want)
		}
	}

	if want := []implementedLookupCall{{base: "main", issues: []int{42, 43}}}; !reflect.DeepEqual(client.lookups, want) {
		t.Fatalf("lookups = %+v, want one call shared by both stages %+v", client.lookups, want)
	}
	if want := strings.Repeat("Issue #42 is implemented (PR #70 merged into main), skipping\n", 2); warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
}
