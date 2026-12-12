package batch

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// openSearch answers the filter's is:open search with the given open issues.
func openSearch(open ...int) func(context.Context, string) ([]github.Issue, error) {
	return func(context.Context, string) ([]github.Issue, error) {
		issues := make([]github.Issue, 0, len(open))
		for _, number := range open {
			issues = append(issues, github.Issue{Number: number, State: "open"})
		}
		return issues, nil
	}
}

func neverFetched(t *testing.T) func(context.Context, int) (*github.Issue, error) {
	t.Helper()
	return func(_ context.Context, number int) (*github.Issue, error) {
		t.Errorf("unexpected per-issue fetch of #%d", number)
		return nil, nil
	}
}

func TestFilterSatisfiedIssues_ClosedKeepsItsMessageAndImplementedIsSkippedAfterIt(t *testing.T) {
	// #41 is closed (and has a merged PR), #42 is open and Implemented, #43 is open.
	client := newImplementedFilterClient(map[string]map[int]int{"main": {41: 60, 42: 70}})
	var warnings bytes.Buffer

	got, err := FilterSatisfiedIssues(context.Background(), []int{41, 42, 43}, openSearch(42, 43), neverFetched(t), NewImplementedFilter(client, "main", &warnings), &warnings)
	if err != nil {
		t.Fatalf("FilterSatisfiedIssues() error = %v", err)
	}

	if want := []int{43}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterSatisfiedIssues() = %v, want %v", got, want)
	}
	wantWarnings := "Issue #41 is closed, skipping\nIssue #42 is implemented (PR #70 merged into main), skipping\n"
	if warnings.String() != wantWarnings {
		t.Fatalf("warnings = %q, want %q", warnings.String(), wantWarnings)
	}
	// The closed issue never reaches the Implemented lookup.
	if want := []implementedLookupCall{{base: "main", issues: []int{42, 43}}}; !reflect.DeepEqual(client.lookups, want) {
		t.Fatalf("lookups = %+v, want %+v", client.lookups, want)
	}
}

func TestFilterSatisfiedIssues_ASelectionLeftEmptyByImplementedOrClosedItemsFailsLikeAllClosed(t *testing.T) {
	tests := []struct {
		name string
		open []int
	}{
		{name: "implemented and closed", open: []int{42}},
		{name: "implemented only", open: []int{42, 43}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70, 43: 71}})
			var warnings bytes.Buffer

			got, err := FilterSatisfiedIssues(context.Background(), []int{42, 43}, openSearch(tt.open...), neverFetched(t), NewImplementedFilter(client, "main", &warnings), &warnings)

			if !errors.Is(err, ErrAllExplicitClosed) || len(got) != 0 {
				t.Fatalf("FilterSatisfiedIssues() = %v, %v, want no selection and ErrAllExplicitClosed", got, err)
			}
		})
	}
}

func TestFilterSatisfiedIssues_FailsClosedWhenImplementedStateCannotBeRead(t *testing.T) {
	client := newImplementedFilterClient(nil)
	client.lookupErr = errors.New("graphql down")
	var warnings bytes.Buffer

	got, err := FilterSatisfiedIssues(context.Background(), []int{42, 43}, openSearch(42, 43), neverFetched(t), NewImplementedFilter(client, "main", &warnings), &warnings)

	if err == nil || !strings.Contains(err.Error(), "graphql down") || errors.Is(err, ErrAllExplicitClosed) || len(got) != 0 {
		t.Fatalf("FilterSatisfiedIssues() = %v, %v, want an error naming the cause and no selection", got, err)
	}
}

func TestFilterSatisfiedIssues_AllClosedNeedsNoLookup(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})
	var warnings bytes.Buffer

	_, err := FilterSatisfiedIssues(context.Background(), []int{42}, openSearch(), neverFetched(t), NewImplementedFilter(client, "", &warnings), &warnings)

	if !errors.Is(err, ErrAllExplicitClosed) || len(client.lookups) != 0 || client.defaultCalls != 0 {
		t.Fatalf("FilterSatisfiedIssues() error = %v with %d lookups and %d default reads, want ErrAllExplicitClosed and none", err, len(client.lookups), client.defaultCalls)
	}
	if want := "Issue #42 is closed, skipping\n"; warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
}

func TestFilterSatisfiedIssues_UsesThePerIssueFetchWhenTheSearchFails(t *testing.T) {
	client := newImplementedFilterClient(map[string]map[int]int{"main": {42: 70}})
	search := func(context.Context, string) ([]github.Issue, error) { return nil, errors.New("search down") }
	fetch := func(_ context.Context, number int) (*github.Issue, error) {
		return &github.Issue{Number: number, State: "open"}, nil
	}
	var warnings bytes.Buffer

	got, err := FilterSatisfiedIssues(context.Background(), []int{42, 43}, search, fetch, NewImplementedFilter(client, "main", &warnings), &warnings)
	if err != nil {
		t.Fatalf("FilterSatisfiedIssues() error = %v", err)
	}

	if want := []int{43}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterSatisfiedIssues() = %v, want %v", got, want)
	}
}
