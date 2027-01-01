package batch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/hostgit"
	"github.com/rafaelromao/sandman/internal/prompt"
)

func parseLogForCompletion(logPath string) bool {
	data, err := os.ReadFile(logPath)
	if err != nil {
		return false
	}

	lines := strings.Split(string(data), "\n")
	start := -1
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "--- retry ") {
			start = i + 1
			break
		}
	}
	if start == -1 {
		return false
	}

	for i := len(lines) - 1; i >= start; i-- {
		if strings.TrimSpace(lines[i]) == "# Todos" {
			start = i
			break
		}
	}
	if start < 0 || start >= len(lines) || strings.TrimSpace(lines[start]) != "# Todos" {
		return false
	}

	hasItem := false
	for i := start + 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			break
		}
		if strings.HasPrefix(line, "- [") {
			hasItem = true
			if !strings.HasPrefix(line, "- [✓]") && !strings.HasPrefix(line, "- [x]") && !strings.HasPrefix(line, "- [X]") {
				return false
			}
		}
	}

	return hasItem
}

func checkPRMerged(ctx context.Context, client github.Client, branch string) bool {
	merged, err := checkPRMergedAtHead(ctx, client, branch, "")
	return err == nil && merged
}

func mergedPRBaseMatches(actualBase, expectedBase string) bool {
	actualBase = strings.TrimSpace(actualBase)
	expectedBase = strings.TrimSpace(expectedBase)
	return actualBase != "" && expectedBase != "" && actualBase == expectedBase
}

func mergedPRBaseMismatchCompletion(pr *github.PR, expectedBase string) map[string]any {
	actualBase := ""
	pullRequest := 0
	if pr != nil {
		actualBase = strings.TrimSpace(pr.BaseRefName)
		pullRequest = pr.Number
	}
	return map[string]any{
		"reason":        string(mergedPRBaseMismatchReason),
		"pull_request":  pullRequest,
		"actual_base":   actualBase,
		"expected_base": strings.TrimSpace(expectedBase),
	}
}

// mergedPRCodeOnBase reports whether the issue's implementation code was
// found on the Run's Base branch by the client's implemented-PR lookup, even
// though the merged closing pull request targets another branch. It returns
// false with an empty evidence error whenever the lookup cannot apply: no
// pull request, a pull request that is not merged or does not close the issue,
// a blank base, or a pull request already targeting the base. Otherwise it
// asks the shared satisfaction predicate: an error comes back as its text, and
// whether the predicate answered for the issue decides the fact; a client
// without the lookup makes the predicate answer false.
func mergedPRCodeOnBase(ctx context.Context, finder optionalRole[github.ImplementedPRFinder], pr *github.PR, base string, issue int) (bool, string) {
	if pr == nil || (!pr.Merged && !strings.EqualFold(pr.State, "merged")) || !pr.ClosesIssue(issue) ||
		strings.TrimSpace(base) == "" || mergedPRBaseMatches(pr.BaseRefName, base) {
		return false, ""
	}
	answers, err := newBlockerSatisfaction(finder, explicitBaseBranch(base)).satisfied(ctx, map[int]string{issue: "open"})
	if err != nil {
		return false, err.Error()
	}
	return answers[issue], ""
}

// closedWorkAbsentFromBase returns the failure diagnostic of a Run that ended
// success on a closed work item whose code the Base branch lacks, and nil
// otherwise. A merged pull request of the Run's own was already judged by the
// lifecycle; without one, closure is judged like a closed blocker's.
func (s *runSession) closedWorkAbsentFromBase(ctx context.Context, issue *github.Issue, branch string) map[string]any {
	if !s.isIssueDriven() || s.deps.github.client == nil || !github.IsIssueClosed(issue) {
		return nil
	}
	pr, err := s.deps.github.client.FindPRByBranch(ctx, branch)
	if err == nil && pr != nil && (pr.Merged || strings.EqualFold(pr.State, "merged")) && pr.ClosesIssue(s.issueNumber) {
		return nil
	}
	satisfied, err := newRoleSatisfaction(s.deps.github, explicitBaseBranch(s.baseBranch)).
		satisfied(ctx, map[int]string{s.issueNumber: issue.State})
	if err == nil && satisfied[s.issueNumber] {
		return nil
	}
	completion := mergedPRBaseMismatchCompletion(nil, s.baseBranch)
	if err != nil {
		completion["evidence_error"] = err.Error()
	}
	return map[string]any{"completion": completion}
}

type mergedPRIssueCheck struct {
	decision lifecycleDecision
}

func checkMergedPRForIssue(ctx context.Context, client github.Client, implementedPRs optionalRole[github.ImplementedPRFinder], branch string, issueNumber int, expectedBase string) mergedPRIssueCheck {
	if client == nil || strings.TrimSpace(branch) == "" || issueNumber <= 0 {
		return mergedPRIssueCheck{}
	}
	pr, err := client.FindPRByBranch(ctx, branch)
	if err != nil || pr == nil {
		return mergedPRIssueCheck{}
	}
	if !pr.Merged && !strings.EqualFold(pr.State, "merged") {
		if body, changed := github.EnsureClosingReference(pr.Body, issueNumber); changed {
			_ = client.EditPRBody(ctx, pr.Number, body)
		}
		return mergedPRIssueCheck{}
	}
	if !pr.ClosesIssue(issueNumber) {
		// A merged pull request without the closing reference is not this
		// issue's implementation; callers keep their own missing-reference
		// handling for it.
		return mergedPRIssueCheck{}
	}
	codeOnBase, codeEvidenceError := mergedPRCodeOnBase(ctx, implementedPRs, pr, expectedBase, issueNumber)
	decision := decideImplementationPRLifecycle(implementationPRFacts{
		pr:                pr,
		baseBranch:        expectedBase,
		mergeFacts:        &mergedMergeFacts{mergedWithClosingIntent: true},
		codeOnBase:        codeOnBase,
		codeEvidenceError: codeEvidenceError,
	})
	return mergedPRIssueCheck{decision: decision}
}

func mergedPRMissingClosingReference(ctx context.Context, client github.Client, branch string, issueNumber int) bool {
	if client == nil || strings.TrimSpace(branch) == "" || issueNumber <= 0 {
		return false
	}
	pr, err := client.FindPRByBranch(ctx, branch)
	return err == nil && pr != nil && (pr.Merged || strings.EqualFold(pr.State, "merged")) && !pr.ClosesIssue(issueNumber)
}

func CheckPRMergedAtHead(ctx context.Context, client github.Client, branch, headSHA string) (bool, error) {
	return checkPRMergedAtHead(ctx, client, branch, headSHA)
}

func checkPRMergedAtHead(ctx context.Context, client github.Client, branch, headSHA string) (bool, error) {
	if client == nil || strings.TrimSpace(branch) == "" {
		return false, nil
	}
	pr, err := client.FindPRByBranch(ctx, branch)
	if err != nil || pr == nil {
		return false, err
	}
	if !pr.Merged && !strings.EqualFold(pr.State, "merged") {
		return false, nil
	}
	if strings.TrimSpace(headSHA) != "" && strings.TrimSpace(pr.HeadRefOid) != "" && !strings.EqualFold(pr.HeadRefOid, headSHA) {
		return false, nil
	}
	return true, nil
}

func findOpenPRByBranch(ctx context.Context, client github.Client, branch string) (*github.PR, error) {
	if client == nil || strings.TrimSpace(branch) == "" {
		return nil, nil
	}
	pr, err := client.FindPRByBranch(ctx, branch)
	if err != nil || pr == nil {
		return nil, err
	}
	if !strings.EqualFold(pr.State, "open") {
		return nil, nil
	}
	return pr, nil
}

// EmptyTaskTemplate is the fallback prompt used when the task document
// is missing (the file does not exist). The continuation prompt now passes
// the original .sandman/task.md content with an additive freshness guard, so
// the missing-file fallback must mirror the original default-task-prompt.md layout
// (# Task, ## Execution Checklist, …) rather than the obsolete
// Completed/Pending/Blockers/Key Decisions/Next Step scratchpad. The
// embedded template carries placeholder keys like {{ISSUE_NUMBER}} that
// the agent must substitute; the orchestration layer never pre-renders
// them on this path because no issue data is available here.
var EmptyTaskTemplate = prompt.DefaultPrompt()

// ReadTaskContent reads the task document at the given path and returns
// its verbatim content. The second return value is true when the file was read
// successfully. When the file is missing (os.IsNotExist), EmptyTaskTemplate
// is returned and exists is false. Other read errors (permission denied, I/O
// failure) are surfaced through the error return.
func ReadTaskContent(path string) (content string, exists bool, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return EmptyTaskTemplate, false, nil
		}
		return "", false, err
	}
	return string(raw), true, nil
}

// ReadContinuationTaskContent requires the agent-owned Task to exist. Runtime
// re-entry cannot safely substitute a default Task because that could discard
// the agent's latest checkpoint.
func ReadContinuationTaskContent(path string) (string, error) {
	content, exists, err := ReadTaskContent(path)
	if err != nil {
		return "", fmt.Errorf("read continuation Task %q: %w", path, err)
	}
	if !exists {
		return "", fmt.Errorf("continuation Task %q is missing", path)
	}
	return content, nil
}

func LogRetryMarker(logPath string, attempt, maxRetries int) {
	_ = logRetryMarker(logPath, attempt, maxRetries)
}

// markRetry is logRetryMarker, or the writer that a test injected.
func (opts runSessionOptions) markRetry(logPath string, attempt, maxRetries int) error {
	if opts.logRetryMarker != nil {
		return opts.logRetryMarker(logPath, attempt, maxRetries)
	}
	return logRetryMarker(logPath, attempt, maxRetries)
}

func logRetryMarker(logPath string, attempt, maxRetries int) error {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	defer file.Close()
	if _, err := fmt.Fprintf(file, "--- retry %d/%d ---\n", attempt, maxRetries); err != nil {
		return fmt.Errorf("write retry marker: %w", err)
	}
	return nil
}

func currentBranchHead(workDir string) (string, error) {
	cmd := hostgit.Command("", "-C", workDir, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w\n%s", err, out)
	}
	return strings.TrimSpace(string(out)), nil
}
