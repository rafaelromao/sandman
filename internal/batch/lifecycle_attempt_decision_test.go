package batch

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

// The attempt decision is a pure function of what one observation gathered:
// it receives no context, client, event log, worktree or clock, so it cannot
// read or write anything outside its snapshot.
func TestDecideLifecycleForAttempt_ReadsOnlyItsSnapshot(t *testing.T) {
	decide := reflect.TypeOf(decideLifecycleForAttempt)
	if decide.NumIn() != 1 || decide.In(0) != reflect.TypeOf(lifecycleAttemptSnapshot{}) ||
		decide.NumOut() != 1 || decide.Out(0) != reflect.TypeOf(lifecycleVerdict{}) {
		t.Fatalf("decideLifecycleForAttempt is %s, want func(lifecycleAttemptSnapshot) lifecycleVerdict", decide)
	}
	errorType := reflect.TypeOf((*error)(nil)).Elem()
	seen := map[reflect.Type]bool{}
	var walk func(path string, typ reflect.Type)
	walk = func(path string, typ reflect.Type) {
		if seen[typ] {
			return
		}
		seen[typ] = true
		switch typ.Kind() {
		case reflect.Func, reflect.Chan, reflect.UnsafePointer:
			t.Errorf("%s is a %s: the decision could run code or block outside its snapshot", path, typ)
		case reflect.Interface:
			// Plain values (any) and errors carry data. Any other interface,
			// such as a context, a GitHub client, an event log or a writer,
			// would let the decision perform I/O.
			if typ != errorType && typ.NumMethod() != 0 {
				t.Errorf("%s is %s: the decision could perform I/O through it", path, typ)
			}
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(path, typ.Elem())
		case reflect.Map:
			walk(path+"[key]", typ.Key())
			walk(path+"[value]", typ.Elem())
		case reflect.Struct:
			for i := range typ.NumField() {
				field := typ.Field(i)
				walk(path+"."+field.Name, field.Type)
			}
		}
	}
	walk("snapshot", decide.In(0))
}

func attemptDecisionPR() *github.PR {
	return &github.PR{
		Number: continuityPR, State: "open", HeadRefName: continuityBranch, HeadRefOid: "head-1",
		BaseRefName: "main", StatusCheckRollup: "SUCCESS", MergeStateStatus: "CLEAN",
	}
}

// Deciding a snapshot twice returns the same verdict and leaves the gathered
// evidence as it was, including the paths that write into evidence maps.
func TestDecideLifecycleForAttempt_LeavesItsSnapshotUnchanged(t *testing.T) {
	feedback := map[string]any{
		"reason":      "REVIEW_CHANGES_REQUESTED",
		"next_action": actionableFeedbackNextAction,
	}
	for name, snapshot := range map[string]lifecycleAttemptSnapshot{
		"actionable feedback relaunch": {
			stage: attemptObserved, branch: continuityBranch, attemptStatus: "success",
			pr: attemptDecisionPR(), headSHA: "head-1", worktreeHeadSHA: "head-1",
			evidence:          retainedReviewEvidence{present: true, actionable: true, payload: feedback},
			reviewDiagnostics: map[string]any{"review_diagnostic": map[string]any{"status": "invalid"}},
		},
		"lookup failure drops a superseded CI wait": {
			stage: attemptLookupFailed, branch: continuityBranch, attemptStatus: "success",
			prior:                    map[string]any{"ci_wait": map[string]any{"head_sha": "head-1"}},
			priorEstablished:         true,
			managedCIIdentityChanged: true,
		},
		"inconclusive replacement CI": {
			stage: attemptCIEvidenceInconclusive, branch: continuityBranch,
			lookupError:   "replacement-outcome-not-reflected-in-current-rollup",
			ciUnavailable: map[string]any{"ci_wait": map[string]any{"head_sha": "head-1"}},
		},
		"pending delegated review with diagnostics": {
			stage: attemptObserved, branch: continuityBranch, attemptStatus: "success",
			pr: attemptDecisionPR(), headSHA: "head-1", worktreeHeadSHA: "head-1", reviewCommand: "/review",
			evidence: retainedReviewEvidence{present: true, requestActive: true, payload: map[string]any{
				"review_request": map[string]any{"trigger_id": "trigger-1", "head_sha": "head-1"},
			}},
			reviewDiagnostics: map[string]any{
				"review_request":    map[string]any{"classification": map[string]any{"outcome": "pending"}},
				"review_diagnostic": map[string]any{"status": "valid"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := attemptSnapshotMaps(t, snapshot)
			first := decideLifecycleForAttempt(snapshot)
			second := decideLifecycleForAttempt(snapshot)
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("the same snapshot decided twice differs:\nfirst:  %+v\nsecond: %+v", first, second)
			}
			if after := attemptSnapshotMaps(t, snapshot); after != before {
				t.Fatalf("decision wrote into its snapshot:\nbefore: %s\nafter:  %s", before, after)
			}
			if first.Action == lifecycleNone {
				t.Fatalf("snapshot selected no action: %+v", first)
			}
		})
	}
}

func attemptSnapshotMaps(t *testing.T, snapshot lifecycleAttemptSnapshot) string {
	t.Helper()
	data, err := json.Marshal([]map[string]any{
		snapshot.evidence.payload, snapshot.reviewDiagnostics, snapshot.prior, snapshot.ciUnavailable,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Wherever gathering stops reading, the decision renders the verdict the
// observation selects at that point.
func TestDecideLifecycleForAttempt_RendersEveryGatheringStop(t *testing.T) {
	missingPR := lifecycleAttemptSnapshot{stage: attemptNoPullRequest, branch: continuityBranch, attemptStatus: "success", issueState: "open"}
	lookupFailed := lifecycleAttemptSnapshot{
		stage: attemptLookupFailed, branch: continuityBranch, attemptStatus: "success",
		prior: map[string]any{
			"ci_wait":        map[string]any{"head_sha": "head-1"},
			"review_request": map[string]any{"trigger_id": "trigger-1"},
		},
		priorEstablished: true,
	}
	shortageErr := errors.New("event log unreadable")

	type stopCase struct {
		name     string
		snapshot lifecycleAttemptSnapshot
		check    func(t *testing.T, got lifecycleVerdict)
	}
	cases := []stopCase{
		{"not observed selects no action", lifecycleAttemptSnapshot{stage: attemptNotObserved}, wantNoLifecycleAction},
		{"cancellation aborts", lifecycleAttemptSnapshot{stage: attemptCancelled}, wantLifecycleAction(lifecycleAborted)},
		{"already resolved without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.alreadyResolved = true }), wantNoLifecycleAction},
		{"failed attempt without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.attemptStatus = "failure" }), wantNoLifecycleAction},
		{"closed issue without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.issueState = "CLOSED" }), wantNoLifecycleAction},
		{"cancelled without a pull request aborts", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.cancelled = true }), wantLifecycleAction(lifecycleAborted)},
		// Cancellation is consulted only after the three no-action checks.
		{"cancelled and already resolved without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.cancelled, s.alreadyResolved = true, true }), wantNoLifecycleAction},
		{"cancelled after a failed attempt without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.cancelled, s.attemptStatus = true, "failure" }), wantNoLifecycleAction},
		{"cancelled on a closed issue without a pull request selects no action", withAttempt(missingPR, func(s *lifecycleAttemptSnapshot) { s.cancelled, s.issueState = true, "closed" }), wantNoLifecycleAction},
		{"open issue without a pull request resumes publication", missingPR, func(t *testing.T, got lifecycleVerdict) {
			wantLifecycleAction(lifecycleResume)(t, got)
			want := map[string]any{"reason": string(missingPRReason), "next_action": missingPRNextAction, "branch": continuityBranch, "gate": string(gateOwnedWorkRequired)}
			if !reflect.DeepEqual(got.Evidence, want) {
				t.Fatalf("missing pull request evidence = %v, want %v", got.Evidence, want)
			}
		}},
		{"quota owns a failed attempt with no established operation", lifecycleAttemptSnapshot{
			stage: attemptLookupFailed, attemptStatus: "failure", usageLimitReached: true, prior: map[string]any{},
		}, wantNoLifecycleAction},
		{"lookup failure waits for GitHub with the established operation", lookupFailed, func(t *testing.T, got lifecycleVerdict) {
			wantGitHubRecovery(t, got, "lookup-failed")
			if got.Evidence["ci_wait"] == nil || got.Evidence["review_request"] == nil {
				t.Fatalf("established operation was not retained: %v", got.Evidence)
			}
		}},
		{"a changed managed CI identity drops the retained CI wait", withAttempt(lookupFailed, func(s *lifecycleAttemptSnapshot) { s.managedCIIdentityChanged = true }), func(t *testing.T, got lifecycleVerdict) {
			wantGitHubRecovery(t, got, "lookup-failed")
			if _, ok := got.Evidence["ci_wait"]; ok || got.Evidence["review_request"] == nil {
				t.Fatalf("superseded CI wait kept or review request lost: %v", got.Evidence)
			}
		}},
		{"refresh failure names the refresh", withAttempt(lookupFailed, func(s *lifecycleAttemptSnapshot) { s.refreshUnavailable, s.lookupError = true, blindReviewLookupError }), func(t *testing.T, got lifecycleVerdict) {
			wantGitHubRecovery(t, got, "refresh-failed")
		}},
		{"a named failed read keeps its name", withAttempt(lookupFailed, func(s *lifecycleAttemptSnapshot) { s.lookupError = reviewAuthorLookupError }), func(t *testing.T, got lifecycleVerdict) {
			wantGitHubRecovery(t, got, reviewAuthorLookupError)
		}},
		{"verified completion finishes", lifecycleAttemptSnapshot{
			stage: attemptCompleted, completion: lifecycleDecision{action: lifecycleSuccess, gate: lifecycleGateResolved, handled: true},
		}, func(t *testing.T, got lifecycleVerdict) {
			wantLifecycleAction(lifecycleSuccess)(t, got)
			if got.Kind != lifecycleVerdictCompletion {
				t.Fatalf("completion kind = %v, want completion", got.Kind)
			}
		}},
		{"unreadable CI wait state resumes repair", lifecycleAttemptSnapshot{stage: attemptCIWaitStateError}, func(t *testing.T, got lifecycleVerdict) {
			wantLifecycleAction(lifecycleResume)(t, got)
			if got.Evidence["gate"] != string(gateCIWaitTimeout) || got.Evidence["reason"] != "CI_WAIT_STATE_ERROR" {
				t.Fatalf("CI wait state error evidence = %v", got.Evidence)
			}
		}},
		{"unreadable shortage history applies its row", lifecycleAttemptSnapshot{
			stage: attemptShortageHistoryUnavailable, branch: continuityBranch, shortageErr: shortageErr,
		}, func(t *testing.T, got lifecycleVerdict) {
			want := ciShortageUnavailable(continuityOutcomes, continuityBranch, shortageErr)
			if !reflect.DeepEqual(got, want) || got.Evidence["reason"] != string(ciRecoveryStateUnavailableReason) {
				t.Fatalf("shortage history verdict = %+v, want %+v", got, want)
			}
		}},
	}
	for _, lookupError := range []string{
		"contradictory-managed-ci-replacement-outcome",
		"current-replacement-source-failure-unclassified",
		"replacement-outcome-not-reflected-in-current-rollup",
	} {
		cases = append(cases, stopCase{"inconclusive replacement CI waits for GitHub: " + lookupError, lifecycleAttemptSnapshot{
			stage: attemptCIEvidenceInconclusive, lookupError: lookupError,
			ciUnavailable: map[string]any{"ci_wait": map[string]any{"head_sha": "head-1"}},
		}, func(t *testing.T, got lifecycleVerdict) {
			wantGitHubRecovery(t, got, lookupError)
			if got.Evidence["ci_wait"] == nil {
				t.Fatalf("retained CI wait lost: %v", got.Evidence)
			}
		}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, decideLifecycleForAttempt(tc.snapshot))
		})
	}
}

func withAttempt(snapshot lifecycleAttemptSnapshot, change func(*lifecycleAttemptSnapshot)) lifecycleAttemptSnapshot {
	change(&snapshot)
	return snapshot
}

func wantNoLifecycleAction(t *testing.T, got lifecycleVerdict) {
	t.Helper()
	if got.Action != lifecycleNone || got.Evidence != nil {
		t.Fatalf("got %+v, want no lifecycle action", got)
	}
}

func wantLifecycleAction(action lifecycleAction) func(*testing.T, lifecycleVerdict) {
	return func(t *testing.T, got lifecycleVerdict) {
		t.Helper()
		if got.Action != action {
			t.Fatalf("action = %v, want %v (%+v)", got.Action, action, got)
		}
	}
}

func wantGitHubRecovery(t *testing.T, got lifecycleVerdict, lookupError string) {
	t.Helper()
	if got.Action != lifecycleAwait || got.Kind != lifecycleVerdictGitHubUnavailable || got.Evidence["lookup_error"] != lookupError {
		t.Fatalf("got %+v, want a GitHub recovery wait naming %q", got, lookupError)
	}
}
