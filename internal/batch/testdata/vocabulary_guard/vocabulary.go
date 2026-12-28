// Package batch is planted source for TestCentralizedVocabularyGuards_ReportThePlantedLines.
// A comment names the guard that must report the line: leak, literal or both.
package batch

type (
	gate   string
	reason string
)

const (
	gateCIFailure   gate   = "ci-failure"
	gatePending     gate   = "pending"
	ciFailureReason reason = "CI_FAILURE"

	githubChangesRequested = "CHANGES_REQUESTED"
)
