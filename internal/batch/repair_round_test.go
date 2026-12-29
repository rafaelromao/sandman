package batch

import (
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
)

// The in-session relaunch allowance is per repair round (head and review
// request). A request appearing or vanishing on the same head is the same
// round, so it must not grant a fresh allowance (#3051); a different request
// or a new head still starts a new one.

func triggerEvidence(gate, reason, trigger string) map[string]any {
	evidence := map[string]any{"gate": gate, "reason": reason, "head_sha": "head-1"}
	if trigger != "" {
		evidence["review_request"] = map[string]any{"trigger_id": trigger}
	}
	return evidence
}

// relaunches feeds each observation to the continuity decision in order and
// reports which ones relaunched the implementor.
func relaunches(t *testing.T, gate, reason string, triggers ...string) []bool {
	t.Helper()
	s := &runSession{deps: runDeps{eventLog: &spyEventLog{}}, decisionPRHead: "head-1"}
	got := make([]bool, 0, len(triggers))
	for _, trigger := range triggers {
		evidence := triggerEvidence(gate, reason, trigger)
		verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: evidence})
		resumed := verdict.Action == lifecycleResume
		if resumed {
			s.recordResume(evidence, false)
		}
		got = append(got, resumed)
	}
	return got
}

func TestRepairRound_RequestFlappingSharesOneAllowance(t *testing.T) {
	for _, gate := range []struct{ gate, reason string }{
		{"merge-conflict", "MERGE_CONFLICT"},
		{"ci-failure", "CI_FAILURE"},
		{string(gateReadyToMerge), "REVIEW_APPROVED"},
	} {
		t.Run(gate.gate, func(t *testing.T) {
			got := relaunches(t, gate.gate, gate.reason, "", "T1", "", "T1", "")
			want := []bool{true, true, true, false, false}
			if !equalBools(got, want) {
				t.Fatalf("relaunches = %v, want %v: the allowance must not reset when the same request flaps", got, want)
			}
		})
	}
}

func TestRepairRound_DifferentRequestStartsANewRound(t *testing.T) {
	got := relaunches(t, "merge-conflict", "MERGE_CONFLICT", "T1", "T1", "T1", "T1", "", "T2")
	want := []bool{true, true, true, false, false, true}
	if !equalBools(got, want) {
		t.Fatalf("relaunches = %v, want %v: T1 then no request then T2 is a new round", got, want)
	}
}

func TestRepairRound_NewHeadStartsANewRound(t *testing.T) {
	s := &runSession{deps: runDeps{eventLog: &spyEventLog{}}, decisionPRHead: "head-1"}
	evidence := triggerEvidence("merge-conflict", "MERGE_CONFLICT", "T1")
	for i := 0; i < s.resumeCapFor(); i++ {
		if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: evidence}); verdict.Action != lifecycleResume {
			t.Fatalf("relaunch %d = %v, want a resume within the allowance", i+1, verdict.Action)
		}
		s.recordResume(evidence, false)
	}
	if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: evidence}); verdict.Action == lifecycleResume {
		t.Fatal("the allowance on head-1 did not run out")
	}
	s.decisionPRHead = "head-2"
	if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: evidence}); verdict.Action != lifecycleResume {
		t.Fatalf("new head = %v/%v, want a fresh allowance", verdict.Action, verdict.Evidence)
	}
}

func equalBools(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// An incoming request-less round stands for the request known before the
// observation, like the previous round: after feedback established T2, CI
// repair that omits it gets T2's own bounded round, while T1 merely
// disappearing and returning shares T1's.
func TestRepairRound_IncomingRequestlessRoundUsesTheKnownRequest(t *testing.T) {
	ciWith := func(trigger string) map[string]any {
		evidence := triggerEvidence("ci-failure", "CI_FAILURE", "")
		if trigger != "" {
			evidence["review_request"] = map[string]any{"trigger_id": trigger, "responses": []any{map[string]any{"id": "R" + trigger[1:]}}}
		}
		return evidence
	}
	feedbackT2 := map[string]any{"gate": string(gateActionableFeedback), "reason": string(informalFeedbackReason), "head_sha": "head-1",
		"review_request": map[string]any{"trigger_id": "T2", "responses": []any{map[string]any{"id": "R2"}}}}
	t.Run("feedback established a replacement", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		got := observeLogged(t, s, log, ciWith("T1"), ciWith("T1"), ciWith("T1"), feedbackT2, ciWith(""))
		if want := []bool{true, true, true, true, true}; !equalBools(got, want) {
			t.Fatalf("relaunches = %v, want %v: CI repair after T2 feedback gets T2's round", got, want)
		}
	})
	t.Run("same request disappears and returns", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		got := observeLogged(t, s, log, ciWith("T1"), ciWith(""), ciWith("T1"), ciWith(""))
		if want := []bool{true, true, true, false}; !equalBools(got, want) {
			t.Fatalf("relaunches = %v, want %v: T1's round is shared", got, want)
		}
	})
}

// The allowance uses the same ordered sources of the known request as the
// hold decision, including an identified hold as the fallback: with only an
// identified T1 hold on record, request-less CI repairs spend T1's round,
// explicit T1 still waits and explicit T2 gets a fresh round.
func TestRepairRound_IdentifiedHoldIsAKnownRequestSource(t *testing.T) {
	t1 := mergeConflictEvidence("T1", "R1")
	setup := func(t *testing.T) *runSession {
		t.Helper()
		at := time.Now()
		log := &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{
				"await": true, "resume_stalled": true, stalledResumesKey: []any{resumeSignature(t1, "head-1")},
			}},
		}}
		s := loggedSession(log, "head-1")
		ci := triggerEvidence("ci-failure", "CI_FAILURE", "")
		if got := observeLogged(t, s, log, ci, ci, ci); !equalBools(got, []bool{true, true, true}) {
			t.Fatalf("CI repairs = %v, want T1's round spent", got)
		}
		return s
	}
	for _, tc := range []struct {
		name   string
		latest map[string]any
		want   lifecycleAction
	}{
		{"explicit T1 waits", t1, lifecycleAwait},
		{"explicit T2 gets a fresh round", mergeConflictEvidence("T2", "R2"), lifecycleResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if verdict := applyContinuityForTest(setup(t), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
			}
		})
	}
}
