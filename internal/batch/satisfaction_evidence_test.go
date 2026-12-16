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

func newImplementedLookupClient(merged map[string]map[int]int) *implementedLookupClient {
	return &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{}, merged: merged, defaultBranch: "main"}
}

func TestSatisfactionEvidence_SkipDropsAnImplementedIssueAndNamesItsPullRequest(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"main": {42: 70}})
	var warnings bytes.Buffer
	evidence := NewSatisfactionEvidence(client, nil)

	kept, skipped, err := evidence.SkipImplemented(context.Background(), "main", []int{42, 43}, &warnings)
	if err != nil {
		t.Fatalf("SkipImplemented() error = %v", err)
	}

	if want := []int{43}; !reflect.DeepEqual(kept, want) || skipped != 1 {
		t.Fatalf("SkipImplemented() = %v skipped %d, want %v skipped 1", kept, skipped, want)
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

func TestSatisfactionEvidence_SkipKeepsAnIssueImplementedOnlyIntoAnotherBase(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"release/1": {42: 70}})
	var warnings bytes.Buffer

	kept, skipped, err := NewSatisfactionEvidence(client, nil).SkipImplemented(context.Background(), "main", []int{42}, &warnings)
	if err != nil {
		t.Fatalf("SkipImplemented() error = %v", err)
	}

	if want := []int{42}; !reflect.DeepEqual(kept, want) || skipped != 0 || warnings.Len() != 0 {
		t.Fatalf("SkipImplemented() = %v skipped %d warnings %q, want %v kept silently", kept, skipped, warnings.String(), want)
	}
}

func TestSatisfactionEvidence_AnUnnamedBaseIsTheRequestBaseReadOnce(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"main": {42: 70}})
	client.defaultBranch = "main"
	evidence := NewSatisfactionEvidence(client, nil)

	if _, _, err := evidence.SkipImplemented(context.Background(), "", []int{42}, &bytes.Buffer{}); err != nil {
		t.Fatalf("first SkipImplemented() error = %v", err)
	}
	if _, _, err := evidence.SkipImplemented(context.Background(), "", []int{43}, &bytes.Buffer{}); err != nil {
		t.Fatalf("second SkipImplemented() error = %v", err)
	}

	if client.defaultCalls != 1 {
		t.Fatalf("default branch reads = %d, want 1", client.defaultCalls)
	}
}

// The unnamed request Base and the same Base reached by its name are one Base:
// an answer read through either is never asked for again through the other.
func TestSatisfactionEvidence_TheRequestBaseAndItsNameShareAnswers(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"main": {42: 70}})
	evidence := NewSatisfactionEvidence(client, nil)

	if _, _, err := evidence.SkipImplemented(context.Background(), "main", []int{42}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	client.merged = nil // A second lookup would lose the first answer.
	satisfied, err := evidence.Satisfied(context.Background(), "", map[int]string{42: "open"})
	if err != nil {
		t.Fatal(err)
	}

	if !satisfied[42] || len(client.lookups) != 1 {
		t.Fatalf("satisfied = %v after %d lookups, want #42 satisfied from the first answer", satisfied, len(client.lookups))
	}
}

// A closure confirmed during the command satisfies a work item on every Base,
// even when an older snapshot still reads it as open, and needs no lookup.
func TestSatisfactionEvidence_ConfirmedClosureWinsOverAnOpenSnapshot(t *testing.T) {
	client := newImplementedLookupClient(nil)
	client.lookupErr = errors.New("the lookup must not be needed")
	evidence := NewSatisfactionEvidence(client, nil)
	evidence.RecordState(50, "CLOSED")

	for _, base := range []string{"", "main", "develop"} {
		satisfied, err := evidence.Satisfied(context.Background(), base, map[int]string{50: "open"})
		if err != nil || !satisfied[50] {
			t.Fatalf("base %q: satisfied = %v, err = %v, want #50 satisfied by its confirmed closure", base, satisfied, err)
		}
	}
	if len(client.lookups) != 0 || client.defaultCalls != 0 {
		t.Fatalf("lookups = %+v, default reads = %d, want none", client.lookups, client.defaultCalls)
	}
}

// An issue confirmed open during the command is judged by the lookup even when
// an older snapshot reads it as closed.
func TestSatisfactionEvidence_ConfirmedOpenStateWinsOverAClosedSnapshot(t *testing.T) {
	client := newImplementedLookupClient(nil)
	evidence := NewSatisfactionEvidence(client, nil)
	evidence.RecordState(50, "open")

	satisfied, err := evidence.Satisfied(context.Background(), "main", map[int]string{50: "closed"})
	if err != nil || satisfied[50] {
		t.Fatalf("satisfied = %v, err = %v, want #50 unsatisfied", satisfied, err)
	}
}

func TestSatisfactionEvidence_ClosureFilterRecordsWhatItConfirms(t *testing.T) {
	client := newImplementedLookupClient(nil)
	evidence := NewSatisfactionEvidence(client, nil)
	search := func(context.Context, string) ([]github.Issue, error) { return nil, errors.New("search down") }
	fetch := func(_ context.Context, number int) (*github.Issue, error) {
		if number == 50 {
			return &github.Issue{Number: 50, State: "closed"}, nil
		}
		return nil, errors.New("unreadable")
	}

	open, err := evidence.FilterClosedIssues(context.Background(), []int{50, 51}, search, fetch, &bytes.Buffer{})
	if !errors.Is(err, ErrAllExplicitClosed) {
		t.Fatalf("FilterClosedIssues() error = %v, want the all-closed refusal", err)
	}

	if len(open) != 0 || !evidence.Closed(50) || evidence.Closed(51) {
		t.Fatalf("open = %v, closed(50) = %v, closed(51) = %v, want #50 recorded closed and #51 unknown", open, evidence.Closed(50), evidence.Closed(51))
	}
	if _, known := evidence.closed[51]; known {
		t.Fatal("an unreadable work item was recorded as evidence")
	}
}

// Missing from the open search is enough to skip a work item, but not to
// confirm its closure: a stale index must not release a dependent that the
// launch would otherwise recheck.
func TestSatisfactionEvidence_SearchAbsenceIsNotAConfirmedClosure(t *testing.T) {
	evidence := NewSatisfactionEvidence(newImplementedLookupClient(nil), nil)
	search := func(context.Context, string) ([]github.Issue, error) {
		return []github.Issue{{Number: 6, State: "open"}}, nil
	}

	open, err := evidence.FilterClosedIssues(context.Background(), []int{5, 6}, search, nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(open, []int{6}) {
		t.Fatalf("open = %v, want #5 skipped", open)
	}
	if _, known := evidence.closed[5]; known {
		t.Fatal("#5 was recorded from its absence in the search")
	}
	if closed, known := evidence.closed[6]; !known || closed {
		t.Fatalf("#6 evidence = %v (known %v), want confirmed open", closed, known)
	}
}

func TestSatisfactionEvidence_SameBaseResolvesTheRequestBaseOnlyWhenNeeded(t *testing.T) {
	client := newImplementedLookupClient(nil)
	client.defaultBranch = "main"
	evidence := NewSatisfactionEvidence(client, nil)

	for _, tc := range []struct {
		a, b string
		want bool
	}{{"main", "main", true}, {"", "", true}, {"main", "develop", false}} {
		if got, err := evidence.SameBase(context.Background(), tc.a, tc.b); err != nil || got != tc.want {
			t.Fatalf("SameBase(%q, %q) = %v, %v, want %v", tc.a, tc.b, got, err, tc.want)
		}
	}
	if client.defaultCalls != 0 {
		t.Fatalf("default reads = %d, want none for named or identical Bases", client.defaultCalls)
	}
	if got, err := evidence.SameBase(context.Background(), "", "main"); err != nil || !got {
		t.Fatalf("SameBase(\"\", main) = %v, %v, want the request Base to name main", got, err)
	}
	if got, err := evidence.SameBase(context.Background(), "develop", ""); err != nil || got {
		t.Fatalf("SameBase(develop, \"\") = %v, %v, want different Bases", got, err)
	}
	if client.defaultCalls != 1 {
		t.Fatalf("default reads = %d, want one", client.defaultCalls)
	}
}

func TestSatisfactionEvidence_SkipMakesNoCallWithoutCandidates(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"main": {42: 70}})

	kept, skipped, err := NewSatisfactionEvidence(client, nil).SkipImplemented(context.Background(), "", nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("SkipImplemented() error = %v", err)
	}

	if len(kept) != 0 || skipped != 0 || len(client.lookups) != 0 || client.defaultCalls != 0 {
		t.Fatalf("SkipImplemented(nil) = %v/%d with %d lookups and %d default reads, want nothing at all", kept, skipped, len(client.lookups), client.defaultCalls)
	}
}

func TestSatisfactionEvidence_AClientWithoutTheLookupKeepsEverything(t *testing.T) {
	client := &fakeGitHubClient{}

	kept, skipped, err := NewSatisfactionEvidence(client, nil).SkipImplemented(context.Background(), "", []int{42, 43}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("SkipImplemented() error = %v", err)
	}

	if want := []int{42, 43}; !reflect.DeepEqual(kept, want) || skipped != 0 {
		t.Fatalf("SkipImplemented() = %v skipped %d, want %v kept", kept, skipped, want)
	}
}

func TestSatisfactionEvidence_SkipFailsClosedWhenTheStateCannotBeRead(t *testing.T) {
	t.Run("lookup error", func(t *testing.T) {
		client := newImplementedLookupClient(nil)
		client.lookupErr = errors.New("graphql down")

		kept, _, err := NewSatisfactionEvidence(client, nil).SkipImplemented(context.Background(), "main", []int{42}, &bytes.Buffer{})

		if err == nil || !strings.Contains(err.Error(), "graphql down") || len(kept) != 0 {
			t.Fatalf("SkipImplemented() = %v, %v, want an error naming the cause and no selection", kept, err)
		}
	})
	t.Run("unreadable default branch", func(t *testing.T) {
		client := newImplementedLookupClient(nil)
		client.defaultErr = errors.New("no default")

		kept, _, err := NewSatisfactionEvidence(client, nil).SkipImplemented(context.Background(), "", []int{42}, &bytes.Buffer{})

		if err == nil || !strings.Contains(err.Error(), "git.base_branch") || len(kept) != 0 {
			t.Fatalf("SkipImplemented() = %v, %v, want an error naming git.base_branch and no selection", kept, err)
		}
	})
}

func TestSatisfactionEvidence_ARepeatedSkipAsksGitHubOnlyOnceAndReportsTheSameAnswer(t *testing.T) {
	client := newImplementedLookupClient(map[string]map[int]int{"main": {42: 70}})
	var warnings bytes.Buffer
	evidence := NewSatisfactionEvidence(client, nil)

	for i := 0; i < 2; i++ {
		kept, skipped, err := evidence.SkipImplemented(context.Background(), "main", []int{42, 43}, &warnings)
		if err != nil {
			t.Fatalf("SkipImplemented() #%d error = %v", i+1, err)
		}
		if want := []int{43}; !reflect.DeepEqual(kept, want) || skipped != 1 {
			t.Fatalf("SkipImplemented() #%d = %v skipped %d, want %v skipped 1", i+1, kept, skipped, want)
		}
	}

	if want := []implementedLookupCall{{base: "main", issues: []int{42, 43}}}; !reflect.DeepEqual(client.lookups, want) {
		t.Fatalf("lookups = %+v, want one call shared by both stages %+v", client.lookups, want)
	}
	if want := strings.Repeat("Issue #42 is implemented (PR #70 merged into main), skipping\n", 2); warnings.String() != want {
		t.Fatalf("warnings = %q, want %q", warnings.String(), want)
	}
}
