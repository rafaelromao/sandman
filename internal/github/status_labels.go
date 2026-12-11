package github

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// StatusLabel is the fixed definition of one informational status label the
// runtime projects onto issue-driven work items when status_labels is on.
type StatusLabel struct {
	Name        string
	Color       string
	Description string
}

// The two status labels. They are the single home of the label names, colours
// and descriptions: the runtime writer and `sandman init` refer to these
// identifiers, never to the strings, and a structural guard keeps it so.
var (
	// ImplementedLabel marks a work item whose Run finished `success`. Sandman
	// never removes it.
	ImplementedLabel = StatusLabel{
		Name:        "sandman:implemented",
		Color:       "0e8a16",
		Description: "Sandman: implementation merged into the base branch; closing is up to your delivery flow.",
	}
	// NeedsAttentionLabel marks a work item that stopped and needs a human:
	// failure, blocked or stalled.
	NeedsAttentionLabel = StatusLabel{
		Name:        "sandman:needs-attention",
		Color:       "e36209",
		Description: "Sandman stopped and needs a human: failure, blocked or stalled.",
	}
)

// StatusLabels lists both status labels, in the order init creates them.
func StatusLabels() []StatusLabel {
	return []StatusLabel{ImplementedLabel, NeedsAttentionLabel}
}

// IssueLabeler is the optional capability the runtime type-asserts to write
// status labels (like IssueCommentPoster, it keeps every other Client fake
// compiling; a client without it yields no labels). It can only add, remove
// and create labels: it has no way to change a work item's open or closed
// state, and labels are never read back as evidence.
type IssueLabeler interface {
	// AddIssueLabel adds an existing label to an issue. Adding a label the
	// issue already carries is a no-op.
	AddIssueLabel(ctx context.Context, issueNumber int, name string) error
	// RemoveIssueLabel removes a label from an issue. Removing a label the
	// issue does not carry, or that the repository never created, succeeds.
	RemoveIssueLabel(ctx context.Context, issueNumber int, name string) error
	// EnsureLabel creates the label with its fixed colour and description when
	// the repository lacks it. An existing label is left untouched, so an
	// operator's edits to it are never overwritten.
	EnsureLabel(ctx context.Context, label StatusLabel) error
}

// AddIssueLabel adds label name to the issue through the REST API. The label
// must already exist: callers ensure it first, because the API would
// otherwise create it with a default colour and no description.
func (c *CLIClient) AddIssueLabel(ctx context.Context, issueNumber int, name string) error {
	if err := validateLabelCall(issueNumber, name); err != nil {
		return err
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "POST",
		fmt.Sprintf("repos/%s/%s/issues/%d/labels", owner, repo, issueNumber),
		"-f", "labels[]="+name)
	if _, err := c.runCmd(callCtx, cmd, "gh api add issue label"); err != nil {
		return fmt.Errorf("gh api add issue label: %w", err)
	}
	return nil
}

// RemoveIssueLabel removes label name from the issue through the REST API. A
// 404 means the issue does not carry the label or the repository does not
// have it, which is the state the caller wanted, so it is success.
func (c *CLIClient) RemoveIssueLabel(ctx context.Context, issueNumber int, name string) error {
	if err := validateLabelCall(issueNumber, name); err != nil {
		return err
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "DELETE",
		fmt.Sprintf("repos/%s/%s/issues/%d/labels/%s", owner, repo, issueNumber, url.PathEscape(name)))
	if _, err := c.runCmd(callCtx, cmd, "gh api remove issue label"); err != nil {
		if isLabelNotFound(err) {
			return nil
		}
		return fmt.Errorf("gh api remove issue label: %w", err)
	}
	return nil
}

// EnsureLabel creates the label with `gh label create`, without --force so an
// existing label is never overwritten. "already exists" is success.
func (c *CLIClient) EnsureLabel(ctx context.Context, label StatusLabel) error {
	if strings.TrimSpace(label.Name) == "" {
		return fmt.Errorf("gh label create: label name must not be empty")
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "label", "create", label.Name,
		"--color", label.Color, "--description", label.Description)
	if _, err := c.runCmd(callCtx, cmd, "gh label create"); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return nil
		}
		return fmt.Errorf("gh label create: %w", err)
	}
	return nil
}

func validateLabelCall(issueNumber int, name string) error {
	if issueNumber <= 0 {
		return fmt.Errorf("issue number must be positive, got %d", issueNumber)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("label name must not be empty")
	}
	return nil
}

// isLabelNotFound reports GitHub's own 404, the only answer that means the
// label is already absent. A bare "not found" is not enough: a missing gh
// binary says that too.
func isLabelNotFound(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "http 404")
}

// Ensure CLIClient keeps the optional status-label capability the runtime
// type-asserts against.
var _ IssueLabeler = (*CLIClient)(nil)
