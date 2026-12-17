package batch

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// rowBases classifies each listed row as fresh work executing on the given
// Base; an unlisted row executes on the request Base.
type rowBases map[int]string

func (b rowBases) ClassifyCandidate(_ context.Context, number int) (Candidate, error) {
	return Candidate{Base: b[number]}, nil
}

// preparedSpecification prepares Specification #10 with open children #11 and
// #12. The metadata snapshot answers the is:open search; the live client answers
// the Implemented lookup, as in the command where the snapshot is a cache.
func preparedSpecification(t *testing.T, live *implementedLookupClient, warnings *bytes.Buffer, input Preparation) (*ResolvedBatch, error) {
	t.Helper()
	issues := func() map[int]*github.Issue {
		return map[int]*github.Issue{
			10: {Number: 10, Title: "Specification", State: "open", Body: "## Children\n\n- #11\n- #12\n"},
			11: {Number: 11, Title: "Child 11", State: "open"},
			12: {Number: 12, Title: "Child 12", State: "open"},
		}
	}
	metadata := &fakeGitHubClient{issues: issues(), searchIssuesResult: []github.Issue{
		{Number: 10, State: "open"}, {Number: 11, State: "open"}, {Number: 12, State: "open"},
	}}
	live.fakeGitHubClient = &fakeGitHubClient{issues: issues()}
	if input.Issues == nil {
		input.Issues = []int{10}
	}
	return NewPreparer(metadata, live, warnings).Prepare(context.Background(), input)
}

func TestPreparer_ExpansionDropsAnImplementedChildAndTheParentGateIgnoresIt(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70}}, defaultBranch: "main"}
	var warnings bytes.Buffer

	resolved, err := preparedSpecification(t, live, &warnings, Preparation{BaseBranch: "main"})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if want := []int{12, 10}; !reflect.DeepEqual(resolved.Issues, want) {
		t.Fatalf("Issues = %v, want %v", resolved.Issues, want)
	}
	if want := []int{12}; !reflect.DeepEqual(resolved.Deps[10], want) {
		t.Fatalf("Deps[10] = %v, want the Parent completion gate to wait only on %v", resolved.Deps[10], want)
	}
	if want := []int{11, 12}; !reflect.DeepEqual(resolved.ParentChildren[10], want) {
		t.Fatalf("ParentChildren[10] = %v, want provenance %v", resolved.ParentChildren[10], want)
	}
	if want := "Issue #11 is implemented (PR #70 merged into main), skipping\n"; !strings.Contains(warnings.String(), want) {
		t.Fatalf("warnings = %q, want them to contain %q", warnings.String(), want)
	}
	if want := []implementedLookupCall{{base: "main", issues: []int{11, 12}}}; !reflect.DeepEqual(live.lookups, want) {
		t.Fatalf("lookups = %+v, want one grouped call for the discovered children %+v", live.lookups, want)
	}
}

func TestPreparer_ExpansionLeavesTheSpecificationAloneWhenEveryChildIsImplemented(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70, 12: 71}}, defaultBranch: "main"}

	resolved, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{BaseBranch: "main"})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if want := []int{10}; !reflect.DeepEqual(resolved.Issues, want) || len(resolved.Deps[10]) != 0 {
		t.Fatalf("Issues = %v Deps[10] = %v, want the Specification as a single-row batch with no gate", resolved.Issues, resolved.Deps[10])
	}
}

func TestPreparer_ExpansionDoesNotLookUpTheNumbersTheUserTyped(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70, 12: 71}}, defaultBranch: "main"}

	// #11 was typed, so selection already judged it: preparation only judges what
	// expansion introduced.
	resolved, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{BaseBranch: "main", Issues: []int{10, 11}})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if want := []implementedLookupCall{{base: "main", issues: []int{12}}}; !reflect.DeepEqual(live.lookups, want) {
		t.Fatalf("lookups = %+v, want only the introduced child %+v", live.lookups, want)
	}
	if want := []int{11, 10}; !reflect.DeepEqual(resolved.Issues, want) {
		t.Fatalf("Issues = %v, want %v", resolved.Issues, want)
	}
}

func TestPreparer_ExpansionLooksNothingUpWhenItIntroducesNoWorkItem(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70}}, defaultBranch: "main"}

	resolved, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{BaseBranch: "main", Issues: []int{11, 12}})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if len(live.lookups) != 0 || live.defaultCalls != 0 || !reflect.DeepEqual(resolved.Issues, []int{11, 12}) {
		t.Fatalf("Issues = %v with %d lookups and %d default reads, want the typed numbers untouched", resolved.Issues, len(live.lookups), live.defaultCalls)
	}
}

func TestPreparer_ExpansionStillDropsAClosedChildWithoutLookingItUp(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70}}, defaultBranch: "main"}
	var warnings bytes.Buffer
	issues := map[int]*github.Issue{
		10: {Number: 10, Title: "Specification", State: "open", Body: "## Children\n\n- #11\n- #12\n"},
		11: {Number: 11, Title: "Closed child", State: "closed"},
		12: {Number: 12, Title: "Child 12", State: "open"},
	}
	metadata := &fakeGitHubClient{issues: issues, searchIssuesResult: []github.Issue{{Number: 10, State: "open"}, {Number: 12, State: "open"}}}
	live.fakeGitHubClient = &fakeGitHubClient{issues: issues}

	resolved, err := NewPreparer(metadata, live, &warnings).Prepare(context.Background(), Preparation{Issues: []int{10}, BaseBranch: "main"})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if want := []int{12, 10}; !reflect.DeepEqual(resolved.Issues, want) {
		t.Fatalf("Issues = %v, want %v", resolved.Issues, want)
	}
	if want := "Issue #11 is closed, skipping\n"; !strings.Contains(warnings.String(), want) || strings.Contains(warnings.String(), "implemented") {
		t.Fatalf("warnings = %q, want the closed message %q and no implemented one", warnings.String(), want)
	}
	if want := []implementedLookupCall{{base: "main", issues: []int{12}}}; !reflect.DeepEqual(live.lookups, want) {
		t.Fatalf("lookups = %+v, want the closed child left out %+v", live.lookups, want)
	}
}

func TestPreparer_ExpansionFailsClosedWhenImplementedStateCannotBeRead(t *testing.T) {
	live := &implementedLookupClient{lookupErr: errors.New("graphql down")}

	_, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{BaseBranch: "main"})

	if err == nil || !strings.Contains(err.Error(), "graphql down") {
		t.Fatalf("Prepare() error = %v, want the lookup failure", err)
	}
}

func TestPreparer_ReadyContinuationsAreNeverFilteredByImplementedState(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70}}, defaultBranch: "main"}

	resolved, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{BaseBranch: "main", Issues: []int{12}, ReadyIssues: []int{11}})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}

	if !reflect.DeepEqual(resolved.Issues, []int{12, 11}) || len(live.lookups) != 0 {
		t.Fatalf("Issues = %v with %d lookups, want the ready continuation kept without a lookup", resolved.Issues, len(live.lookups))
	}
}

func TestPreparer_DiscoveredReadyContinuationIsNotFiltered(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70}}, defaultBranch: "main"}
	var warnings bytes.Buffer
	resolved, err := preparedSpecification(t, live, &warnings, Preparation{BaseBranch: "main", ReadyIssues: []int{11}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved.Deps[10], []int{11, 12}) {
		t.Fatalf("parent gate = %v, want both children", resolved.Deps[10])
	}
	if !reflect.DeepEqual(live.lookups, []implementedLookupCall{{base: "main", issues: []int{12}}}) {
		t.Fatalf("lookups = %+v, want only fresh child #12", live.lookups)
	}
	if strings.Contains(warnings.String(), "Issue #11") {
		t.Fatalf("ready continuation was reported skipped: %s", warnings.String())
	}
}

func TestPreparer_UsesEachRowsSavedBaseForExternalBlockers(t *testing.T) {
	issues := map[int]*github.Issue{
		10: {Number: 10, State: "open", BlockedBy: []int{50}},
		20: {Number: 20, State: "open", BlockedBy: []int{50}},
		50: {Number: 50, State: "open"},
	}
	live := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{issues: issues},
		merged:           map[string]map[int]int{"main": {50: 70}},
	}
	resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
		Issues: []int{10, 20}, BaseBranch: "develop", Candidates: rowBases{10: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved.Released[10], []int{50}) || !reflect.DeepEqual(resolved.Blocked[20], []int{50}) {
		t.Fatalf("released=%v blocked=%v, want #50 released for main and blocked for develop", resolved.Released, resolved.Blocked)
	}
	if !reflect.DeepEqual(live.lookups, []implementedLookupCall{{base: "main", issues: []int{50}}, {base: "develop", issues: []int{50}}}) {
		t.Fatalf("lookups = %+v, want independent lookup per base", live.lookups)
	}
}

func TestPreparer_UsesSavedBaseForDiscoveredContinuedChild(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"develop": {11: 70}}, defaultBranch: "main"}
	resolved, err := preparedSpecification(t, live, &bytes.Buffer{}, Preparation{
		BaseBranch: "develop", Candidates: rowBases{11: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved.Deps[10], []int{12}) || !reflect.DeepEqual(resolved.Released[10], []int{11}) {
		t.Fatalf("parent gate = %v, released = %v, want only #12 gated and #11 released on develop", resolved.Deps[10], resolved.Released[10])
	}
	if !reflect.DeepEqual(live.lookups, []implementedLookupCall{{base: "main", issues: []int{11}}, {base: "develop", issues: []int{12}}, {base: "develop", issues: []int{11}}}) {
		t.Fatalf("lookups = %+v, want selection and parent gate judged against their respective bases", live.lookups)
	}
}

func TestPreparer_ParentGatesUseEachParentsBase(t *testing.T) {
	issues := map[int]*github.Issue{
		10: {Number: 10, State: "open", Title: "Main Specification", Body: "## Children\n\n- #50\n", BlockedBy: []int{50}},
		20: {Number: 20, State: "open", Title: "Develop Specification", Body: "## Children\n\n- #50\n"},
		50: {Number: 50, State: "open", Title: "Child"},
	}
	live := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{issues: issues, searchIssuesResult: []github.Issue{
			{Number: 10, State: "open"}, {Number: 20, State: "open"}, {Number: 50, State: "open"},
		}},
		merged: map[string]map[int]int{"develop": {50: 70}},
	}
	resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
		Issues: []int{10, 20}, BaseBranch: "develop", Candidates: rowBases{10: "main"},
		IncludeDependencies: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(resolved.Issues, 50) || !reflect.DeepEqual(resolved.Blocked[10], []int{50}) || len(resolved.Blocked[20]) != 0 {
		t.Fatalf("issues=%v blocked=%v released=%v deps=%v", resolved.Issues, resolved.Blocked, resolved.Released, resolved.Deps)
	}
	if !reflect.DeepEqual(resolved.Released[20], []int{50}) {
		t.Fatalf("develop parent released=%v, want #50", resolved.Released[20])
	}
}

func TestPreparer_ImplicitDefaultSharesSelectionEvidenceWithSavedBase(t *testing.T) {
	issues := map[int]*github.Issue{
		10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #50\n"},
		50: {Number: 50, State: "open", Title: "Child"},
	}
	live := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{issues: issues, searchIssuesResult: []github.Issue{
			{Number: 10, State: "open"}, {Number: 50, State: "open"},
		}},
		merged: map[string]map[int]int{"main": {50: 70}}, defaultBranch: "main",
	}
	evidence := NewSatisfactionEvidence(live, nil)
	if _, _, err := evidence.SkipImplemented(context.Background(), "main", []int{50}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	live.merged = nil // A second lookup would lose the selection's evidence.
	resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
		Issues: []int{10}, Candidates: rowBases{50: "main"},
		ExcludedIssues: map[int]struct{}{50: {}},
		Evidence:       evidence,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resolved.Released[10], []int{50}) || len(resolved.Blocked[10]) != 0 || len(live.lookups) != 1 {
		t.Fatalf("released=%v blocked=%v lookups=%v", resolved.Released, resolved.Blocked, live.lookups)
	}
}

func TestPreparer_ParentGateHandlesClosedAndImplementedChildren(t *testing.T) {
	for _, tc := range []struct {
		name       string
		childState string
		parentBase string
		merged     map[string]map[int]int
		blocked    bool
		released   bool
	}{
		{name: "same base", childState: "open", parentBase: "develop", merged: map[string]map[int]int{"develop": {50: 70}}, released: true},
		{name: "other base", childState: "open", parentBase: "main", merged: map[string]map[int]int{"develop": {50: 70}}, blocked: true},
		{name: "closed", childState: "closed", parentBase: "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := map[int]*github.Issue{
				10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #50\n"},
				50: {Number: 50, State: tc.childState, Title: "Child"},
			}
			open := []github.Issue{{Number: 10, State: "open"}}
			if tc.childState == "open" {
				open = append(open, github.Issue{Number: 50, State: "open"})
			}
			live := &implementedLookupClient{
				fakeGitHubClient: &fakeGitHubClient{issues: issues, searchIssuesResult: open},
				merged:           tc.merged,
			}
			resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
				Issues: []int{10}, BaseBranch: "develop", Candidates: rowBases{10: tc.parentBase},
			})
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(resolved.Issues, 50) || (len(resolved.Blocked[10]) > 0) != tc.blocked || (len(resolved.Released[10]) > 0) != tc.released {
				t.Fatalf("issues=%v blocked=%v released=%v", resolved.Issues, resolved.Blocked, resolved.Released)
			}
			if tc.childState == "closed" && len(live.lookups) != 0 {
				t.Fatalf("closed child looked up: %+v", live.lookups)
			}
		})
	}
}
