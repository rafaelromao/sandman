package events

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// RunState projects a run's lifecycle from the append-only event log.
type RunState struct {
	RunID    string
	Started  Event
	Finished *Event
	// activeDuration stores completed active segments. activeSince is set only
	// while the current lifecycle phase is executing, so await time is never
	// included in elapsed duration.
	activeDuration time.Duration
	activeSince    time.Time
	// firstStartedAt identifies this RunID's first execution admission. Started
	// retains the latest admission event for ownership, recovery and metadata.
	firstStartedAt time.Time
	// ownerBatchID is folded from accepted lifecycle evidence in append order.
	// Terminal observation retains ownership without starting a new time segment.
	ownerBatchID string
	// AwaitEvent records the most recent run.await event for a run that
	// is awaiting external progress (CI, review, decision publication).
	// When set, the run is active (Finished is nil) and the event's
	// payload carries await_reason, branch, base_branch, and optional
	// review_request. Consumers read AwaitReason() and
	// AwaitReviewRequest() for the structured fields.
	AwaitEvent *Event
	// awaiting reports whether the most recently projected lifecycle event
	// puts the active run in an await phase. AwaitEvent is intentionally
	// retained separately as historical evidence for diagnostics.
	awaiting bool
	// ResumedEvent records the most recent run.resumed event for a run
	// whose agent session was relaunched in-session with request-scoped
	// review evidence (actionable feedback or a ready-to-merge
	// approval). When set, the run stays active (Finished is nil);
	// Started and AwaitEvent are preserved. Consumers read
	// ResumeReason() for the structured reason.
	ResumedEvent *Event
	// CapacityQueuedEvent records the latest resolved continuation that is
	// waiting for an execution slot. It is historical evidence, like AwaitEvent;
	// capacityQueued describes whether it is the current non-terminal phase.
	CapacityQueuedEvent *Event
	capacityQueued      bool
	// Retries holds every run.retry event emitted against this run, in
	// input (events.jsonl) order. It is the projection's view of the
	// retry timeline; state-level helpers (LiveAttempt,
	// LastRetryReason) and any future consumer (e.g. the active-row
	// chip) read it directly so both code paths agree. The slice is
	// append-only — run.started and run.continued reset Finished but
	// never reset Retries — because the orchestrator emits a
	// run.retry only after the matching run.started (see ADR-0035
	// for the projection rule).
	Retries []Event
}

// ProjectRunStates folds events into run states keyed by run ID.
func ProjectRunStates(events []Event) []RunState {
	states := make(map[string]*RunState)
	order := make([]string, 0, len(events))

	getOrCreate := func(runID string) *RunState {
		if state, ok := states[runID]; ok {
			return state
		}
		state := &RunState{RunID: runID}
		states[runID] = state
		order = append(order, runID)
		return state
	}

	for _, event := range events {
		if event.RunID == "" {
			continue
		}
		state := getOrCreate(event.RunID)
		switch event.Type {
		case TypeRunStarted:
			if state.IsTerminal() {
				continue
			}
			state.accumulateActiveUntil(event.Timestamp)
			if state.firstStartedAt.IsZero() {
				state.firstStartedAt = event.Timestamp
			}
			state.Started = event
			state.Finished = nil
			state.awaiting = false
			state.capacityQueued = false
			state.activeSince = event.Timestamp
		case TypeRunContinued:
			if state.IsTerminal() {
				continue
			}
			// RunID, not batch ownership, identifies the execution clock.
			// Paused segments are already closed and cannot count as active time.
			state.accumulateActiveUntil(event.Timestamp)
			if state.firstStartedAt.IsZero() {
				state.firstStartedAt = event.Timestamp
			}
			state.Started = event
			state.Finished = nil
			state.awaiting = false
			state.capacityQueued = false
			state.activeSince = event.Timestamp
		case TypeRunBlocked:
			if state.IsTerminal() {
				continue
			}
			state.accumulateActiveUntil(event.Timestamp)
			if !state.HasStarted() {
				state.Started = event
			}
			finished := event
			state.Finished = &finished
			state.awaiting = false
			state.capacityQueued = false
			state.activeSince = time.Time{}
		case TypeRunQueued:
			if state.HasStarted() || state.IsTerminal() {
				// A stale admission event cannot return execution to its initial
				// queue or replace an existing terminal decision.
				continue
			}
			state.Started = event
			// New admission is explicitly unfinished. Untagged append-only
			// historical rows retain their terminal placeholder interpretation.
			initial, _ := payloadBool(event.Payload, "initial_admission")
			terminal, _ := payloadBool(event.Payload, "terminal_placeholder")
			if !initial || terminal {
				finished := event
				state.Finished = &finished
			}
			state.awaiting = false
			state.capacityQueued = false
			state.activeDuration = 0
			state.activeSince = time.Time{}
		case TypeRunAwait:
			if state.IsTerminal() {
				continue
			}
			// run.await is a non-terminal event: it records that the run
			// is awaiting external progress (CI, review, decision
			// publication) without consuming retries or holding capacity.
			// The run stays active (Finished is not set).
			state.accumulateActiveUntil(event.Timestamp)
			awaitEvent := event
			state.AwaitEvent = &awaitEvent
			state.awaiting = true
			state.capacityQueued = false
		case TypeRunCapacityQueued:
			if state.IsTerminal() {
				continue
			}
			// Persist scheduler readiness without returning a started run to
			// its initial queue. A started continuation stays waiting until
			// execution resumes; an unstarted row remains queued for admission.
			state.accumulateActiveUntil(event.Timestamp)
			queuedEvent := event
			state.CapacityQueuedEvent = &queuedEvent
			if state.Started.RunID == "" {
				state.Started = event
			}
			state.awaiting = false
			state.capacityQueued = true
		case TypeRunResumed:
			// run.resumed is a non-terminal event: it records that the
			// run relaunched its agent session in-session with
			// request-scoped review evidence (actionable feedback or a
			// ready-to-merge approval). The run stays active (Finished
			// is not set); Started and AwaitEvent are preserved.
			resumeEvent := event
			state.ResumedEvent = &resumeEvent
			if state.Finished == nil {
				if state.awaiting || state.activeSince.IsZero() {
					state.activeSince = event.Timestamp
				}
				state.awaiting = false
				state.capacityQueued = false
			}
		case TypeRunFinished, TypeRunAborted, TypeRunCancelled:
			if state.IsTerminal() {
				continue
			}
			state.accumulateActiveUntil(event.Timestamp)
			finished := event
			state.Finished = &finished
			state.awaiting = false
			state.capacityQueued = false
		case TypeRunRetry:
			if state.IsTerminal() {
				continue
			}
			state.Retries = append(state.Retries, event)
			if state.awaiting || state.capacityQueued {
				state.activeSince = event.Timestamp
			}
			state.awaiting = false
			state.capacityQueued = false
		}
		switch event.Type {
		case TypeRunStarted, TypeRunContinued, TypeRunQueued, TypeRunAwait, TypeRunCapacityQueued, TypeRunBlocked, TypeRunFinished, TypeRunAborted, TypeRunCancelled:
			if id, ok := payloadString(event.Payload, "batch_id"); ok && id != "" {
				state.ownerBatchID = id
			}
		}
	}

	runs := make([]RunState, 0, len(order))
	for _, runID := range order {
		runs = append(runs, *states[runID])
	}
	return runs
}

// IssueLabel returns the human-facing issue label for the run.
func (r RunState) IssueLabel() string {
	if r.IsReview() && r.RunID != "" {
		return r.RunID
	}
	if r.IsPromptOnly() {
		return "prompt-only"
	}
	return fmt.Sprintf("#%d", r.IssueNumber())
}

// IssueNumber returns the GitHub issue number, if any.
func (r RunState) IssueNumber() int {
	if r.Started.IssueRef != nil {
		return *r.Started.IssueRef
	}
	if r.Finished != nil && r.Finished.IssueRef != nil {
		return *r.Finished.IssueRef
	}
	if r.Started.Issue != 0 {
		return r.Started.Issue
	}
	if r.Finished != nil {
		return r.Finished.Issue
	}
	return 0
}

// IsPromptOnly reports whether the run was started without issue data.
func (r RunState) IsPromptOnly() bool {
	return r.IssueNumber() == 0 && r.Started.IssueRef == nil && (r.Finished == nil || r.Finished.IssueRef == nil)
}

// IsPortalHidden reports whether runtime metadata marks this run as internal
// and therefore absent from the portal projection.
func (r RunState) IsPortalHidden() bool {
	if hidden, ok := payloadBool(r.Started.Payload, "portal_hidden"); ok && hidden {
		return true
	}
	if r.Finished != nil {
		if hidden, ok := payloadBool(r.Finished.Payload, "portal_hidden"); ok && hidden {
			return true
		}
	}
	return false
}

// IsReview reports whether the run was tagged as a review-agent run. The
// orchestrator sets payload["review"] = true on the run.started (and
// run.finished) event when the batch was issued by `sandman review`
// (the review daemon). Implementation runs leave the key absent.
func (r RunState) IsReview() bool {
	if flag, ok := payloadBool(r.Started.Payload, "review"); ok && flag {
		return true
	}
	if r.Finished != nil {
		if flag, ok := payloadBool(r.Finished.Payload, "review"); ok && flag {
			return true
		}
	}
	return false
}

// RunKind returns the taxonomy tag for the run as a string. It is the
// canonical reader for the run's kind ("review", "prompt-only", or
// "issue"). It mirrors the IsReview / IsPromptOnly predicates so each
// branch matches the corresponding helper.
func (r RunState) RunKind() string {
	if r.IsReview() {
		return "review"
	}
	if r.IsPromptOnly() {
		return "prompt-only"
	}
	return "issue"
}

// IsActive reports whether the run has not finished yet.
func (r RunState) IsActive() bool {
	return !r.IsTerminal()
}

// IsTerminal is the lifecycle completion predicate for all readers and artifact
// operations. Completion comes from a terminal event, not a status label:
// unstarted placeholders and ready admissions can both be labelled queued.
// The zero state (no lifecycle evidence) is never terminal.
func (r RunState) IsTerminal() bool {
	return r.Finished != nil
}

// HasStarted reports actual execution admission, never an initial queue or an
// artifact snapshot. It remains true through external and capacity waits.
func (r RunState) HasStarted() bool {
	return r.Started.Type == TypeRunStarted || r.Started.Type == TypeRunContinued
}

// ReadRunStates reads the authoritative event projection, keyed by RunID.
// Missing IDs remain unknown; callers must not fall back to artifact snapshots.
func ReadRunStates(log EventLog) (map[string]RunState, error) {
	if log == nil {
		return nil, fmt.Errorf("read run lifecycle: event log is required")
	}
	list, err := log.Read()
	if err != nil {
		return nil, fmt.Errorf("read run lifecycle: %w", err)
	}
	states := make(map[string]RunState)
	for _, state := range ProjectRunStates(list) {
		states[state.RunID] = state
	}
	return states, nil
}

// IsAwaiting reports whether a run is waiting for external progress.
// It does not infer state from AwaitEvent alone because that
// event remains available after a continuation or resume for diagnostics.
func (r RunState) IsAwaiting() bool {
	return r.IsActive() && r.awaiting
}

// IsCapacityQueued reports whether a non-terminal continuation is waiting for
// execution capacity after its external gate resolved.
func (r RunState) IsCapacityQueued() bool {
	return r.IsActive() && r.capacityQueued
}

// Status returns the terminal status, or the waiting/admission status of a
// durable capacity continuation. Once started, a run never returns to queued.
func (r RunState) Status() string {
	if r.IsAwaiting() {
		return "waiting"
	}
	if r.IsCapacityQueued() {
		if r.HasStarted() {
			return "waiting"
		}
		return RunStatusQueued.String()
	}
	if r.IsActive() && r.Started.Type == TypeRunQueued {
		return RunStatusQueued.String()
	}
	return runStatusFromFinished(r.Finished).String()
}

// runStatusFromFinished maps a finished event to the corresponding
// RunStatus, preserving the exact input→string contract the portal
// and orchestrator rely on. An unfinished run maps to RunStatusZero
// (String() == ""); a run.blocked event maps to RunStatusBlocked; a
// run.queued event to RunStatusQueued; run.aborted, plus legacy
// run.cancelled for back-compat, to RunStatusAborted; any other type (typically
// run.finished) reads the payload's status field verbatim, mapping
// named strings to their named constants and unknown strings to
// RunStatusUnknown (which String()-round-trips the raw value).
func runStatusFromFinished(finished *Event) RunStatus {
	if finished == nil {
		return RunStatusZero
	}
	switch finished.Type {
	case TypeRunBlocked:
		return RunStatusBlocked
	case TypeRunQueued:
		return RunStatusQueued
	case TypeRunAborted, TypeRunCancelled:
		return RunStatusAborted
	}
	status, _ := finished.Payload["status"].(string)
	return RunStatusFromPayload(status)
}

// Branch returns the run branch from the first event that recorded one.
func (r RunState) Branch() string {
	if r.IsCapacityQueued() && r.CapacityQueuedEvent != nil {
		if branch, ok := payloadString(r.CapacityQueuedEvent.Payload, "branch"); ok && branch != "" {
			return branch
		}
	}
	if branch, ok := payloadString(r.Started.Payload, "branch"); ok && branch != "" {
		return branch
	}
	if r.Finished != nil {
		if branch, ok := payloadString(r.Finished.Payload, "branch"); ok && branch != "" {
			return branch
		}
	}
	return ""
}

// BatchID returns the current event-derived owner, including slot-free finishes.
func (r RunState) BatchID() string {
	if r.ownerBatchID != "" {
		return r.ownerBatchID
	}
	if r.IsCapacityQueued() && r.CapacityQueuedEvent != nil {
		if id, ok := payloadString(r.CapacityQueuedEvent.Payload, "batch_id"); ok && id != "" {
			return id
		}
	}
	if r.IsAwaiting() && r.AwaitEvent != nil {
		if id, ok := payloadString(r.AwaitEvent.Payload, "batch_id"); ok && id != "" {
			return id
		}
	}
	if id, ok := payloadString(r.Started.Payload, "batch_id"); ok && id != "" {
		return id
	}
	if r.Finished != nil {
		if id, ok := payloadString(r.Finished.Payload, "batch_id"); ok && id != "" {
			return id
		}
	}
	return ""
}

// Duration returns the active execution time between start and finish. Time
// spent in an await phase is excluded.
func (r RunState) Duration() time.Duration {
	if r.Finished == nil || r.Started.Timestamp.IsZero() || r.Finished.Timestamp.IsZero() {
		return 0
	}
	return r.DurationAt(r.Finished.Timestamp)
}

// StartedAt returns the first execution admission for this RunID, independent
// of subsequent continuation ownership. Unstarted placeholders retain their
// admission timestamp, including projections constructed without folded events.
func (r RunState) StartedAt() time.Time {
	if !r.firstStartedAt.IsZero() {
		return r.firstStartedAt
	}
	return r.Started.Timestamp
}

// DurationAt returns the active execution time observed at at. An awaiting
// run is frozen at the accumulated active time; an active run includes the
// current segment through at. Terminal runs are capped at their terminal event.
func (r RunState) DurationAt(at time.Time) time.Duration {
	if r.Started.Timestamp.IsZero() || at.IsZero() {
		return 0
	}
	if r.Finished != nil && !r.Finished.Timestamp.IsZero() && at.After(r.Finished.Timestamp) {
		at = r.Finished.Timestamp
	}

	duration := r.activeDuration
	if !r.awaiting && !r.capacityQueued && !r.activeSince.IsZero() && at.After(r.activeSince) {
		duration += at.Sub(r.activeSince)
	}
	return duration.Round(time.Second)
}

// ExecutionClock returns the completed active duration and the start of the
// current active segment. A zero segment start means the run is waiting,
// capacity-queued, or terminal, so callers must keep the returned baseline
// frozen instead of interpolating from a lifecycle start timestamp.
func (r RunState) ExecutionClock() (time.Duration, time.Time) {
	baseline := r.activeDuration.Round(time.Second)
	if r.Finished != nil || r.awaiting || r.capacityQueued {
		return baseline, time.Time{}
	}
	return baseline, r.activeSince
}

func (r *RunState) accumulateActiveUntil(at time.Time) {
	if r.awaiting || r.activeSince.IsZero() {
		return
	}
	if at.After(r.activeSince) {
		r.activeDuration += at.Sub(r.activeSince)
	}
	r.activeSince = time.Time{}
}

// RetriesTotal returns the configured retry count from the finished payload.
func (r RunState) RetriesTotal() int {
	if r.Finished == nil {
		return 0
	}
	v, _ := payloadInt(r.Finished.Payload, "retries_total")
	return v
}

// RetriesDone returns the count of retries actually executed by the run
// (initial run excluded), read from the `retries_done` key of the
// finished-run payload (run.finished / run.aborted). At terminal time
// it matches the active-row `LiveAttempt` value for the same run, so
// the active row and the finished row render the same number for the
// same run — `emitTerminal` in `internal/batch/run_session.go` writes
// `retries_done` as `AgentRunResult.RetriesTotal - 1`, while
// `LiveAttempt` returns the equivalent value computed from the live
// `run.retry` stream. Returns 0 when the run has not finished yet, or
// when the finished payload omits the key (legacy shapes).
func (r RunState) RetriesDone() int {
	if r.Finished == nil {
		return 0
	}
	v, _ := payloadInt(r.Finished.Payload, "retries_done")
	return v
}

// LiveAttempt returns the count of retries that have actually occurred
// (initial run excluded), reading from the projected Retries slice so
// the answer is meaningful before `run.finished` is written. The
// orchestrator's `run.retry` payload carries `attempt` as the
// about-to-start 1-indexed attempt number, where the loop counter
// starts at 0 for the initial run — so the i-th retry event writes
// `attempt: i+1`. This helper therefore walks the slice and reports
// the maximum `attempt - 1`, with each candidate clamped at 0 so a
// malformed payload (`attempt: 0` or any non-positive value) cannot
// drag the running best below 0 and cannot produce a negative retry
// count. At terminal time it matches `RetriesDone` for the same run,
// so the active row and the finished row render the same number for
// the same run. Returns 0 when no retries exist.
func (r RunState) LiveAttempt() int {
	best := 0
	for _, event := range r.Retries {
		v, ok := payloadInt(event.Payload, "attempt")
		if !ok {
			continue
		}
		retries := v - 1
		if retries < 0 {
			retries = 0
		}
		if retries > best {
			best = retries
		}
	}
	return best
}

// LastRetryReason returns the `reason` of the most recent `run.retry`
// event. "Most recent" means the event with the largest Timestamp; ties
// are broken by last-encountered in the events.jsonl file order (which
// is the order in ProjectRunStates saw the events, and the order the
// Retries slice is built in). Returns "" when no retries exist, or when
// the most recent retry payload omits the `reason` key (the current
// orchestrator shape; this is intentional — the helper is reader-side,
// and the writer-side fix is a separate concern).
func (r RunState) LastRetryReason() string {
	var latest *Event
	for i := range r.Retries {
		event := r.Retries[i]
		if latest == nil || !event.Timestamp.Before(latest.Timestamp) {
			copy := event
			latest = &copy
		}
	}
	if latest == nil {
		return ""
	}
	if latest.Payload == nil {
		return ""
	}
	v, _ := latest.Payload["reason"].(string)
	return v
}

// AwaitReason returns the await reason from the most recent run.await
// event payload, or "" if the run is not in an await state.
func (r RunState) AwaitReason() string {
	if r.AwaitEvent == nil {
		return ""
	}
	v, _ := payloadString(r.AwaitEvent.Payload, "await_reason")
	return v
}

// AwaitReviewRequest returns the review_request map from the most
// recent run.await event payload, or nil if absent. The returned map
// is a direct reference to the payload value; callers must not mutate
// it.
func (r RunState) AwaitReviewRequest() map[string]any {
	if r.AwaitEvent == nil {
		return nil
	}
	if r.AwaitEvent.Payload == nil {
		return nil
	}
	v, ok := r.AwaitEvent.Payload["review_request"]
	if !ok {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

// ResumeReason returns the reason from the most recent run.resumed
// event payload ("feedback" or "approval"), or "" if the run has no
// resume event.
func (r RunState) ResumeReason() string {
	if r.ResumedEvent == nil {
		return ""
	}
	v, _ := payloadString(r.ResumedEvent.Payload, "reason")
	return v
}

// ContextExhausted reports terminal context exhaustion from the finished
// event. The marker is deliberately event-derived so a successful clean retry
// does not retain stale cause state in a mutable run record.
func (r RunState) ContextExhausted() bool {
	if r.Finished == nil {
		return false
	}
	v, _ := payloadBool(r.Finished.Payload, "context_exhausted")
	return v
}

func payloadString(payload map[string]any, key string) (string, bool) {
	if payload == nil {
		return "", false
	}
	v, ok := payload[key]
	if !ok {
		return "", false
	}
	str, ok := v.(string)
	return str, ok
}

func payloadBool(payload map[string]any, key string) (bool, bool) {
	if payload == nil {
		return false, false
	}
	v, ok := payload[key]
	if !ok {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		return b == "true", true
	}
	return false, false
}

func payloadInt(payload map[string]any, key string) (int, bool) {
	if payload == nil {
		return 0, false
	}
	v, ok := payload[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		if n > int64(math.MaxInt) || n < int64(math.MinInt) {
			return 0, false
		}
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		if n != math.Trunc(n) {
			return 0, false
		}
		if n > float64(math.MaxInt) || n < float64(math.MinInt) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		if i > int64(math.MaxInt) || i < int64(math.MinInt) {
			return 0, false
		}
		return int(i), true
	}
	return 0, false
}
