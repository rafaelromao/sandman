package github

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// rollupIncident is the sanitized rollup of the incident behind issue #3065:
// a `pr-title` workflow with cancel-in-progress left two CANCELLED `title`
// check runs next to two SUCCESS ones, while every `ci` job passed. The
// entries are deliberately not in chronological order.
const rollupIncident = `[
  {"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T21:06:44Z","detailsUrl":"https://github.com/o/r/actions/runs/102/job/12"},
  {"__typename":"CheckRun","workflowName":"ci","name":"build","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T21:01:42Z","detailsUrl":"https://github.com/o/r/actions/runs/100/job/10"},
  {"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-12-06T20:55:09Z","detailsUrl":"https://github.com/o/r/actions/runs/98/job/8"},
  {"__typename":"CheckRun","workflowName":"ci","name":"test","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T21:01:42Z","detailsUrl":"https://github.com/o/r/actions/runs/100/job/9"},
  {"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-12-06T21:01:42Z","detailsUrl":"https://github.com/o/r/actions/runs/101/job/11"},
  {"__typename":"CheckRun","workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T20:50:31Z","detailsUrl":"https://github.com/o/r/actions/runs/97/job/7"}
]`

// findPRWithRollup returns the PR that FindPRByBranch builds from a `gh pr
// list` payload carrying the given statusCheckRollup.
func findPRWithRollup(t *testing.T, rollup string) *PR {
	t.Helper()
	runner := &fakeRunner{responses: []fakeResponse{{output: `[{"number":42,"state":"open","headRefName":"rollup-branch","headRefOid":"head","statusCheckRollup":` + rollup + `}]`}}}
	client := &CLIClient{runner: runner}
	pr, err := client.FindPRByBranch(context.Background(), "rollup-branch")
	if err != nil || pr == nil {
		t.Fatalf("FindPRByBranch() = (%+v, %v)", pr, err)
	}
	return pr
}

func TestFindPRByBranch_RollupIgnoresCheckRunsSupersededByLaterRun(t *testing.T) {
	pr := findPRWithRollup(t, rollupIncident)

	if pr.StatusCheckRollup != "success" {
		t.Fatalf("StatusCheckRollup = %q, want success: the cancelled title runs were superseded", pr.StatusCheckRollup)
	}
	if pr.CIFailedWorkflow != nil || pr.CIMultipleFailedWorkflows {
		t.Fatalf("superseded cancellations reported as failing workflow: %+v multiple=%t", pr.CIFailedWorkflow, pr.CIMultipleFailedWorkflows)
	}
	if pr.CIActiveFailedWorkflowRunID != "" {
		t.Fatalf("CIActiveFailedWorkflowRunID = %q, want none", pr.CIActiveFailedWorkflowRunID)
	}
	if pr.CIHasActiveChecks || len(pr.CIActiveWorkflowChecks) != 0 {
		t.Fatalf("no check is active: has=%t checks=%+v", pr.CIHasActiveChecks, pr.CIActiveWorkflowChecks)
	}
}

// zeroStart is what GitHub reports for a check run that has not started.
const zeroStart = "0001-01-01T00:00:00Z"

// checkRun renders one CheckRun rollup entry. Empty fields are omitted, as gh
// omits what it does not know.
func checkRun(workflow, name, status, conclusion, startedAt, detailsURL string) string {
	fields := map[string]string{
		"__typename": "CheckRun", "workflowName": workflow, "name": name,
		"status": status, "conclusion": conclusion, "startedAt": startedAt, "detailsUrl": detailsURL,
	}
	for key, value := range fields {
		if value == "" {
			delete(fields, key)
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(out)
}

func rollupOf(entries ...string) string { return "[" + strings.Join(entries, ",") + "]" }

func job(repository string, run, jobID int) string {
	return "https://github.com/" + repository + "/actions/runs/" + strconv.Itoa(run) + "/job/" + strconv.Itoa(jobID)
}

// TestFindPRByBranch_RollupSupersession drives every interpretation of the
// rollup (state, failing workflow, active checks) through FindPRByBranch.
func TestFindPRByBranch_RollupSupersession(t *testing.T) {
	const external1, external2 = "https://ci.example.com/builds/1", "https://ci.example.com/builds/2"
	for _, test := range []struct {
		name          string
		rollup        string
		wantRollup    string
		wantFailedRun string
		wantActive    []string
	}{
		{
			name: "start time decides when no job ids can be compared",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", external1),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", external2),
			),
			wantRollup: "success",
		},
		{
			name: "job link with a query still yields its job id",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)+"?pr=7"),
				checkRun("pr-title", "title", "QUEUED", "", zeroStart, job("o/r", 102, 12)+"?pr=7"),
			),
			wantRollup: "pending",
			wantActive: []string{"title"},
		},
		{
			// B is newer than A by job id, C is newer than B by start time and
			// A is newer than C by start time: no entry is the latest, so
			// nothing may be dropped and the cancellation still counts.
			name: "inconsistent evidence keeps every entry",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:30:00Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:00:00Z", job("o/r", 102, 21)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:15:00Z", external1),
			),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "a later cancellation supersedes an earlier success",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
			),
			wantRollup:    "failure",
			wantFailedRun: "102",
		},
		{
			name: "a later failure supersedes an earlier cancellation",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "FAILURE", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
			),
			wantRollup:    "failure",
			wantFailedRun: "102",
		},
		{
			name:          "a cancellation with no later run stays a failure",
			rollup:        rollupOf(checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11))),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "a later queued run that has not started supersedes a cancellation",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "QUEUED", "", zeroStart, job("o/r", 102, 12)),
			),
			wantRollup: "pending",
			wantActive: []string{"title"},
		},
		{
			name: "a later in-progress run supersedes a cancellation",
			rollup: rollupOf(
				checkRun("pr-title", "title", "IN_PROGRESS", "", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
			),
			wantRollup: "pending",
			wantActive: []string{"title"},
		},
		{
			name: "a still-running earlier run is never superseded",
			rollup: rollupOf(
				checkRun("pr-title", "title", "IN_PROGRESS", "", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
			),
			wantRollup: "pending",
			wantActive: []string{"title"},
		},
		{
			name: "the same check name in two workflows is not collapsed",
			rollup: rollupOf(
				checkRun("ci", "lint", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 100, 11)),
				checkRun("docs", "lint", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("o/r", 200, 12)),
			),
			wantRollup:    "failure",
			wantFailedRun: "100",
		},
		{
			name: "job ids of different repositories are not compared",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "", job("other/fork", 102, 12)),
			),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "start times decide across different repositories",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("other/fork", 102, 12)),
			),
			wantRollup: "success",
		},
		{
			name: "repositories are compared without regard to case",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "", job("O/R", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "", job("o/r", 102, 12)),
			),
			wantRollup: "success",
		},
		{
			name: "missing timestamps and links keep both entries",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "", ""),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "", ""),
			),
			wantRollup: "failure",
		},
		{
			name: "zero start times prove nothing",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", zeroStart, external1),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", zeroStart, external2),
			),
			wantRollup: "failure",
		},
		{
			// A run cancelled before it started carries the zero time, which
			// must not count as an earlier real start.
			name: "a zero start time is not older than a real one",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", zeroStart, external1),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", external2),
			),
			wantRollup: "failure",
		},
		{
			name: "a start time on only one entry proves nothing",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", external1),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "", external2),
			),
			wantRollup: "failure",
		},
		{
			name: "job id order takes precedence over an older start time",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:00:00Z", job("o/r", 102, 12)),
			),
			wantRollup:    "failure",
			wantFailedRun: "102",
		},
		{
			name: "job id order takes precedence over a newer start time",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:30:00Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:00:00Z", job("o/r", 102, 12)),
			),
			wantRollup: "success",
		},
		{
			name: "equal job ids do not fall back to start times",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:00:00Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:30:00Z", job("o/r", 101, 11)),
			),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "a rerun job of the same workflow run supersedes the first attempt",
			rollup: rollupOf(
				checkRun("pr-title", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("o/r", 101, 14)),
			),
			wantRollup: "success",
		},
		{
			name: "entries without a name are never collapsed",
			rollup: rollupOf(
				checkRun("pr-title", "", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("pr-title", "", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
			),
			wantRollup: "failure",
		},
		{
			name: "entries without a workflow are never collapsed",
			rollup: rollupOf(
				checkRun("", "title", "COMPLETED", "CANCELLED", "2026-12-06T21:01:42Z", job("o/r", 101, 11)),
				checkRun("", "title", "COMPLETED", "SUCCESS", "2026-12-06T21:06:44Z", job("o/r", 102, 12)),
			),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "only check runs are collapsed",
			rollup: rollupOf(
				`{"workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"CANCELLED","detailsUrl":"`+job("o/r", 101, 11)+`"}`,
				`{"workflowName":"pr-title","name":"title","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"`+job("o/r", 102, 12)+`"}`,
			),
			wantRollup:    "failure",
			wantFailedRun: "101",
		},
		{
			name: "status contexts are never collapsed",
			rollup: rollupOf(
				`{"__typename":"StatusContext","context":"legacy-ci","state":"FAILURE","startedAt":"2026-12-06T21:01:42Z"}`,
				`{"__typename":"StatusContext","context":"legacy-ci","state":"SUCCESS","startedAt":"2026-12-06T21:06:44Z"}`,
			),
			wantRollup: "failure",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr := findPRWithRollup(t, test.rollup)
			if pr.StatusCheckRollup != test.wantRollup {
				t.Fatalf("StatusCheckRollup = %q, want %q", pr.StatusCheckRollup, test.wantRollup)
			}
			gotFailedRun := ""
			if pr.CIFailedWorkflow != nil {
				gotFailedRun = pr.CIFailedWorkflow.RunID
			}
			if gotFailedRun != test.wantFailedRun {
				t.Fatalf("failing workflow run = %q, want %q", gotFailedRun, test.wantFailedRun)
			}
			var gotActive []string
			for _, check := range pr.CIActiveWorkflowChecks {
				gotActive = append(gotActive, check.Name)
			}
			if !reflect.DeepEqual(gotActive, test.wantActive) {
				t.Fatalf("active checks = %v, want %v", gotActive, test.wantActive)
			}
			if pr.CIHasActiveChecks != (len(test.wantActive) > 0) {
				t.Fatalf("CIHasActiveChecks = %t, want %t", pr.CIHasActiveChecks, len(test.wantActive) > 0)
			}
		})
	}
}

// TestCIExecutionIDFromJSON_HashesSupersededChecksToo is a characterization
// test: the execution identity covers every link in the rollup, including the
// superseded runs, so reducing the rollup to its latest checks must not renew
// an in-flight CI wait. The expected value is the SHA-256 of the six sorted,
// NUL-joined links of rollupIncident, computed independently of the code.
func TestCIExecutionIDFromJSON_HashesSupersededChecksToo(t *testing.T) {
	const want = "checks:195d8462bd3d5ede691a780296eb8c66f32b4d61b4f515f83ca69938493300e8"
	if got := ciExecutionIDFromJSON([]byte(rollupIncident)); got != want {
		t.Fatalf("ciExecutionIDFromJSON() = %q, want %q", got, want)
	}
	if pr := findPRWithRollup(t, rollupIncident); pr.CIExecutionID != want {
		t.Fatalf("PR.CIExecutionID = %q, want %q", pr.CIExecutionID, want)
	}
}
