package cmd

import (
	"fmt"
	"strings"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

func (r *runInvocation) configureRequest(prepared *preparedRun, req *batch.Request) error {
	cmd, cfg, deps := r.cmd, r.cfg, r.deps
	resolvedBatch := prepared.batch
	reviewCommand := r.promptConfig.ReviewCommand
	reviewTimeoutSet, reviewTimeout := req.ReviewTimeoutSet, req.ReviewTimeout
	phaseWriter := req.PhaseWriter
	modes := make(map[int]batch.IssueMode)
	previousRunIDs := make(map[int]string)
	previousRunBatchIDs := make(map[int]string)
	reuseSessions := make(map[int]bool)
	branches := make(map[int]string)
	baseBranches := make(map[int]string)
	taskPrompts := make(map[int]string)
	continueIssues := make([]int, 0, len(resolvedBatch.Issues))
	continuationTimeout := cfg.EffectiveReviewTimeout()
	if reviewTimeoutSet {
		continuationTimeout = reviewTimeout
	}
	composeContinuation := func(content string) string {
		return prompt.ContinuationTaskPromptWithReviewSettings(content, reviewCommand, true, continuationTimeout)
	}
	// Rows --continue promotes to --override with an earlier Run: they
	// execute on the request Base, like every row without a Base of its own.
	var promotedWithRun []int
	if r.continueFlag {
		for _, num := range resolvedBatch.Issues {
			route, err := r.admission.routeContinuation(num)
			if err != nil {
				return err
			}
			if !route.continued {
				modes[num] = batch.ModeOverride
				fmt.Fprintf(cmd.ErrOrStderr(), "[--continue] promoting #%d to --override (%s)\n", num, route.promotion)
				if route.priorRun {
					branches[num] = route.branch
					promotedWithRun = append(promotedWithRun, num)
				}
				continue
			}
			branches[num] = route.branch
			baseBranches[num] = route.savedBase
			continueIssues = append(continueIssues, num)
			taskPath := paths.WorktreeTaskPath(route.worktreePath)
			content, err := readTaskPrompt(cmd, taskPath)
			if err != nil {
				return fmt.Errorf("read task %q for issue #%d: %w", taskPath, num, err)
			}
			modes[num] = batch.ModeContinue
			previousRunIDs[num] = route.lastRun.RunID
			previousRunBatchIDs[num] = previousRunBatchID(route.lastRun)
			reuseSessions[num] = r.reuseSessionFlag
			taskPrompts[num] = composeContinuation(content)
		}
	}
	var err error
	var continuationReq batch.Request
	var hasContinuationReq bool
	if r.continueFlag && (len(continueIssues) > 0 || r.runID != "") {
		continuationReq, err = buildContinuationRequest(cmd.Context(), cmd, deps, cfg, continueIssues, r.runID)
		if err != nil {
			return err
		}
		hasContinuationReq = true
	}
	if r.overrideFlag {
		modes = make(map[int]batch.IssueMode, len(resolvedBatch.Issues))
		for _, num := range resolvedBatch.Issues {
			modes[num] = batch.ModeOverride
		}
	}

	req.Issues = resolvedBatch.Issues
	req.IssueTitles = resolvedBatch.IssueTitles
	req.Dependencies = resolvedBatch.Deps
	req.Blocked = resolvedBatch.ExternalBlockers()
	req.Agent = r.agentName
	req.Model = resolveModel(r.modelFlag, cfg, r.agentCfg)
	req.Variant = r.variant
	req.VariantSet = r.variantSet
	req.Mode = modes
	req.PreviousRunIDs = previousRunIDs
	req.PreviousRunBatchIDs = previousRunBatchIDs
	req.ReuseSession = reuseSessions
	req.Branches = branches
	req.BaseBranches = baseBranches
	req.TaskPrompts = taskPrompts

	req.PromptConfig = r.promptConfig
	if hasContinuationReq {
		mergeContinuationRequest(req, continuationReq, r.runID != "" && len(resolvedBatch.Issues) == 0)
	}
	if r.runID == "" && (!r.overridePrompt || r.issueSelectionProvided) && len(r.readyContinuations) > 0 {
		continuationTimeout := cfg.EffectiveReviewTimeout()
		if reviewTimeoutSet {
			continuationTimeout = reviewTimeout
		}
		if err := batch.ApplyReadyContinuations(req, r.readyContinuations, r.layout, continuationTimeout); err != nil {
			return err
		}
	}
	// The request Base selection pinned is the one every row without a
	// Base of its own was admitted for, so execution uses it unchanged.
	if strings.TrimSpace(req.BaseBranch) == "" {
		if req.BaseBranch, err = r.admission.requestBase(cmd.Context()); err != nil {
			return err
		}
	}
	for _, num := range promotedWithRun {
		req.BaseBranches[num] = req.BaseBranch
	}
	// Specification expansion and closed-issue filtering can leave no
	// issue, which the batch runner would launch as prompt-only.
	if r.compactFlag && len(req.Issues) == 0 &&
		(req.PromptConfig.PromptFlag != "" || req.PromptConfig.TemplateFlag != "" || req.PromptConfig.TaskPrompt != "") {
		return MarkUsage(fmt.Errorf("--compact applies to issue Runs, not prompt-only continuations"))
	}
	req.PhaseWriter = phaseWriter

	prepared.continueIssues = continueIssues
	return nil
}

func mergeContinuationRequest(req *batch.Request, continuationReq batch.Request, promptOnly bool) {
	// A prompt-only continuation keeps the Base its Run was cut
	// from. Continued rows keep theirs through BaseBranches; the
	// request Base serves the other rows.
	if promptOnly {
		*req = continuationReq
	}
	for k, v := range continuationReq.PreviousRunIDs {
		req.PreviousRunIDs[k] = v
	}
	for k, v := range continuationReq.PreviousRunBatchIDs {
		req.PreviousRunBatchIDs[k] = v
	}
	for k, v := range continuationReq.ReuseSession {
		req.ReuseSession[k] = v
	}
	for k, v := range continuationReq.Branches {
		req.Branches[k] = v
	}
	for k, v := range continuationReq.BaseBranches {
		req.BaseBranches[k] = v
	}
	for k, v := range continuationReq.TaskPrompts {
		req.TaskPrompts[k] = v
	}
	if continuationReq.PromptConfig.TaskPrompt != "" {
		req.PromptConfig.TaskPrompt = continuationReq.PromptConfig.TaskPrompt
	}
	if continuationReq.PromptConfig.PromptFlag != "" {
		req.PromptConfig.PromptFlag = continuationReq.PromptConfig.PromptFlag
	}
}
