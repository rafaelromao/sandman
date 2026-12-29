package review

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// errPriorReviewAuthorLookup marks a failed read of an author's repository
// permission. Their text can be neither supplied nor dropped, so nothing is
// rendered.
var errPriorReviewAuthorLookup = errors.New("prior review author permission lookup failed")

// priorReviewAuthors decides whose text may enter one render of the review
// history, asking GitHub once per distinct author.
type priorReviewAuthors struct {
	reader   github.CollaboratorPermissionReader
	canWrite map[string]bool
}

// allows reports whether login has write access to the repository. An empty
// login and one no user account can have, such as an app's "name[bot]", have
// no permission to look up. The blind review helper applies the same rule.
func (a *priorReviewAuthors) allows(ctx context.Context, login string) (bool, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" || strings.Trim(login, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return false, nil
	}
	if allowed, known := a.canWrite[login]; known {
		return allowed, nil
	}
	if a.reader == nil {
		return false, fmt.Errorf("%w: the GitHub client cannot report permissions", errPriorReviewAuthorLookup)
	}
	permission, err := a.reader.CollaboratorPermission(ctx, login)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errPriorReviewAuthorLookup, err)
	}
	if strings.TrimSpace(permission) == "" {
		return false, fmt.Errorf("%w: GitHub reported no permission", errPriorReviewAuthorLookup)
	}
	a.canWrite[login] = github.PermissionAllowsWrite(permission)
	return a.canWrite[login], nil
}

// PriorReviewContext derives the review history independently of trigger
// eligibility. Blind and delegated reviewers receive the same authoritative
// history, including earlier blind publications. Only entries whose author has
// write access to the repository are supplied (ADR-0074); the others are
// counted, never quoted. A failed permission lookup returns an error and no
// history.
func PriorReviewContext(ctx context.Context, comments []github.PRComment, reviews []github.PRReview, inline []github.PRReviewComment, permissions github.CollaboratorPermissionReader) (bool, string, error) {
	authors := &priorReviewAuthors{reader: permissions, canWrite: map[string]bool{}}
	ignored := 0
	admit := func(login string) (bool, error) {
		allowed, err := authors.allows(ctx, login)
		if err == nil && !allowed {
			ignored++
		}
		return allowed, err
	}
	comments = append([]github.PRComment(nil), comments...)
	sort.SliceStable(comments, func(i, j int) bool {
		return comments[i].CreatedAt.Before(comments[j].CreatedAt)
	})
	var entries []string
	reports := 0
	for _, comment := range comments {
		if IsReviewRequest(comment.Body) {
			continue
		}
		// Filter before numbering, so an outsider's forged report neither
		// appears nor shifts the review rounds.
		if allowed, err := admit(comment.AuthorLogin); err != nil {
			return false, "", err
		} else if !allowed {
			continue
		}
		// Label every comment so the reviewer can follow review rounds and
		// their verdicts without reconstructing them (#3124). The blind
		// review helper renders the same labels.
		created := comment.CreatedAt.UTC().Format(time.RFC3339)
		label := fmt.Sprintf("### Comment (%s)", created)
		if verdict, report := reviewpub.ReportVerdict(comment.Body); report {
			reports++
			label = fmt.Sprintf("### Sandman review report %d: %s (%s)", reports, reportVerdictLabel(verdict), created)
		}
		entries = append(entries, label+"\n\n"+comment.Body)
	}
	for _, review := range reviews {
		if allowed, err := admit(review.AuthorLogin); err != nil {
			return false, "", err
		} else if !allowed {
			continue
		}
		entries = append(entries, fmt.Sprintf("### Formal review (%s)\n\n%s", review.State, review.Body))
	}
	for _, comment := range inline {
		if allowed, err := admit(comment.AuthorLogin); err != nil {
			return false, "", err
		} else if !allowed {
			continue
		}
		location := comment.Path
		if comment.Line > 0 {
			location = fmt.Sprintf("%s:%d", location, comment.Line)
		}
		entries = append(entries, fmt.Sprintf("### Inline review (%s)\n\n%s", location, comment.Body))
	}
	var parts []string
	if len(entries) > 0 {
		parts = append(parts, "## Authoritative prior review entries\n\n"+strings.Join(entries, "\n\n---\n\n"))
	}
	switch {
	case ignored == 1:
		parts = append(parts, "1 entry from an author without write access was ignored.")
	case ignored > 1:
		parts = append(parts, fmt.Sprintf("%d entries from authors without write access were ignored.", ignored))
	}
	return len(entries) > 0, strings.Join(parts, "\n\n---\n\n"), nil
}

func reportVerdictLabel(verdict reviewpub.Verdict) string {
	switch verdict {
	case reviewpub.Approved:
		return "APPROVED"
	case reviewpub.ChangesRequested:
		return "CHANGES_REQUESTED"
	}
	return "verdict unknown"
}

// ReviewPromptData composes the renderer's inputs after the caller has fetched
// the linked issue and authoritative history.
func ReviewPromptData(pr *github.PR, issue *github.Issue, focus, runDir string, priorExists bool, priorContext string) prompt.PRData {
	acceptanceCriteria := ""
	if pr.LinkedIssueNumber() > 0 && issue != nil {
		acceptanceCriteria = issue.Body
	}
	return prompt.PRData{
		Number: pr.Number, Title: pr.Title, Body: pr.Body,
		AcceptanceCriteria: acceptanceCriteria, ReviewFocus: focus, RunDir: runDir,
		PriorReviewExists: priorExists, PriorReviewContext: priorContext,
	}
}

// ReviewSnapshotHeader pins the checkout and comparison base supplied to either
// reviewer. It is part of the prompt, not an implementor-provided hint.
func ReviewSnapshotHeader(head, base string) string {
	return fmt.Sprintf("## Review snapshot\n\nCheckout commit: `%s`\nComparison base: `origin/%s`\n\n", head, base)
}
