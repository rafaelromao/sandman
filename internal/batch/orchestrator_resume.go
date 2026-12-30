package batch

import (
	"context"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// defaultAwaitResumeMax bounds in-session agent relaunches per session when
// runSessionOptions.awaitResumeMax is zero (the production default).
const defaultAwaitResumeMax = 3

// Entry re-evaluation machinery for resuming agent work on PR lifecycle
// transitions (issue #2595). A session that re-enters a run whose PR gate is
// already resolvable must not launch the agent blindly: a merely pending gate
// emits run.await and ends without launching, while a ready-to-merge or
// actionable-feedback gate relaunches the agent with the request-scoped
// evidence (the entry launch IS the resume).

// isEntryResumeCandidate reports whether the session should re-evaluate the
// external gate before its first agent launch. Continuation sessions always
// qualify; fresh sessions qualify when the worktree still carries retained
// review artifacts from an earlier run.
func (s *runSession) isEntryResumeCandidate(workDir string) bool {
	if s.mode == ModeContinue {
		return true
	}
	return reviewTimeoutArtifactsPresent(workDir)
}

// resumeEvidenceFor builds the request-scoped evidence envelope handed to a
// resumed agent session. extras carries the gate outcome (gate, reason,
// next_action, and any retained review_request); the live PR supplies the
// current pull-request facts when the gate outcome did not already carry
// them.
func (s *runSession) resumeEvidenceFor(ctx context.Context, branch string, extras map[string]any) map[string]any {
	evidence := map[string]any{}
	for k, v := range extras {
		evidence[k] = v
	}
	switch evidenceGate(evidence) {
	case gateReadyToMerge:
		setDefaultEvidence(evidence, "outcome", string(gateReadyToMerge))
		setDefaultEvidence(evidence, "reason", string(reviewApprovedReason))
		setDefaultEvidence(evidence, "next_action", "revalidate current-head approval, CI, and mergeability, then execute the normal pull-request merge gate")
	case gateActionableFeedback:
		setDefaultEvidence(evidence, "outcome", string(gateActionableFeedback))
		setDefaultEvidence(evidence, "reason", string(actionableFeedbackReason))
		setDefaultEvidence(evidence, "next_action", actionableFeedbackNextAction)
	case gatePRHeadChanged:
		setDefaultEvidence(evidence, "outcome", string(gatePRHeadChanged))
		setDefaultEvidence(evidence, "reason", string(prHeadReconcileRequiredReason))
		setDefaultEvidence(evidence, "next_action", "safely reconcile the implementation worktree to the exact current pull-request head, then revalidate review, CI, and mergeability")
	}
	if s.deps.github.client != nil {
		if pr, err := s.deps.github.client.FindPRByBranch(ctx, branch); err == nil && pr != nil {
			if _, ok := evidence["pull_request"]; !ok {
				evidence["pull_request"] = pr.Number
			}
			if _, ok := evidence["head_sha"]; !ok {
				evidence["head_sha"] = pr.HeadRefOid
			}
		}
	}
	return evidence
}

func setDefaultEvidence(evidence map[string]any, key string, value any) {
	if _, ok := evidence[key]; !ok {
		evidence[key] = value
	}
}

// resumePromptFor composes the attempt prompt for a resumed session: the
// preserved task content with the request-scoped evidence attached, wrapped
// in the canonical continuation prompt. Without evidence the output is
// byte-identical to today's continuation.
func (s *runSession) resumePromptFor(taskContent string, evidence map[string]any, reviewTimeout int, ciRepairRequired bool) string {
	directive := prompt.TaskDirectiveNone
	switch {
	case ciRepairRequired:
		directive = prompt.TaskDirectiveCIRemediation
	case approvalOverrideInEvidence(evidence):
		directive = prompt.TaskDirectiveApprovalOverride
	case s.reviewRequestOwed(evidence):
		directive = prompt.TaskDirectiveReviewRequest
	}
	return prompt.ContinuationTaskPromptWithReviewSettings(
		prompt.TaskWithReviewEvidenceAndDirective(taskContent, evidence, directive),
		s.renderCfg.ReviewCommand, s.renderCfg.ReviewCommandSet, reviewTimeout,
	)
}

// reviewRequestOwed reports whether the evidence relaunches the implementor for
// a missing review request that the current start's review command asks for.
func (s *runSession) reviewRequestOwed(evidence map[string]any) bool {
	return evidenceReason(evidence) == reviewRequestRequiredReason && strings.TrimSpace(s.renderCfg.ReviewCommand) != ""
}

// supersedeSavedStep replaces the implementor's Next Step when the relaunch is
// for an owed review request: an implementor follows its own saved step before
// the evidence, so a step naming another review path would repeat it. A Task
// whose Next Step cannot be located keeps it.
func (s *runSession) supersedeSavedStep(workDir, taskContent string, evidence map[string]any) string {
	if !s.reviewRequestOwed(evidence) {
		return taskContent
	}
	nonce, ok := readTaskNonce(workDir)
	if !ok {
		return taskContent
	}
	return prompt.SupersedeNextStep(taskContent, nonce, prompt.ReviewRequestNextStep)
}

// tryEntryResume re-evaluates the external gate at session entry for resume
// candidates. It returns (result, started, handled): handled is true only
// when the session ended at entry (immediate run.await without launching);
// when the gate is resume-worthy, the entry launch prompt is prepared and
// handled is false so the caller proceeds with the normal launch flow.
func (s *runSession) tryEntryResume(ctx context.Context, branch string, wt sandbox.Sandbox, logPath, runID string) (AgentRunResult, bool, bool) {
	if !s.isEntryResumeCandidate(wt.WorkDir()) || s.deps.github.client == nil {
		return AgentRunResult{}, false, false
	}
	hostPathsReady := s.restoreHostPathsBeforeExternalGate(wt)
	verdict := newLifecycleObserver(s).Observe(ctx, lifecycleObservationRequest{
		WorkDir: wt.WorkDir(), Branch: branch, RunID: runID,
		HostPathsReady: hostPathsReady, AttemptStatus: "success",
	})
	if !verdict.handled() {
		return AgentRunResult{}, false, false
	}
	if verdict.Action == lifecycleFailure && verdict.ImplementorWork {
		// An idle gate at session entry means nobody is resolving yet and
		// the next step is implementor-owned work (push, create the PR,
		// request review): launch the agent instead of terminalizing or
		// waiting, so the session can perform it (issue #2743). A session
		// that exits with the work still undone fails at the post-agent
		// decision.
		return AgentRunResult{}, false, false
	}
	if verdict.terminal() {
		result := AgentRunResult{
			IssueNumber:  s.issueNumber,
			Issue:        issueRef(s.issueNumber),
			Status:       verdict.status(),
			Branch:       branch,
			RetriesTotal: 1,
		}
		result.Status = s.finishDecidedTerminal(ctx, runID, result, verdict.Evidence, wt, branch)
		return result, true, true
	}
	if verdict.Action != lifecycleAwait && verdict.Action != lifecycleResume {
		return AgentRunResult{}, false, false
	}
	if verdict.Action == lifecycleAwait {
		result := AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "await", Branch: branch, RetriesTotal: 1}
		if !s.opts.foregroundLifecycle {
			result.Status = s.emitAwait(ctx, runID, result, verdict.Evidence)
			return result, true, true
		}
		s.emitAwait(ctx, runID, result, verdict.Evidence)
		verdict = newLifecycleObserver(s).waitForTransition(ctx, lifecycleObservationRequest{
			WorkDir: wt.WorkDir(), Branch: branch, RunID: runID,
			HostPathsReady: hostPathsReady, AttemptStatus: result.Status,
		}, result, verdict)
		if verdict.Action == lifecycleResume {
			return s.prepareEntryResume(ctx, wt, branch, runID, verdict)
		}
		result.Status = verdict.status()
		if verdict.Action == lifecycleAwait {
			return result, true, true
		}
		result.Status = s.finishDecidedTerminal(ctx, runID, result, verdict.Evidence, wt, branch)
		return result, true, true
	}
	return s.prepareEntryResume(ctx, wt, branch, runID, verdict)
}

func (s *runSession) prepareEntryResume(ctx context.Context, wt sandbox.Sandbox, branch, runID string, verdict lifecycleVerdict) (AgentRunResult, bool, bool) {
	if ctx.Err() != nil {
		result := AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "aborted", Branch: branch, RetriesTotal: 1}
		result.Status = s.finishDecidedTerminal(ctx, runID, result, nil, wt, branch)
		return result, true, true
	}
	evidence := s.resumeEvidenceFor(ctx, branch, verdict.Evidence)
	taskContent, err := ReadContinuationTaskContent(paths.WorktreeTaskPath(wt.WorkDir()))
	if err != nil {
		result := s.lifecycleEarlyFailure("read continuation Task", branch, runID, err)
		return result, true, true
	}
	// First entry does not consume an allowance. Later feedback entries in
	// the same active row count as relaunches even after releasing capacity.
	s.recordResume(verdict.Evidence, true)
	taskContent = s.supersedeSavedStep(wt.WorkDir(), taskContent, evidence)
	s.renderCfg.TaskPrompt = s.resumePromptFor(taskContent, evidence, s.renderCfg.ReviewTimeout, verdict.ciRepairRequired)
	s.entryResumePromptPrepared = true
	return AgentRunResult{}, false, false
}

// resumeCapFor returns the per-session in-session resume cap, defaulting to
// defaultAwaitResumeMax when the session option is unset.
func (s *runSession) resumeCapFor() int {
	if s.opts.awaitResumeMax > 0 {
		return s.opts.awaitResumeMax
	}
	return defaultAwaitResumeMax
}

// resumePromptFromGate is the in-session counterpart of tryEntryResume: after
// the agent completes cleanly and the external gate turns resume-worthy
// (ready-to-merge or actionable-feedback), it emits run.resumed and returns
// the continuation prompt carrying the request-scoped review evidence. The
// returned bool reports whether the selected resume can be performed.
func (s *runSession) resumePromptFromGate(ctx context.Context, wt sandbox.Sandbox, branch, runID string, verdict lifecycleVerdict) (string, bool, error) {
	if s.deps.github.client == nil || ctx.Err() != nil || verdict.Action != lifecycleResume {
		return "", false, nil
	}
	evidence := s.resumeEvidenceFor(ctx, branch, verdict.Evidence)
	if ctx.Err() != nil {
		return "", false, nil
	}
	gate := evidenceGate(evidence)
	taskContent, err := ReadContinuationTaskContent(paths.WorktreeTaskPath(wt.WorkDir()))
	if err != nil {
		return "", false, err
	}
	s.recordResume(verdict.Evidence, false)
	s.emitResume(ctx, runID, branch, gate, evidence)
	taskContent = s.supersedeSavedStep(wt.WorkDir(), taskContent, evidence)
	return s.resumePromptFor(taskContent, evidence, s.renderCfg.ReviewTimeout, verdict.ciRepairRequired), true, nil
}

func (s *runSession) recordResume(evidence map[string]any, entry bool) {
	// The launch acts on this evidence: a repeat after it can be a stall.
	s.lastResumeSignature = s.pendingResumeSignature
	if s.pendingBackMergeHead != "" {
		s.backMergedHead = s.pendingBackMergeHead
	}
	if evidenceGate(evidence) == gateActionableFeedback {
		if s.feedbackAllowance == nil {
			s.feedbackAllowance = new(reviewFeedbackAllowance)
		}
		if !entry || s.feedbackAllowance.hasLaunched {
			s.feedbackAllowance.charge(s.pendingResumeRound)
		}
		return
	}
	s.lastResumeRound = specificRepairRound(s.lastResumeRound, s.pendingResumeRound)
	if !entry {
		s.resumeCount++
	}
}

// emitResume writes the run.resumed event (issue #2595). It records the
// resume trigger (reason + gate), the run coordinates, and the retained
// review_request so the projection and operators can attribute the relaunch.
func (s *runSession) emitResume(ctx context.Context, runID, branch string, gate gate, evidence map[string]any) {
	if ctx.Err() != nil || s.deps.eventLog == nil {
		return
	}
	reason := feedbackResumeReason
	switch gate {
	case gateReadyToMerge:
		reason = approvalResumeReason
	case gateCIWaitTimeout:
		reason = ciWaitTimeoutReason
	case gateCIFailure:
		reason = ciFailureReason
	case gateMergeConflict:
		reason = mergeConflictReason
	case gatePRHeadChanged:
		reason = prHeadReconcileRequiredReason
	}
	event := events.Event{
		Type:      events.TypeRunResumed,
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     s.issueNumber,
		Payload: map[string]any{
			"reason":        string(reason),
			"gate":          string(gate),
			"branch":        branch,
			"base_branch":   s.baseBranch,
			"retries_total": s.retries,
			"run_id":        runID,
		},
	}
	if s.issueNumber > 0 {
		event.IssueRef = issueRef(s.issueNumber)
	}
	if reviewRequest, ok := evidence["review_request"]; ok {
		event.Payload["review_request"] = reviewRequest
	}
	if ciWait, ok := evidence["ci_wait"]; ok {
		event.Payload["ci_wait"] = ciWait
	}
	// A merge-conflict relaunch records the review identity it acted on, so a
	// restarted observer resolves a request-less observation to this round
	// rather than to an older hold (#3051).
	if s.latestMergeConflictSignature != "" {
		event.Payload[mergeConflictSignatureKey] = s.latestMergeConflictSignature
	}
	labels := s.issueStatusLabels()
	wasHold := labels != nil && waitWasHold(s.deps.eventLog, runID)
	_ = s.deps.eventLog.Log(event)
	labels.holdTransition(ctx, s.issueNumber, wasHold, false)
}
