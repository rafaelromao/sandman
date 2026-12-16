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

// candidateTable classifies rows for preparation tests: the Base each
// executes on (unlisted rows use the request Base) and which ones are
// continuations the Run lifecycle must see. It records every question.
type candidateTable struct {
	bases         map[int]string
	continuations map[int]bool
	asked         []int
}

func (c *candidateTable) ClassifyCandidate(_ context.Context, number int) (Candidate, error) {
	c.asked = append(c.asked, number)
	return Candidate{Base: c.bases[number], Continuation: c.continuations[number]}, nil
}

// A closure confirmed by the live fallback while expanding a Specification is
// the gate's evidence too: the discovery snapshot that still reads the child as
// open must not send it to the Implemented lookup or block the Parent.
func TestPreparer_ConfirmedClosureDuringExpansionReleasesTheParentGateWithoutALookup(t *testing.T) {
	snapshot := map[int]*github.Issue{
		10: {Number: 10, Title: "Specification", State: "open", Body: "## Children\n\n- #50\n"},
		50: {Number: 50, Title: "Child", State: "open"},
	}
	metadata := &fakeGitHubClient{issues: snapshot, searchIssuesError: errors.New("search unavailable")}
	live := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{issues: map[int]*github.Issue{
			10: {Number: 10, Title: "Specification", State: "open"},
			50: {Number: 50, Title: "Child", State: "closed"},
		}},
		lookupErr:     errors.New("the Implemented lookup must not be needed"),
		defaultBranch: "main",
	}
	var warnings bytes.Buffer

	resolved, err := NewPreparer(metadata, live, &warnings).Prepare(context.Background(), Preparation{Issues: []int{10}})
	if err != nil {
		t.Fatalf("Prepare() error = %v, want the confirmed closure to satisfy the gate", err)
	}

	if !reflect.DeepEqual(resolved.Issues, []int{10}) || len(resolved.Deps[10]) != 0 || len(resolved.Blocked[10]) != 0 || len(resolved.Released[10]) != 0 {
		t.Fatalf("issues=%v deps=%v blocked=%v released=%v, want the Parent runnable alone", resolved.Issues, resolved.Deps, resolved.Blocked, resolved.Released)
	}
	if !strings.Contains(warnings.String(), "Issue #50 is closed, skipping") {
		t.Fatalf("warnings = %q, want the closed child reported", warnings.String())
	}
	if len(live.lookups) != 0 || live.defaultCalls != 0 {
		t.Fatalf("lookups = %+v, default reads = %d, want none for a confirmed closure", live.lookups, live.defaultCalls)
	}
}

// The same holds for selection's confirmed closure of a typed blocker.
func TestPreparer_SelectionClosureSatisfiesADeclaredBlockerOverAStaleSnapshot(t *testing.T) {
	issues := map[int]*github.Issue{
		10: {Number: 10, State: "open", BlockedBy: []int{50}},
		50: {Number: 50, State: "open"},
	}
	live := &implementedLookupClient{
		fakeGitHubClient: &fakeGitHubClient{issues: issues},
		lookupErr:        errors.New("the Implemented lookup must not be needed"),
	}
	evidence := NewSatisfactionEvidence(live, nil)
	evidence.RecordState(50, "closed")

	for _, include := range []bool{false, true} {
		resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
			Issues: []int{10}, IncludeDependencies: include, Evidence: evidence,
		})
		if err != nil {
			t.Fatalf("include=%v: Prepare() error = %v", include, err)
		}
		if !reflect.DeepEqual(resolved.Issues, []int{10}) || len(resolved.Blocked[10]) != 0 || len(resolved.Released[10]) != 0 {
			t.Fatalf("include=%v: issues=%v blocked=%v released=%v", include, resolved.Issues, resolved.Blocked, resolved.Released)
		}
	}
}

// Dependency expansion asks the command how a blocker it would add executes.
// Whether the blocker still needs a Run is judged on that Base; whether it
// releases its dependent is judged on the dependent's Base.
func TestPreparer_DependencyCandidatesAreJudgedOnTheBaseTheyWouldExecuteOn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		blockerRow Candidate
		wantAdded  bool
	}{
		// A promoted or fresh blocker executes on the request Base (develop),
		// where it is not Implemented yet: it needs its own Run.
		{name: "request Base", blockerRow: Candidate{}, wantAdded: true},
		// A continued blocker executes on its saved Base, where it is already
		// Implemented: no Run, and the dependent on develop stays blocked.
		{name: "saved Base", blockerRow: Candidate{Base: "main"}, wantAdded: false},
		// A merged continuation must reach the Run lifecycle regardless.
		{name: "merged continuation", blockerRow: Candidate{Base: "main", Continuation: true}, wantAdded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := map[int]*github.Issue{
				43: {Number: 43, State: "open", BlockedBy: []int{42}},
				42: {Number: 42, State: "open"},
			}
			live := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{issues: issues}, merged: map[string]map[int]int{"main": {42: 70}}}
			classifier := &candidateTable{bases: map[int]string{42: tc.blockerRow.Base}, continuations: map[int]bool{42: tc.blockerRow.Continuation}}

			resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
				Issues: []int{43}, IncludeDependencies: true, BaseBranch: "develop", Candidates: classifier,
			})
			if err != nil {
				t.Fatal(err)
			}

			if got := slices.Contains(resolved.Issues, 42); got != tc.wantAdded {
				t.Fatalf("issues = %v, want #42 added = %v", resolved.Issues, tc.wantAdded)
			}
			if tc.wantAdded {
				if !reflect.DeepEqual(resolved.Deps[43], []int{42}) || len(resolved.Blocked[43]) != 0 {
					t.Fatalf("deps=%v blocked=%v, want #43 gated in-batch on #42", resolved.Deps, resolved.Blocked)
				}
				return
			}
			if !reflect.DeepEqual(resolved.Blocked[43], []int{42}) {
				t.Fatalf("blocked = %v, want #43 blocked by #42, which is not Implemented into develop", resolved.Blocked)
			}
		})
	}
}

// A blocker selection already rejected as satisfied on its own Base is never
// re-added, even when another lookup would answer differently.
func TestPreparer_DependencyExpansionNeverReaddsASelectionRejection(t *testing.T) {
	issues := map[int]*github.Issue{
		43: {Number: 43, State: "open", BlockedBy: []int{42}},
		42: {Number: 42, State: "open"},
	}
	live := &implementedLookupClient{fakeGitHubClient: &fakeGitHubClient{issues: issues}}
	classifier := &candidateTable{}

	resolved, err := NewPreparer(live, live, &bytes.Buffer{}).Prepare(context.Background(), Preparation{
		Issues: []int{43}, IncludeDependencies: true, BaseBranch: "develop", Candidates: classifier,
		ExcludedIssues: map[int]struct{}{42: {}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(resolved.Issues, 42) || !reflect.DeepEqual(resolved.Blocked[43], []int{42}) {
		t.Fatalf("issues=%v blocked=%v, want #42 left out and #43 blocked", resolved.Issues, resolved.Blocked)
	}
	if slices.Contains(classifier.asked, 42) {
		t.Fatalf("classified %v, want the rejected #42 never reconsidered", classifier.asked)
	}
}

// Discovery classifies what it introduces through the same seam: a child that
// is a continuation joins unfiltered; a fresh child is judged on its own Base.
func TestPreparer_DiscoveryUsesTheCommandsClassification(t *testing.T) {
	live := &implementedLookupClient{merged: map[string]map[int]int{"main": {11: 70, 12: 71}}, defaultBranch: "main"}
	classifier := &candidateTable{continuations: map[int]bool{11: true}}
	var warnings bytes.Buffer

	resolved, err := preparedSpecification(t, live, &warnings, Preparation{BaseBranch: "main", Candidates: classifier})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(resolved.Issues, 11) || slices.Contains(resolved.Issues, 12) {
		t.Fatalf("issues = %v, want continuation #11 kept and Implemented #12 skipped", resolved.Issues)
	}
	if strings.Contains(warnings.String(), "Issue #11") {
		t.Fatalf("warnings = %q, want no skip for the continuation", warnings.String())
	}
	if !reflect.DeepEqual(live.lookups, []implementedLookupCall{{base: "main", issues: []int{12}}}) {
		t.Fatalf("lookups = %+v, want only the fresh child", live.lookups)
	}
}
