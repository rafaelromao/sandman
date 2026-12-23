package batch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/rafaelromao/sandman/internal/github"
)

// errReviewAuthorLookup marks a failed lookup of a review author's repository
// permission. The response it concerns can be neither trusted nor ignored, so
// the observation persists nothing and the Run waits for GitHub to recover.
var errReviewAuthorLookup = errors.New("review author permission lookup failed")

// reviewAuthorLookupError names the failed read in the GitHub-recovery wait.
const reviewAuthorLookupError = "review-author-lookup-failed"

// reviewAuthorAccessMarker is the classification field that records that
// every response in its sources passed the author check. A classification
// without it was observed before the check existed and is never evidence.
const (
	reviewAuthorAccessKey    = "author_access"
	reviewAuthorAccessMarker = "write"
)

// authorsChecked reports whether every response in the classification passed
// the author check. Only such a classification approves, requests changes or
// relays feedback.
func (c *reviewClassification) authorsChecked() bool {
	return c != nil && c.Raw[reviewAuthorAccessKey] == reviewAuthorAccessMarker
}

// reviewAuthorAccess remembers, for each Run, the repository permission of
// every review author it looked up, so a Run asks GitHub once per author. It
// is shared by every session of an executor: a released-capacity wait builds a
// new session per poll, and rows are observed in parallel.
type reviewAuthorAccess struct {
	mu          sync.Mutex
	permissions map[string]string
}

func newReviewAuthorAccess() *reviewAuthorAccess {
	return &reviewAuthorAccess{permissions: map[string]string{}}
}

// canWrite reports whether login may approve or request changes on the Run's
// pull request: its repository permission must be admin, maintain or write.
// It also returns the permission, for diagnostics. An empty login and a client
// that cannot report permissions never qualify. A failed lookup wraps
// errReviewAuthorLookup and is not remembered, so the next poll asks again.
func (a *reviewAuthorAccess) canWrite(ctx context.Context, client github.Client, runID, login string) (bool, string, error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return false, "unknown", nil
	}
	reader, ok := client.(github.CollaboratorPermissionReader)
	if !ok {
		return false, "unsupported", nil
	}
	key := runID + "\x00" + strings.ToLower(login)
	a.mu.Lock()
	permission, known := a.permissions[key]
	a.mu.Unlock()
	if !known {
		looked, err := reader.CollaboratorPermission(ctx, login)
		if err != nil {
			return false, "", fmt.Errorf("%w: %w", errReviewAuthorLookup, err)
		}
		permission = strings.ToLower(strings.TrimSpace(looked))
		if permission == "" {
			return false, "", fmt.Errorf("%w: GitHub reported no permission", errReviewAuthorLookup)
		}
		a.mu.Lock()
		a.permissions[key] = permission
		a.mu.Unlock()
	}
	return github.PermissionAllowsWrite(permission), permission, nil
}

// reviewAuthors returns the executor's store, or a store private to this
// session when it was built without one.
func (s *runSession) reviewAuthors() *reviewAuthorAccess {
	if s.deps.reviewAuthors == nil {
		s.deps.reviewAuthors = newReviewAuthorAccess()
	}
	return s.deps.reviewAuthors
}

// reviewAuthorCanWrite checks one response author for this Run.
func (s *runSession) reviewAuthorCanWrite(ctx context.Context, login string) (bool, string, error) {
	return s.reviewAuthors().canWrite(ctx, s.deps.github.client, s.issueRunID(), login)
}

// ignoredReviewResponse is the diagnostic record of a response whose author
// lacks write access. It never carries the response's body, so nothing the
// author wrote reaches a decision or a resume prompt.
func ignoredReviewResponse(source, id, author, permission string, at string) map[string]any {
	return map[string]any{
		"source":             source,
		"id":                 id,
		"author":             strings.TrimSpace(author),
		"permission":         permission,
		"response_timestamp": at,
	}
}
