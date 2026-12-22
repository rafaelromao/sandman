package batch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// Runner-shortage recovery (issue #3036). A verified GitHub-hosted runner
// shortage on the current head is not a code defect, so the runtime, not the
// implementor, reruns the failed jobs of that workflow attempt. One 24-hour
// window opens at the first verification. The first rerun is immediate, a
// further rerun waits ten minutes and needs fresh shortage evidence on a newer
// execution, and an intent is recorded before every request so a possibly
// committed request is never replayed. The window lives in its own durable
// events, so it survives the ordinary CI wait that follows a replacement.
const (
	ciShortageRecoveryKey      = "ci_shortage_recovery"
	ciShortageRecoveryProtocol = "ci-shortage-recovery/v1"
	ciShortageRecoveryGate     = "ci-shortage-recovery"
	ciShortageRecoveryReason   = "CI_RUNNER_SHORTAGE"
	ciRerunRefusedReason       = "CI_RERUN_REFUSED"
	ciShortageWindowEvent      = "ci.shortage_recovery.window_opened"
	ciShortageStatusEvent      = "ci.shortage_recovery.status_check"
	ciShortageIntentEvent      = "ci.shortage_recovery.rerun_intent"
	ciShortageOutcomeEvent     = "ci.shortage_recovery.rerun_outcome"
	ciShortageRetiredEvent     = "ci.shortage_recovery.binding_retired"
)

var ciShortageRecoverySpec = recoverySpec{
	Key:        ciShortageRecoveryKey,
	Protocol:   ciShortageRecoveryProtocol,
	Gate:       ciShortageRecoveryGate,
	Operation:  "ci-shortage-recovery",
	Interval:   ciRecoveryInterval,
	Bound:      24 * time.Hour,
	Components: []github.StatusComponent{github.ComponentActions},
}

// ciShortageExecution is the durable identity of one Actions execution.
type ciShortageExecution struct {
	Repository  string `json:"repository"`
	PullRequest int    `json:"pull_request"`
	BaseRefName string `json:"base_ref_name"`
	BaseSHA     string `json:"base_sha"`
	HeadSHA     string `json:"head_sha"`
	WorkflowID  int64  `json:"workflow_id"`
	Event       string `json:"event"`
	RunID       int64  `json:"run_id"`
	RunNumber   int64  `json:"run_number"`
	Attempt     int    `json:"attempt"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
}

func ciShortageExecutionFrom(execution github.ManagedCIExecution) ciShortageExecution {
	return ciShortageExecution(execution)
}

func (e ciShortageExecution) managed() github.ManagedCIExecution {
	return github.ManagedCIExecution(e)
}

type ciShortagePRBinding struct {
	repository, head, baseRef, baseSHA string
	number                             int
}

func (e ciShortageExecution) prBinding() ciShortagePRBinding {
	return ciShortagePRBinding{strings.ToLower(e.Repository), strings.ToLower(e.HeadSHA),
		e.BaseRefName, strings.ToLower(e.BaseSHA), e.PullRequest}
}

func (e ciShortageExecution) id() string {
	return fmt.Sprintf("actions:%d:%d:%d", e.WorkflowID, e.RunID, e.Attempt)
}

// follows reports whether e is a newer execution of the same workflow than
// earlier: a higher attempt of the same run, or a later run.
func (e ciShortageExecution) follows(earlier ciShortageExecution) bool {
	if e.WorkflowID != earlier.WorkflowID {
		return false
	}
	if e.RunID == earlier.RunID {
		return e.Attempt > earlier.Attempt
	}
	return e.RunNumber > earlier.RunNumber
}

// ciShortageIntent is a rerun request that was about to be sent for one source
// execution. Outcome is empty until the request's result is recorded.
type ciShortageIntent struct {
	ID                   string              `json:"id"`
	Source               ciShortageExecution `json:"source"`
	StartedUnixSeconds   int64               `json:"started_unix_seconds"`
	RequestByUnixSeconds int64               `json:"request_by_unix_seconds,omitempty"`
	Outcome              string              `json:"outcome,omitempty"`
}

// blocks reports whether the intent forbids a request for source: an intent
// whose request may have reached GitHub blocks its source and anything older.
func (i ciShortageIntent) blocks(source ciShortageExecution) bool {
	switch github.ManagedCIRerunOutcome(i.Outcome) {
	case github.ManagedCIRerunNotSent, github.ManagedCIRerunStale:
		return false
	}
	return i.Source.WorkflowID == source.WorkflowID && !source.follows(i.Source)
}

// ciShortageRecord is the recovery state carried by every recovery event and
// wait, beside the window.
type ciShortageRecord struct {
	Issue                int                 `json:"issue"`
	Branch               string              `json:"branch"`
	Repository           string              `json:"repository"`
	PullRequest          int                 `json:"pull_request"`
	HeadSHA              string              `json:"head_sha"`
	Source               ciShortageExecution `json:"source"`
	ShortageChecks       []string            `json:"shortage_checks"`
	Writes               int                 `json:"rerun_requests"`
	LastWriteUnixSeconds int64               `json:"last_rerun_unix_seconds,omitempty"`
	// NotBeforeUnixSeconds defers the next request after a skipped interval,
	// without claiming that a request was sent.
	NotBeforeUnixSeconds int64                `json:"not_before_unix_seconds,omitempty"`
	LastOutcome          string               `json:"last_rerun_outcome,omitempty"`
	LastCause            string               `json:"last_rerun_cause,omitempty"`
	Replacement          *ciShortageExecution `json:"replacement,omitempty"`
	ReplacementObserved  int64                `json:"replacement_observed_unix_seconds,omitempty"`
	Intent               *ciShortageIntent    `json:"mutation_intent,omitempty"`
}

type ciShortageRecoveryState struct {
	Window recoveryWindow
	ciShortageRecord
}

func (s ciShortageRecoveryState) bound() time.Time { return s.Window.bound(ciShortageRecoverySpec) }

func (o *lifecycleObserver) replacementCIWaitEvidence(ctx context.Context, workDir string, pr *github.PR, head string, execution *github.ManagedCIExecution) (map[string]any, error) {
	started := o.runtimeNow
	if anchor := o.shortageAnchor; anchor != nil && anchor.ReplacementObserved > 0 {
		if retained := anchor.replacementForPR(pr, head); retained != nil &&
			managedCIExecutionIdentityMatches(*retained, *execution) {
			started = func() time.Time { return time.Unix(anchor.ReplacementObserved, 0) }
		}
	}
	return o.ciWaitEvidenceAt(ctx, workDir, pr, head, started, execution)
}

func (s ciShortageRecoveryState) matchesPR(pr *github.PR, head string) bool {
	return pr != nil && pr.Number == s.PullRequest &&
		strings.EqualFold(pr.HeadRefOid, s.HeadSHA) && strings.EqualFold(head, s.HeadSHA) &&
		pr.BaseRefName == s.Source.BaseRefName &&
		(pr.BaseRefOid == "" || strings.EqualFold(pr.BaseRefOid, s.Source.BaseSHA))
}

func (s ciShortageRecoveryState) replacementForPR(pr *github.PR, head string) *github.ManagedCIExecution {
	if !s.matchesPR(pr, head) || s.Replacement == nil ||
		!strings.EqualFold(pr.HeadRefOid, s.HeadSHA) || !strings.EqualFold(head, s.HeadSHA) ||
		pr.BaseRefName != s.Replacement.BaseRefName ||
		(pr.BaseRefOid != "" && !strings.EqualFold(pr.BaseRefOid, s.Replacement.BaseSHA)) {
		return nil
	}
	replacement := s.Replacement.managed()
	return &replacement
}

func (s ciShortageRecoveryState) lastWrite() time.Time {
	if s.LastWriteUnixSeconds <= 0 {
		return time.Time{}
	}
	return time.Unix(s.LastWriteUnixSeconds, 0).UTC()
}

// nextWrite is when the window may send its next request: at once before
// the first request, then an interval after the previous one.
func (s ciShortageRecoveryState) nextWrite() time.Time {
	next := s.Window.WindowStarted
	if last := s.lastWrite(); !last.IsZero() {
		next = last.Add(ciShortageRecoverySpec.Interval)
	}
	if s.NotBeforeUnixSeconds > 0 {
		if notBefore := time.Unix(s.NotBeforeUnixSeconds, 0).UTC(); notBefore.After(next) {
			next = notBefore
		}
	}
	return next
}

func (s ciShortageRecoveryState) payload() map[string]any {
	payload := ciShortageRecoverySpec.payload(s.Window)
	data, err := json.Marshal(s.ciShortageRecord)
	if err == nil {
		var record map[string]any
		if json.Unmarshal(data, &record) == nil {
			for key, value := range record {
				payload[key] = value
			}
		}
	}
	return payload
}

func ciShortageRecoveryFromEvidence(evidence map[string]any) (ciShortageRecoveryState, bool) {
	window, ok := ciShortageRecoverySpec.fromEvidence(evidence)
	if !ok {
		return ciShortageRecoveryState{}, false
	}
	data, err := json.Marshal(evidence[ciShortageRecoveryKey])
	if err != nil {
		return ciShortageRecoveryState{}, false
	}
	var record ciShortageRecord
	if json.Unmarshal(data, &record) != nil || record.PullRequest <= 0 ||
		strings.TrimSpace(record.HeadSHA) == "" || record.Source.RunID <= 0 || record.Source.Attempt <= 0 ||
		record.Source.WorkflowID <= 0 {
		return ciShortageRecoveryState{}, false
	}
	return ciShortageRecoveryState{Window: window, ciShortageRecord: record}, true
}

// ciShortageFold is the recovery state rebuilt from the Run's durable events,
// whatever its current wait.
type ciShortageFold struct {
	retired     map[ciShortagePRBinding]time.Time
	state       ciShortageRecoveryState
	predecessor *ciShortageRecoveryState
	// open reports a window for the same pull request and head.
	open bool
	// intents are this Run's and its continuation predecessors' requests.
	intents []ciShortageIntent
}

func (f ciShortageFold) blocked(source ciShortageExecution) (ciShortageIntent, bool) {
	for _, intent := range f.intents {
		if intent.blocks(source) {
			return intent, true
		}
	}
	return ciShortageIntent{}, false
}

// shortageRecoveryFold rebuilds the window for one pull-request head and every
// rerun intent of the Run and its `run.continued` lineage. A continuation
// starts its own window but inherits its predecessors' intents, so it cannot
// replay a request that may already have been committed.
func shortageRecoveryFold(log events.EventLog, runID string, pullRequest int, headSHA string) (ciShortageFold, error) {
	if log == nil || strings.TrimSpace(runID) == "" {
		return ciShortageFold{}, fmt.Errorf("runner-shortage recovery history is unavailable")
	}
	history, err := log.Read()
	if err != nil {
		return ciShortageFold{}, err
	}
	var fold ciShortageFold
	visited := map[string]bool{}
	retired := make(map[ciShortagePRBinding]time.Time)
	fold.retired = retired
	for current := runID; current != "" && !visited[current]; {
		visited[current] = true
		previous := ""
		intents := map[string]int{}
		var runIntents []ciShortageIntent
		var lastMatching *ciShortageRecoveryState
		var lastMatchingAt time.Time
		for _, event := range history {
			if event.RunID != current || event.Payload == nil {
				continue
			}
			if event.Type == "run.continued" {
				if candidate := stringField(event.Payload["previous_run_id"]); candidate != "" && candidate != current {
					if previous != "" && previous != candidate {
						return ciShortageFold{}, fmt.Errorf("runner-shortage recovery has ambiguous continuation history")
					}
					previous = candidate
				}
				continue
			}
			if _, present := event.Payload[ciShortageRecoveryKey]; !present {
				continue
			}
			state, valid := ciShortageRecoveryFromEvidence(event.Payload)
			if !valid {
				if strings.HasPrefix(event.Type, "ci.shortage_recovery.") {
					return ciShortageFold{}, fmt.Errorf("runner-shortage recovery evidence is invalid")
				}
				continue
			}
			switch event.Type {
			case ciShortageRetiredEvent:
				binding := state.Source.prBinding()
				if event.Timestamp.After(retired[binding]) {
					retired[binding] = event.Timestamp
				}
			case ciShortageIntentEvent:
				if state.Intent == nil || state.Intent.ID == "" {
					return ciShortageFold{}, fmt.Errorf("runner-shortage rerun intent is invalid")
				}
				intents[state.Intent.ID] = len(runIntents)
				runIntents = append(runIntents, *state.Intent)
			case ciShortageOutcomeEvent:
				id := stringField(event.Payload["intent_id"])
				index, known := intents[id]
				if !known {
					return ciShortageFold{}, fmt.Errorf("runner-shortage rerun outcome does not match an intent")
				}
				runIntents[index].Outcome = stringField(event.Payload["rerun_outcome"])
				if state.Intent != nil {
					runIntents[index].RequestByUnixSeconds = state.Intent.RequestByUnixSeconds
				}
			}
			if (pullRequest == 0 || state.PullRequest == pullRequest) &&
				(headSHA == "" || strings.EqualFold(strings.TrimSpace(state.HeadSHA), strings.TrimSpace(headSHA))) &&
				event.Type != ciShortageRetiredEvent &&
				!shortageBindingRetired(retired, state.Source.prBinding(), state.Window.WindowStarted) {
				lastMatching = &state
				lastMatchingAt = state.Window.WindowStarted
			}
		}
		if lastMatching != nil && shortageBindingRetired(retired, lastMatching.Source.prBinding(), lastMatchingAt) {
			lastMatching = nil
		}
		if lastMatching != nil {
			if current == runID {
				fold.state, fold.open = *lastMatching, true
			} else if fold.predecessor == nil {
				fold.predecessor = lastMatching
			}
		}
		fold.intents = append(fold.intents, runIntents...)
		if visited[previous] {
			return ciShortageFold{}, fmt.Errorf("runner-shortage recovery has cyclic continuation history")
		}
		current = previous
	}
	return fold, nil
}

func shortageBindingRetired(retired map[ciShortagePRBinding]time.Time, binding ciShortagePRBinding, established time.Time) bool {
	at, ok := retired[binding]
	return ok && !established.After(at)
}

// managedCIShortageCandidate is a verified current-head shortage the runtime
// may recover instead of spending implementor repair.
type managedCIShortageCandidate struct {
	Source       github.ManagedCIExecution
	ShortageJobs []github.ManagedCIFailureEvidence
	// Inconclusive reports that a replacement could not be ruled out.
	Inconclusive bool
}

type managedCIReplacementLookup interface {
	FindManagedCIReplacement(context.Context, github.ManagedCIExecution) (*github.ManagedCIExecution, error)
}

func managedCIShortageCandidateFor(
	failure managedCIFailureObservation,
	pr *github.PR,
	headSHA string,
) *managedCIShortageCandidate {
	if failure.IndependentFailure || len(failure.ReplacementFailures) > 0 || pr == nil ||
		!strings.EqualFold(strings.TrimSpace(pr.State), "open") ||
		strings.EqualFold(strings.TrimSpace(pr.StatusCheckRollup), "success") ||
		strings.TrimSpace(headSHA) == "" ||
		!strings.EqualFold(strings.TrimSpace(pr.HeadRefOid), strings.TrimSpace(headSHA)) ||
		ciRecoveryNeedsBaseMerge(pr) {
		return nil
	}
	if failure.Replacement != nil && len(failure.ReplacementShortages) > 0 {
		return &managedCIShortageCandidate{
			Source: *failure.Replacement, ShortageJobs: failure.ReplacementShortages,
			Inconclusive: failure.Unknown && failure.Source != nil &&
				!managedCIExecutionIdentityMatches(*failure.Source, *failure.Replacement),
		}
	}
	if !failure.VerifiedShortage || failure.Source == nil ||
		!strings.EqualFold(strings.TrimSpace(failure.Source.HeadSHA), strings.TrimSpace(headSHA)) ||
		failure.Replacement != nil && managedCIReplacementFollows(*failure.Source, *failure.Replacement) {
		return nil
	}
	return &managedCIShortageCandidate{
		Source:       *failure.Source,
		ShortageJobs: append([]github.ManagedCIFailureEvidence(nil), failure.ShortageFailures...),
		Inconclusive: failure.Unknown,
	}
}

// shortageRecoveryEligible reports whether the decided verdict is one the
// runtime-owned recovery replaces: ordinary CI repair, or a wait on GitHub
// caused by inconclusive replacement evidence.
func shortageRecoveryEligible(verdict lifecycleVerdict, candidate *managedCIShortageCandidate) bool {
	if verdict.Action == lifecycleResume && verdict.ciRepairRequired {
		return true
	}
	return verdict.Action == lifecycleAwait && (verdict.Kind == lifecycleVerdictGitHubUnavailable ||
		managedCIWaitIncludesExecution(verdict.Evidence, &candidate.Source))
}

func (o *lifecycleObserver) shortageRerunner() (github.ManagedCIRerunner, bool) {
	if o.deps.githubClient == nil {
		return nil, false
	}
	rerunner, ok := o.deps.githubClient.(github.ManagedCIRerunner)
	return rerunner, ok
}

// observeShortageRecovery owns one observation of a verified shortage: it
// opens or continues the window and sends at most one rerun request.
func (o *lifecycleObserver) observeShortageRecovery(
	ctx context.Context,
	request lifecycleObservationRequest,
	candidate managedCIShortageCandidate,
	decided lifecycleVerdict,
) lifecycleVerdict {
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	rerunner, ok := o.shortageRerunner()
	if !ok {
		return decided
	}
	source := ciShortageExecutionFrom(candidate.Source)
	fold, err := shortageRecoveryFold(o.deps.eventLog, request.RunID, source.PullRequest, source.HeadSHA)
	if err != nil {
		return ciShortageUnavailable(o.continuityTable(), request.Branch, err)
	}
	now := o.runtimeNow()
	state := fold.state
	if !fold.open {
		state = ciShortageRecoveryState{
			Window: recoveryWindow{WindowStarted: now, NextAttempt: now},
			ciShortageRecord: ciShortageRecord{
				Issue: o.issueNumber, Branch: request.Branch, Repository: source.Repository,
				PullRequest: source.PullRequest, HeadSHA: source.HeadSHA, Source: source,
			},
		}
	}
	state.Branch, state.Source = request.Branch, source
	state.ShortageChecks = ciShortageCheckNames(candidate.ShortageJobs)
	if !fold.open {
		if err := o.logShortageEvent(request, state, ciShortageWindowEvent, nil); err != nil {
			return ciShortageUnavailable(o.continuityTable(), request.Branch, err)
		}
	}
	if !now.Before(state.bound()) {
		state.LastCause = "the 24-hour recovery window ended without a passing replacement"
		return o.ciShortageExhausted(state)
	}
	if candidate.Inconclusive {
		// Without proof that no replacement exists, a request could duplicate
		// one already running. Re-read at the ordinary cadence instead.
		state.LastOutcome = "replacement-lookup-inconclusive"
		return o.ciShortageAwait(decided, state, now.Add(managedObservationInterval))
	}
	if intent, blocked := fold.blocked(source); blocked {
		// A request for this execution may already be committed: only read
		// GitHub until the replacement appears.
		state.Intent = &intent
		if intent.Outcome == "" {
			state.LastOutcome = "intent-unresolved-no-replay"
		}
		return o.ciShortageAwait(decided, state, o.shortageReadAfter(state, now))
	}
	state.Intent = nil
	for _, prior := range fold.intents {
		// The write cadence survives continuation independently of its new
		// deadline. A crash before recording the outcome also counts.
		if strings.EqualFold(prior.Source.Repository, source.Repository) &&
			prior.Source.PullRequest == source.PullRequest &&
			prior.Outcome != string(github.ManagedCIRerunNotSent) &&
			prior.Outcome != string(github.ManagedCIRerunStale) {
			state.LastWriteUnixSeconds = max(state.LastWriteUnixSeconds, prior.StartedUnixSeconds, prior.RequestByUnixSeconds)
		}
	}
	if next := state.nextWrite(); now.Before(next) {
		return o.ciShortageAwait(decided, state, next)
	}
	if !o.checkRecoveryStatus(ctx, ciShortageRecoverySpec, &state.Window, now) {
		if ctx.Err() != nil {
			return lifecycleVerdict{Action: lifecycleAborted}
		}
		state.LastOutcome = "skipped-github-actions-outage"
		// A skipped attempt counts toward the interval.
		state.NotBeforeUnixSeconds = now.Add(ciShortageRecoverySpec.Interval).Unix()
		if err := o.logShortageEvent(request, state, ciShortageStatusEvent, map[string]any{"status_decision": "skip"}); err != nil {
			state.LastCause = "status evidence write failed: " + err.Error()
		}
		return o.ciShortageAwait(decided, state, now.Add(ciShortageRecoverySpec.Interval))
	}
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	if err := o.logShortageEvent(request, state, ciShortageStatusEvent, map[string]any{"status_decision": "attempt"}); err != nil {
		state.LastOutcome = "status-evidence-write-failed"
		return o.ciShortageAwait(decided, state, now.Add(managedObservationInterval))
	}
	if reason := o.revalidateShortageSource(ctx, request, candidate); reason != "" {
		if ctx.Err() != nil {
			return lifecycleVerdict{Action: lifecycleAborted}
		}
		state.LastOutcome = reason
		return o.ciShortageAwait(decided, state, now.Add(managedObservationInterval))
	}
	now = o.runtimeNow()
	if !now.Before(state.bound()) {
		return o.ciShortageAwait(decided, state, state.bound())
	}
	requestBy := now.Add(min(time.Minute, state.bound().Sub(now)))
	intent := ciShortageIntent{ID: source.id(), Source: source, StartedUnixSeconds: now.Unix(),
		RequestByUnixSeconds: requestBy.Unix() + 1}
	state.Intent = &intent
	state.LastOutcome = "mutation-intent-recorded"
	if err := o.logShortageEvent(request, state, ciShortageIntentEvent, nil); err != nil {
		state.Intent = nil
		state.LastOutcome = "mutation-intent-write-failed"
		return o.ciShortageAwait(decided, state, now.Add(managedObservationInterval))
	}
	if ctx.Err() != nil {
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	remaining := requestBy.Sub(o.runtimeNow())
	if remaining <= 0 {
		return o.ciShortageAwait(decided, state, state.bound())
	}
	mutationCtx, cancel := context.WithTimeout(ctx, remaining)
	result := rerunner.RerunFailedManagedCIJobs(mutationCtx, candidate.Source)
	cancel()
	if ctx.Err() != nil {
		// The unresolved intent stays durable; it is never replayed.
		return lifecycleVerdict{Action: lifecycleAborted}
	}
	intent.Outcome = string(result.Outcome)
	state.LastOutcome, state.LastCause = string(result.Outcome), strings.TrimSpace(result.Cause)
	if result.Committed() {
		state.Writes++
		responseTime := o.runtimeNow()
		state.LastWriteUnixSeconds = responseTime.Unix()
		if responseTime.Nanosecond() != 0 {
			state.LastWriteUnixSeconds++
		}
		intent.RequestByUnixSeconds = state.LastWriteUnixSeconds
	}
	if result.Replacement != nil && managedCIReplacementFollows(candidate.Source, *result.Replacement) {
		replacement := ciShortageExecutionFrom(*result.Replacement)
		state.Replacement = &replacement
		state.ReplacementObserved = o.runtimeNow().Unix()
	}
	state.Intent = &intent
	if err := o.logShortageEvent(request, state, ciShortageOutcomeEvent, map[string]any{
		"intent_id": intent.ID, "rerun_outcome": intent.Outcome,
	}); err != nil {
		state.LastCause = strings.TrimSpace(state.LastCause + "; outcome evidence write failed: " + err.Error())
	}
	if result.Outcome == github.ManagedCIRerunRefused {
		return o.ciShortageRefused(state, result)
	}
	if !result.Committed() {
		state.Intent = nil
	}
	return o.ciShortageAwait(decided, state, now.Add(managedObservationInterval))
}

// shortageReadAfter schedules the next read while a possibly committed request
// awaits its replacement: the ordinary cadence for the first ten minutes,
// then every ten minutes.
func (o *lifecycleObserver) shortageReadAfter(state ciShortageRecoveryState, now time.Time) time.Time {
	if last := state.lastWrite(); last.IsZero() || now.Before(last.Add(ciShortageRecoverySpec.Interval)) {
		return now.Add(managedObservationInterval)
	}
	return now.Add(ciShortageRecoverySpec.Interval)
}

// revalidateShortageSource re-reads the pull request and the managed CI
// evidence immediately before a request. It returns why no request may be
// sent, or "" when the same verified shortage is still current.
func (o *lifecycleObserver) revalidateShortageSource(
	ctx context.Context,
	request lifecycleObservationRequest,
	candidate managedCIShortageCandidate,
) string {
	pr, err := o.lifecyclePRForBranch(ctx, request.Branch)
	if err != nil || pr == nil {
		return "pre-mutation-pr-revalidation-failed"
	}
	if !strings.EqualFold(strings.TrimSpace(pr.State), "open") ||
		!strings.EqualFold(strings.TrimSpace(pr.HeadRefOid), strings.TrimSpace(candidate.Source.HeadSHA)) ||
		strings.EqualFold(strings.TrimSpace(pr.StatusCheckRollup), "success") || ciRecoveryNeedsBaseMerge(pr) {
		return "pre-mutation-pull-request-changed"
	}
	if strings.TrimSpace(pr.BaseRefOid) == "" {
		resolved := *pr
		resolved.BaseRefOid = candidate.Source.BaseSHA
		pr = &resolved
	}
	failure := o.observeManagedCIFailure(ctx, pr, candidate.Source.HeadSHA, candidate.Source.Repository)
	if failure.IndependentFailure || len(failure.ReplacementFailures) > 0 {
		return "pre-mutation-confirmed-code-or-test-failure"
	}
	current := managedCIShortageCandidateFor(failure, pr, candidate.Source.HeadSHA)
	if lookup, ok := o.deps.githubClient.(managedCIReplacementLookup); ok {
		replacement, err := lookup.FindManagedCIReplacement(ctx, candidate.Source)
		if replacement != nil {
			return "pre-mutation-shortage-changed"
		}
		if err != nil {
			return "pre-mutation-replacement-lookup-inconclusive"
		}
		if current == nil && !failure.Unknown && failure.Source == nil {
			diagnosis := o.observeRetainedManagedCIExecutionFailure(ctx, candidate.Source)
			current = managedCIShortageCandidateFor(diagnosis, pr, candidate.Source.HeadSHA)
		}
	}
	switch {
	case current == nil:
		return "pre-mutation-shortage-changed"
	case current.Inconclusive:
		return "pre-mutation-replacement-lookup-inconclusive"
	case !managedCIExecutionIdentityMatches(current.Source, candidate.Source):
		return "pre-mutation-source-changed"
	}
	return ""
}

func ciShortageCheckNames(failures []github.ManagedCIFailureEvidence) []string {
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		names = append(names, strings.TrimSpace(failure.CheckName))
	}
	return names
}

func (o *lifecycleObserver) ciShortageAwait(decided lifecycleVerdict, state ciShortageRecoveryState, next time.Time) lifecycleVerdict {
	if bound := state.bound(); bound.Before(next) {
		next = bound
	}
	state.Window.NextAttempt = next
	evidence := map[string]any{
		"gate": ciShortageRecoveryGate, "await_reason": ciShortageRecoveryGate,
		"reason": ciShortageRecoveryReason, "branch": state.Branch,
		"pull_request": state.PullRequest, "head_sha": state.HeadSHA,
		ciShortageRecoveryKey: state.payload(),
		"next_action":         "wait for the runtime to rerun the failed jobs of the runner-shortage workflow attempt",
	}
	for _, key := range []string{"review_request", stalledResumesKey} {
		if value, ok := decided.Evidence[key]; ok {
			evidence[key] = value
		}
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciShortageRecoveryReason, cause: causeResolving},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: evidence}, lifecycleVerdict{},
	)
}

func (o *lifecycleObserver) ciShortageExhausted(state ciShortageRecoveryState) lifecycleVerdict {
	evidence := map[string]any{
		"reason":              ciRecoveryExhaustedReason,
		"external_gate":       ciShortageRecoveryGate,
		"next_action":         "inspect the GitHub-hosted runner shortage on the current-head workflow, rerun its failed jobs, and continue with `sandman run --continue`",
		"pull_request":        state.PullRequest,
		"head_sha":            state.HeadSHA,
		ciShortageRecoveryKey: state.payload(),
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRecoveryExhaustedReason, cause: causeFailure},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: map[string]any{"gate": ciShortageRecoveryGate}},
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

func (o *lifecycleObserver) ciShortageRefused(state ciShortageRecoveryState, result github.ManagedCIRerunResult) lifecycleVerdict {
	evidence := map[string]any{
		"reason":        ciRerunRefusedReason,
		"external_gate": ciShortageRecoveryGate,
		"workflow_id":   state.Source.WorkflowID,
		"workflow_run":  state.Source.RunID,
		"run_attempt":   state.Source.Attempt,
		"refusal_cause": strings.TrimSpace(result.Cause),
		"next_action": "GitHub refused to rerun the failed jobs: grant the token permission to rerun Actions " +
			"workflows or rerun the failed jobs in GitHub, then continue with `sandman run --continue`",
		"pull_request":        state.PullRequest,
		"head_sha":            state.HeadSHA,
		ciShortageRecoveryKey: state.payload(),
	}
	return o.applyContinuityDisposition(
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRerunRefusedReason, cause: causeFailure},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: map[string]any{"gate": ciShortageRecoveryGate}},
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

// ciShortageUnavailable applies the table's row for runner-shortage recovery
// history that could not be safely read or appended.
func ciShortageUnavailable(table continuityTable, branch string, err error) lifecycleVerdict {
	evidence := map[string]any{
		"gate": ciShortageRecoveryGate, "await_reason": ciShortageRecoveryGate, "branch": branch,
		"reason":            ciRecoveryStateUnavailableReason,
		"observation_error": "runner-shortage recovery history could not be safely read: " + err.Error(),
	}
	return continuityDisposition(table,
		continuityRow{gate: ciShortageRecoveryGate, reason: ciRecoveryStateUnavailableReason, cause: causeFailure},
		lifecycleVerdict{Action: lifecycleAwait, Evidence: evidence},
		lifecycleVerdict{Action: lifecycleFailure, Evidence: evidence},
	)
}

func (o *lifecycleObserver) logShortageEvent(
	request lifecycleObservationRequest,
	state ciShortageRecoveryState,
	eventType string,
	extras map[string]any,
) error {
	if o.deps.eventLog == nil {
		return fmt.Errorf("runner-shortage recovery event log is unavailable")
	}
	payload := map[string]any{
		"branch": request.Branch, "base_branch": o.baseBranch, "batch_id": o.batchID,
		ciShortageRecoveryKey: state.payload(),
	}
	for key, value := range extras {
		payload[key] = value
	}
	event := events.Event{
		Type: eventType, Timestamp: o.runtimeNow(), RunID: request.RunID,
		Issue: o.issueNumber, IssueRef: issueRef(o.issueNumber), Payload: payload,
	}
	if durable, ok := o.deps.eventLog.(interface{ LogDurable(events.Event) error }); ok {
		return durable.LogDurable(event)
	}
	return o.deps.eventLog.Log(event)
}
