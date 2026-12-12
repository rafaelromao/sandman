package github

import "strings"

// IsIssueClosed reports whether the issue is in the "closed" state. A
// nil issue is treated as not-closed. The match is case-insensitive
// and ignores surrounding whitespace, matching the historical helper
// in internal/batch/dependencies.go.
//
// IsIssueClosed is the single place callers should check for the
// closed state; orchestrator and cmd code must not compare
// issue.State against "closed" directly.
func IsIssueClosed(issue *Issue) bool {
	return issue != nil && IsClosedState(issue.State)
}

// IsClosedState reports whether a GitHub issue state names a closed issue, for
// callers that hold only the state string. Like IsIssueClosed it ignores case
// and surrounding whitespace, and it holds whatever the close reason.
func IsClosedState(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "closed")
}
