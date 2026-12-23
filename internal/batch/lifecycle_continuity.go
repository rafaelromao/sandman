package batch

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// AFK continuity (issue #2916). A started Run whose pull request is open at
// its current head never becomes terminal-failed when the only missing
// evidence is review, CI, or a review request the runtime did not observe:
// it waits for external recovery or proceeds to merge. This file holds the
// two rules that enforce it where lifecycle decisions become results:
//
//   - a lifecycle relaunch that leaves the resume signature unchanged (no new
//     head, request, or response) is a stall. A stall or an exhausted relaunch
//     allowance on work the implementor owns and cannot resolve (merge work,
//     CI repair, review-request delivery, a blind round, informal feedback)
//     ends the Run with REMEDIATION_BUDGET_EXHAUSTED (#3001); on merge-conflict
//     repair, the expired CI wait and the idle gate it waits instead of failing;
//   - a lifecycle failure is terminal only when its reason is permanent.

const (
	resumeStalledReason     = "RESUME_STALLED"
	resumeStalledNextAction = "the last implementation relaunch produced no new pull-request head or review request; waiting for a new head, a new review response or request, or a resolved gate"
	stalledResumesKey       = "stalled_resumes"
	// mergeConflictSignatureKey carries, on run.resumed, the resolved
	// merge-conflict signature the relaunch acted on.
	mergeConflictSignatureKey = "merge_conflict_signature"
	// partialLedgerKey marks a wait whose stalled ledger was built without
	// reading the Run's history; writers merge it into the retained ledger
	// instead of replacing it, and never persist the marker.
	partialLedgerKey  = "stalled_resumes_partial"
	maxStalledResumes = 16

	// reviewFeedbackStalledReason ends a Run whose informal review feedback
	// relaunch left the head, the review request and its responses unchanged
	// (#2999): the implementor found nothing it could do, and no operation is
	// resolving the feedback. The evidence names the feedback in the retained
	// review request and the stalled resume signature under stalledResumeKey.
	reviewFeedbackStalledReason     = "REVIEW_FEEDBACK_STALLED"
	reviewFeedbackStalledNextAction = "inspect the stalled review feedback, address or answer it, then continue with `sandman run --continue`"
	stalledResumeKey                = "stalled_resume"
	stalledReasonKey                = "stalled_reason"
	stallRemediationNextAction      = "inspect the current pull-request remediation evidence and continue in a fresh session"
)

// resumeSignature identifies what a lifecycle relaunch is asked to act on:
// the selected gate and reason, the live pull-request head, and (where
// relevant) the review request and identities of its responses. A failed CI
// repair is scoped to its check execution instead: review delivery or approval
// does not advance that work. CI rollup and merge state are excluded so a
// flapping check cannot make the same evidence look new. A merge-conflict
// observation without its review request is resolved to the last known
// request by resolveMergeConflictSignature before it is compared.
func resumeSignature(extras map[string]any, liveHead string) string {
	gate, _ := extras["gate"].(string)
	reason, _ := extras["reason"].(string)
	head := strings.ToLower(strings.TrimSpace(liveHead))
	if head == "" {
		head, _ = extras["head_sha"].(string)
	}
	signature := map[string]any{"gate": gate, "reason": reason, "head": strings.ToLower(strings.TrimSpace(head))}
	if gate == "ci-failure" && reason == "CI_FAILURE" {
		if executionID := strings.TrimSpace(stringEvidence(extras, "ci_execution_id")); executionID != "" {
			signature["ci_execution_id"] = executionID
		}
	} else if request, ok := extras["review_request"]; ok {
		var decoded any
		if data, err := json.Marshal(request); err == nil && json.Unmarshal(data, &decoded) == nil {
			if object, ok := decoded.(map[string]any); ok {
				signature["trigger"] = object["trigger_id"]
			}
			ids := map[string]bool{}
			collectResponseIDs(decoded, ids)
			list := make([]string, 0, len(ids))
			for id := range ids {
				list = append(list, id)
			}
			sort.Strings(list)
			signature["responses"] = list
		}
	}
	if blind, ok := extras[blindReviewKey].(map[string]any); ok {
		signature["blind_response"] = blind["comment_id"]
		signature["blind_verdict"] = blind["verdict"]
	}
	data, _ := json.Marshal(signature)
	return string(data)
}

func collectResponseIDs(value any, ids map[string]bool) {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			if key == "id" {
				if id, ok := nested.(string); ok && strings.TrimSpace(id) != "" {
					ids[id] = true
				}
				continue
			}
			collectResponseIDs(nested, ids)
		}
	case []any:
		for _, nested := range typed {
			collectResponseIDs(nested, ids)
		}
	}
}

// stallsOnRepeat reports whether one unchanged relaunch already proves there
// is nothing to do. Review feedback the implementor addressed leaves a new
// head or a new request; a feedback relaunch that leaves neither found
// nothing to fix (the #2914 loop, where an approval read as feedback made the
// implementor ask for a formal review instead). Merge, CI and conflict work
// keep the documented in-session allowance, because those may need several
// attempts on the same head.
func stallsOnRepeat(extras map[string]any) bool {
	gate, _ := extras["gate"].(string)
	// Genuine requested changes keep their full relaunch allowance before
	// their terminal outcome.
	return gate == gateBlindReviewRequired || (gate == gateActionableFeedback && !formalChangesRequested(extras))
}

// formalChangesRequested reports genuine repair evidence: a formal
// CHANGES_REQUESTED review, a review daemon publication whose
// machine-readable verdict requests changes, or a daemon approval its own
// verdict sections contradict (an approval override, #2998). Only genuine
// requested changes keep a terminal outcome once the relaunch allowance cannot
// address them. The override is derived from the retained report; the
// approval_override flag next to it is evidence only.
func formalChangesRequested(extras map[string]any) bool {
	reason, _ := extras["reason"].(string)
	if reason == actionableFeedbackReason {
		return true
	}
	if reason != informalFeedbackReason {
		return false
	}
	for _, body := range retainedFeedbackBodies(extras) {
		if daemonRequestedChanges(body) {
			return true
		}
	}
	return false
}

// stalledAwaitExtras turns a resume the implementor cannot advance into a
// wait that remembers the stalled signature, so runtime observation does not
// relaunch on the same evidence. Earlier stalled signatures are kept so an
// oscillating decision stays bounded.
func stalledAwaitExtras(extras map[string]any, signature string, prior []string) map[string]any {
	wait := cloneLifecycleExtras(extras)
	wait["await"] = true
	wait["resume_stalled"] = true
	wait[stalledReasonKey] = wait["reason"]
	wait["reason"] = resumeStalledReason
	wait["next_action"] = resumeStalledNextAction
	wait[stalledResumesKey] = appendStalledResume(prior, signature)
	return wait
}

// stalledTerminalEvidence renders the terminal failure of a relaunch that
// stopped on a terminal row of the outcome table, the one place that chooses
// its reason. A stalled informal-feedback relaunch ends as
// REVIEW_FEEDBACK_STALLED and records the signature that stalled; every other
// row ends as the exhausted remediation budget. The result carries no wait
// marker, so the Run finishes instead of waiting.
func stalledTerminalEvidence(row continuityRow, evidence map[string]any, signature string) map[string]any {
	if row.cause == causeStall && row.gate == gateActionableFeedback && row.reason == informalFeedbackReason {
		failure := classifiedLifecycleFailureEvidence(row.gate, evidence, reviewFeedbackStalledReason, reviewFeedbackStalledNextAction)
		failure[stalledResumeKey] = signature
		return failure
	}
	if next, owned := exhaustedWorkNextActions[row.gate]; owned && row.reason != actionableFeedbackReason {
		failure := remediationBudgetFailureEvidence(row.gate, evidence, next)
		failure[stalledReasonKey] = stringEvidence(evidence, "reason")
		failure[stalledResumeKey] = signature
		if blind, ok := evidence[blindReviewKey]; ok {
			failure[blindReviewKey] = blind
		}
		return failure
	}
	return remediationBudgetFailureEvidence(row.gate, evidence, stallRemediationNextAction)
}

// exhaustedWorkNextActions names, for each owned-work gate that ends the Run
// when it stalls or uses up its relaunch allowance (#3001), what the operator
// fixes before continuing. A gate absent from the map ends with the generic
// remediation next action.
var exhaustedWorkNextActions = map[string]string{
	gateOwnedWorkRequired:   "no confirmed current-head review request was delivered: deliver one or fix what blocks its delivery, then continue with `sandman run --continue`",
	gateActionableFeedback:  "review feedback could not be addressed within the per-head relaunch allowance: inspect it, address or answer it, then continue with `sandman run --continue`",
	gateBlindReviewRequired: "the blind review round could not publish a current-head verdict: inspect the round and its publication, fix what blocks it, then continue with `sandman run --continue`",
	"ci-failure":            "CI repair could not make the current-head checks pass: inspect them with `gh pr checks`, fix the failure, then continue with `sandman run --continue`",
	gateReadyToMerge:        "merge work could not finish: inspect why the approved current head is not merged (required checks, mergeability, branch protection), fix it, then continue with `sandman run --continue`",
}

func appendStalledResume(prior []string, signature string) []any {
	list := make([]any, 0, len(prior)+1)
	for _, existing := range prior {
		if existing != signature {
			list = append(list, existing)
		}
	}
	list = append(list, signature)
	if len(list) > maxStalledResumes {
		list = list[len(list)-maxStalledResumes:]
	}
	return list
}

// stalledResumes reads the stalled signatures carried by an await payload.
func stalledResumes(payload map[string]any) []string {
	var list []string
	switch typed := payload[stalledResumesKey].(type) {
	case []any:
		for _, value := range typed {
			if signature, ok := value.(string); ok {
				list = append(list, signature)
			}
		}
	case []string:
		list = append(list, typed...)
	}
	return list
}

// latestStalledResumes folds the Run's events and returns the stalled
// signatures of its current wait. A read failure is returned so the caller
// fails closed: it keeps waiting rather than relaunching on evidence that may
// already have stalled.
func latestStalledResumes(log events.EventLog, runID string) ([]string, error) {
	stalled, _, err := latestContinuityEvidence(log, runID)
	return stalled, err
}

// latestContinuityEvidence also returns the newest merge-conflict review
// identity the Run recorded. Waits and relaunches carry it; the newest event
// in log order that carries it wins, so it survives later ordinary waits,
// relaunches on other gates and entry resumes, and never depends on
// timestamps (#3051).
func latestContinuityEvidence(log events.EventLog, runID string) (stalled []string, known string, err error) {
	if log == nil || strings.TrimSpace(runID) == "" {
		return nil, "", nil
	}
	list, err := log.Read()
	if err != nil {
		return nil, "", fmt.Errorf("read run lifecycle: %w", err)
	}
	found := false
	for _, state := range events.ProjectRunStates(list) {
		if state.RunID != runID {
			continue
		}
		found = true
		if state.AwaitEvent != nil {
			stalled = stalledResumes(state.AwaitEvent.Payload)
		}
	}
	if !found {
		return nil, "", nil
	}
	bindings := map[string]string{}
	for _, event := range list {
		if event.RunID != runID {
			continue
		}
		if signature, ok := event.Payload[mergeConflictSignatureKey].(string); ok && signature != "" {
			known = signature
		} else if signature := legacyResumedRequestSignature(event); signature != "" {
			known = signature
		}
		if event.Type == events.TypeRunAwait {
			bindRequestlessEntries(bindings, event.Payload, known)
		}
	}
	return identifyRequestlessHold(stalled, bindings), known, nil
}

// bindRequestlessEntries records, for each request-less merge-conflict entry
// a wait introduces into the stalled ledger, the request known at that point.
// An entry is bound once, when it first enters the ledger: a later wait that
// copies the ledger never rebinds it. A wait this binary wrote (it records
// its identity) resolves its entries when it writes them, so its new
// request-less entries had no known request and stay unbound.
func bindRequestlessEntries(bindings map[string]string, payload map[string]any, known string) {
	_, stamped := payload[mergeConflictSignatureKey]
	entries := stalledResumes(payload)
	// A binding lasts only while its entry stays in consecutive ledger
	// snapshots: an evicted entry that returns is bound at re-entry.
	for entry := range bindings {
		if !slices.Contains(entries, entry) {
			delete(bindings, entry)
		}
	}
	for _, entry := range entries {
		if _, seen := bindings[entry]; seen {
			continue
		}
		bindings[entry] = ""
		if held, ok := parseMergeConflictSignature(entry); ok && held.Trigger == nil && !stamped {
			if request, ok := parseMergeConflictSignature(known); ok && request.Trigger != nil && mergeConflictKey(request) == mergeConflictKey(held) {
				bindings[entry] = known
			}
		}
	}
}

// identifyRequestlessHold replaces each request-less merge-conflict entry of
// the current hold with the request it was bound to when it entered the
// ledger, as a hold an earlier binary wrote may lack it. The identified entry
// takes the original's slot, so the bounded ledger never grows and carrying
// it forward evicts no other stall.
func identifyRequestlessHold(stalled []string, bindings map[string]string) []string {
	out := make([]string, 0, len(stalled))
	for _, entry := range stalled {
		if bound := bindings[entry]; bound != "" {
			entry = bound
		}
		if !slices.Contains(out, entry) {
			out = append(out, entry)
		}
	}
	return out
}

// repairRound identifies the relaunch allowance in use, independently of
// resumeSignature. A new request can change the feedback evidence, but only
// a new head starts a fresh feedback allowance. Other gates use request and
// head; sameRepairRound decides when two of those rounds are the same.
func repairRound(evidence map[string]any, liveHead string) string {
	head := strings.ToLower(strings.TrimSpace(liveHead))
	if head == "" {
		head = strings.ToLower(strings.TrimSpace(stringEvidence(evidence, "head_sha")))
	}
	if stringEvidence(evidence, "gate") == gateActionableFeedback {
		return head
	}
	var trigger any
	if request, ok := evidence["review_request"]; ok {
		if data, err := json.Marshal(request); err == nil {
			var object map[string]any
			if json.Unmarshal(data, &object) == nil {
				trigger = object["trigger_id"]
			}
		}
	}
	return fmt.Sprintf("%s|%v", head, trigger)
}

// legacyResumedRequestSignature identifies the delegated review request a
// run.resumed written before merge_conflict_signature existed acted on, from
// its review_request and that request's head, in merge-conflict form. It
// returns "" when the event carries no such request.
func legacyResumedRequestSignature(event events.Event) string {
	if event.Type != events.TypeRunResumed {
		return ""
	}
	request, ok := event.Payload["review_request"].(map[string]any)
	if !ok {
		return ""
	}
	head, _ := request["head_sha"].(string)
	if strings.TrimSpace(head) == "" {
		return ""
	}
	signature := resumeSignature(map[string]any{"gate": "merge-conflict", "reason": "MERGE_CONFLICT", "review_request": request}, head)
	if parsed, ok := parseMergeConflictSignature(signature); !ok || parsed.Trigger == nil {
		return ""
	}
	return signature
}

// knownRoundRequest resolves a request-less repair round to the request known
// for its head, from the same ordered sources as the hold decision (this
// session, the Run's recorded identity, then the recorded hold), so a
// round charged while the request was omitted is that request's round and
// only a round with no known identity adopts the first request seen.
func (s *runSession) knownRoundRequest(round, recorded string, stalled []string) string {
	// A head-only round is the feedback allowance, one per head whatever the
	// request; it is never resolved to a request.
	if !strings.Contains(round, "|") {
		return round
	}
	head, trigger := splitRepairRound(round)
	if trigger != noRoundTrigger {
		return round
	}
	for _, candidate := range []string{s.latestMergeConflictSignature, recorded} {
		if parsed, ok := parseMergeConflictSignature(candidate); ok && parsed.Trigger != nil && parsed.Head == head {
			return fmt.Sprintf("%s|%v", head, parsed.Trigger)
		}
	}
	for _, known := range s.knownMergeConflictRequests {
		if parsed, ok := parseMergeConflictSignature(known); ok && parsed.Trigger != nil && parsed.Head == head {
			return fmt.Sprintf("%s|%v", head, parsed.Trigger)
		}
	}
	// Fallback, as for the hold decision: the newest identified entry of the
	// recorded hold.
	for i := len(stalled) - 1; i >= 0; i-- {
		if parsed, ok := parseMergeConflictSignature(stalled[i]); ok && parsed.Trigger != nil && parsed.Head == head {
			return fmt.Sprintf("%s|%v", head, parsed.Trigger)
		}
	}
	return round
}

// resolvedRepairRound keys a merge-conflict relaunch allowance by the same
// resolved review request its stall decision uses, so relaunches on
// request-less observations are charged to the request they stand for and a
// replacement request starts a fresh round (#3051). Other rounds are returned
// unchanged.
func resolvedRepairRound(signature, round string) string {
	parsed, ok := parseMergeConflictSignature(signature)
	if !ok || parsed.Trigger == nil {
		return round
	}
	head, _ := splitRepairRound(round)
	return fmt.Sprintf("%s|%v", head, parsed.Trigger)
}

// sameRepairRound reports whether two repair rounds share one relaunch
// allowance. A round without a review request on the same head is the same
// round as one with a request: the observer attaches the PR's request to some
// observations and drops it at expiry boundaries on others, which is not new
// work (#3051). A different request or a new head is a new round.
func sameRepairRound(previous, current string) bool {
	if previous == current {
		return true
	}
	previousHead, previousTrigger := splitRepairRound(previous)
	currentHead, currentTrigger := splitRepairRound(current)
	return previousHead == currentHead && (previousTrigger == noRoundTrigger || currentTrigger == noRoundTrigger)
}

// adoptedRepairRound returns the round to remember when an observation shows
// the first request on a head whose round began without one: that request is
// the round's request from now on, so a different one later is a new round.
// It returns "" when nothing is adopted.
func adoptedRepairRound(previous, current string) string {
	previousHead, previousTrigger := splitRepairRound(previous)
	currentHead, currentTrigger := splitRepairRound(current)
	if previous != "" && previousHead == currentHead && previousTrigger == noRoundTrigger && currentTrigger != noRoundTrigger {
		return current
	}
	return ""
}

// specificRepairRound returns the round to remember after a relaunch: the
// current one, unless it only lacks the review request the previous round on
// the same head carried. Keeping that request lets a later different request
// start a new round.
func specificRepairRound(previous, current string) string {
	previousHead, previousTrigger := splitRepairRound(previous)
	currentHead, currentTrigger := splitRepairRound(current)
	if previousHead == currentHead && currentTrigger == noRoundTrigger && previousTrigger != noRoundTrigger {
		return previous
	}
	return current
}

// noRoundTrigger is how repairRound renders a round without a review request.
const noRoundTrigger = "<nil>"

func splitRepairRound(round string) (head, trigger string) {
	head, trigger, found := strings.Cut(round, "|")
	if !found {
		return round, noRoundTrigger
	}
	return head, trigger
}

// reviewFeedbackAllowance is shared by the active row's sequential executor
// entries and observations. It is not restored from persisted evidence.
type reviewFeedbackAllowance struct {
	usedByHead  map[string]int
	hasLaunched bool
}

func (a *reviewFeedbackAllowance) usedFor(head string) int {
	if a == nil {
		return 0
	}
	return a.usedByHead[head]
}

func (a *reviewFeedbackAllowance) charge(head string) {
	if a.usedByHead == nil {
		a.usedByHead = make(map[string]int)
	}
	a.usedByHead[head]++
}

// continuityHoldPayload reports a wait entered by the AFK-continuity rules
// (a stalled relaunch or a continuity hold). Such a wait has no operation
// deadline: its recovery identity is the Run itself.
func continuityHoldPayload(payload map[string]any) bool {
	stalled, _ := payload["resume_stalled"].(bool)
	hold, _ := payload["continuity_hold"].(bool)
	return stalled || hold
}

func continuityHoldOperation(runID string) string {
	return "hold:" + runID
}

// ownedWorkHold is the continuity hold for owned work nothing can advance. It
// remembers the owned-work signature so observation does not relaunch the
// implementor on the same evidence.
func (s *runSession) ownedWorkHold(extras map[string]any, signature string, stalled []string) map[string]any {
	external, _ := extras["external_gate"].(string)
	hold := continuityHold(extras, external)
	hold[stalledResumesKey] = appendStalledResume(stalled, signature)
	return hold
}

func containsSignature(list []string, signature string) bool {
	for _, existing := range list {
		if resumeSignaturesEquivalent(existing, signature) {
			return true
		}
	}
	return false
}

// The observer attaches the PR's review request to some merge-conflict
// observations and drops it at expiry boundaries on others (#3051). On an
// unchanged head an observation without the request therefore means the last
// request known for that head, not "no request": resolveMergeConflictSignature
// fills it in before any stall, round or hold decision, so every recorded
// signature carries the identity its round acted on and is compared strictly.
// Blind publication identity is never filled in or relaxed.

// mergeConflictKey groups merge-conflict signatures that differ only by their
// delegated review request. The known request belongs to the pull-request
// head (and blind publication), not to a gate.
func mergeConflictKey(parsed mergeConflictSignature) string {
	return fmt.Sprintf("%s|%v|%v", parsed.Head, parsed.BlindResponse, parsed.BlindVerdict)
}

// learnReviewRequest records the delegated review request a relaunch decision
// on any other gate carries as the request known for its head. Only
// relaunches define it: a wait acts on nothing, and may still carry a request
// a newer one replaced. It is the request known for the head, so a later
// merge-conflict observation that omits it, and the relaunch allowance that
// gates share on the head, resolve to the same request (#3051). Merge-conflict
// observations learn inside resolveMergeConflictSignature instead, after the
// first-request check.
func (s *runSession) learnReviewRequest(evidence map[string]any) {
	if stringEvidence(evidence, "gate") == "merge-conflict" {
		return
	}
	if _, ok := evidence["review_request"]; !ok {
		return
	}
	asConflict := cloneLifecycleExtras(evidence)
	asConflict["gate"] = "merge-conflict"
	asConflict["reason"] = "MERGE_CONFLICT"
	signature := resumeSignature(asConflict, s.decisionPRHead)
	parsed, ok := parseMergeConflictSignature(signature)
	if !ok || parsed.Trigger == nil {
		return
	}
	if s.knownMergeConflictRequests == nil {
		s.knownMergeConflictRequests = make(map[string]string)
	}
	s.knownMergeConflictRequests[mergeConflictKey(parsed)] = signature
	s.latestMergeConflictSignature = signature
}

// resolveMergeConflictSignature returns the signature a merge-conflict
// observation stands for, and whether its request is the first one ever known
// for the head. A request-less observation takes the last known request: the
// session's own, else (after a restart) the newest identity the Run recorded,
// else the newest identified entry of the recorded hold. With no request ever known, the first one seen cannot be told
// apart from the retained request returning, so firstIdentity lets it match a
// request-less hold once; it is then recorded and compared strictly.
func (s *runSession) resolveMergeConflictSignature(signature string, stalled []string, recorded string) (resolved string, firstIdentity bool) {
	parsed, ok := parseMergeConflictSignature(signature)
	if !ok {
		return signature, false
	}
	key := mergeConflictKey(parsed)
	known := s.knownMergeConflictRequests[key]
	if known == "" {
		if latest, ok := parseMergeConflictSignature(recorded); ok && latest.Trigger != nil && mergeConflictKey(latest) == key {
			known = recorded
		}
	}
	if known == "" {
		for _, existing := range stalled {
			held, ok := parseMergeConflictSignature(existing)
			if ok && held.Trigger != nil && mergeConflictKey(held) == key {
				known = existing
			}
		}
	}
	if parsed.Trigger == nil {
		if known != "" {
			s.latestMergeConflictSignature = known
			return known, false
		}
		return signature, false
	}
	// The request is recorded as known only once the decision acts on it
	// (commitMergeConflictRequest): an observation that merely matches a
	// hold may carry a request a newer one replaced.
	s.pendingMergeConflictRequest = signature
	return signature, known == ""
}

// commitMergeConflictRequest records the merge-conflict request the decision
// resolved as the request known for its head. It runs when the decision
// relaunches on it, or when it is the first request ever known for the head,
// which waits once but is recorded so a different one later is progress.
func (s *runSession) commitMergeConflictRequest() {
	signature := s.pendingMergeConflictRequest
	s.pendingMergeConflictRequest = ""
	parsed, ok := parseMergeConflictSignature(signature)
	if !ok || parsed.Trigger == nil {
		return
	}
	if s.knownMergeConflictRequests == nil {
		s.knownMergeConflictRequests = make(map[string]string)
	}
	s.knownMergeConflictRequests[mergeConflictKey(parsed)] = signature
	s.latestMergeConflictSignature = signature
}

// mergePartialLedger applies the entries of a ledger built without the Run's
// history to the resolved retained ledger (the one continuity decisions use,
// where a legacy entry and its bound request are one stall), keeping its
// order and bounds, and removes the partial marker. A ledger without the
// marker is returned unchanged.
func mergePartialLedger(resolved []string, known string, observed map[string]any) map[string]any {
	if partial, _ := observed[partialLedgerKey].(bool); !partial {
		return observed
	}
	merged := cloneLifecycleExtras(observed)
	delete(merged, partialLedgerKey)
	ledger := slices.Clone(resolved)
	for _, entry := range stalledResumes(observed) {
		entry = resolveRequestlessEntry(entry, known, ledger)
		if isFirstRequestAlias(entry, known, ledger) {
			// The same in-place adoption as a readable decision (#3051).
			ledger = stalledResumes(map[string]any{stalledResumesKey: replaceRequestlessEntries(ledger, entry)})
			continue
		}
		// The decision's own equivalence: evidence it already treats as
		// stalled keeps its existing slot (#3051).
		if !containsSignature(ledger, entry) {
			ledger = stalledResumes(map[string]any{stalledResumesKey: appendStalledResume(ledger, entry)})
		}
	}
	list := make([]any, len(ledger))
	for i, entry := range ledger {
		list[i] = entry
	}
	merged[stalledResumesKey] = list
	return merged
}

// isFirstRequestAlias reports whether an explicit merge-conflict entry is the
// first request ever known for its key while the ledger still holds that
// key's request-less entry: it is that entry's identity, not a new stall.
func isFirstRequestAlias(entry, known string, ledger []string) bool {
	parsed, ok := parseMergeConflictSignature(entry)
	if !ok || parsed.Trigger == nil || slices.Contains(ledger, entry) {
		return false
	}
	key := mergeConflictKey(parsed)
	if request, ok := parseMergeConflictSignature(known); ok && request.Trigger != nil && mergeConflictKey(request) == key {
		return false
	}
	requestless := false
	for _, existing := range ledger {
		held, ok := parseMergeConflictSignature(existing)
		if !ok || mergeConflictKey(held) != key {
			continue
		}
		if held.Trigger != nil {
			return false
		}
		requestless = true
	}
	return requestless
}

// resolveRequestlessEntry gives a request-less merge-conflict entry the
// request it stands for, so it is compared with the stall it aliases rather
// than taking a second slot: the Run's known request for the same key, else
// the ledger's newest identified entry for that key. An explicit request, or
// an entry with no known request, is returned unchanged.
func resolveRequestlessEntry(entry, known string, ledger []string) string {
	parsed, ok := parseMergeConflictSignature(entry)
	if !ok || parsed.Trigger != nil {
		return entry
	}
	key := mergeConflictKey(parsed)
	if request, ok := parseMergeConflictSignature(known); ok && request.Trigger != nil && mergeConflictKey(request) == key {
		return known
	}
	for i := len(ledger) - 1; i >= 0; i-- {
		if held, ok := parseMergeConflictSignature(ledger[i]); ok && held.Trigger != nil && mergeConflictKey(held) == key {
			return ledger[i]
		}
	}
	return entry
}

// replaceRequestlessEntries returns the ledger with the request-less
// merge-conflict entries a first request stands for replaced, in place, by
// that request's signature. The ledger keeps its length and order.
func replaceRequestlessEntries(stalled []string, signature string) []any {
	parsed, ok := parseMergeConflictSignature(signature)
	out := make([]any, 0, len(stalled))
	replaced := false
	for _, existing := range stalled {
		if held, isConflict := parseMergeConflictSignature(existing); ok && isConflict && held.Trigger == nil && mergeConflictKey(held) == mergeConflictKey(parsed) {
			if replaced {
				continue
			}
			existing, replaced = signature, true
		}
		out = append(out, existing)
	}
	if !replaced {
		return appendStalledResume(stalled, signature)
	}
	return out
}

// firstIdentityMatchesHold reports whether a request-less hold exists for the
// same merge-conflict evidence, which the first request ever known for the
// head stands for.
func firstIdentityMatchesHold(stalled []string, signature string) bool {
	parsed, ok := parseMergeConflictSignature(signature)
	if !ok {
		return false
	}
	for _, existing := range stalled {
		held, ok := parseMergeConflictSignature(existing)
		if ok && held.Trigger == nil && mergeConflictKey(held) == mergeConflictKey(parsed) {
			return true
		}
	}
	return false
}

type mergeConflictSignature struct {
	Gate          string `json:"gate"`
	Reason        string `json:"reason"`
	Head          string `json:"head"`
	Trigger       any    `json:"trigger"`
	BlindResponse any    `json:"blind_response"`
	BlindVerdict  any    `json:"blind_verdict"`
}

func parseMergeConflictSignature(signature string) (mergeConflictSignature, bool) {
	var parsed mergeConflictSignature
	if json.Unmarshal([]byte(signature), &parsed) != nil || parsed.Gate != "merge-conflict" {
		return mergeConflictSignature{}, false
	}
	return parsed, true
}

// resumeSignaturesEquivalent preserves historical stalled signatures while
// comparing failed-CI work by its actual identity. Older signatures included
// review trigger/response identities; those fields never advance CI repair.
// If an older signature has no CI execution identity, retain its hold
// conservatively because there is no baseline from which to prove progress.
// It is pairwise and strict for merge-conflict signatures, which are resolved
// to their known review request first (resolveMergeConflictSignature).
func resumeSignaturesEquivalent(left, right string) bool {
	if left == right {
		return true
	}
	var a, b struct {
		Gate          string `json:"gate"`
		Reason        string `json:"reason"`
		Head          string `json:"head"`
		CIExecutionID string `json:"ci_execution_id"`
	}
	if json.Unmarshal([]byte(left), &a) != nil || json.Unmarshal([]byte(right), &b) != nil {
		return false
	}
	if a.Gate != "ci-failure" || b.Gate != "ci-failure" || a.Reason != "CI_FAILURE" || b.Reason != "CI_FAILURE" {
		return false
	}
	if a.Head != b.Head {
		return false
	}
	return a.CIExecutionID == "" || b.CIExecutionID == "" || a.CIExecutionID == b.CIExecutionID
}

// lifecycleFailureReasons is the failure-reason view of the continuity
// outcome table: reason -> permanent. A permanent reason may end a Run whose
// pull request is open; a recoverable one holds instead.
var lifecycleFailureReasons = continuityOutcomes.failureReasons()

// lifecycleFailureRecoverable reports whether a lifecycle failure reason
// holds instead of terminating a Run whose pull request is open at its
// current head. Unknown reasons are permanent: a new terminal reason must be
// classified in the outcome table, and the continuity contract enforces that.
func lifecycleFailureRecoverable(reason string) bool {
	return continuityOutcomes.outcome(continuityRow{reason: reason, cause: causeFailure}) != outcomeTerminal
}

// failureContinuity applies the classified failure outcome only when the
// failure belongs to the current open pull-request head. Completion failures,
// closed/stale pull requests and unknown reasons remain terminal.
func failureContinuity(table continuityTable, decision lifecycleDecision, failure map[string]any, pr *github.PR, head string) (lifecycleVerdict, bool) {
	if decision.action != lifecycleFailure || decision.completionFailure ||
		pr == nil || !strings.EqualFold(strings.TrimSpace(pr.State), "open") ||
		strings.TrimSpace(head) == "" ||
		!strings.EqualFold(strings.TrimSpace(pr.HeadRefOid), strings.TrimSpace(head)) {
		return lifecycleVerdict{}, false
	}
	cause := decision.cause
	if cause == "" {
		cause = causeFailure
	}
	row := continuityRow{reason: stringEvidence(failure, "reason"), cause: cause}
	if cause != causeFailure {
		row.gate = string(decision.gate)
	}
	if table.outcome(row) != outcomeHold {
		return lifecycleVerdict{}, false
	}
	return lifecycleVerdict{
		Action:   lifecycleAwait,
		Evidence: continuityHold(failure, string(decision.gate)),
	}, true
}

// idleGateAwaitsReview reports an idle-gate owned-work outcome whose only
// missing evidence is a review nobody has requested through Sandman: no
// delegated review command applies and no formal CHANGES_REQUESTED review is
// outstanding. The pull request's current head must be known.
func idleGateAwaitsReview(extras map[string]any) bool {
	reason, _ := extras["reason"].(string)
	decision, _ := extras["review_decision"].(string)
	head, _ := extras["expected_head_sha"].(string)
	return reason == idleGateReason && strings.TrimSpace(head) != "" &&
		!strings.EqualFold(strings.TrimSpace(decision), "CHANGES_REQUESTED")
}

// continuityHold turns a recoverable lifecycle failure into a wait. The
// extras keep the failure's evidence; the wait carries its gate.
func continuityHold(failure map[string]any, gate string) map[string]any {
	wait := cloneLifecycleExtras(failure)
	if wait == nil {
		wait = map[string]any{}
	}
	if gate == "" {
		gate, _ = wait["external_gate"].(string)
	}
	if gate == "" {
		gate = string(lifecycleGatePending)
	}
	wait["gate"] = gate
	wait["await"] = true
	wait["continuity_hold"] = true
	return wait
}
