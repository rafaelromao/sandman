package github

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// ManagedCIRerunOutcome is what one runner-shortage rerun request did. Only
// ManagedCIRerunNotSent and ManagedCIRerunStale prove that no request reached
// GitHub; every other outcome may have committed the rerun.
type ManagedCIRerunOutcome string

const (
	// ManagedCIRerunConfirmed: GitHub accepted the request and a higher
	// attempt of the source run was read back.
	ManagedCIRerunConfirmed ManagedCIRerunOutcome = "confirmed"
	// ManagedCIRerunAcceptedUnconfirmed: GitHub accepted the request, but the
	// read-back did not show a higher attempt yet.
	ManagedCIRerunAcceptedUnconfirmed ManagedCIRerunOutcome = "accepted-unconfirmed"
	// ManagedCIRerunAlreadyRunning: GitHub reports that the workflow is
	// already running; the replacement must be looked up, not requested again.
	ManagedCIRerunAlreadyRunning ManagedCIRerunOutcome = "already-running"
	// ManagedCIRerunRefused: GitHub definitively refused the request for
	// permission or eligibility. Cause carries GitHub's message.
	ManagedCIRerunRefused ManagedCIRerunOutcome = "refused"
	// ManagedCIRerunAmbiguous: the request may or may not have been committed.
	ManagedCIRerunAmbiguous ManagedCIRerunOutcome = "ambiguous"
	// ManagedCIRerunStale: the pull request or the source attempt changed
	// before the request; nothing was sent.
	ManagedCIRerunStale ManagedCIRerunOutcome = "stale"
	// ManagedCIRerunNotSent: the pre-mutation revalidation could not be read;
	// nothing was sent.
	ManagedCIRerunNotSent ManagedCIRerunOutcome = "not-sent"
	// ManagedCIRerunRejected is a sent request rejected without a permanent
	// eligibility verdict. It still consumes the source attempt's request.
	ManagedCIRerunRejected ManagedCIRerunOutcome = "rejected"
)

// ManagedCIRerunResult is the typed result of one rerun request. Replacement is
// the newer attempt of the source run when one was read.
type ManagedCIRerunResult struct {
	Outcome     ManagedCIRerunOutcome
	Replacement *ManagedCIExecution
	Cause       string
}

// Committed reports whether the request may have reached GitHub.
func (r ManagedCIRerunResult) Committed() bool {
	return r.Outcome != ManagedCIRerunNotSent && r.Outcome != ManagedCIRerunStale
}

// ManagedCIRerunner is the optional runner-shortage mutation capability. It
// sends at most one "rerun failed jobs" request for one verified source
// attempt and never retries it.
type ManagedCIRerunner interface {
	RerunFailedManagedCIJobs(ctx context.Context, source ManagedCIExecution) ManagedCIRerunResult
}

// FindManagedCIReplacement reconciles a completed source without relying on
// failed check links remaining visible after a rerun.
func (c *CLIClient) FindManagedCIReplacement(ctx context.Context, source ManagedCIExecution) (*ManagedCIExecution, error) {
	latest, err := c.RefreshManagedCIExecution(ctx, source)
	if err != nil {
		return nil, err
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	replacement, err := c.findManagedCIReplacement(ctx, owner, repo, source)
	if latest.Attempt > source.Attempt && (replacement == nil || replacement.RunID == latest.RunID && replacement.Attempt <= latest.Attempt) {
		return &latest, nil
	}
	return replacement, err
}

var (
	rerunAlreadyRunningOutput = regexp.MustCompile(`(?i)\balready (?:running|in progress|queued)\b`)
	rerunRefusalOutput        = regexp.MustCompile(`(?i)\b(?:resource not accessible|requires (?:write|actions) permission|permission denied|not authorized|created over a month ago|rerun window (?:has )?expired)\b`)
	rerunRefusalStatus        = regexp.MustCompile(`\bHTTP[ /:]*(?:403|422)\b`)
	rerunAuthOutput           = regexp.MustCompile(`\bHTTP[ /:]*401\b`)
)

// RerunFailedManagedCIJobs revalidates the pull request and the source run,
// then sends one "rerun failed jobs" request for the source workflow attempt
// so every failed job of that attempt is retried together. It confirms the
// request by the run's attempt number, never by changed job IDs, because
// GitHub can assign new IDs to jobs it carries forward.
func (c *CLIClient) RerunFailedManagedCIJobs(ctx context.Context, source ManagedCIExecution) ManagedCIRerunResult {
	if source.PullRequest <= 0 || source.WorkflowID <= 0 || source.RunID <= 0 || source.RunNumber <= 0 ||
		source.Attempt <= 0 || strings.TrimSpace(source.Repository) == "" ||
		strings.TrimSpace(source.BaseRefName) == "" || strings.TrimSpace(source.BaseSHA) == "" ||
		strings.TrimSpace(source.HeadSHA) == "" {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunNotSent, Cause: "incomplete source execution identity"}
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunNotSent, Cause: "resolve repository: " + err.Error()}
	}
	repository := owner + "/" + repo
	if !strings.EqualFold(strings.TrimSpace(source.Repository), repository) {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunStale, Cause: "repository changed"}
	}
	identity, err := c.fetchManagedCIPullRequestIdentity(ctx, owner, repo, source.PullRequest)
	if err != nil {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunNotSent, Cause: "read pull request: " + err.Error()}
	}
	if identity.State != "open" || !managedCIPullRequestIdentityMatchesExecution(identity, source) {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunStale, Cause: "pull request is no longer open at the verified head and base"}
	}
	current, result, ok := c.readManagedCIRerunTarget(ctx, owner, repo, repository, source)
	if !ok {
		return result
	}
	if current.Attempt != source.Attempt || current.Status != "completed" ||
		current.Conclusion != source.Conclusion || current.Conclusion == "success" {
		stale := ManagedCIRerunResult{Outcome: ManagedCIRerunStale, Cause: "source attempt is no longer the latest failed attempt"}
		if current.Attempt > source.Attempt {
			stale.Replacement = &current
		}
		return stale
	}

	replacement, err := c.findManagedCIReplacement(ctx, owner, repo, source)
	if err != nil {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunNotSent, Cause: err.Error()}
	}
	if replacement != nil {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunStale, Replacement: replacement, Cause: "newer workflow execution exists"}
	}
	callCtx, cancel := c.boundContext(ctx)
	endpoint := fmt.Sprintf("repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, source.RunID)
	if err := callCtx.Err(); err != nil {
		cancel()
		return ManagedCIRerunResult{Outcome: ManagedCIRerunNotSent, Cause: err.Error()}
	}
	cmd := c.command(callCtx, "gh", "api", "--method", "POST", "-H", "Accept: application/vnd.github+json", endpoint)
	output, err := cmd.CombinedOutput()
	var postErr error
	if err != nil {
		postErr = commandError(callCtx, "gh api rerun failed workflow jobs", err, output)
	}
	cancel()
	if postErr != nil {
		return classifyManagedCIRerunError(postErr)
	}
	readback, _, ok := c.readManagedCIRerunTarget(ctx, owner, repo, repository, source)
	if ok && readback.Attempt > source.Attempt {
		return ManagedCIRerunResult{Outcome: ManagedCIRerunConfirmed, Replacement: &readback}
	}
	return ManagedCIRerunResult{Outcome: ManagedCIRerunAcceptedUnconfirmed, Cause: "no higher attempt was read back"}
}

// readManagedCIRerunTarget reads the latest attempt of the source run and
// checks that it is still the same PR-bound workflow run.
func (c *CLIClient) readManagedCIRerunTarget(
	ctx context.Context,
	owner, repo, repository string,
	source ManagedCIExecution,
) (ManagedCIExecution, ManagedCIRerunResult, bool) {
	run, err := c.fetchManagedWorkflowRun(ctx, owner, repo, source.RunID)
	if err != nil {
		return ManagedCIExecution{}, ManagedCIRerunResult{
			Outcome: ManagedCIRerunNotSent, Cause: "read source run: " + err.Error(),
		}, false
	}
	current, ok := managedCIExecution(run, repository, ManagedCIRequest{
		Repository: repository, PullRequest: source.PullRequest, BaseRefName: source.BaseRefName,
		BaseSHA: source.BaseSHA, HeadSHA: source.HeadSHA,
	}, true)
	if !ok || current.RunID != source.RunID || current.WorkflowID != source.WorkflowID ||
		current.RunNumber != source.RunNumber || current.Attempt < source.Attempt ||
		!strings.EqualFold(current.Event, "pull_request") {
		return ManagedCIExecution{}, ManagedCIRerunResult{
			Outcome: ManagedCIRerunStale, Cause: "source run identity changed",
		}, false
	}
	return current, ManagedCIRerunResult{}, true
}

// classifyManagedCIRerunError separates a definitive refusal from an outcome
// that may have been committed. A rate limit or failed authentication is
// rejected by GitHub, but still counts as a sent request.
func classifyManagedCIRerunError(err error) ManagedCIRerunResult {
	message := strings.TrimSpace(err.Error())
	switch {
	case rerunAlreadyRunningOutput.MatchString(message):
		return ManagedCIRerunResult{Outcome: ManagedCIRerunAlreadyRunning, Cause: message}
	case IsRateLimited(err) || rerunAuthOutput.MatchString(message):
		// Rejected before the write was processed. An expired token is an
		// authentication problem, not a permanent eligibility refusal.
		return ManagedCIRerunResult{Outcome: ManagedCIRerunRejected, Cause: message}
	case !IsTransient(err) && rerunRefusalStatus.MatchString(message) && rerunRefusalOutput.MatchString(message):
		return ManagedCIRerunResult{Outcome: ManagedCIRerunRefused, Cause: message}
	default:
		return ManagedCIRerunResult{Outcome: ManagedCIRerunAmbiguous, Cause: message}
	}
}
