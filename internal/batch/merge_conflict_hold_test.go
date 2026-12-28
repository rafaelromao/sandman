package batch

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
)

// A merge-conflict hold waits for a new head or new review evidence. The
// observer attaches the PR's review request to some observations and drops it
// at expiry boundaries on others, so the same request appearing or vanishing
// must not read as new evidence (#3051). A different request or response, or
// a new head, still is.

func mergeConflictEvidence(trigger string, responses ...string) map[string]any {
	evidence := map[string]any{"gate": "merge-conflict", "reason": "MERGE_CONFLICT", "head_sha": "head-1"}
	if trigger == "" {
		return evidence
	}
	list := make([]any, 0, len(responses))
	for _, id := range responses {
		list = append(list, map[string]any{"id": id})
	}
	evidence["review_request"] = map[string]any{"trigger_id": trigger, "responses": list}
	return evidence
}

// stalledSession returns a session whose Run already waits on the given
// stalled evidence, observed at head.
func stalledSession(head string, stalled ...map[string]any) *runSession {
	signatures := make([]any, 0, len(stalled))
	for _, evidence := range stalled {
		signatures = append(signatures, resumeSignature(evidence, "head-1"))
	}
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "run", Payload: map[string]any{"branch": "b"}},
		{Type: "run.await", RunID: "run", Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: signatures}},
	}}
	return &runSession{deps: runDeps{eventLog: log}, decisionPRHead: head}
}

func TestMergeConflictHold_SameReviewEvidenceAppearingOrVanishingKeepsWaiting(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stalled, latest map[string]any
	}{
		{"request appears after the stall", mergeConflictEvidence(""), mergeConflictEvidence("T1", "R1")},
		{"request vanishes after the stall", mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stalledSession("head-1", tc.stalled)
			verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest})
			if verdict.Action != lifecycleAwait || verdict.Evidence["reason"] != string(resumeStalledReason) {
				t.Fatalf("verdict = %v/%v, want the stalled hold to keep waiting", verdict.Action, verdict.Evidence)
			}
		})
	}
}

func TestMergeConflictHold_NewReviewEvidenceOrHeadRelaunches(t *testing.T) {
	for _, tc := range []struct {
		name    string
		head    string
		stalled []map[string]any
		latest  map[string]any
	}{
		{"new response", "head-1", []map[string]any{mergeConflictEvidence("T1", "R1")}, mergeConflictEvidence("T1", "R1", "R2")},
		{"new request", "head-1", []map[string]any{mergeConflictEvidence("T1", "R1")}, mergeConflictEvidence("T2")},
		// Once a request is known for this head, a different one is progress.
		{"new request after a stall without one", "head-1",
			[]map[string]any{mergeConflictEvidence(""), mergeConflictEvidence("T1", "R1")}, mergeConflictEvidence("T2")},
		{"new head", "head-2", []map[string]any{mergeConflictEvidence("")}, mergeConflictEvidence("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stalledSession(tc.head, tc.stalled...)
			verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest})
			if verdict.Action != lifecycleResume {
				t.Fatalf("verdict = %v/%v, want a relaunch on new evidence", verdict.Action, verdict.Evidence)
			}
		})
	}
}

// With no request recorded for the head, the first request seen cannot be
// told apart from the retained one returning, so the hold keeps waiting.
func TestMergeConflictHold_FirstRequestAfterAStallWithoutOneWaits(t *testing.T) {
	s := stalledSession("head-1", mergeConflictEvidence(""))
	verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T2")})
	if verdict.Action != lifecycleAwait {
		t.Fatalf("verdict = %v/%v, want the hold to keep waiting", verdict.Action, verdict.Evidence)
	}
	if stalled := stalledResumes(verdict.Evidence); !slices.Contains(stalled, resumeSignature(mergeConflictEvidence("T2"), "head-1")) {
		t.Fatalf("stalled = %v, want the request recorded so a later different one is progress", stalled)
	}
}

// The relaxed match belongs to merge-conflict holds only: review gates still
// relaunch when a request appears after a stall without one.
func TestMergeConflictHold_EquivalenceStaysConfined(t *testing.T) {
	for _, gate := range []string{string(gateActionableFeedback), string(gateBlindReviewRequired)} {
		t.Run(gate, func(t *testing.T) {
			without := map[string]any{"gate": gate, "reason": string(informalFeedbackReason), "head_sha": "head-1"}
			with := cloneLifecycleExtras(without)
			with["review_request"] = map[string]any{"trigger_id": "T1"}
			other := cloneLifecycleExtras(without)
			other["review_request"] = map[string]any{"trigger_id": "T2"}
			for _, pair := range [][2]map[string]any{{without, with}, {with, other}} {
				s := stalledSession("head-1", pair[0])
				verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: pair[1]})
				if verdict.Action != lifecycleResume {
					t.Fatalf("%s: verdict = %v/%v, want a relaunch on the new request", gate, verdict.Action, verdict.Evidence)
				}
			}
		})
	}
}

// The hold records the request it matched, so the next different request is
// progress: stall without a request, T1 appears and waits, then T2 relaunches.
func TestMergeConflictHold_RecordedRequestMakesTheNextOneProgress(t *testing.T) {
	s := stalledSession("head-1", mergeConflictEvidence(""))
	first := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T1", "R1")})
	if first.Action != lifecycleAwait {
		t.Fatalf("T1 = %v/%v, want a wait", first.Action, first.Evidence)
	}
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "run", Payload: map[string]any{"branch": "b"}},
		{Type: "run.await", RunID: "run", Payload: first.Evidence},
	}}
	next := &runSession{deps: runDeps{eventLog: log}, decisionPRHead: "head-1"}
	second := applyContinuityForTest(next, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T2")})
	if second.Action != lifecycleResume {
		t.Fatalf("T2 after T1 was recorded = %v/%v, want a relaunch", second.Action, second.Evidence)
	}
}

func withBlind(evidence map[string]any, comment, verdict string) map[string]any {
	evidence = cloneLifecycleExtras(evidence)
	evidence[blindReviewKey] = map[string]any{"comment_id": comment, "verdict": verdict}
	return evidence
}

// Blind publications are strict evidence: the relaxed match covers only a
// missing delegated request, so a first or replacement blind report on a
// still-conflicted head wakes the hold.
func TestMergeConflictHold_BlindPublicationIsProgress(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stalled, latest map[string]any
	}{
		{"first blind report", mergeConflictEvidence(""), withBlind(mergeConflictEvidence(""), "B1", "changes_requested")},
		{"replacement blind report", withBlind(mergeConflictEvidence(""), "B1", "changes_requested"), withBlind(mergeConflictEvidence(""), "B2", "approved")},
		{"changed blind verdict", withBlind(mergeConflictEvidence(""), "B1", "changes_requested"), withBlind(mergeConflictEvidence(""), "B1", "approved")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stalledSession("head-1", tc.stalled)
			verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest})
			if verdict.Action != lifecycleResume {
				t.Fatalf("verdict = %v/%v, want a relaunch on the new blind publication", verdict.Action, verdict.Evidence)
			}
		})
	}
	t.Run("same blind report with a flapping request", func(t *testing.T) {
		s := stalledSession("head-1", withBlind(mergeConflictEvidence(""), "B1", "changes_requested"))
		latest := withBlind(mergeConflictEvidence("T1", "R1"), "B1", "changes_requested")
		if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: latest}); verdict.Action != lifecycleAwait {
			t.Fatalf("verdict = %v/%v, want the hold to keep waiting", verdict.Action, verdict.Evidence)
		}
	})
}

// When the allowance runs out on an observation without the request, the
// hold keeps the request the session last acted on, so a rehydrated observer
// can still tell a flap (T1 returns: wait) from a replacement (T2: relaunch).
func TestMergeConflictHold_ExhaustedHoldKeepsTheKnownRequest(t *testing.T) {
	acted := mergeConflictEvidence("T1", "R1")
	s := &runSession{deps: runDeps{eventLog: &spyEventLog{}}, decisionPRHead: "head-1"}
	for i := 0; i < s.resumeCapFor(); i++ {
		if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: acted}); verdict.Action != lifecycleResume {
			t.Fatalf("relaunch %d = %v, want a resume within the allowance", i+1, verdict.Action)
		}
		s.recordResume(acted, false)
	}
	hold := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("")})
	if hold.Action != lifecycleAwait {
		t.Fatalf("exhausted = %v/%v, want a hold", hold.Action, hold.Evidence)
	}
	for _, tc := range []struct {
		name   string
		latest map[string]any
		want   lifecycleAction
	}{
		{"T1 returns", mergeConflictEvidence("T1", "R1"), lifecycleAwait},
		{"T2 replaces it", mergeConflictEvidence("T2", "R2"), lifecycleResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &spyEventLog{events: []events.Event{
				{Type: "run.started", RunID: "run", Payload: map[string]any{"branch": "b"}},
				{Type: "run.await", RunID: "run", Payload: hold.Evidence},
			}}
			rehydrated := &runSession{deps: runDeps{eventLog: log}, decisionPRHead: "head-1"}
			if verdict := applyContinuityForTest(rehydrated, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
			}
		})
	}
}

// observeAll feeds observations to one session in order, recording each
// relaunch, and returns which ones relaunched.
func observeAll(s *runSession, observations ...map[string]any) []bool {
	got := make([]bool, 0, len(observations))
	for _, evidence := range observations {
		verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: evidence})
		if verdict.Action == lifecycleResume {
			s.recordResume(evidence, false)
		}
		got = append(got, verdict.Action == lifecycleResume)
	}
	return got
}

// A relaunch on an observation that omitted the request still acted on the
// known request, so the hold it leads to compares later requests strictly,
// in the same session and after rehydration.
func TestMergeConflictHold_LaunchWithoutTheRequestKeepsItsIdentity(t *testing.T) {
	newSession := func() *runSession {
		return &runSession{deps: runDeps{eventLog: &spyEventLog{}}, decisionPRHead: "head-1"}
	}
	t1 := mergeConflictEvidence("T1", "R1")
	s := newSession()
	if got := observeAll(s, t1, t1, mergeConflictEvidence("")); !equalBools(got, []bool{true, true, true}) {
		t.Fatalf("launches = %v, want the full allowance", got)
	}
	hold := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("")})
	if hold.Action != lifecycleAwait {
		t.Fatalf("exhausted = %v/%v, want a hold", hold.Action, hold.Evidence)
	}
	if !slices.Contains(stalledResumes(hold.Evidence), resumeSignature(t1, "head-1")) {
		t.Fatalf("hold = %v, want it to record the known request T1/R1", stalledResumes(hold.Evidence))
	}
	for _, tc := range []struct {
		name   string
		latest map[string]any
		want   lifecycleAction
	}{
		{"same request returns", t1, lifecycleAwait},
		{"replacement request", mergeConflictEvidence("T2", "R2"), lifecycleResume},
		{"new response on the same request", mergeConflictEvidence("T1", "R1", "R2"), lifecycleResume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &spyEventLog{events: []events.Event{
				{Type: "run.started", RunID: "run", Payload: map[string]any{"branch": "b"}},
				{Type: "run.await", RunID: "run", Payload: hold.Evidence},
			}}
			rehydrated := &runSession{deps: runDeps{eventLog: log}, decisionPRHead: "head-1"}
			if verdict := applyContinuityForTest(rehydrated, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
			}
		})
	}
}

// An older request-less hold must not stall a newer round: once T2 is
// relaunched, a request-less flap and T2's return keep using the allowance.
func TestMergeConflictHold_OldRequestlessHoldDoesNotStallANewRound(t *testing.T) {
	s := stalledSession("head-1", mergeConflictEvidence(""), mergeConflictEvidence("T1", "R1"))
	t2 := mergeConflictEvidence("T2", "R2")
	if got := observeAll(s, t2, mergeConflictEvidence(""), t2); !equalBools(got, []bool{true, true, true}) {
		t.Fatalf("launches = %v, want T2, its flap and its return to use the allowance", got)
	}
}

// observeLogged drives one session like the runtime does: each relaunch is
// recorded and logged as run.resumed, each wait is logged as run.await, so a
// session started later on the same log sees what a restart would.
func observeLogged(t *testing.T, s *runSession, log *spyEventLog, observations ...map[string]any) []bool {
	t.Helper()
	got := make([]bool, 0, len(observations))
	for _, evidence := range observations {
		verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: cloneLifecycleExtras(evidence)})
		switch verdict.Action {
		case lifecycleResume:
			s.recordResume(verdict.Evidence, false)
			s.emitResume(t.Context(), "run", "b", evidenceGate(verdict.Evidence), verdict.Evidence)
		case lifecycleAwait:
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, verdict.Evidence)
		}
		got = append(got, verdict.Action == lifecycleResume)
	}
	return got
}

func loggedSession(log *spyEventLog, head string) *runSession {
	return &runSession{deps: runDeps{eventLog: log}, decisionPRHead: head}
}

func startedLog() *spyEventLog {
	return &spyEventLog{events: []events.Event{{Type: "run.started", RunID: "run", Timestamp: time.Now(), Payload: map[string]any{"branch": "b"}}}}
}

// A round that began without a request takes the first request seen for the
// head, so a different request after it is a new round with a fresh
// allowance, even when the first one only waited.
func TestMergeConflictHold_FirstSeenRequestBecomesTheRound(t *testing.T) {
	// ci-failure is not listed: its signature ignores review requests by
	// design, so its stall already holds on any request.
	for _, gate := range []struct{ gate, reason string }{
		{"merge-conflict", "MERGE_CONFLICT"},
	} {
		t.Run(gate.gate, func(t *testing.T) {
			log := startedLog()
			s := loggedSession(log, "head-1")
			none := triggerEvidence(gate.gate, gate.reason, "")
			got := observeLogged(t, s, log, none, none, none, none, triggerEvidence(gate.gate, gate.reason, "T1"), triggerEvidence(gate.gate, gate.reason, "T2"))
			if want := []bool{true, true, true, false, false, true}; !equalBools(got, want) {
				t.Fatalf("relaunches = %v, want %v: T2 differs from the first-seen T1", got, want)
			}
		})
	}
}

// After a restart, a request-less observation resolves to the request of the
// newest relaunch, not of an older hold, so an older hold cannot stall the
// newer round.
func TestMergeConflictHold_RestartResolvesToTheNewestRound(t *testing.T) {
	log := startedLog()
	t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
	if got := observeLogged(t, loggedSession(log, "head-1"), log, t1, t1, t1, t1, t2); !equalBools(got, []bool{true, true, true, false, true}) {
		t.Fatalf("before restart = %v, want T1's allowance, its hold, then T2", got)
	}
	restarted := loggedSession(log, "head-1")
	if got := observeLogged(t, restarted, log, mergeConflictEvidence(""), mergeConflictEvidence("")); !equalBools(got, []bool{true, true}) {
		t.Fatalf("after restart = %v, want the flaps to resolve to T2's round and relaunch", got)
	}
}

// The identity of the newest merge-conflict round survives a restart however
// the session continued: through a later ordinary wait, a relaunch on another
// gate, or an entry resume that writes no run.resumed. Event order decides,
// not timestamps.
func TestMergeConflictHold_RestartKeepsTheNewestRoundAcrossLaterEvents(t *testing.T) {
	t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
	pending := map[string]any{"gate": "pending", "reason": "CI_PENDING", "head_sha": "head-1"}
	ciFailure := triggerEvidence("ci-failure", "CI_FAILURE", "")
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, log *spyEventLog, s *runSession)
	}{
		{"ordinary wait after the relaunch", func(t *testing.T, log *spyEventLog, s *runSession) {
			verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: pending})
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, verdict.Evidence)
		}},
		{"another gate relaunches next", func(t *testing.T, log *spyEventLog, s *runSession) {
			observeLogged(t, s, log, ciFailure)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := startedLog()
			s := loggedSession(log, "head-1")
			observeLogged(t, s, log, t1, t1, t1, t1, t2)
			tc.after(t, log, s)
			if got := observeLogged(t, loggedSession(log, "head-1"), log, mergeConflictEvidence(""), mergeConflictEvidence("")); !equalBools(got, []bool{true, true}) {
				t.Fatalf("after restart = %v, want the flaps to resolve to T2's round", got)
			}
		})
	}
	t.Run("entry resume then a wait", func(t *testing.T) {
		log := startedLog()
		observeLogged(t, loggedSession(log, "head-1"), log, t1, t1, t1, t1)
		entry := loggedSession(log, "head-1")
		verdict := applyContinuityForTest(entry, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t2})
		if verdict.Action != lifecycleResume {
			t.Fatalf("T2 entry = %v, want a resume", verdict.Action)
		}
		entry.recordResume(verdict.Evidence, true) // an entry resume emits no run.resumed
		wait := applyContinuityForTest(entry, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: pending})
		entry.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, wait.Evidence)
		if got := observeLogged(t, loggedSession(log, "head-1"), log, mergeConflictEvidence("")); !equalBools(got, []bool{true}) {
			t.Fatalf("after second restart = %v, want the flap to resolve to T2's round", got)
		}
	})
	t.Run("equal timestamps follow log order", func(t *testing.T) {
		at := time.Now()
		resumed := resumeSignature(t2, "head-1")
		newer := resumeSignature(mergeConflictEvidence("T2", "R2", "R3"), "head-1")
		log := &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{"gate": "merge-conflict", mergeConflictSignatureKey: resumed}},
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{
				"await": true, "resume_stalled": true, mergeConflictSignatureKey: newer,
				stalledResumesKey: []any{resumeSignature(t1, "head-1"), newer},
			}},
		}}
		if got := observeLogged(t, loggedSession(log, "head-1"), log, mergeConflictEvidence("")); !equalBools(got, []bool{false}) {
			t.Fatalf("flap = %v, want it to resolve to the newer held round and wait", got)
		}
	})
}

// A batch-observed wait whose operation is unchanged still persists a change
// in its continuity ledger (stalled signatures or the resolved review
// identity), so the first request a hold saw is remembered and a replacement
// after it is new evidence for a fresh observer.
func TestMergeConflictHold_BatchWaitPersistsTheFirstRequest(t *testing.T) {
	log := startedLog()
	held := loggedSession(log, "head-1")
	held.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, stalledAwaitExtras(mergeConflictEvidence(""), resumeSignature(mergeConflictEvidence(""), "head-1"), nil))

	observer := loggedSession(log, "head-1")
	first := applyContinuityForTest(observer, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T1", "R1")})
	if first.Action != lifecycleAwait {
		t.Fatalf("first request = %v/%v, want the one-time wait", first.Action, first.Evidence)
	}
	if first.Evidence[mergeConflictSignatureKey] != resumeSignature(mergeConflictEvidence("T1", "R1"), "head-1") {
		t.Fatalf("wait evidence = %v, want it to carry the resolved identity", first.Evidence)
	}
	e := &runExecutor{deps: runDeps{eventLog: log}}
	row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
	before := len(log.events)
	if err := e.persistObservedAwait(t.Context(), row, first.Evidence); err != nil {
		t.Fatal(err)
	}
	if len(log.events) == before {
		t.Fatal("the batch writer dropped a wait whose only change was its continuity ledger")
	}

	fresh := loggedSession(log, "head-1")
	if verdict := applyContinuityForTest(fresh, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T2", "R2")}); verdict.Action != lifecycleResume {
		t.Fatalf("replacement after the first request = %v/%v, want a relaunch", verdict.Action, verdict.Evidence)
	}
	// Re-persisting the same ledger writes nothing new.
	before = len(log.events)
	if err := e.persistObservedAwait(t.Context(), row, first.Evidence); err != nil {
		t.Fatal(err)
	}
	if len(log.events) != before {
		t.Fatal("an unchanged wait was written again")
	}
}

// The stall decision and the relaunch allowance use the same resolved request:
// relaunches on request-less observations that resolve to T2 are charged to
// T2's round, so an explicit T2 still waits while a replacement T3 starts a
// fresh round.
func TestMergeConflictHold_AllowanceUsesTheResolvedRequest(t *testing.T) {
	log := startedLog()
	t2 := mergeConflictEvidence("T2", "R2")
	first := loggedSession(log, "head-1")
	if got := observeLogged(t, first, log, t2); !equalBools(got, []bool{true}) {
		t.Fatalf("T2 = %v, want a relaunch that records it", got)
	}
	spent := func(t *testing.T) *runSession {
		t.Helper()
		restarted := loggedSession(log, "head-1")
		none := mergeConflictEvidence("")
		if got := observeLogged(t, restarted, log, none, none, none); !equalBools(got, []bool{true, true, true}) {
			t.Fatalf("request-less relaunches = %v, want the allowance spent on T2's round", got)
		}
		return restarted
	}
	t.Run("explicit T2 waits", func(t *testing.T) {
		if verdict := applyContinuityForTest(spent(t), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t2}); verdict.Action != lifecycleAwait {
			t.Fatalf("explicit T2 = %v/%v, want a wait: its round is spent", verdict.Action, verdict.Evidence)
		}
	})
	t.Run("replacement T3 starts a fresh round", func(t *testing.T) {
		if verdict := applyContinuityForTest(spent(t), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T3", "R3")}); verdict.Action != lifecycleResume {
			t.Fatalf("explicit T3 = %v/%v, want a relaunch in a fresh round", verdict.Action, verdict.Evidence)
		}
	})
}

// The known review request belongs to the head, not to the merge-conflict
// gate: a request CI repair saw is the request a later conflict hold stands
// for, so the same request waits and a replacement relaunches, in-session and
// after rehydration.
func TestMergeConflictHold_RequestSeenByAnotherGateIsKnown(t *testing.T) {
	ciWithT1 := triggerEvidence("ci-failure", "CI_FAILURE", "")
	ciWithT1["review_request"] = map[string]any{"trigger_id": "T1", "responses": []any{map[string]any{"id": "R1"}}}
	none := mergeConflictEvidence("")
	setup := func(t *testing.T) (*spyEventLog, *runSession) {
		t.Helper()
		log := startedLog()
		s := loggedSession(log, "head-1")
		if got := observeLogged(t, s, log, ciWithT1, none, none, none); !equalBools(got, []bool{true, true, true, false}) {
			t.Fatalf("CI repair then conflict = %v, want the shared allowance spent and a hold", got)
		}
		return log, s
	}
	for _, tc := range []struct {
		name   string
		latest map[string]any
		want   lifecycleAction
	}{
		{"same request waits", mergeConflictEvidence("T1", "R1"), lifecycleAwait},
		{"replacement relaunches", mergeConflictEvidence("T2", "R2"), lifecycleResume},
	} {
		t.Run(tc.name+" in session", func(t *testing.T) {
			_, s := setup(t)
			if verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
			}
		})
		t.Run(tc.name+" after rehydration", func(t *testing.T) {
			log, _ := setup(t)
			if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
			}
		})
	}
}

// Only relaunches define the known request: a wait on another gate acts on
// nothing, so it neither switches off the first-request exception nor
// replaces a newer known request with an older one it still carries.
func TestMergeConflictHold_WaitsOnOtherGatesDoNotDefineTheKnownRequest(t *testing.T) {
	pendingWith := func(trigger string) map[string]any {
		evidence := map[string]any{"gate": "pending", "reason": "CI_PENDING", "head_sha": "head-1"}
		evidence["review_request"] = map[string]any{"trigger_id": trigger, "responses": []any{map[string]any{"id": "R" + trigger[1:]}}}
		return evidence
	}
	wait := func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
		t.Helper()
		verdict := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: evidence})
		s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, verdict.Evidence)
	}
	t.Run("first-request exception survives a pending wait", func(t *testing.T) {
		log := startedLog()
		none := mergeConflictEvidence("")
		observeLogged(t, loggedSession(log, "head-1"), log, none, none, none, none)
		restarted := loggedSession(log, "head-1")
		wait(t, log, restarted, pendingWith("T1"))
		t1 := mergeConflictEvidence("T1", "R1")
		if got := observeLogged(t, restarted, log, t1, none, t1, none); !equalBools(got, []bool{false, false, false, false}) {
			t.Fatalf("flapping T1 after a pending wait = %v, want every observation to wait", got)
		}
	})
	t.Run("an older request on a later wait does not replace the newer one", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
		observeLogged(t, s, log, t1, t1, t1, t1, t2)
		wait(t, log, s, pendingWith("T1"))
		none := mergeConflictEvidence("")
		if got := observeLogged(t, s, log, none, none); !equalBools(got, []bool{true, true}) {
			t.Fatalf("flaps after the stale wait = %v, want them to stand for T2 and relaunch", got)
		}
	})
}

// A known request takes priority wherever a record lacks one: a run.resumed
// written before merge_conflict_signature existed still identifies its
// request, and a request-less round on a head with a known request is that
// request's round. The first-request fallback stays for histories that never
// identified one.
func TestMergeConflictHold_KnownRequestTakesPriority(t *testing.T) {
	t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
	none := mergeConflictEvidence("")
	t.Run("pre-upgrade relaunch record", func(t *testing.T) {
		at := time.Now()
		log := &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{
				"gate": "merge-conflict", "review_request": map[string]any{"trigger_id": "T1", "head_sha": "head-1", "responses": []any{map[string]any{"id": "R1"}}},
			}},
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{
				"await": true, "resume_stalled": true, stalledResumesKey: []any{resumeSignature(none, "head-1")},
			}},
		}}
		for _, tc := range []struct {
			name   string
			latest map[string]any
			want   lifecycleAction
		}{
			{"omitted T1 waits", none, lifecycleAwait},
			{"explicit T1 waits", t1, lifecycleAwait},
			{"explicit T2 relaunches", t2, lifecycleResume},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
					t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
				}
			})
		}
	})
	t.Run("feedback identified T1 before request-less CI repairs", func(t *testing.T) {
		feedback := map[string]any{"gate": string(gateActionableFeedback), "reason": string(informalFeedbackReason), "head_sha": "head-1",
			"review_request": map[string]any{"trigger_id": "T1", "responses": []any{map[string]any{"id": "R1"}}}}
		ci := triggerEvidence("ci-failure", "CI_FAILURE", "")
		setup := func(t *testing.T) *runSession {
			t.Helper()
			log := startedLog()
			s := loggedSession(log, "head-1")
			if got := observeLogged(t, s, log, feedback, ci, ci, ci); !equalBools(got, []bool{true, true, true, true}) {
				t.Fatalf("feedback then CI repairs = %v, want each to relaunch", got)
			}
			return s
		}
		for _, tc := range []struct {
			name   string
			latest map[string]any
			want   lifecycleAction
		}{
			{"omitted T1 waits", none, lifecycleAwait},
			{"explicit T1 waits", t1, lifecycleAwait},
			{"explicit T2 relaunches", t2, lifecycleResume},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if verdict := applyContinuityForTest(setup(t), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
					t.Fatalf("verdict = %v/%v, want %v", verdict.Action, verdict.Evidence, tc.want)
				}
			})
		}
	})
}

// An old request-less hold entry carried forward by a later wait must not be
// attached to a request learned after it.
func TestMergeConflictHold_CarriedRequestlessEntryDoesNotStallANewerRound(t *testing.T) {
	log := startedLog()
	none := mergeConflictEvidence("")
	observeLogged(t, loggedSession(log, "head-1"), log, none, none, none, none)
	s := loggedSession(log, "head-1")
	first := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: mergeConflictEvidence("T1", "R1")})
	s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, first.Evidence)
	t2 := mergeConflictEvidence("T2", "R2")
	if got := observeLogged(t, s, log, t2); !equalBools(got, []bool{true}) {
		t.Fatalf("T2 = %v, want a relaunch", got)
	}
	pending := map[string]any{"gate": "pending", "reason": "CI_PENDING", "head_sha": "head-1"}
	wait := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: pending})
	s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, wait.Evidence)
	if got := observeLogged(t, loggedSession(log, "head-1"), log, t2); !equalBools(got, []bool{true}) {
		t.Fatalf("T2 after a carrying wait and restart = %v, want T2's round to continue", got)
	}
}

// A request-less hold entry is bound to the request known when it first
// entered the stalled ledger; a later wait that merely copies the ledger,
// whether written by a fresh batch observer or by an earlier binary, never
// rebinds it to a newer request.
func TestMergeConflictHold_CarriedEntryKeepsItsFirstBinding(t *testing.T) {
	t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
	none := mergeConflictEvidence("")
	check := func(t *testing.T, log *spyEventLog) {
		t.Helper()
		for _, tc := range []struct {
			name   string
			latest map[string]any
			want   lifecycleAction
		}{
			{"T2 continues its round", t2, lifecycleResume},
		} {
			if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
				t.Fatalf("%s: verdict = %v/%v, want %v", tc.name, verdict.Action, verdict.Evidence, tc.want)
			}
		}
	}
	t.Run("fresh batch observer persists a later wait", func(t *testing.T) {
		log := startedLog()
		observeLogged(t, loggedSession(log, "head-1"), log, none, none, none, none)
		s := loggedSession(log, "head-1")
		first := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1})
		s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, first.Evidence)
		if got := observeLogged(t, s, log, t2); !equalBools(got, []bool{true}) {
			t.Fatalf("T2 = %v, want a relaunch", got)
		}
		fresh := loggedSession(log, "head-1")
		ci := map[string]any{"gate": "pending", "reason": "CI_PENDING", "head_sha": "head-1", "ci_wait": map[string]any{"execution": "changed"}}
		wait := applyContinuityForTest(fresh, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: ci})
		e := &runExecutor{deps: runDeps{eventLog: log}}
		row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
		if err := e.persistObservedAwait(t.Context(), row, wait.Evidence); err != nil {
			t.Fatal(err)
		}
		check(t, log)
	})
	t.Run("earlier binary's wait carries the old hold", func(t *testing.T) {
		at := time.Now()
		legacyResumed := func(trigger, response string) events.Event {
			return events.Event{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{
				"gate": "merge-conflict", "review_request": map[string]any{"trigger_id": trigger, "head_sha": "head-1", "responses": []any{map[string]any{"id": response}}},
			}}
		}
		hold := map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: []any{resumeSignature(none, "head-1")}}
		log := &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			legacyResumed("T1", "R1"),
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: hold},
			legacyResumed("T2", "R2"),
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: cloneLifecycleExtras(hold)},
		}}
		if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1}); verdict.Action != lifecycleAwait {
			t.Fatalf("T1 = %v/%v, want the old hold to keep waiting", verdict.Action, verdict.Evidence)
		}
		check(t, log)
	})
}

// The previous round is resolved against what was known before the incoming
// observation, so a replacement request never claims relaunches spent before
// it appeared, while the returning known request gets no extra allowance.
func TestMergeConflictHold_ReplacementDoesNotClaimEarlierRelaunches(t *testing.T) {
	feedback := map[string]any{"gate": string(gateActionableFeedback), "reason": string(informalFeedbackReason), "head_sha": "head-1",
		"review_request": map[string]any{"trigger_id": "T1", "responses": []any{map[string]any{"id": "R1"}}}}
	ci := triggerEvidence("ci-failure", "CI_FAILURE", "")
	t1, t2 := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2")
	t.Run("spent request-less round, then a replacement", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		if got := observeLogged(t, s, log, ci, ci, ci, feedback, t2, t2, t2); !equalBools(got, []bool{true, true, true, true, true, true, true}) {
			t.Fatalf("relaunches = %v, want T2 to get its own full allowance", got)
		}
	})
	t.Run("partly used request-less round after T1 was known", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		if got := observeLogged(t, s, log, feedback, ci, t2, t2, t2, t2); !equalBools(got, []bool{true, true, true, true, true, false}) {
			t.Fatalf("relaunches = %v, want T2 to get exactly three relaunches", got)
		}
	})
	t.Run("returning T1 adds no allowance", func(t *testing.T) {
		log := startedLog()
		s := loggedSession(log, "head-1")
		if got := observeLogged(t, s, log, feedback, ci, ci, ci, t1); !equalBools(got, []bool{true, true, true, true, false}) {
			t.Fatalf("relaunches = %v, want T1's spent round to hold", got)
		}
	})
}

// A merge-conflict observation that only matches a hold acts on nothing, so
// it does not replace the request the newest round acted on.
func TestMergeConflictHold_HeldObservationDoesNotReplaceTheKnownRequest(t *testing.T) {
	t1, t2, none := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2"), mergeConflictEvidence("")
	setup := func(t *testing.T) (*spyEventLog, *runSession) {
		t.Helper()
		log := startedLog()
		s := loggedSession(log, "head-1")
		if got := observeLogged(t, s, log, t1, t1, t1, none, t2, t1); !equalBools(got, []bool{true, true, true, false, true, false}) {
			t.Fatalf("setup = %v, want T1's round, its hold, T2, then T1 held", got)
		}
		return log, s
	}
	t.Run("flaps stay in T2's round", func(t *testing.T) {
		log, s := setup(t)
		if got := observeLogged(t, s, log, none, none); !equalBools(got, []bool{true, true}) {
			t.Fatalf("flaps = %v, want T2's remaining relaunches", got)
		}
	})
	t.Run("request-less CI repair stays in T2's round", func(t *testing.T) {
		log, s := setup(t)
		ci := triggerEvidence("ci-failure", "CI_FAILURE", "")
		ci["ci_execution_id"] = "e9"
		if got := observeLogged(t, s, log, ci, ci, ci); !equalBools(got, []bool{true, true, false}) {
			t.Fatalf("CI repair = %v, want T2's remaining two relaunches", got)
		}
	})
}

// Identifying a legacy request-less entry replaces it in its own ledger slot:
// with a full ledger, an ordinary wait carries every existing stall without
// evicting one, so unchanged T0 and T1 still wait and a new request resumes.
func TestMergeConflictHold_IdentifiedLegacyEntryKeepsItsSlot(t *testing.T) {
	t0, t1 := mergeConflictEvidence("T0", "R0"), mergeConflictEvidence("T1", "R1")
	none := mergeConflictEvidence("")
	ledger := []any{resumeSignature(t0, "head-1")}
	for i := 0; len(ledger) < maxStalledResumes-1; i++ {
		ledger = append(ledger, resumeSignature(map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": fmt.Sprintf("old-%d", i)}, "head-1"))
	}
	ledger = append(ledger, resumeSignature(none, "head-1"))
	at := time.Now()
	newLog := func() *spyEventLog {
		return &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{
				"gate": "merge-conflict", "review_request": map[string]any{"trigger_id": "T1", "head_sha": "head-1", "responses": []any{map[string]any{"id": "R1"}}},
			}},
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: ledger}},
		}}
	}
	pending := map[string]any{"gate": "pending", "reason": "CI_PENDING", "head_sha": "head-1", "ci_wait": map[string]any{"execution": "changed"}}
	writers := map[string]func(t *testing.T, log *spyEventLog){
		"session writer": func(t *testing.T, log *spyEventLog) {
			s := loggedSession(log, "head-1")
			wait := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: pending})
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, wait.Evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog) {
			wait := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleAwait, Evidence: pending})
			e := &runExecutor{deps: runDeps{eventLog: log}}
			row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
			if err := e.persistObservedAwait(t.Context(), row, wait.Evidence); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				latest map[string]any
				want   lifecycleAction
			}{
				{"unchanged T0 waits", t0, lifecycleAwait},
				{"unchanged T1 waits", t1, lifecycleAwait},
				{"new request resumes", mergeConflictEvidence("T2", "R2"), lifecycleResume},
			} {
				log := newLog()
				write(t, log)
				if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != tc.want {
					t.Fatalf("%s after an ordinary wait: verdict = %v/%v, want %v", tc.name, verdict.Action, verdict.Evidence, tc.want)
				}
			}
		})
	}
}

// Adopting the first request replaces the matched request-less entry in the
// ledger instead of adding a second slot, so a full ledger keeps its oldest
// stall (E0) through both wait writers and rehydration.
func TestMergeConflictHold_FirstRequestAdoptionKeepsTheLedgerBounded(t *testing.T) {
	ciE0 := map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": "E0"}
	none, t1 := mergeConflictEvidence(""), mergeConflictEvidence("T1", "R1")
	ledger := []any{resumeSignature(ciE0, "head-1")}
	for i := 0; len(ledger) < maxStalledResumes-1; i++ {
		ledger = append(ledger, resumeSignature(map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": fmt.Sprintf("old-%d", i)}, "head-1"))
	}
	ledger = append(ledger, resumeSignature(none, "head-1"))
	writers := map[string]func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any){
		"session writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			e := &runExecutor{deps: runDeps{eventLog: log}}
			row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
			if err := e.persistObservedAwait(t.Context(), row, evidence); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				latest   map[string]any
				relaunch bool
			}{
				{"unchanged E0 keeps its stall outcome", ciE0, false},
				{"omitted T1 waits", none, false},
				{"explicit T1 waits", t1, false},
				{"replacement T2 resumes", mergeConflictEvidence("T2", "R2"), true},
			} {
				at := time.Now()
				log := &spyEventLog{events: []events.Event{
					{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
					{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: ledger}},
				}}
				s := loggedSession(log, "head-1")
				adopted := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1})
				if adopted.Action != lifecycleAwait {
					t.Fatalf("first request = %v, want the one-time wait", adopted.Action)
				}
				if n := len(stalledResumes(adopted.Evidence)); n > maxStalledResumes {
					t.Fatalf("ledger has %d entries, want at most %d", n, maxStalledResumes)
				}
				write(t, log, s, adopted.Evidence)
				verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest})
				if got := verdict.Action == lifecycleResume; got != tc.relaunch {
					t.Fatalf("%s after adoption: verdict = %v/%v, want relaunch=%v", tc.name, verdict.Action, verdict.Evidence, tc.relaunch)
				}
			}
		})
	}
}

// Adoption keeps the adopted entry's position, so the next distinct stall
// evicts the oldest entry it would have evicted anyway, not an older-but-
// still-live stall (E0).
func TestMergeConflictHold_AdoptionKeepsTheEntryPosition(t *testing.T) {
	ciE0 := map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": "E0"}
	none, t1 := mergeConflictEvidence(""), mergeConflictEvidence("T1", "R1")
	ledger := []any{resumeSignature(none, "head-1"), resumeSignature(ciE0, "head-1")}
	for i := 0; len(ledger) < maxStalledResumes; i++ {
		ledger = append(ledger, resumeSignature(map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": fmt.Sprintf("old-%d", i)}, "head-1"))
	}
	writers := map[string]func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any){
		"session writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			e := &runExecutor{deps: runDeps{eventLog: log}}
			row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
			if err := e.persistObservedAwait(t.Context(), row, evidence); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			at := time.Now()
			log := &spyEventLog{events: []events.Event{
				{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
				{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: ledger}},
			}}
			s := loggedSession(log, "head-1")
			adopted := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1})
			if adopted.Action != lifecycleAwait {
				t.Fatalf("adoption = %v, want a wait", adopted.Action)
			}
			write(t, log, s, adopted.Evidence)
			// The next distinct stall: an exhausted round on another request.
			next := loggedSession(log, "head-1")
			t9 := mergeConflictEvidence("T9", "R9")
			next.lastResumeRound = "head-1|T9"
			next.resumeCount = next.resumeCapFor()
			held := applyContinuityForTest(next, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t9})
			if held.Action != lifecycleAwait {
				t.Fatalf("exhausted T9 = %v, want a hold", held.Action)
			}
			write(t, log, next, held.Evidence)
			if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: ciE0}); verdict.Action == lifecycleResume {
				t.Fatalf("unchanged E0 = %v/%v, want its stall outcome kept", verdict.Action, verdict.Evidence)
			}
		})
	}
}

// A legacy binding lasts only while its entry stays in the ledger: an entry
// evicted and recorded again is bound to the evidence at re-entry.
func TestMergeConflictHold_EvictedLegacyEntryRebindsOnReentry(t *testing.T) {
	none := mergeConflictEvidence("")
	at := time.Now()
	legacyResumed := func(trigger string) events.Event {
		return events.Event{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{
			"gate": "merge-conflict", "review_request": map[string]any{"trigger_id": trigger, "head_sha": "head-1", "responses": []any{map[string]any{"id": "R" + trigger[1:]}}},
		}}
	}
	others := []any{}
	for i := 0; len(others) < maxStalledResumes; i++ {
		others = append(others, resumeSignature(map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": fmt.Sprintf("x-%d", i)}, "head-1"))
	}
	await := func(ledger []any) events.Event {
		return events.Event{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: ledger}}
	}
	log := &spyEventLog{events: []events.Event{
		{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
		legacyResumed("T1"),
		await([]any{resumeSignature(none, "head-1")}),
		await(others), // the request-less entry is evicted
		legacyResumed("T2"),
		await(append(slices.Clone(others[1:]), resumeSignature(none, "head-1"))), // and recorded again, under T2
	}}
	for _, tc := range []struct {
		name   string
		latest map[string]any
	}{
		{"omitted T2 waits", none},
		{"explicit T2 waits", mergeConflictEvidence("T2", "R2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest}); verdict.Action != lifecycleAwait {
				t.Fatalf("verdict = %v/%v, want a wait", verdict.Action, verdict.Evidence)
			}
		})
	}
}

// failingReadLog fails its next Read once, then reads the underlying log.
type failingReadLog struct {
	*spyEventLog
	fail bool
}

func (l *failingReadLog) Read() ([]events.Event, error) {
	if l.fail {
		l.fail = false
		return nil, errors.New("transient read failure")
	}
	return l.spyEventLog.Read()
}

// A transient read failure keeps the fail-closed wait but neither adopts a
// first request nor lets its partial ledger replace the retained one.
func TestMergeConflictHold_ReadFailureKeepsVerifiedEvidence(t *testing.T) {
	ciE0 := map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": "E0"}
	t1, t2, none := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("T2", "R2"), mergeConflictEvidence("")
	row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
	t.Run("held E0 keeps its outcome", func(t *testing.T) {
		at := time.Now()
		base := &spyEventLog{events: []events.Event{
			{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
			{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true,
				stalledResumesKey: []any{resumeSignature(ciE0, "head-1"), resumeSignature(none, "head-1")}}},
		}}
		flaky := &failingReadLog{spyEventLog: base, fail: true}
		s := &runSession{deps: runDeps{eventLog: flaky}, decisionPRHead: "head-1"}
		wait := applyContinuityForTest(s, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1})
		if wait.Action != lifecycleAwait {
			t.Fatalf("unreadable log = %v, want the fail-closed wait", wait.Action)
		}
		e := &runExecutor{deps: runDeps{eventLog: base}}
		if err := e.persistObservedAwait(t.Context(), row, wait.Evidence); err != nil {
			t.Fatal(err)
		}
		if verdict := applyContinuityForTest(loggedSession(base, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: ciE0}); verdict.Action == lifecycleResume {
			t.Fatalf("unchanged E0 after the failed read = %v/%v, want its stall outcome kept", verdict.Action, verdict.Evidence)
		}
	})
	for name, write := range map[string]func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any){
		"session writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			e := &runExecutor{deps: runDeps{eventLog: log}}
			if err := e.persistObservedAwait(t.Context(), row, evidence); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run("T2 stays the known request through the "+name, func(t *testing.T) {
			log := startedLog()
			s := loggedSession(log, "head-1")
			observeLogged(t, s, log, t1, t1, t1, t1, t2)
			flaky := &failingReadLog{spyEventLog: log, fail: true}
			reader := &runSession{deps: runDeps{eventLog: flaky}, decisionPRHead: "head-1"}
			wait := applyContinuityForTest(reader, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: t1})
			if wait.Action != lifecycleAwait {
				t.Fatalf("unreadable log = %v, want the fail-closed wait", wait.Action)
			}
			reader.deps.eventLog = log
			write(t, log, reader, wait.Evidence)
			if verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: none}); verdict.Action != lifecycleResume {
				t.Fatalf("omitted T2 after the failed read = %v/%v, want T2's round to relaunch", verdict.Action, verdict.Evidence)
			}
		})
	}
}

// A partial ledger is merged against the resolved ledger, where a legacy
// request-less entry and its bound request are one stall: at the bound, a
// fail-closed wait on unchanged T1 evicts nothing.
func TestMergeConflictHold_PartialMergeUsesTheResolvedLedger(t *testing.T) {
	ciE0 := map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": "E0"}
	t1, none := mergeConflictEvidence("T1", "R1"), mergeConflictEvidence("")
	full := func(last map[string]any) []any {
		ledger := []any{resumeSignature(ciE0, "head-1")}
		for i := 0; len(ledger) < maxStalledResumes-1; i++ {
			ledger = append(ledger, resumeSignature(map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": fmt.Sprintf("old-%d", i)}, "head-1"))
		}
		return append(ledger, resumeSignature(last, "head-1"))
	}
	holds := map[string]func(at time.Time) []events.Event{
		"legacy hold bound to T1": func(at time.Time) []events.Event {
			return []events.Event{
				{Type: "run.resumed", RunID: "run", Timestamp: at, Payload: map[string]any{
					"gate": "merge-conflict", "review_request": map[string]any{"trigger_id": "T1", "head_sha": "head-1", "responses": []any{map[string]any{"id": "R1"}}},
				}},
				{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: full(none)}},
			}
		},
		"never-identified hold": func(at time.Time) []events.Event {
			return []events.Event{
				{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true, stalledResumesKey: full(none)}},
			}
		},
		"current-format T1 hold": func(at time.Time) []events.Event {
			return []events.Event{
				{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true,
					mergeConflictSignatureKey: resumeSignature(t1, "head-1"), stalledResumesKey: full(t1)}},
			}
		},
	}
	row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
	writers := map[string]func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any){
		"session writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			e := &runExecutor{deps: runDeps{eventLog: log}}
			if err := e.persistObservedAwait(t.Context(), row, evidence); err != nil {
				t.Fatal(err)
			}
		},
	}
	for holdName, hold := range holds {
		for writerName, write := range writers {
			for inputName, input := range map[string]map[string]any{"explicit T1": t1, "omitted T1": none} {
				if holdName == "never-identified hold" && inputName == "omitted T1" {
					continue // no request is known at all: nothing identifies T1
				}
				t.Run(holdName+"/"+writerName+"/"+inputName, func(t *testing.T) {
					for _, tc := range []struct {
						name     string
						latest   map[string]any
						relaunch bool
					}{
						{"unchanged E0 keeps its outcome", ciE0, false},
						{"explicit T1 waits", t1, false},
						{"omitted T1 waits", none, false},
						{"replacement T2 resumes", mergeConflictEvidence("T2", "R2"), true},
					} {
						at := time.Now()
						log := &spyEventLog{events: append([]events.Event{{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}}}, hold(at)...)}
						flaky := &failingReadLog{spyEventLog: log, fail: true}
						reader := &runSession{deps: runDeps{eventLog: flaky}, decisionPRHead: "head-1"}
						wait := applyContinuityForTest(reader, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: cloneLifecycleExtras(input)})
						if wait.Action != lifecycleAwait {
							t.Fatalf("unreadable log = %v, want the fail-closed wait", wait.Action)
						}
						reader.deps.eventLog = log
						write(t, log, reader, wait.Evidence)
						verdict := applyContinuityForTest(loggedSession(log, "head-1"), "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.latest})
						if got := verdict.Action == lifecycleResume; got != tc.relaunch {
							t.Fatalf("%s: verdict = %v/%v, want relaunch=%v", tc.name, verdict.Action, verdict.Evidence, tc.relaunch)
						}
					}
				})
			}
		}
	}
}

// The partial merge uses the decision's own equivalence: a legacy CI stall
// without an execution identity already covers current CI evidence on the
// head, so it keeps its slot; a different identified execution stays a
// distinct stall.
func TestMergeConflictHold_PartialMergeUsesSignatureEquivalence(t *testing.T) {
	conflict := mergeConflictEvidence("T1", "R1")
	legacyCI := map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1"}
	ciWith := func(id string) map[string]any {
		return map[string]any{"gate": "ci-failure", "reason": "CI_FAILURE", "head_sha": "head-1", "ci_execution_id": id}
	}
	row := RowSpec{IssueNumber: 42, RunID: "run", Branches: map[int]string{42: "b"}, BaseBranch: "main", BatchID: "batch"}
	writers := map[string]func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any){
		"session writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			s.emitAwait(t.Context(), "run", AgentRunResult{Branch: "b"}, evidence)
		},
		"batch writer": func(t *testing.T, log *spyEventLog, s *runSession, evidence map[string]any) {
			e := &runExecutor{deps: runDeps{eventLog: log}}
			if err := e.persistObservedAwait(t.Context(), row, evidence); err != nil {
				t.Fatal(err)
			}
		},
	}
	full := func(newest map[string]any) []any {
		ledger := []any{resumeSignature(conflict, "head-1")}
		for i := 0; len(ledger) < maxStalledResumes-1; i++ {
			ledger = append(ledger, resumeSignature(mergeConflictEvidence(fmt.Sprintf("X%d", i), "R"), fmt.Sprintf("head-x%d", i)))
		}
		return append(ledger, resumeSignature(newest, "head-1"))
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				newest      map[string]any
				observed    map[string]any
				conflictHas bool
			}{
				{"equivalent legacy CI keeps its slot", legacyCI, ciWith("E1"), true},
				{"a different execution is a distinct stall", ciWith("E5"), ciWith("E6"), false},
			} {
				at := time.Now()
				log := &spyEventLog{events: []events.Event{
					{Type: "run.started", RunID: "run", Timestamp: at, Payload: map[string]any{"branch": "b"}},
					{Type: "run.await", RunID: "run", Timestamp: at, Payload: map[string]any{"await": true, "resume_stalled": true,
						mergeConflictSignatureKey: resumeSignature(conflict, "head-1"), stalledResumesKey: full(tc.newest)}},
				}}
				flaky := &failingReadLog{spyEventLog: log, fail: true}
				reader := &runSession{deps: runDeps{eventLog: flaky}, decisionPRHead: "head-1"}
				wait := applyContinuityForTest(reader, "b", "run", lifecycleVerdict{Action: lifecycleResume, Evidence: tc.observed})
				if wait.Action != lifecycleAwait {
					t.Fatalf("%s: unreadable log = %v, want the fail-closed wait", tc.name, wait.Action)
				}
				reader.deps.eventLog = log
				write(t, log, reader, wait.Evidence)
				stalled, _, err := latestContinuityEvidence(log, "run")
				if err != nil {
					t.Fatal(err)
				}
				if got := slices.Contains(stalled, resumeSignature(conflict, "head-1")); got != tc.conflictHas {
					t.Fatalf("%s: conflict stall kept = %v, want %v (ledger %d entries)", tc.name, got, tc.conflictHas, len(stalled))
				}
				if !tc.conflictHas && !slices.Contains(stalled, resumeSignature(tc.observed, "head-1")) {
					t.Fatalf("%s: the distinct execution was not recorded", tc.name)
				}
			}
		})
	}
}
