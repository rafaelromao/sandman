package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

const (
	closedSkipMessage      = "Issue #41 is closed, skipping"
	implementedSkipMessage = "Issue #42 is implemented (PR #70 merged into main), skipping"
)

// newSatisfiedSelectionGitHub seeds #41 (closed), #42 (open, Implemented into
// main by PR #70) and #43 (open, not implemented). #42 and #43 carry the bug
// label.
func newSatisfiedSelectionGitHub() *implementedPlanningGitHub {
	return &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			41: {Number: 41, State: "closed", Title: "Closed", Labels: []string{"bug"}},
			42: {Number: 42, State: "open", Title: "Implemented", Labels: []string{"bug"}},
			43: {Number: 43, State: "open", Title: "Todo", Labels: []string{"bug"}},
		}),
		merged: map[string]map[int]int{"main": {42: 70}},
	}
}

// recordingIssuePicker selects every issue it is offered and remembers them.
type recordingIssuePicker struct{ offered []int }

func (p *recordingIssuePicker) Select(issues []github.Issue) ([]int, error) {
	p.offered = nil
	for _, issue := range issues {
		p.offered = append(p.offered, issue.Number)
	}
	return slices.Clone(p.offered), nil
}

// runSelection runs `sandman run` against gh and reports what it did instead of
// failing the test, so a refused selection can be asserted on.
func runSelection(t *testing.T, gh github.Client, picker IssuePicker, args ...string) (*spyBatchRunner, string, error) {
	t.Helper()
	spy := &spyBatchRunner{result: &batch.Result{}}
	deps := newRunDeps(t, spy)
	deps.GitHubClient = gh
	if picker != nil {
		deps.IssuePicker = picker
		deps.IsTTY = func() bool { return true }
	}
	var stderr bytes.Buffer
	cmd := NewRunCmd(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return spy, stderr.String(), err
}

func requireSelected(t *testing.T, spy *spyBatchRunner, stderr string, err error, want ...int) {
	t.Helper()
	if err != nil {
		t.Fatalf("sandman run: %v (stderr: %q)", err, stderr)
	}
	got := slices.Clone(spy.req.Issues)
	slices.Sort(got)
	if !spy.called || !slices.Equal(got, want) {
		t.Fatalf("batch issues = %v (called=%v), want %v (stderr: %q)", spy.req.Issues, spy.called, want, stderr)
	}
}

func TestRun_ExplicitNumbersSkipClosedAndImplementedWorkItems(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()

	spy, stderr, err := runSelection(t, gh, nil, "41", "42", "43")

	requireSelected(t, spy, stderr, err, 43)
	for _, want := range []string{closedSkipMessage, implementedSkipMessage} {
		if strings.Count(stderr, want) != 1 {
			t.Errorf("stderr = %q, want %q exactly once", stderr, want)
		}
	}
	if got := gh.lookupBases(); !slices.Equal(got, []string{"main"}) {
		t.Fatalf("Implemented lookups = %v, want one grouped request against the default branch", got)
	}
}

func TestRun_ASelectionMadeOnlyOfImplementedOrClosedWorkItemsFailsLikeAllClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "implemented only", args: []string{"42"}},
		{name: "implemented and closed", args: []string{"41", "42"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy, stderr, err := runSelection(t, newSatisfiedSelectionGitHub(), nil, tc.args...)

			if !errors.Is(err, batch.ErrAllExplicitClosed) || spy.called {
				t.Fatalf("sandman run %v = %v (called=%v, stderr: %q), want the all-closed failure and no batch", tc.args, err, spy.called, stderr)
			}
		})
	}
}

func TestRun_AnUnboundedRangeToleratesAndSkipsImplementedWorkItems(t *testing.T) {
	t.Run("range only", func(t *testing.T) {
		spy, stderr, err := runSelection(t, newSatisfiedSelectionGitHub(), nil, "42:")

		requireSelected(t, spy, stderr, err, 43)
		if strings.Count(stderr, implementedSkipMessage) != 1 {
			t.Errorf("stderr = %q, want the skip message once", stderr)
		}
	})

	t.Run("an explicit Implemented number is not brought back by the range", func(t *testing.T) {
		gh := newSatisfiedSelectionGitHub()

		spy, stderr, err := runSelection(t, gh, nil, "42", "43:")

		requireSelected(t, spy, stderr, err, 43)
		if strings.Count(stderr, implementedSkipMessage) != 1 {
			t.Errorf("stderr = %q, want the skip message once", stderr)
		}
	})

	t.Run("a range of Implemented work items alone selects nothing", func(t *testing.T) {
		gh := newSatisfiedSelectionGitHub()
		gh.issues[43].State = "closed"

		spy, stderr, err := runSelection(t, gh, nil, "42:")

		if err == nil || !strings.Contains(err.Error(), "no issues selected") || spy.called {
			t.Fatalf("sandman run 42: = %v (called=%v, stderr: %q), want no issues selected", err, spy.called, stderr)
		}
	})
}

func TestRun_LabelAndQuerySelectionsSkipImplementedWorkItems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		prime func(*implementedPlanningGitHub)
	}{
		{name: "label alone", args: []string{"--label", "bug"}},
		{name: "query alone", args: []string{"--query", "author:me"}, prime: func(gh *implementedPlanningGitHub) {
			gh.searchIssuesResult = []github.Issue{{Number: 42, State: "open"}, {Number: 43, State: "open"}}
		}},
		{name: "numbers with a label, resolved locally", args: []string{"--label", "bug", "41", "42", "43"}},
		{name: "numbers with a local query", args: []string{"--query", "label:bug", "42", "43"}},
		{name: "numbers with a query resolved by search", args: []string{"--query", "author:me", "42", "43"}, prime: func(gh *implementedPlanningGitHub) {
			gh.searchIssuesResult = []github.Issue{{Number: 42, State: "open"}, {Number: 43, State: "open"}}
		}},
		{name: "unbounded range with a label", args: []string{"--label", "bug", "42:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := newSatisfiedSelectionGitHub()
			if tc.prime != nil {
				tc.prime(gh)
			}

			spy, stderr, err := runSelection(t, gh, nil, tc.args...)

			requireSelected(t, spy, stderr, err, 43)
			if strings.Count(stderr, implementedSkipMessage) != 1 {
				t.Errorf("stderr = %q, want the skip message once", stderr)
			}
			if got := gh.lookupBases(); len(got) != 1 {
				t.Errorf("Implemented lookups = %v, want one grouped request", got)
			}
		})
	}
}

func TestRun_ALabelSelectionEmptiedByImplementedWorkItemsSelectsNothing(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	gh.issues[43].State = "closed"

	spy, stderr, err := runSelection(t, gh, nil, "--label", "bug")

	if err == nil || !strings.Contains(err.Error(), "no issues selected") || spy.called {
		t.Fatalf("sandman run --label bug = %v (called=%v, stderr: %q), want no issues selected", err, spy.called, stderr)
	}
}

func TestRun_AQueryThatAsksForClosedWorkItemsIsNotFilteredByImplementedState(t *testing.T) {
	for _, state := range []string{"is:closed", "state:closed"} {
		t.Run(state, func(t *testing.T) {
			gh := newSatisfiedSelectionGitHub()
			gh.merged["main"][41] = 71

			spy, stderr, err := runSelection(t, gh, nil, "--query", state, "41")

			requireSelected(t, spy, stderr, err, 41)
			if got := gh.lookupBases(); len(got) != 0 {
				t.Errorf("Implemented lookups = %v, want none for a selection that asks for closed work items", got)
			}
		})
	}

	// Only an exact token asks for closed work items; a negation or a label that
	// merely contains the text does not.
	for _, query := range []string{"-is:closed", `label:"is:closed"`} {
		t.Run(query+" is still filtered", func(t *testing.T) {
			gh := newSatisfiedSelectionGitHub()
			gh.searchIssuesResult = []github.Issue{{Number: 42, State: "open"}, {Number: 43, State: "open"}}
			// A label query is matched locally against the work items' own labels.
			gh.issues[42].Labels = append(gh.issues[42].Labels, "is:closed")
			gh.issues[43].Labels = append(gh.issues[43].Labels, "is:closed")

			spy, stderr, err := runSelection(t, gh, nil, "--query", query, "42", "43")

			requireSelected(t, spy, stderr, err, 43)
		})
	}
}

func TestRun_ThePickerIsOfferedOnlyWorkItemsThatAreNotImplemented(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	picker := &recordingIssuePicker{}

	spy, stderr, err := runSelection(t, gh, picker)

	requireSelected(t, spy, stderr, err, 43)
	if !slices.Equal(picker.offered, []int{43}) {
		t.Fatalf("picker offered %v, want only #43", picker.offered)
	}
	if strings.Count(stderr, implementedSkipMessage) != 1 {
		t.Errorf("stderr = %q, want the skip message once", stderr)
	}
}

func TestRun_AnImplementedChildIsDroppedFromASpecificationExpansion(t *testing.T) {
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #42\n- #43\n"},
			42: {Number: 42, State: "open", Title: "Implemented child"},
			43: {Number: 43, State: "open", Title: "Todo child"},
		}),
		merged: map[string]map[int]int{"main": {42: 70}},
	}

	spy, stderr, err := runSelection(t, gh, nil, "10")

	requireSelected(t, spy, stderr, err, 10, 43)
	if !slices.Equal(spy.req.Dependencies[10], []int{43}) {
		t.Errorf("Specification #10 gated on %v, want only #43", spy.req.Dependencies[10])
	}
	if strings.Count(stderr, implementedSkipMessage) != 1 {
		t.Errorf("stderr = %q, want the skip message once", stderr)
	}
}

func TestRun_AFailedImplementedLookupAbortsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		extra *github.Issue
	}{
		{name: "explicit numbers", args: []string{"42", "43"}},
		{name: "label", args: []string{"--label", "bug"}},
		{
			name:  "specification expansion",
			args:  []string{"10"},
			extra: &github.Issue{Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #42\n- #43\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := newSatisfiedSelectionGitHub()
			if tc.extra != nil {
				gh.issues[tc.extra.Number] = tc.extra
			}
			gh.lookupErr = errors.New("graphql down")

			spy, stderr, err := runSelection(t, gh, nil, tc.args...)

			if err == nil || !strings.Contains(err.Error(), "graphql down") || spy.called {
				t.Fatalf("sandman run %v = %v (called=%v, stderr: %q), want the lookup failure and no batch", tc.args, err, spy.called, stderr)
			}
		})
	}
}

// A ready continuation is already running work, so it joins the batch whether or
// not its work item is Implemented, and it is never asked about.
func TestRun_AReadyContinuationIsNotFilteredByImplementedState(t *testing.T) {
	f := newCompactFixture(t, nil)
	_, readyRunID := addReadyContinuation(t, f)
	fake := f.deps.GitHubClient.(*fakeGitHubClient)
	fake.issues[44] = &github.Issue{Number: 44, State: "open", Title: "Fresh"}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
			fakeGitHubClient: fake,
			comments:         make(map[int][]github.IssueComment),
			subIssues:        make(map[int][]int),
			mentions:         make(map[int][]github.Issue),
		},
		merged: map[string]map[int]int{"main": {43: 90}},
	}
	f.deps.GitHubClient = gh
	f.deps.ConfigStore = &fakeStore{config: &config.Config{Agent: "opencode", WorktreeDir: f.deps.ConfigStore.(*fakeStore).config.WorktreeDir, ReviewCommand: "/oc review",
		AgentProviders: map[string]config.Agent{"opencode": {Preset: "opencode", Command: "true"}}}}

	// #43 is Implemented, but it is a ready continuation beside the fresh #44.
	out, err := f.run(t, "44")

	if err != nil || !f.spy.called {
		t.Fatalf("err = %v, batch ran = %t\n%s", err, f.spy.called, out)
	}
	if !f.spy.req.ReadyContinuations[43] || f.spy.req.RunIDs[43] != readyRunID || !slices.Contains(f.spy.req.Issues, 43) {
		t.Fatalf("ready #43 was lost or filtered: issues %v\n%s", f.spy.req.Issues, out)
	}
	if !slices.Equal(gh.lookedUp, []int{44}) {
		t.Fatalf("looked up %v, want only the selected #44 and never the ready #43", gh.lookedUp)
	}
}

func TestRun_SelectedReadyContinuationIsNeverLookedUp(t *testing.T) {
	for _, args := range [][]string{{"43"}, {"--label", "bug"}, {"43:"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := newCompactFixture(t, nil)
			_, readyRunID := addReadyContinuation(t, f)
			fake := f.deps.GitHubClient.(*fakeGitHubClient)
			fake.issues[43] = &github.Issue{Number: 43, State: "open", Title: "Ready", Labels: []string{"bug"}}
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
					fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
					subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
				},
				merged: map[string]map[int]int{"main": {43: 90}},
			}
			f.deps.GitHubClient = gh
			out, err := f.run(t, args...)
			if err != nil || !f.spy.called || !f.spy.req.ReadyContinuations[43] || f.spy.req.RunIDs[43] != readyRunID {
				t.Fatalf("err=%v called=%v request=%+v output=%s", err, f.spy.called, f.spy.req, out)
			}
			if slices.Contains(gh.lookedUp, 43) || strings.Contains(out, "Issue #43 is implemented") {
				t.Fatalf("ready #43 looked up or skipped: %v, %s", gh.lookedUp, out)
			}
		})
	}
}

func TestRun_PickerOffersReadyContinuationWithoutLookingItUp(t *testing.T) {
	f := newCompactFixture(t, nil)
	addReadyContinuation(t, f)
	fake := f.deps.GitHubClient.(*fakeGitHubClient)
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
			fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
			subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
		},
		merged: map[string]map[int]int{"main": {43: 90}},
	}
	picker := &recordingIssuePicker{}
	f.deps.GitHubClient = gh
	f.deps.IssuePicker = picker
	f.deps.IsTTY = func() bool { return true }
	out, err := f.run(t)
	if err != nil || !f.spy.req.ReadyContinuations[43] || !slices.Contains(picker.offered, 43) || slices.Contains(gh.lookedUp, 43) {
		t.Fatalf("err=%v picker=%v lookups=%v output=%s", err, picker.offered, gh.lookedUp, out)
	}
}

func TestRun_ReadyContinuationDiscoveredInSpecificationIsNotLookedUp(t *testing.T) {
	f := newCompactFixture(t, nil)
	addReadyContinuation(t, f)
	fake := f.deps.GitHubClient.(*fakeGitHubClient)
	fake.issues[10] = &github.Issue{Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #43\n"}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
			fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
			subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
		},
		merged: map[string]map[int]int{"main": {43: 90}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "10")
	if err != nil || !f.spy.req.ReadyContinuations[43] || !slices.Contains(f.spy.req.Dependencies[10], 43) || slices.Contains(gh.lookedUp, 43) {
		t.Fatalf("err=%v dependencies=%v lookups=%v output=%s", err, f.spy.req.Dependencies, gh.lookedUp, out)
	}
}

func TestRun_QuotedClosedTokenFiltersOpenSearchResults(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	gh.searchIssuesResult = []github.Issue{{Number: 41, State: "closed"}, {Number: 42, State: "open"}, {Number: 43, State: "open"}}
	gh.merged["main"][41] = 71
	spy, stderr, err := runSelection(t, gh, nil, "--query", `label:"QA is:closed follow-up"`)
	requireSelected(t, spy, stderr, err, 43)
	if !slices.Equal(gh.lookedUp, []int{42, 43}) {
		t.Fatalf("looked up %v, want only open results", gh.lookedUp)
	}
}

func TestBuildIssueQuery_QuotedAndNegatedState(t *testing.T) {
	for query, want := range map[string]string{
		`label:"QA is:closed follow-up"`: `label:"QA is:closed follow-up" is:open`,
		`-is:closed`:                     `-is:closed is:open`,
		`is:closed`:                      `is:closed`,
		`state:closed`:                   `state:closed`,
	} {
		if got := buildIssueQuery("", query); got != want {
			t.Errorf("query %q = %q, want %q", query, got, want)
		}
	}
}

func TestRun_EmptySelectedIssuesDoNotBecomePromptOnly(t *testing.T) {
	gh := newSatisfiedSelectionGitHub()
	gh.issues[43].State = "closed"
	spy, stderr, err := runSelection(t, gh, nil, "--label", "bug", "--prompt", "Return only OK.")
	if err == nil || !strings.Contains(err.Error(), "no issues selected") || spy.called {
		t.Fatalf("err=%v called=%v stderr=%s", err, spy.called, stderr)
	}
}

func TestRun_EmptySelectedIssuesWithPromptStillResumesReadyContinuation(t *testing.T) {
	f := newCompactFixture(t, nil)
	addReadyContinuation(t, f)
	fake := f.deps.GitHubClient.(*fakeGitHubClient)
	fake.issues[42].Labels = []string{"bug"}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
			fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
			subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
		},
		merged: map[string]map[int]int{"main": {42: 70, 43: 90}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "--label", "bug", "--prompt", "Return only OK.")
	if err != nil || !f.spy.called || !slices.Equal(f.spy.req.Issues, []int{43}) || !f.spy.req.ReadyContinuations[43] {
		t.Fatalf("err=%v called=%v issues=%v output=%s", err, f.spy.called, f.spy.req.Issues, out)
	}
}

func TestRun_SelectedReadySpecificationExpandsChildren(t *testing.T) {
	f := newCompactFixture(t, nil)
	addReadyContinuation(t, f)
	fake := f.deps.GitHubClient.(*fakeGitHubClient)
	fake.issues[43].Body = "## Children\n\n- #50\n"
	fake.issues[50] = &github.Issue{Number: 50, State: "open", Title: "Child"}
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
			fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
			subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
		},
		merged: map[string]map[int]int{"main": {43: 90}},
	}
	f.deps.GitHubClient = gh
	out, err := f.run(t, "43")
	if err != nil || !f.spy.req.ReadyContinuations[43] || !slices.Contains(f.spy.req.Dependencies[43], 50) || slices.Contains(gh.lookedUp, 43) {
		t.Fatalf("err=%v dependencies=%v lookups=%v output=%s", err, f.spy.req.Dependencies, gh.lookedUp, out)
	}
}

func TestRun_EmptySpecificationAfterPreparationDoesNotLaunchPromptOnly(t *testing.T) {
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10: {Number: 10, State: "closed", Title: "Specification", Body: "## Children\n\n- #42\n"},
			42: {Number: 42, State: "open", Title: "Implemented child"},
		}),
		merged: map[string]map[int]int{"main": {42: 70}},
	}
	spy, stderr, err := runSelection(t, gh, nil, "10", "--query", "is:closed", "--prompt", "Return only OK.")
	if err == nil || !strings.Contains(err.Error(), "no issues selected") || spy.called {
		t.Fatalf("err=%v called=%v stderr=%s", err, spy.called, stderr)
	}
}

func TestBuildIssueQuery_RespectsExplicitClosedState(t *testing.T) {
	if got := buildIssueQuery("", "is:closed"); got != "is:closed" {
		t.Fatalf("query = %q, want is:closed", got)
	}
}

func TestRun_UnrelatedReadyDoesNotOverrideAllSatisfiedSelection(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newCompactFixture(t, nil)
			addReadyContinuation(t, f)
			fake := f.deps.GitHubClient.(*fakeGitHubClient)
			fake.issues[42].State = state
			gh := &implementedPlanningGitHub{
				specDiscoveryGitHubClient: &specDiscoveryGitHubClient{
					fakeGitHubClient: fake, comments: make(map[int][]github.IssueComment),
					subIssues: make(map[int][]int), mentions: make(map[int][]github.Issue),
				},
				merged: map[string]map[int]int{"main": {42: 70}},
			}
			f.deps.GitHubClient = gh
			out, err := f.run(t, "42")
			if !errors.Is(err, batch.ErrAllExplicitClosed) || f.spy.called {
				t.Fatalf("state=%s err=%v called=%v output=%s", state, err, f.spy.called, out)
			}
		})
	}
}

func TestRun_ExplicitlySkippedChildIsNotRejudgedAfterExpansion(t *testing.T) {
	gh := &implementedPlanningGitHub{
		specDiscoveryGitHubClient: newSpecDiscoveryGitHub(map[int]*github.Issue{
			10: {Number: 10, State: "open", Title: "Specification", Body: "## Children\n\n- #42\n- #43\n"},
			42: {Number: 42, State: "open", Title: "Implemented"},
			43: {Number: 43, State: "open", Title: "Child"},
		}),
		merged: map[string]map[int]int{"main": {42: 70}},
	}
	changing := &changingImplementedGitHub{implementedPlanningGitHub: gh}
	spy, stderr, err := runSelection(t, changing, nil, "10", "42")
	requireSelected(t, spy, stderr, err, 10, 43)
	if strings.Count(stderr, implementedSkipMessage) != 1 {
		t.Errorf("skip message count: %s", stderr)
	}
	if count := slices.DeleteFunc(slices.Clone(gh.lookedUp), func(n int) bool { return n != 42 }); len(count) != 1 {
		t.Errorf("#42 lookups = %v, want once", gh.lookedUp)
	}
}

type changingImplementedGitHub struct {
	*implementedPlanningGitHub
	calls int
}

func (c *changingImplementedGitHub) FindImplementingPRs(ctx context.Context, base string, issues []int) (map[int]github.ImplementingPR, error) {
	c.calls++
	found, err := c.implementedPlanningGitHub.FindImplementingPRs(ctx, base, issues)
	if c.calls > 1 {
		delete(found, 42)
	}
	return found, err
}
