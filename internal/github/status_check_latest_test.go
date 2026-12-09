package github

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

const zeroStartedAt = "0001-01-01T00:00:00Z"

// rollupCheck renders one CheckRun the way `gh pr list --json statusCheckRollup`
// does. An empty job leaves the details URL off.
func rollupCheck(workflow, name, status, conclusion, startedAt string, run, job int) string {
	url := ""
	if job > 0 {
		url = fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", run, job)
	}
	return fmt.Sprintf(
		`{"__typename":"CheckRun","workflowName":%q,"name":%q,"status":%q,"conclusion":%q,"startedAt":%q,"detailsUrl":%q}`,
		workflow, name, status, conclusion, startedAt, url,
	)
}

func rollupJSON(checks ...string) json.RawMessage {
	raw := "["
	for i, check := range checks {
		if i > 0 {
			raw += ","
		}
		raw += check
	}
	return json.RawMessage(raw + "]")
}

// supersededTitleRollup is the shape that failed a batch of managed Runs: green
// CI jobs, plus a pr-title workflow that re-ran on each PR edit and left its
// cancelled attempts in the rollup. GitHub lists the entries out of order.
func supersededTitleRollup() json.RawMessage {
	return rollupJSON(
		rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 101, 11),
		rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-07T11:17:48Z", 301, 31),
		rollupCheck("ci", "build", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 10),
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", 102, 12),
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-07T11:18:09Z", 302, 32),
		rollupCheck("ci", "test", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 13),
		rollupCheck("ci", "e2e", "COMPLETED", "SKIPPED", "2026-12-06T21:01:42Z", 100, 14),
	)
}

func TestRollupStateFromJSON_SupersededChecks(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		want string
	}{
		{
			name: "cancelled attempts followed by a passing run of the same check",
			raw:  supersededTitleRollup(),
			want: "success",
		},
		{
			name: "earlier failure followed by a passing rerun",
			raw: rollupJSON(
				rollupCheck("ci", "test", "COMPLETED", "FAILURE", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("ci", "test", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", 200, 20),
			),
			want: "success",
		},
		{
			name: "passing run followed by a later cancellation",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:30:00Z", 200, 20),
			),
			want: "failure",
		},
		{
			name: "cancellation with no later run of its check",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("ci", "build", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 11),
			),
			want: "failure",
		},
		{
			name: "cancellation followed by a queued replacement that has not started",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("pr-title", "title", "QUEUED", "", zeroStartedAt, 200, 20),
			),
			want: "pending",
		},
		{
			name: "cancellation followed by a failing replacement",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("pr-title", "title", "COMPLETED", "FAILURE", "2026-12-06T21:30:00Z", 200, 20),
			),
			want: "failure",
		},
		{
			name: "same check name in another workflow is not a replacement",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("release", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", 200, 20),
			),
			want: "failure",
		},
		{
			name: "a still-running earlier entry is never superseded",
			raw: rollupJSON(
				rollupCheck("ci", "test", "IN_PROGRESS", "", "2026-12-06T21:01:42Z", 100, 10),
				rollupCheck("ci", "test", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", 200, 20),
			),
			want: "pending",
		},
		{
			name: "order unproven without links or start times keeps both",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", zeroStartedAt, 0, 0),
				rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", zeroStartedAt, 0, 0),
			),
			want: "failure",
		},
		{
			name: "start times decide when entries have no job links",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", 0, 0),
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 0, 0),
			),
			want: "success",
		},
		{
			name: "job ids decide before start times",
			raw: rollupJSON(
				rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T22:00:00Z", 100, 10),
				rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:00:00Z", 200, 20),
			),
			want: "success",
		},
		{
			name: "entries from different repositories are not compared by job id",
			raw: json.RawMessage(`[` +
				`{"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"CANCELLED","detailsUrl":"https://github.com/o/r/actions/runs/1/job/10"},` +
				`{"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/x/y/actions/runs/2/job/20"}]`),
			want: "failure",
		},
		{
			name: "legacy status contexts are never collapsed",
			raw:  json.RawMessage(`[{"__typename":"StatusContext","context":"legacy-ci","state":"FAILURE"},{"__typename":"StatusContext","context":"legacy-ci","state":"SUCCESS"}]`),
			want: "failure",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := rollupStateFromJSON(test.raw); got != test.want {
				t.Fatalf("rollupStateFromJSON() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLatestStatusChecks_KeepsEveryEntryWhenNothingIsSuperseded(t *testing.T) {
	var checks []statusCheckRun
	raw := rollupJSON(
		rollupCheck("ci", "build", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 10),
		rollupCheck("ci", "test", "COMPLETED", "FAILURE", "2026-12-06T21:01:42Z", 100, 11),
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 101, 12),
	)
	if err := json.Unmarshal(raw, &checks); err != nil {
		t.Fatal(err)
	}
	if got := latestStatusChecks(checks); !reflect.DeepEqual(got, checks) {
		t.Fatalf("latestStatusChecks() = %+v, want the input unchanged", got)
	}
}

// contradictoryTitleChecks is a group whose pairwise order is a cycle: B is
// newer than A by job id (same repository), C is newer than B by start time
// (different repository, so no job-id comparison), and A is newer than C by
// start time. No entry can be called the latest.
func contradictoryTitleChecks() []string {
	return []string{
		rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T23:00:00Z", 100, 10),
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:00:00Z", 200, 20),
		`{"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T22:00:00Z","detailsUrl":"https://github.com/x/y/actions/runs/300/job/30"}`,
	}
}

func TestLatestStatusChecks_ContradictoryOrderKeepsTheWholeGroup(t *testing.T) {
	trio := contradictoryTitleChecks()
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		raw := rollupJSON(trio[order[0]], trio[order[1]], trio[order[2]])
		var checks []statusCheckRun
		if err := json.Unmarshal(raw, &checks); err != nil {
			t.Fatal(err)
		}
		if got := latestStatusChecks(checks); len(got) != 3 {
			t.Fatalf("order %v: latestStatusChecks() kept %d of 3 entries, want all: the order contradicts itself", order, len(got))
		}
		if got := rollupStateFromJSON(raw); got != "failure" {
			t.Fatalf("order %v: rollupStateFromJSON() = %q, want failure: the cancelled entry may be the latest", order, got)
		}
	}
}

func TestLatestStatusChecks_ContradictoryOrderDoesNotSpreadToOtherChecks(t *testing.T) {
	trio := contradictoryTitleChecks()
	raw := rollupJSON(
		trio[0], trio[1], trio[2],
		rollupCheck("ci", "test", "COMPLETED", "FAILURE", "2026-12-06T21:01:42Z", 400, 40),
		rollupCheck("ci", "test", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", 500, 50),
	)
	var checks []statusCheckRun
	if err := json.Unmarshal(raw, &checks); err != nil {
		t.Fatal(err)
	}
	got := latestStatusChecks(checks)
	if len(got) != 4 {
		t.Fatalf("latestStatusChecks() kept %d entries, want the 3 contradictory titles and the latest ci test", len(got))
	}
	for _, check := range got {
		if check.Name == "test" && check.Conclusion != "SUCCESS" {
			t.Fatalf("ci test kept %q, want only its later SUCCESS", check.Conclusion)
		}
	}
}

func TestLatestStatusChecks_NeverDropsEveryEntryOfACheck(t *testing.T) {
	trio := contradictoryTitleChecks()
	raw := rollupJSON(trio[0], trio[1], trio[2])
	var checks []statusCheckRun
	if err := json.Unmarshal(raw, &checks); err != nil {
		t.Fatal(err)
	}
	if got := latestStatusChecks(checks); len(got) == 0 {
		t.Fatal("latestStatusChecks() dropped every entry, so an empty rollup would read as success")
	}
}

func TestLatestStatusChecks_ConsumersIgnoreSupersededEntries(t *testing.T) {
	raw := supersededTitleRollup()
	if workflow, active, ambiguous := ciFailedWorkflowFromJSON(raw); workflow != nil || active || ambiguous {
		t.Fatalf("ciFailedWorkflowFromJSON() = (%+v, %t, %t), want no failing workflow", workflow, active, ambiguous)
	}
	if ciHasActiveChecksFromJSON(raw) {
		t.Fatal("ciHasActiveChecksFromJSON() = true, want no active checks")
	}
	if active := ciActiveWorkflowChecksFromJSON(raw); len(active) != 0 {
		t.Fatalf("ciActiveWorkflowChecksFromJSON() = %+v, want none", active)
	}
}

func TestLatestStatusChecks_StaleCancellationDoesNotHideTheLiveReplacement(t *testing.T) {
	raw := rollupJSON(
		rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 101, 11),
		rollupCheck("pr-title", "title", "QUEUED", "", zeroStartedAt, 102, 12),
		rollupCheck("ci", "build", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", 100, 10),
	)
	if got := rollupStateFromJSON(raw); got != "pending" {
		t.Fatalf("rollupStateFromJSON() = %q, want pending", got)
	}
	if !ciHasActiveChecksFromJSON(raw) {
		t.Fatal("ciHasActiveChecksFromJSON() = false, want the queued replacement")
	}
	want := []CIWorkflowCheck{{
		Name: "title", DetailsURL: "https://github.com/o/r/actions/runs/102/job/12", Repository: "o/r", RunID: 102,
	}}
	if got := ciActiveWorkflowChecksFromJSON(raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("ciActiveWorkflowChecksFromJSON() = %+v, want %+v", got, want)
	}
	if workflow, _, _ := ciFailedWorkflowFromJSON(raw); workflow != nil {
		t.Fatalf("ciFailedWorkflowFromJSON() = %+v, want the superseded cancellation ignored", workflow)
	}
}

func TestLatestStatusChecks_StillReportsAnIndependentFailure(t *testing.T) {
	raw := rollupJSON(
		rollupCheck("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", 101, 11),
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", 102, 12),
		rollupCheck("ci", "test", "COMPLETED", "FAILURE", "2026-12-06T21:01:42Z", 100, 10),
	)
	if got := rollupStateFromJSON(raw); got != "failure" {
		t.Fatalf("rollupStateFromJSON() = %q, want failure", got)
	}
	workflow, _, ambiguous := ciFailedWorkflowFromJSON(raw)
	if ambiguous || workflow == nil || workflow.RunID != "100" ||
		len(workflow.FailedChecks) != 1 || workflow.FailedChecks[0].Name != "test" {
		t.Fatalf("ciFailedWorkflowFromJSON() = (%+v, ambiguous=%t), want the ci test failure alone", workflow, ambiguous)
	}
}

func TestCLIClient_FindPRByBranch_IgnoresSupersededCancelledChecks(t *testing.T) {
	output := fmt.Sprintf(
		`[{"number":243,"state":"open","headRefName":"branch","headRefOid":"head","statusCheckRollup":%s}]`,
		supersededTitleRollup(),
	)
	pr, err := (&CLIClient{runner: &fakeRunner{responses: []fakeResponse{{output: output}}}}).
		FindPRByBranch(t.Context(), "branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	if pr.StatusCheckRollup != "success" {
		t.Fatalf("StatusCheckRollup = %q, want success: a superseded cancellation is not a failure", pr.StatusCheckRollup)
	}
	if pr.CIHasActiveChecks || pr.CIActiveFailedWorkflowRunID != "" || len(pr.CIActiveWorkflowChecks) != 0 {
		t.Fatalf("CI fields = (active=%t, failed run=%q, checks=%+v), want none",
			pr.CIHasActiveChecks, pr.CIActiveFailedWorkflowRunID, pr.CIActiveWorkflowChecks)
	}
}

// A later entry outside a cycle cannot make the contradictory evidence safe
// to discard. The entire group must stay visible to all rollup consumers.
func TestLatestStatusChecks_ContradictoryOrderWithNewerSibling(t *testing.T) {
	trio := contradictoryTitleChecks()
	raw := rollupJSON(
		trio[0], trio[1], trio[2],
		rollupCheck("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-07T00:00:00Z", 400, 40),
	)
	var checks []statusCheckRun
	if err := json.Unmarshal(raw, &checks); err != nil {
		t.Fatal(err)
	}
	if got := latestStatusChecks(checks); !reflect.DeepEqual(got, checks) {
		t.Fatalf("latestStatusChecks() = %+v, want all entries in the contradictory group", got)
	}
	if got := rollupStateFromJSON(raw); got != "failure" {
		t.Fatalf("rollupStateFromJSON() = %q, want failure", got)
	}
}
