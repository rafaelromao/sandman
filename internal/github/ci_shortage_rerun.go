package github

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// CIShortageRerunClient is an optional mutation capability for recovering a
// verified hosted-runner shortage. It reruns every failed job of one workflow
// attempt together in a single request, so the shortage job and its dependent
// gate retry while successful independent jobs are preserved. It is separate
// from Client so clients without it remain valid and fail closed.
type CIShortageRerunClient interface {
	RerunFailedWorkflowJobs(ctx context.Context, runID int64) error
}

// CIRerunErrorKind classifies a failed rerun request.
type CIRerunErrorKind string

const (
	// CIRerunAmbiguous is a transient or uncertain failure: the request may
	// have been committed, so it must be reconciled by reading GitHub state.
	CIRerunAmbiguous CIRerunErrorKind = "ambiguous"
	// CIRerunAlreadyRunning reports that GitHub already runs the workflow;
	// the replacement is looked for instead of issuing another write.
	CIRerunAlreadyRunning CIRerunErrorKind = "already-running"
	// CIRerunRefused is a definitive permission or eligibility refusal.
	CIRerunRefused CIRerunErrorKind = "refused"
)

var ciRerunHTTPStatus = regexp.MustCompile(`\(HTTP (\d{3})\)`)

// ClassifyCIRerunError classifies a rerun error. The message is checked before
// the status code, because GitHub reports an already-running workflow with
// the same status as a refusal. Unexplained validation errors are ambiguous.
func ClassifyCIRerunError(err error) CIRerunErrorKind {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "already running") || strings.Contains(message, "already in progress") {
		return CIRerunAlreadyRunning
	}
	if strings.Contains(message, "rate limit") || strings.Contains(message, "retry-after") {
		return CIRerunAmbiguous
	}
	matches := ciRerunHTTPStatus.FindAllStringSubmatch(err.Error(), -1)
	if strings.Contains(message, "http 403") &&
		(strings.Contains(message, "resource not accessible") || strings.Contains(message, "permission")) {
		return CIRerunRefused
	}
	if len(matches) == 0 {
		return CIRerunAmbiguous
	}
	switch matches[len(matches)-1][1] {
	case "403", "404":
		return CIRerunRefused
	case "422":
		if strings.Contains(message, "unable to retry this workflow run") ||
			strings.Contains(message, "resource not accessible") {
			return CIRerunRefused
		}
		return CIRerunAmbiguous
	default:
		return CIRerunAmbiguous
	}
}

// RerunFailedWorkflowJobs posts one rerun-failed-jobs request for the latest
// attempt of a workflow run. It is never retried here: a failed request may
// have been committed and must be reconciled by the caller.
func (c *CLIClient) RerunFailedWorkflowJobs(ctx context.Context, runID int64) error {
	if runID <= 0 {
		return fmt.Errorf("rerun failed workflow jobs: invalid workflow run ID %d", runID)
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return fmt.Errorf("rerun failed workflow jobs: resolve repository: %w", err)
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	endpoint := fmt.Sprintf("repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, runID)
	cmd := c.command(callCtx, "gh", "api", "--method", "POST", "-H", "Accept: application/vnd.github+json", endpoint)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return commandError(callCtx, "gh api rerun failed workflow jobs", err, out)
	}
	return nil
}
