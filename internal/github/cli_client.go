package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultCallTimeout is the default per-call deadline applied to every
// gh invocation, capped by an earlier caller deadline. A hung gh
// cannot wedge the calling goroutine beyond this value. Configurable
// via WithTimeout when constructing via NewCLIClient.
const DefaultCallTimeout = 30 * time.Second

// blockedByHeadingPattern parses blocker headings; see docs/usage/issue-body-formats.md.
var blockedByHeadingPattern = regexp.MustCompile(`(?im)^\s*##\s+(?:blocked by|depends on|blocked-by)\s*$`)

var githubActionsJobURLPattern = regexp.MustCompile(`(?i)^https://github\.com/[^/?#]+/[^/?#]+/actions/runs/([1-9][0-9]*)/job/[1-9][0-9]*/?(?:[?#].*)?$`)

// IsBlockedByHeading reports whether `heading` carries the canonical
// H2 text of a blocker section. Exposed so other parsers (e.g.
// `SpecificationResolver`'s candidate harvest in
// `internal/batch`) share the single blocker vocabulary defined
// here. The case-insensitive flag lets `## blocked by`,
// `## Blocked-By`, and `##   Depends on` all match.
func IsBlockedByHeading(heading string) bool {
	return blockedByHeadingPattern.MatchString(heading)
}

// bulletIssuePattern parses strict issue lines; see docs/usage/issue-body-formats.md.
var bulletIssuePattern = regexp.MustCompile(`(?m)^\s*(?:-\s*)?(?:\[#(\d+)\]|#(\d+)|\[(?:[^\]]*)\]\([^()]*?/issues/(\d+)\))\s*$`)

// bulletLinePattern parses annotated bullet lines; see docs/usage/issue-body-formats.md.
var bulletLinePattern = regexp.MustCompile(`(?m)^\s*-\s+(?:\[#(\d+)\]|#(\d+)|\[(?:[^\]]*)\]\([^()]*?/issues/(\d+)\))[^\n]*$`)

// tableRowIssuePattern parses issue references inside markdown table
// cells. The pattern is shape-compatible with `bulletIssuePattern`
// (same three capture groups for `#N`, `[#N]`, and `[text](url)`),
// but it allows the row to be framed by `|` delimiters and to carry
// additional cell content before the reference. The widened pattern
// is what lets a threeterm-style children table under `## Leaf
// children` (issue #305) — e.g. `| `slug` | [#232](url) |` — feed
// the parser that `ParseChildrenFromBody` calls. Mirrors
// `bulletIssuePattern` so `parseBulletsInSection` can reuse the same
// `issueNumberFromMatch` helper without per-pattern branching.
var tableRowIssuePattern = regexp.MustCompile(`(?m)^\s*\|[^\n]*?(?:\[#(\d+)\]|#(\d+)|\[(?:[^\]]*)\]\([^()]*?/issues/(\d+)\))[^\n]*$`)

// nextHeadingPattern finds the next H2 section; see docs/usage/issue-body-formats.md.
var nextHeadingPattern = regexp.MustCompile(`(?m)^\s*##\s`)

// headerLinePattern consumes an entire H2 heading line up to (but
// not including) the trailing newline. `nextHeadingPattern` matches
// only `## ` at the start of a line, which leaves the heading text
// unconsumed; the walker uses this pattern to slice the line out
// in one shot so the heading title (consumed for matcher input)
// carries the full heading text.
var headerLinePattern = regexp.MustCompile(`(?m)^\s*##\s+[^\n]+`)

// childrenHeadingPattern parses children headings; see docs/usage/issue-body-formats.md.
//
// The match widens beyond the literal `## Children` / `## Child
// Issues` heading text: any H2 whose title contains the word
// "children" or "child" (case-insensitive substring), or a
// `subissues` spelling, is recognised as a children section. The
// substring match mirrors the parent heading pattern in
// internal/batch/spec_parse.go, where the `## Parent area` /
// `## Parent spec` heading variants are all recognised as parent
// sections. The widening is what lets a threeterm-style body that
// lists leaf children under `## Leaf children` (issue #305) be
// detected as a specification and expanded, instead of being passed
// through unchanged.
var childrenHeadingPattern = regexp.MustCompile(`(?im)^\s*##\s+(?:[^\n]*child[^\n]*|[^\n]*sub[ -]?issues[^\n]*)\s*$`)

// execRunner abstracts os/exec for testability. The context is threaded
// through so fakes can honour cancellation when the caller cancels its
// context.
type execRunner interface {
	Run(ctx context.Context, name string, arg ...string) *exec.Cmd
}

// realRunner delegates to exec.CommandContext. The Cmd is configured
// with a process-group cancel so a context cancellation kills the
// entire process tree, not just the immediate child — without this, a
// `gh` invocation that spawned grandchild processes would leak the
// hung subprocess even after ctx was cancelled.
type realRunner struct{}

func (r *realRunner) Run(ctx context.Context, name string, arg ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, arg...)
	configureCancelProcessGroup(cmd)
	return cmd
}

// configureCancelProcessGroup wires the *exec.Cmd so context
// cancellation kills the entire process group, not just the immediate
// child. Called from realRunner.Run and reused by tests.
func configureCancelProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid, err := syscall.Getpgid(cmd.Process.Pid)
		if err != nil {
			return syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		}
		return syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

// CLIClient wraps the gh CLI for GitHub operations.
//
// Timeout, when non-zero, is applied as a per-call deadline to every
// gh invocation. Read-only availability failures permit three attempts with
// bounded backoff; mutations are never availability-retried. A caller deadline
// caps every attempt and retry without being renewed.
type CLIClient struct {
	runner       execRunner
	RepoOverride string
	Timeout      time.Duration
	mu           sync.Mutex
	repo         *repoRef
}

type repoRef struct {
	override string
	owner    string
	name     string
}

// CLIOption configures a CLIClient returned by NewCLIClient.
type CLIOption func(*CLIClient)

// WithTimeout returns a CLIOption that sets the per-call timeout on
// the constructed CLIClient. A non-positive value disables the
// per-call timeout (callers must then provide their own deadline).
func WithTimeout(d time.Duration) CLIOption {
	return func(c *CLIClient) {
		c.Timeout = d
	}
}

// WithRunner returns a CLIOption that swaps the execRunner used to
// build *exec.Cmd values. Production code uses the real runner;
// tests inject fakes.
func WithRunner(r execRunner) CLIOption {
	return func(c *CLIClient) {
		c.runner = r
	}
}

// NewCLIClient returns a CLIClient wired with the default 30 s
// per-call timeout. Zero-value `&CLIClient{runner: ...}` construction
// remains supported for unit tests that want to opt out of the
// production timeout; production wiring goes through NewCLIClient so
// the bug class from issue #1780 — a hung gh wedging the daemon — is
// closed by default.
func NewCLIClient(opts ...CLIOption) *CLIClient {
	c := &CLIClient{Timeout: DefaultCallTimeout, runner: &realRunner{}}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// boundContext returns the caller's context, layered with the
// configured Timeout, capped by any earlier caller deadline.
// When the configured Timeout is zero (zero-value struct) the caller's
// context is returned unchanged so unit tests can opt out of the
// production deadline. The returned cancel func, if non-nil, must be
// invoked to release the timer.
func (c *CLIClient) boundContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.Timeout)
}

type issuePayload struct {
	Number                   int                      `json:"number"`
	State                    string                   `json:"state"`
	Title                    string                   `json:"title"`
	Body                     string                   `json:"body"`
	BlockedBy                json.RawMessage          `json:"blocked_by"`
	IssueDependencies        issueDependenciesPayload `json:"issue_dependencies"`
	IssueDependenciesSummary dependencySummary        `json:"issue_dependencies_summary"`
	Labels                   []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

type issueDependenciesPayload struct {
	BlockedBy json.RawMessage `json:"blocked_by"`
}

type prPayload struct {
	Number                  int             `json:"number"`
	State                   string          `json:"state"`
	Title                   string          `json:"title"`
	Body                    string          `json:"body"`
	MergedAt                string          `json:"mergedAt"`
	HeadRefName             string          `json:"headRefName"`
	HeadRefOid              string          `json:"headRefOid"`
	BaseRefName             string          `json:"baseRefName"`
	BaseRefOid              string          `json:"baseRefOid"`
	UpdatedAt               string          `json:"updatedAt"`
	ClosedAt                string          `json:"closedAt"`
	ReviewDecision          string          `json:"reviewDecision"`
	MergeStateStatus        string          `json:"mergeStateStatus"`
	StatusCheckRollup       json.RawMessage `json:"statusCheckRollup"`
	ClosingIssuesReferences []struct {
		Number int `json:"number"`
	} `json:"closingIssuesReferences"`
}

// statusCheckRun mirrors the CheckRun shape that gh CLI ≥ 2.65 emits
// for statusCheckRollup. Older versions emit a flat string like
// "success"; the helper below tolerates both.
type statusCheckRun struct {
	TypeName     string `json:"__typename"`
	Conclusion   string `json:"conclusion"`
	Status       string `json:"status"`
	State        string `json:"state"`
	DetailsURL   string `json:"detailsUrl"`
	Name         string `json:"name"`
	WorkflowName string `json:"workflowName"`
	StartedAt    string `json:"startedAt"`
}

// decodeLatestStatusChecks decodes an array-shaped statusCheckRollup and keeps
// only the latest entry of each check, so every interpretation of the rollup
// evaluates the per-check latest state instead of its history.
func decodeLatestStatusChecks(raw json.RawMessage) ([]statusCheckRun, error) {
	var checks []statusCheckRun
	if err := json.Unmarshal(raw, &checks); err != nil {
		return nil, err
	}
	return latestStatusChecks(checks), nil
}

// latestStatusChecks drops completed check runs that a later run of the same
// check (same workflow and name) provably supersedes, as GitHub does for a
// cancel-in-progress workflow. It keeps the remaining entries in input order.
func latestStatusChecks(checks []statusCheckRun) []statusCheckRun {
	groups := make(map[string][]int)
	for i, check := range checks {
		if key, ok := check.supersessionKey(); ok {
			groups[key] = append(groups[key], i)
		}
	}
	dropped := make(map[int]struct{})
	for _, group := range groups {
		if statusCheckOrderContradicts(statusCheckNewerMatrix(checks, group)) {
			continue
		}
		// Only a completed entry with a provably newer sibling is superseded.
		// It is dropped only if one of those newer siblings is itself not
		// superseded.
		hasNewer := func(i int, eligible func(j int) bool) bool {
			for _, j := range group {
				if j != i && eligible(j) && checks[j].newerThan(checks[i]) {
					return true
				}
			}
			return false
		}
		superseded := make(map[int]bool, len(group))
		for _, i := range group {
			superseded[i] = checks[i].completed() && hasNewer(i, func(int) bool { return true })
		}
		for _, i := range group {
			if superseded[i] && hasNewer(i, func(j int) bool { return !superseded[j] }) {
				dropped[i] = struct{}{}
			}
		}
	}
	kept := make([]statusCheckRun, 0, len(checks)-len(dropped))
	for i, check := range checks {
		if _, drop := dropped[i]; !drop {
			kept = append(kept, check)
		}
	}
	return kept
}

// supersessionKey identifies the check a CheckRun belongs to. Entries without a
// workflow and a name (legacy status contexts, unnamed checks) have none.
func (c statusCheckRun) supersessionKey() (string, bool) {
	workflow := strings.TrimSpace(c.WorkflowName)
	name := strings.TrimSpace(c.Name)
	if c.TypeName != "CheckRun" || workflow == "" || name == "" {
		return "", false
	}
	return workflow + "\x00" + name, true
}

func (c statusCheckRun) completed() bool {
	return strings.EqualFold(strings.TrimSpace(c.Status), "COMPLETED")
}

// newerThan reports whether c is provably a later run of the same check than
// other. An Actions job id from the same repository decides first: ids grow
// with creation, and a queued replacement already has one. Only when no job id
// comparison applies does a real start time on both entries decide. Anything
// else is unprovable, so the caller keeps both entries.
func (c statusCheckRun) newerThan(other statusCheckRun) bool {
	cRepository, cJob, cOK := c.actionsJob()
	otherRepository, otherJob, otherOK := other.actionsJob()
	if cOK && otherOK && strings.EqualFold(cRepository, otherRepository) {
		return cJob > otherJob
	}
	cStart, cStarted := c.startTime()
	otherStart, otherStarted := other.startTime()
	return cStarted && otherStarted && cStart.After(otherStart)
}

// actionsJob returns the repository and Actions job id a check run links to.
// A query or fragment is ignored, as it is when the run is linked to its
// workflow run for failure diagnosis.
func (c statusCheckRun) actionsJob() (string, int64, bool) {
	link := strings.TrimSpace(c.DetailsURL)
	if end := strings.IndexAny(link, "?#"); end >= 0 {
		link = link[:end]
	}
	repository, job, ok := managedActionsJobURLIdentity(link)
	return repository, job.JobID, ok
}

// startTime returns the time the check run started. A check that has not
// started is reported with the zero time, which is not a real start.
func (c statusCheckRun) startTime() (time.Time, bool) {
	started, err := time.Parse(time.RFC3339, strings.TrimSpace(c.StartedAt))
	if err != nil || started.IsZero() {
		return time.Time{}, false
	}
	return started, true
}

// ciExecutionIDFromJSON identifies the current check executions from their
// provider execution links. Status changes and API ordering are not new work;
// rerun job links are. Legacy or incomplete observations cannot renew a wait.
func ciExecutionIDFromJSON(raw json.RawMessage) string {
	var checks []statusCheckRun
	if err := json.Unmarshal(raw, &checks); err != nil || len(checks) == 0 {
		return ""
	}
	links := make(map[string]struct{})
	for _, check := range checks {
		if check.Status == "" {
			return ""
		}
		link := strings.TrimSpace(check.DetailsURL)
		if link == "" {
			return ""
		}
		links[link] = struct{}{}
	}
	if len(links) == 0 {
		return ""
	}
	ordered := make([]string, 0, len(links))
	for link := range links {
		ordered = append(ordered, link)
	}
	sort.Strings(ordered)
	return fmt.Sprintf("checks:%x", sha256.Sum256([]byte(strings.Join(ordered, "\x00"))))
}

// ciHasActiveChecksFromJSON preserves the active-check fact that a failure-first
// rollup intentionally hides. It is used only to retain ownership until an
// already-running current-head workflow reaches a state where GitHub accepts a
// targeted rerun.
func ciHasActiveChecksFromJSON(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	var legacy string
	if err := json.Unmarshal(raw, &legacy); err == nil {
		switch strings.ToLower(strings.TrimSpace(legacy)) {
		case "pending", "in_progress", "queued":
			return true
		default:
			return false
		}
	}
	checks, err := decodeLatestStatusChecks(raw)
	if err != nil || len(checks) == 0 || trimmed == "null" {
		return false
	}
	for _, check := range checks {
		status := strings.ToUpper(strings.TrimSpace(check.Status))
		switch status {
		case "QUEUED", "IN_PROGRESS", "WAITING", "PENDING", "REQUESTED", "CANCEL_REQUESTED":
			return true
		case "COMPLETED":
			continue
		case "":
			switch strings.ToUpper(strings.TrimSpace(check.State)) {
			case "PENDING", "QUEUED", "IN_PROGRESS":
				return true
			}
		}
	}
	return false
}

func ciActiveWorkflowChecksFromJSON(raw json.RawMessage) []CIWorkflowCheck {
	checks, err := decodeLatestStatusChecks(raw)
	if err != nil || len(checks) == 0 {
		return nil
	}
	active := make([]CIWorkflowCheck, 0)
	for _, check := range checks {
		status := strings.ToUpper(strings.TrimSpace(check.Status))
		isActive := false
		switch status {
		case "QUEUED", "IN_PROGRESS", "WAITING", "PENDING", "REQUESTED", "CANCEL_REQUESTED":
			isActive = true
		case "":
			switch strings.ToUpper(strings.TrimSpace(check.State)) {
			case "PENDING", "QUEUED", "IN_PROGRESS":
				isActive = true
			}
		}
		if isActive {
			repository, identity, _ := managedActionsJobURLIdentity(strings.TrimSpace(check.DetailsURL))
			active = append(active, CIWorkflowCheck{
				Name: strings.TrimSpace(check.Name), DetailsURL: strings.TrimSpace(check.DetailsURL),
				Repository: repository, RunID: identity.RunID,
			})
		}
	}
	return active
}

// CIFailedWorkflow identifies the only workflow responsible for failed CI.
type CIFailedWorkflow struct {
	RunID        string
	FailedChecks []CIFailedCheck
	CheckNames   []string
}

// ciFailedWorkflowFromJSON identifies the sole failing workflow and reports
// whether it still has active checks. Unlinked failures cannot qualify.
func ciFailedWorkflowFromJSON(raw json.RawMessage) (*CIFailedWorkflow, bool, bool) {
	checks, err := decodeLatestStatusChecks(raw)
	if err != nil || len(checks) == 0 {
		return nil, false, false
	}
	type runState struct {
		failedChecks []CIFailedCheck
		checkNames   []string
		unknownName  bool
		active       bool
	}
	runs := make(map[string]runState)
	unidentifiedFailure := false
	for _, check := range checks {
		match := githubActionsJobURLPattern.FindStringSubmatch(strings.TrimSpace(check.DetailsURL))
		status := strings.ToUpper(strings.TrimSpace(check.Status))
		conclusion := strings.ToUpper(strings.TrimSpace(check.Conclusion))
		checkState := strings.ToUpper(strings.TrimSpace(check.State))
		failed := (checkState == "FAILURE" || checkState == "ERROR") || (status == "COMPLETED" && conclusion != "" &&
			conclusion != "SUCCESS" && conclusion != "SKIPPED" && conclusion != "NEUTRAL")
		if len(match) != 2 {
			if failed {
				// An unlinked failure cannot be proven to belong to the
				// diagnosed workflow, so it must not be hidden by waiting for
				// another workflow's active sibling.
				unidentifiedFailure = true
			}
			continue
		}
		state := runs[match[1]]
		name := strings.TrimSpace(check.Name)
		if name == "" {
			state.unknownName = true
		} else {
			state.checkNames = append(state.checkNames, name)
		}
		if failed {
			if name == "" {
				unidentifiedFailure = true
				continue
			}
			state.failedChecks = append(state.failedChecks, CIFailedCheck{
				Name:       name,
				DetailsURL: strings.TrimSpace(check.DetailsURL),
			})
		} else {
			switch status {
			case "QUEUED", "IN_PROGRESS", "WAITING", "PENDING", "REQUESTED", "CANCEL_REQUESTED":
				state.active = true
			}
		}
		runs[match[1]] = state
	}
	if unidentifiedFailure {
		return nil, false, false
	}
	var blocked *CIFailedWorkflow
	active := false
	for runID, state := range runs {
		if len(state.failedChecks) == 0 {
			continue
		}
		if blocked != nil {
			return nil, false, true
		}
		if state.unknownName {
			// The selected job name cannot be proven unique when another
			// execution in this workflow has no name in the rollup.
			return nil, false, false
		}
		blocked = &CIFailedWorkflow{RunID: runID, FailedChecks: state.failedChecks, CheckNames: state.checkNames}
		active = state.active
	}
	if blocked == nil {
		return nil, false, false
	}
	sort.Slice(blocked.FailedChecks, func(i, j int) bool {
		return blocked.FailedChecks[i].DetailsURL < blocked.FailedChecks[j].DetailsURL
	})
	sort.Strings(blocked.CheckNames)
	return blocked, active, false
}

func ciRerunBlockedWorkflowRunIDFromJSON(raw json.RawMessage) string {
	evidence, active, _ := ciFailedWorkflowFromJSON(raw)
	if !active {
		return ""
	}
	return evidence.RunID
}

// rollupStateFromJSON converts the raw `gh pr list --json
// statusCheckRollup` value into the canonical rollup string the rest of
// the codebase compares against in T4CheapGate.
//
// Older gh versions emit the value as a flat string ("success",
// "failure", "pending"); newer versions emit an array of CheckRun
// objects whose Conclusion and Status fields must be folded. The
// returned string is "success", "failure", "pending", or "" when the
// value is absent / empty / unrecognised.
func rollupStateFromJSON(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var legacy string
	if err := json.Unmarshal(raw, &legacy); err == nil {
		return legacy
	}
	checks, err := decodeLatestStatusChecks(raw)
	if err != nil {
		return ""
	}
	if len(checks) == 0 {
		return ""
	}
	failure := false
	pending := false
	for _, run := range checks {
		status := strings.ToUpper(strings.TrimSpace(run.Status))
		if status != "" {
			if status != "COMPLETED" {
				pending = true
				continue
			}
			conclusion := strings.ToUpper(strings.TrimSpace(run.Conclusion))
			if conclusion != "" && conclusion != "SUCCESS" && conclusion != "SKIPPED" && conclusion != "NEUTRAL" {
				failure = true
			}
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(run.State)) {
		case "FAILURE", "ERROR":
			failure = true
		case "SUCCESS":
		default:
			pending = true
		}
	}
	if failure {
		return "failure"
	}
	if pending {
		return "pending"
	}
	return "success"
}

type dependencySummary struct {
	BlockedBy      int `json:"blocked_by"`
	TotalBlockedBy int `json:"total_blocked_by"`
	Blocking       int `json:"blocking"`
	TotalBlocking  int `json:"total_blocking"`
}

type issueEventPayload struct {
	Event     string              `json:"event"`
	BlockedBy *dependencyIssueRef `json:"blocked_by"`
	Source    *eventSource        `json:"source"`
}

type dependencyIssueRef struct {
	Number int `json:"number"`
}

type eventSource struct {
	Issue *dependencyIssueRef `json:"issue"`
}

func (c *CLIClient) command(ctx context.Context, name string, arg ...string) *exec.Cmd {
	if name == "gh" && c.RepoOverride != "" {
		arg = append(arg, "--repo", c.RepoOverride)
	}
	if c.runner != nil {
		return c.runner.Run(ctx, name, arg...)
	}
	return exec.CommandContext(ctx, name, arg...)
}

// runCmd executes the cmd with the supplied ctx and reports a wrapped
// error. When ctx is done at exit time, the wrapped error preserves the
// ctx error (via errors.Is) instead of the underlying "signal: killed"
// so callers can detect cancellation. For both branches the captured
// stdout/stderr is appended to the error message when non-empty so the
// surfaced `gh` output (auth failure, rate-limit message, network error
// text) survives the wrap.
func (c *CLIClient) runCmd(ctx context.Context, cmd *exec.Cmd, errMsg string) ([]byte, error) {
	out, err := cmd.CombinedOutput()
	for err != nil {
		commandErr := commandError(ctx, errMsg, err, out)
		rateLimit, ok := commandErr.(*RateLimitError)
		if !ok || rateLimit.RetryAfter <= 0 {
			return out, commandErr
		}
		if err := waitForRateLimit(ctx, rateLimit.RetryAfter); err != nil {
			return out, fmt.Errorf("%w: %w", rateLimit, err)
		}
		// Rebuild through the client seam so injected runners observe every
		// request, including rate-limit retries.
		retry := c.command(ctx, cmd.Path, cmd.Args[1:]...)
		retry.Dir = cmd.Dir
		retry.Env = cmd.Env
		configureCancelProcessGroup(retry)
		out, err = retry.CombinedOutput()
	}
	return out, nil
}

func commandError(ctx context.Context, errMsg string, err error, out []byte) error {
	suffix := ""
	if len(bytes.TrimSpace(out)) > 0 {
		suffix = "\n" + string(out)
	}
	failure := fmt.Errorf("%s: %w%s", errMsg, err, suffix)
	if cerr := ctx.Err(); cerr != nil {
		failure = fmt.Errorf("%s (context: %w): %w%s", errMsg, cerr, err, suffix)
	}
	return classifyCommandError(newCommandFailure(failure, out))
}

// commandFailure is a failed gh command with the answer that GitHub gave. gh
// passes that answer to a script only as text. newCommandFailure is the place
// that reads the statuses and "already exists" from it; callers ask for them
// with errors.As. The type adds nothing to the message.
type commandFailure struct {
	err error
	// httpStatuses holds each status that the output writes as "HTTP nnn",
	// which is how gh reports it: "gh: Not Found (HTTP 404)".
	httpStatuses []int
	// alreadyExists is set when the output says that something already exists.
	alreadyExists bool
}

func (e *commandFailure) Error() string { return e.err.Error() }
func (e *commandFailure) Unwrap() error { return e.err }

var httpStatusPattern = regexp.MustCompile(`(?i)http (\d{3})`)

func newCommandFailure(err error, out []byte) *commandFailure {
	failure := &commandFailure{
		err:           err,
		alreadyExists: bytes.Contains(bytes.ToLower(out), []byte("already exists")),
	}
	for _, match := range httpStatusPattern.FindAllSubmatch(out, -1) {
		if status, err := strconv.Atoi(string(match[1])); err == nil {
			failure.httpStatuses = append(failure.httpStatuses, status)
		}
	}
	return failure
}

// isHTTPNotFound reports whether the output of a failed gh command names HTTP
// 404. A bare "not found" is not enough: a missing gh binary says that too.
func isHTTPNotFound(err error) bool {
	var failure *commandFailure
	return errors.As(err, &failure) && slices.Contains(failure.httpStatuses, http.StatusNotFound)
}

// isAlreadyExists reports whether gh refused to create something because it
// already exists.
func isAlreadyExists(err error) bool {
	var failure *commandFailure
	return errors.As(err, &failure) && failure.alreadyExists
}

func classifyRateLimit(err error) error {
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "rate limit") || strings.Contains(message, "retry-after") {
		return &RateLimitError{Err: err, RetryAfter: parseRateLimitRetryAfter(message, time.Now())}
	}
	return err
}

var retryAfterPattern = regexp.MustCompile(`retry[- ]after\s*:?\s*(\d+)`)
var resetAtPattern = regexp.MustCompile(`reset(?:s)?(?: at)?\s*:?\s*(\d{4}-\d\d-\d\d[t ][^\s]+)`)

func parseRateLimitRetryAfter(message string, now time.Time) time.Duration {
	if match := retryAfterPattern.FindStringSubmatch(message); len(match) == 2 {
		if seconds, err := strconv.Atoi(match[1]); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	}
	if match := resetAtPattern.FindStringSubmatch(message); len(match) == 2 {
		if reset, err := time.Parse(time.RFC3339, strings.ToUpper(strings.ReplaceAll(match[1], " ", "T"))); err == nil && reset.After(now) {
			return time.Until(reset)
		}
	}
	return 0
}

func waitForRateLimit(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *CLIClient) resolveRepo(ctx context.Context) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.repo != nil && c.repo.override == c.RepoOverride {
		return c.repo.owner, c.repo.name, nil
	}

	out, err := c.readCommand(ctx, "gh repo view", "repo", "view", "--json", "owner,name")
	if err != nil {
		return "", "", fmt.Errorf("gh repo view: %w", err)
	}

	var repo struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(out, &repo); err != nil {
		return "", "", fmt.Errorf("parse repo: %w", err)
	}
	if repo.Owner.Login == "" || repo.Name == "" {
		return "", "", fmt.Errorf("parse repo: missing owner or name")
	}

	c.repo = &repoRef{override: c.RepoOverride, owner: repo.Owner.Login, name: repo.Name}
	return c.repo.owner, c.repo.name, nil
}

// FetchDefaultBranch returns the default branch GitHub reports for the current
// repository. A repository with no default branch (for example an empty one) or
// an unreadable answer is an error, never an empty success.
func (c *CLIClient) FetchDefaultBranch(ctx context.Context) (string, error) {
	out, err := c.readCommand(ctx, "gh repo view", "repo", "view", "--json", "defaultBranchRef")
	if err != nil {
		return "", fmt.Errorf("gh repo view: %w", err)
	}
	var repo struct {
		DefaultBranchRef *struct {
			Name string `json:"name"`
		} `json:"defaultBranchRef"`
	}
	if err := json.Unmarshal(out, &repo); err != nil {
		return "", fmt.Errorf("parse default branch: %w", err)
	}
	if repo.DefaultBranchRef == nil || strings.TrimSpace(repo.DefaultBranchRef.Name) == "" {
		return "", fmt.Errorf("repository reports no default branch")
	}
	return strings.TrimSpace(repo.DefaultBranchRef.Name), nil
}

// RepoName returns the current repo in owner/name format.
func (c *CLIClient) RepoName(ctx context.Context) (string, error) {
	owner, name, err := c.resolveRepo(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s", owner, name), nil
}

// ListWorkflowJobs returns jobs for the latest attempt of one workflow run.
// Callers must still validate each job's run identity and attempt before
// selecting a database ID for mutation.
func (c *CLIClient) ListWorkflowJobs(ctx context.Context, runID string) ([]CIWorkflowJob, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(runID), 10, 64)
	if err != nil || id == 0 {
		return nil, fmt.Errorf("list workflow jobs: invalid workflow run ID %q", runID)
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, fmt.Errorf("list workflow jobs: resolve repository: %w", err)
	}
	path := fmt.Sprintf("repos/%s/%s/actions/runs/%d/jobs?filter=latest&per_page=100", owner, repo, id)
	out, err := c.readCommand(ctx, "gh api workflow jobs", "api", path)
	if err != nil {
		return nil, fmt.Errorf("gh api workflow jobs: %w", err)
	}
	var response struct {
		TotalCount int             `json:"total_count"`
		Jobs       []CIWorkflowJob `json:"jobs"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, fmt.Errorf("parse workflow jobs: %w", err)
	}
	if response.TotalCount != len(response.Jobs) {
		return nil, fmt.Errorf("parse workflow jobs: incomplete latest-attempt job list")
	}
	for _, job := range response.Jobs {
		if job.ID <= 0 || job.RunID <= 0 || uint64(job.RunID) != id || job.RunAttempt <= 0 || strings.TrimSpace(job.Name) == "" {
			return nil, fmt.Errorf("parse workflow jobs: incomplete or foreign job identity")
		}
	}
	return response.Jobs, nil
}

// RerunWorkflowJob requests a rerun of one Actions job. This mutation is not
// retried after transport ambiguity; callers must reconcile the workflow
// attempt before deciding whether another mutation is safe.
func (c *CLIClient) RerunWorkflowJob(ctx context.Context, jobID int64) error {
	if jobID <= 0 {
		return fmt.Errorf("rerun workflow job: invalid job database ID %d", jobID)
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return fmt.Errorf("rerun workflow job: resolve repository: %w", err)
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	endpoint := fmt.Sprintf("repos/%s/%s/actions/jobs/%d/rerun", owner, repo, jobID)
	_, err = c.runCmd(callCtx, c.command(callCtx, "gh", "api", "--method", "POST", "-H", "Accept: application/vnd.github+json", endpoint), "gh api rerun workflow job")
	if err != nil {
		return fmt.Errorf("gh api rerun workflow job: %w", err)
	}
	return nil
}

// FetchIssue fetches issue metadata via gh CLI.
func (c *CLIClient) FetchIssue(ctx context.Context, number int) (*Issue, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	issue, err := c.fetchIssuePayload(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}

	blockedBy := parseBlockedBy(issue.Body)
	if nativeBlockedBy, err := c.fetchIssueDependencies(ctx, owner, repo, number, issue); err == nil {
		blockedBy = mergeIssueNumbers(blockedBy, nativeBlockedBy)
	}

	return issueFromPayload(issue, blockedBy), nil
}

func issueFromPayload(issue issuePayload, blockedBy []int) *Issue {
	return &Issue{
		Number:    issue.Number,
		State:     issue.State,
		Title:     issue.Title,
		Body:      issue.Body,
		Labels:    labelNames(issue.Labels),
		BlockedBy: blockedBy,
	}
}

// FetchIssueContent fetches the current issue fields used to render an
// AgentRun without the dependency resolution performed by FetchIssue.
func (c *CLIClient) FetchIssueContent(ctx context.Context, number int) (*Issue, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	issue, err := c.fetchIssuePayload(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	return issueFromPayload(issue, nil), nil
}

// FetchIssueState fetches only the current state needed to recheck a blocker.
func (c *CLIClient) FetchIssueState(ctx context.Context, number int) (string, error) {
	issue, err := c.FetchIssueContent(ctx, number)
	if err != nil {
		return "", err
	}
	return issue.State, nil
}

// FetchPR fetches pull request metadata via gh CLI.
func (c *CLIClient) FetchPR(ctx context.Context, number int) (*PR, error) {
	_, _, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	out, err := c.readCommand(ctx, "gh pr view", "pr", "view", fmt.Sprintf("%d", number), "--json", "number,title,body,state,mergedAt,headRefName,headRefOid,baseRefName,closingIssuesReferences")
	if err != nil {
		return nil, fmt.Errorf("gh pr view: %w", err)
	}

	var payload prPayload
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("parse pr: %w", err)
	}

	var linkedIssueNumbers []int
	for _, reference := range payload.ClosingIssuesReferences {
		if reference.Number > 0 {
			linkedIssueNumbers = append(linkedIssueNumbers, reference.Number)
		}
	}

	return &PR{
		Number:             payload.Number,
		State:              payload.State,
		Title:              payload.Title,
		Body:               payload.Body,
		Merged:             strings.TrimSpace(payload.MergedAt) != "",
		HeadRefName:        payload.HeadRefName,
		HeadRefOid:         payload.HeadRefOid,
		BaseRefName:        payload.BaseRefName,
		BaseRefOid:         payload.BaseRefOid,
		linkedIssueNumber:  firstLinkedIssueNumber(linkedIssueNumbers),
		linkedIssueNumbers: linkedIssueNumbers,
	}, nil
}

func (c *CLIClient) fetchPRClosingIssueNumbers(ctx context.Context, number int) ([]int, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	query := `query($owner:String!,$repo:String!,$number:Int!){repository(owner:$owner,name:$repo){pullRequest(number:$number){closingIssuesReferences(first:100){nodes{number}}}}}`
	out, err := c.readCommand(ctx, "gh api graphql", "api", "graphql", "-F", "owner="+owner, "-F", "repo="+repo, "-F", fmt.Sprintf("number=%d", number), "-f", "query="+query)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ClosingIssuesReferences struct {
						Nodes []struct {
							Number int `json:"number"`
						} `json:"nodes"`
					} `json:"closingIssuesReferences"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("parse graphql PR: %w", err)
	}
	numbers := make([]int, 0, len(payload.Data.Repository.PullRequest.ClosingIssuesReferences.Nodes))
	for _, node := range payload.Data.Repository.PullRequest.ClosingIssuesReferences.Nodes {
		if node.Number > 0 {
			numbers = append(numbers, node.Number)
		}
	}
	return numbers, nil
}

func firstLinkedIssueNumber(numbers []int) int {
	if len(numbers) == 0 {
		return 0
	}
	return numbers[0]
}

// FetchIssueDependencies fetches native GitHub issue dependencies via gh CLI.
func (c *CLIClient) FetchIssueDependencies(ctx context.Context, number int) ([]int, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	issue, err := c.fetchIssuePayload(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}

	return c.fetchIssueDependencies(ctx, owner, repo, number, issue)
}

// FindPRByBranch finds the most recent pull request for a branch via gh CLI.
func (c *CLIClient) FindPRByBranch(ctx context.Context, branch string) (*PR, error) {
	out, err := c.readCommand(ctx, "gh pr list", "pr", "list", "--head", branch, "--state", "all", "--json", "number,state,body,mergedAt,headRefName,headRefOid,baseRefName,updatedAt,closedAt,reviewDecision,mergeStateStatus,statusCheckRollup", "--limit", "1")
	if err != nil {
		return nil, fmt.Errorf("gh pr list: %w", err)
	}

	var payloads []prPayload
	if err := json.Unmarshal(out, &payloads); err != nil {
		return nil, fmt.Errorf("parse prs: %w", err)
	}
	if len(payloads) == 0 {
		return nil, nil
	}
	payload := payloads[0]
	rerunEvidence, active, multipleFailures := ciFailedWorkflowFromJSON(payload.StatusCheckRollup)
	var activeFailedWorkflowRunID string
	var activeFailedWorkflowFailedCheckNames []string
	var activeFailedWorkflowFailedChecks []CIFailedCheck
	var activeFailedWorkflowCheckNames []string
	if active {
		activeFailedWorkflowRunID = rerunEvidence.RunID
		activeFailedWorkflowFailedChecks = append([]CIFailedCheck(nil), rerunEvidence.FailedChecks...)
		activeFailedWorkflowCheckNames = append([]string(nil), rerunEvidence.CheckNames...)
		activeFailedWorkflowFailedCheckNames = make([]string, 0, len(activeFailedWorkflowFailedChecks))
		for _, check := range activeFailedWorkflowFailedChecks {
			activeFailedWorkflowFailedCheckNames = append(activeFailedWorkflowFailedCheckNames, check.Name)
		}
	}
	var linkedIssueNumbers []int
	if strings.TrimSpace(payload.MergedAt) != "" || strings.EqualFold(payload.State, "merged") {
		// Native references enrich the parsed PR, but a transient GraphQL
		// failure must not hide closing intent already present in its body.
		linkedIssueNumbers, _ = c.fetchPRClosingIssueNumbers(ctx, payload.Number)
	}
	return &PR{
		Number:                      payload.Number,
		State:                       payload.State,
		Body:                        payload.Body,
		Merged:                      strings.TrimSpace(payload.MergedAt) != "",
		HeadRefName:                 payload.HeadRefName,
		HeadRefOid:                  payload.HeadRefOid,
		BaseRefName:                 payload.BaseRefName,
		BaseRefOid:                  payload.BaseRefOid,
		linkedIssueNumber:           firstLinkedIssueNumber(linkedIssueNumbers),
		linkedIssueNumbers:          linkedIssueNumbers,
		UpdatedAt:                   parseGitHubTime(payload.UpdatedAt),
		ClosedAt:                    parseGitHubTime(payload.ClosedAt),
		ReviewDecision:              payload.ReviewDecision,
		MergeStateStatus:            payload.MergeStateStatus,
		StatusCheckRollup:           rollupStateFromJSON(payload.StatusCheckRollup),
		CIHasActiveChecks:           ciHasActiveChecksFromJSON(payload.StatusCheckRollup),
		CIActiveWorkflowChecks:      ciActiveWorkflowChecksFromJSON(payload.StatusCheckRollup),
		CIFailedWorkflow:            rerunEvidence,
		CIMultipleFailedWorkflows:   multipleFailures,
		CIActiveFailedWorkflowRunID: activeFailedWorkflowRunID,
		CIActiveFailedWorkflowRunFailedCheckNames: activeFailedWorkflowFailedCheckNames,
		CIActiveFailedWorkflowRunFailedChecks:     activeFailedWorkflowFailedChecks,
		CIActiveFailedWorkflowRunCheckNames:       activeFailedWorkflowCheckNames,
		CIExecutionID:                             ciExecutionIDFromJSON(payload.StatusCheckRollup),
	}, nil
}

// prListPageLimit caps the number of PRs fetched in a single `gh pr list`
// invocation. The review daemon scans all open PRs but is not a real-time
// system; a high cap is appropriate.
const prListPageLimit = "1000"

// ListOpenPRs lists all open pull requests in the current repo via gh CLI.
func (c *CLIClient) ListOpenPRs(ctx context.Context) ([]PR, error) {
	out, err := c.readCommand(ctx, "gh pr list", "pr", "list", "--state", "open", "--json", "number,state,title,body,mergedAt,headRefName,headRefOid,updatedAt", "--limit", prListPageLimit)
	if err != nil {
		return nil, fmt.Errorf("gh pr list: %w", err)
	}

	var payloads []prPayload
	if err := json.Unmarshal(out, &payloads); err != nil {
		return nil, fmt.Errorf("parse prs: %w", err)
	}

	prs := make([]PR, 0, len(payloads))
	for _, payload := range payloads {
		prs = append(prs, PR{
			Number:      payload.Number,
			State:       payload.State,
			Title:       payload.Title,
			Body:        payload.Body,
			Merged:      strings.TrimSpace(payload.MergedAt) != "",
			HeadRefName: payload.HeadRefName,
			HeadRefOid:  payload.HeadRefOid,
			UpdatedAt:   parseGitHubTime(payload.UpdatedAt),
		})
	}
	return prs, nil
}

func parseGitHubTime(value string) time.Time {
	t, _ := time.Parse(time.RFC3339, value)
	return t
}

type prCommentPayload struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

type prReviewPayload struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	State     string `json:"state"`
	CommitID  string `json:"commit_id"`
	Submitted string `json:"submitted_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

type prReviewCommentPayload struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	CommitID  string `json:"commit_id"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

type authenticatedUserPayload struct {
	Login string `json:"login"`
}

// AuthenticatedLogin returns the login for the GitHub user authenticated to
// the gh CLI. A blank login is rejected so callers can fail closed.
func (c *CLIClient) AuthenticatedLogin(ctx context.Context) (string, error) {
	out, err := c.readCommand(ctx, "gh api authenticated user", "api", "user")
	if err != nil {
		return "", fmt.Errorf("gh api authenticated user: %w", err)
	}

	var user authenticatedUserPayload
	if err := json.Unmarshal(out, &user); err != nil {
		return "", fmt.Errorf("parse authenticated user: %w", err)
	}
	login := strings.TrimSpace(user.Login)
	if login == "" {
		return "", fmt.Errorf("parse authenticated user: empty login")
	}
	return login, nil
}

// prCommentPageSize is the per-page count for `gh api` paginated calls.
// 100 is the largest value GitHub accepts.
const prCommentPageSize = "100"

// ListPRComments fetches PR conversation (issue-style) comments for the given
// PR number via the GitHub REST API. These are the comments that appear in
// the PR's "Conversation" tab, where `/sandman review` is typically posted.
func (c *CLIClient) ListPRComments(ctx context.Context, number int) ([]PRComment, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	path := fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=%s&sort=created&direction=asc", owner, repo, number, prCommentPageSize)
	out, err := c.readCommand(ctx, "gh api pr comments", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api pr comments: %w", err)
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}

	var payloads []prCommentPayload
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []prCommentPayload
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse pr comments: %w", err)
		}
		payloads = append(payloads, page...)
	}

	comments := make([]PRComment, 0, len(payloads))
	for _, payload := range payloads {
		comments = append(comments, PRComment{
			ID:          strconv.FormatInt(payload.ID, 10),
			Body:        payload.Body,
			AuthorLogin: payload.User.Login,
			CreatedAt:   parseGitHubTime(payload.CreatedAt),
			UpdatedAt:   parseGitHubTime(payload.UpdatedAt),
		})
	}
	return comments, nil
}

// ListPRReviews fetches formal pull-request reviews. It is an optional
// review-daemon capability because ordinary GitHub clients need only the
// conversation-comment surface exposed by Client.
func (c *CLIClient) ListPRReviews(ctx context.Context, number int) ([]PRReview, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews?per_page=%s", owner, repo, number, prCommentPageSize)
	out, err := c.readCommand(ctx, "gh api pr reviews", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api pr reviews: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var result []PRReview
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []prReviewPayload
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse pr reviews: %w", err)
		}
		for _, payload := range page {
			result = append(result, PRReview{ID: strconv.FormatInt(payload.ID, 10), Body: payload.Body, State: payload.State, CommitID: payload.CommitID, AuthorLogin: payload.User.Login, CreatedAt: parseGitHubTime(payload.Submitted)})
		}
	}
	return result, nil
}

// CollaboratorPermission returns login's permission on the repository as
// GitHub reports it: admin, write, read or none (GitHub reports maintain as
// write and triage as read). A login GitHub does not know as a user answers
// HTTP 404 and has no permission. An empty login is refused without a call.
func (c *CLIClient) CollaboratorPermission(ctx context.Context, login string) (string, error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return "", fmt.Errorf("gh api collaborator permission: login must not be empty")
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return "", err
	}
	path := fmt.Sprintf("repos/%s/%s/collaborators/%s/permission", owner, repo, url.PathEscape(login))
	out, err := c.readCommand(ctx, "gh api collaborator permission", "api", path)
	if err != nil {
		if isHTTPNotFound(err) {
			return "none", nil
		}
		return "", fmt.Errorf("gh api collaborator permission: %w", err)
	}
	var payload struct {
		Permission string `json:"permission"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return "", fmt.Errorf("parse collaborator permission: %w", err)
	}
	permission := strings.ToLower(strings.TrimSpace(payload.Permission))
	if permission == "" {
		return "", fmt.Errorf("parse collaborator permission: empty permission")
	}
	return permission, nil
}

// ListPRReviewComments fetches inline pull-request review comments.
func (c *CLIClient) ListPRReviewComments(ctx context.Context, number int) ([]PRReviewComment, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("repos/%s/%s/pulls/%d/comments?per_page=%s", owner, repo, number, prCommentPageSize)
	out, err := c.readCommand(ctx, "gh api pr review comments", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api pr review comments: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var result []PRReviewComment
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []prReviewCommentPayload
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse pr review comments: %w", err)
		}
		for _, payload := range page {
			result = append(result, PRReviewComment{ID: strconv.FormatInt(payload.ID, 10), Body: payload.Body, Path: payload.Path, Line: payload.Line, CommitID: payload.CommitID, AuthorLogin: payload.User.Login, CreatedAt: parseGitHubTime(payload.CreatedAt)})
		}
	}
	return result, nil
}

// ListIssueComments fetches issue conversation comments for the given
// issue number via the GitHub REST API. These are the comments posted on
// the issue (not on a PR), used by Specification expansion to discover child issue
// references that live in the conversation rather than the issue body.
func (c *CLIClient) ListIssueComments(ctx context.Context, number int) ([]IssueComment, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	path := fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=%s&sort=created&direction=asc", owner, repo, number, prCommentPageSize)
	out, err := c.readCommand(ctx, "gh api issue comments", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api issue comments: %w", err)
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}

	var payloads []prCommentPayload
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []prCommentPayload
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse issue comments: %w", err)
		}
		payloads = append(payloads, page...)
	}

	comments := make([]IssueComment, 0, len(payloads))
	for _, payload := range payloads {
		var createdAt time.Time
		if payload.CreatedAt != "" {
			if t, err := time.Parse(time.RFC3339, payload.CreatedAt); err == nil {
				createdAt = t
			}
		}
		comments = append(comments, IssueComment{
			ID:        strconv.FormatInt(payload.ID, 10),
			Body:      payload.Body,
			CreatedAt: createdAt,
		})
	}
	return comments, nil
}

// ListSubIssues fetches the issue numbers of the given parent issue's native
// GitHub sub-issues via the REST API. It returns a non-nil empty slice when
// the parent has no sub-issues. The endpoint is
// GET /repos/{owner}/{repo}/issues/{number}/sub_issues.
func (c *CLIClient) ListSubIssues(ctx context.Context, parent int) ([]int, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	path := fmt.Sprintf("repos/%s/%s/issues/%d/sub_issues?per_page=%s", owner, repo, parent, prCommentPageSize)
	out, err := c.readCommand(ctx, "gh api sub issues", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api sub issues: %w", err)
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return []int{}, nil
	}

	var payloads []struct {
		Number int `json:"number"`
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []struct {
			Number int `json:"number"`
		}
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse sub issues: %w", err)
		}
		payloads = append(payloads, page...)
	}

	nums := make([]int, 0, len(payloads))
	for _, payload := range payloads {
		nums = append(nums, payload.Number)
	}
	return nums, nil
}

func (c *CLIClient) fetchIssuePayload(ctx context.Context, owner, repo string, number int) (issuePayload, error) {
	out, err := c.readCommand(ctx, "gh api issue", "api", "-H", "Accept: application/vnd.github+json", fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, number))
	if err != nil {
		return issuePayload{}, fmt.Errorf("gh api issue: %w", err)
	}

	var issue issuePayload
	if err := json.Unmarshal(out, &issue); err != nil {
		return issuePayload{}, fmt.Errorf("parse issue: %w", err)
	}

	return issue, nil
}

func (c *CLIClient) fetchIssueDependencies(ctx context.Context, owner, repo string, number int, issue issuePayload) ([]int, error) {
	blockedBy := mergeIssueNumbers(
		parseDependencyIssueNumbers(issue.BlockedBy),
		parseDependencyIssueNumbers(issue.IssueDependencies.BlockedBy),
	)
	if len(blockedBy) > 0 {
		return blockedBy, nil
	}

	// Consult the dedicated /dependencies/blocked_by endpoint for the
	// current set of native blockers. GitHub's public issue payload
	// (repos/{o}/{r}/issues/{n}) returns `blocked_by: null` and
	// `issue_dependencies: null` even when the issue has active native
	// blockers; the dedicated endpoint is the only REST source that
	// surfaces the current state (verified against threeterm #278 in
	// 2026-07). It returns an array of issue objects whose `number`
	// field is the blocker. A non-empty current-state response is
	// authoritative; an empty response retains the legacy event fallback
	// because some repositories expose older event-driven relationships only.
	if current, err := c.fetchIssueDependencyBlockers(ctx, owner, repo, number); err == nil && len(current) > 0 {
		return current, nil
	}

	path := fmt.Sprintf("repos/%s/%s/issues/%d/events", owner, repo, number)
	out, err := c.readCommand(ctx, "gh api issue events", "api", "-H", "Accept: application/vnd.github+json", path)
	if err != nil {
		return nil, fmt.Errorf("gh api issue events: %w", err)
	}

	var events []issueEventPayload
	if err := json.Unmarshal(out, &events); err != nil {
		return nil, fmt.Errorf("parse issue events: %w", err)
	}

	return parseDependencyEvents(events), nil
}

// fetchIssueDependencyBlockers fetches the *current* set of native
// blockers for an issue via the dedicated
// `GET /repos/{owner}/{repo}/issues/{number}/dependencies/blocked_by`
// REST endpoint. A successful empty response and an error both leave the
// caller to use the compatibility events fallback.
func (c *CLIClient) fetchIssueDependencyBlockers(ctx context.Context, owner, repo string, number int) ([]int, error) {
	path := fmt.Sprintf("repos/%s/%s/issues/%d/dependencies/blocked_by", owner, repo, number)
	out, err := c.readCommand(ctx, "gh api issue dependencies blocked_by", "api", "-H", "Accept: application/vnd.github+json", path)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || string(trimmed) == "[]" || string(trimmed) == "null" {
		return nil, nil
	}
	var payload []struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("parse issue dependencies: %w", err)
	}
	numbers := make([]int, 0, len(payload))
	for _, item := range payload {
		if item.Number > 0 {
			numbers = append(numbers, item.Number)
		}
	}
	return mergeIssueNumbers(numbers), nil
}

// parseBlockedBy returns the unique issue numbers declared as blockers
// under a `## Blocked by`, `## Depends on`, or `## Blocked-by` H2 section.
// Inline phrases such as "Blocked by #123" outside a heading are
// intentionally NOT recognized: prose mentions of the phrase appear
// across the issue tracker (including inside child-list annotations
// such as `- #10 (blocked by #2319)`) and treating them as
// authoritative blocker declarations caused unrelated parents to be
// marked as blocked. The heading-only contract is documented in
// docs/usage/issue-body-formats.md.
func parseBlockedBy(body string) []int {
	blockedBy := parseBlockedByHeading(body)
	if len(blockedBy) == 0 {
		return nil
	}
	return blockedBy
}

func parseBlockedByHeading(body string) []int {
	headingIdx := blockedByHeadingPattern.FindStringIndex(body)
	if headingIdx == nil {
		return nil
	}

	afterHeading := body[headingIdx[1]:]
	nextHeadingIdx := nextHeadingPattern.FindStringIndex(afterHeading)

	var section string
	if nextHeadingIdx != nil {
		section = afterHeading[:nextHeadingIdx[0]]
	} else {
		section = afterHeading
	}

	return parseBulletsInSection(section, bulletIssuePattern, bulletLinePattern)
}

// ParseChildrenFromBody returns the unique child issue numbers declared
// under any H2 whose title contains the word "children" or "child"
// (case-insensitive substring, matched by `childrenHeadingPattern`).
// Every matching H2 in the body is scanned in body order, so a body
// that carries an earlier empty `## Child notes` heading followed by
// a populated `## Leaf children` heading returns the leaf-row numbers
// and not an empty list; the implementation is the symmetric
// counterpart of `parentSectionReferences` (ADR-0042), which
// already iterates every matching parent heading. Each section ends
// at the next H2 heading. Bullet entries follow the same shape
// accepted by `## Blocked by` (bare `#N`, link bullet, titled link,
// trailing annotation). Markdown table rows that frame the issue
// reference with `|` delimiters are also accepted, so a children
// table under a `## Leaf children` heading (issue #305) is parsed by
// the same machinery as a bullet list. Inline phrases like
// `Children: #N` and `Child Issues: #N` are intentionally NOT
// recognized: they are frequently used in prose to refer to
// upstream issues, and treating them as authoritative child
// declarations made the resolver sensitive to incidental phrasing.
// The heading-only contract is documented in
// docs/usage/issue-body-formats.md.
func ParseChildrenFromBody(body string) []int {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	matches := headerLinePattern.FindAllStringIndex(body, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[int]struct{})
	var order []int
	for i, m := range matches {
		hStart, hEnd := m[0], m[1]
		headingText := strings.TrimSpace(body[hStart:hEnd])
		if !childrenHeadingPattern.MatchString(headingText) {
			continue
		}
		var sectionEnd int
		if i+1 < len(matches) {
			sectionEnd = matches[i+1][0]
		} else {
			sectionEnd = len(body)
		}
		section := body[hEnd:sectionEnd]
		for _, n := range parseBulletsInSection(section, bulletIssuePattern, bulletLinePattern, tableRowIssuePattern) {
			if n == 0 {
				continue
			}
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			order = append(order, n)
		}
	}
	if len(order) == 0 {
		return nil
	}
	return order
}

func parseBulletsInSection(section string, patterns ...*regexp.Regexp) []int {
	type bulletMatch struct {
		start  int
		number int
	}

	var matches []bulletMatch
	for _, pattern := range patterns {
		for _, indexes := range pattern.FindAllStringSubmatchIndex(section, -1) {
			groups := make([]string, 0, len(indexes)/2-1)
			for i := 2; i < len(indexes); i += 2 {
				if indexes[i] == -1 {
					groups = append(groups, "")
					continue
				}
				groups = append(groups, section[indexes[i]:indexes[i+1]])
			}
			number, ok := issueNumberFromMatch(groups...)
			if !ok {
				continue
			}
			matches = append(matches, bulletMatch{start: indexes[0], number: number})
		}
	}

	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].start < matches[j].start
	})

	blockedBy := make([]int, 0, len(matches))
	seen := make(map[int]struct{}, len(matches))
	for _, match := range matches {
		if _, ok := seen[match.number]; ok {
			continue
		}
		seen[match.number] = struct{}{}
		blockedBy = append(blockedBy, match.number)
	}
	if len(blockedBy) == 0 {
		return nil
	}
	return blockedBy
}

func issueNumberFromMatch(groups ...string) (int, bool) {
	for _, group := range groups {
		if group == "" {
			continue
		}
		number, err := strconv.Atoi(group)
		if err != nil {
			return 0, false
		}
		return number, true
	}
	return 0, false
}

func parseDependencyIssueNumbers(raw json.RawMessage) []int {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}

	var numbers []int
	collectDependencyIssueNumbers(value, &numbers)
	return mergeIssueNumbers(numbers)
}

func collectDependencyIssueNumbers(value any, numbers *[]int) {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if number, ok := issueNumberFromAny(item); ok {
				*numbers = append(*numbers, number)
				continue
			}
			collectDependencyIssueNumbers(item, numbers)
		}
	case map[string]any:
		if number, ok := issueNumberFromAny(typed["number"]); ok {
			*numbers = append(*numbers, number)
			return
		}
		for _, nested := range typed {
			switch nested.(type) {
			case []any, map[string]any:
				collectDependencyIssueNumbers(nested, numbers)
			}
		}
	}
}

func issueNumberFromAny(value any) (int, bool) {
	number, ok := value.(float64)
	if !ok {
		return 0, false
	}
	if number <= 0 || float64(int(number)) != number {
		return 0, false
	}
	return int(number), true
}

func parseDependencyEvents(events []issueEventPayload) []int {
	var blockedBy []int
	for _, event := range events {
		switch event.Event {
		case "blocked_by_added":
			if event.BlockedBy == nil || event.BlockedBy.Number == 0 {
				continue
			}
			blockedBy = mergeIssueNumbers(blockedBy, []int{event.BlockedBy.Number})
		case "blocked_by_removed":
			if event.BlockedBy == nil || event.BlockedBy.Number == 0 {
				continue
			}
			blockedBy = removeIssueNumber(blockedBy, event.BlockedBy.Number)
		case "cross-referenced":
			if event.Source == nil || event.Source.Issue == nil || event.Source.Issue.Number == 0 {
				continue
			}
			blockedBy = mergeIssueNumbers(blockedBy, []int{event.Source.Issue.Number})
		}
	}
	if len(blockedBy) == 0 {
		return nil
	}
	return blockedBy
}

func mergeIssueNumbers(groups ...[]int) []int {
	var merged []int
	seen := make(map[int]struct{})
	for _, group := range groups {
		for _, number := range group {
			if _, ok := seen[number]; ok {
				continue
			}
			seen[number] = struct{}{}
			merged = append(merged, number)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func removeIssueNumber(numbers []int, target int) []int {
	filtered := numbers[:0]
	for _, number := range numbers {
		if number == target {
			continue
		}
		filtered = append(filtered, number)
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// SearchIssues searches for issues via gh CLI.
//
// Results are sorted by issue number ascending because gh issue list
// returns issues in GitHub's default sort order (last updated) and many
// call sites (unbounded ranges, label/query selection) depend on a
// deterministic ascending order to produce stable batches.
func (c *CLIClient) SearchIssues(ctx context.Context, query string) ([]Issue, error) {
	out, err := c.readCommand(ctx, "gh issue list", "issue", "list", "--search", query, "--json", "number,state,title,body,labels", "--limit", "1000")
	if err != nil {
		return nil, fmt.Errorf("gh issue list: %w", err)
	}
	var payloads []issuePayload
	if err := json.Unmarshal(out, &payloads); err != nil {
		return nil, fmt.Errorf("parse issues: %w", err)
	}

	issues := make([]Issue, 0, len(payloads))
	for _, payload := range payloads {
		issues = append(issues, Issue{
			Number: payload.Number,
			State:  payload.State,
			Title:  payload.Title,
			Body:   payload.Body,
			Labels: labelNames(payload.Labels),
		})
	}
	sort.SliceStable(issues, func(i, j int) bool {
		return issues[i].Number < issues[j].Number
	})
	return issues, nil
}

func labelNames(labels []struct {
	Name string `json:"name"`
}) []string {
	if len(labels) == 0 {
		return nil
	}

	names := make([]string, 0, len(labels))
	for _, label := range labels {
		names = append(names, label.Name)
	}
	return names
}

// ListOpenIssues lists every open issue in the current repo via the
// GitHub REST API (`gh api repos/.../issues?state=open --paginate`).
// The REST endpoint returns issues AND pull requests, so each result
// is filtered client-side by checking the `pull_request` field (null
// for issues, populated for PRs) — only issues pass through. The
// result set is the last-resort harvest source for the Specification
// resolver's open-issue scan (see ADR-0044): every candidate is then
// filtered through the broadened `HasParentSectionBacklinkTo`
// matcher, so the scan only surfaces candidates that the verifier
// would accept. Results are sorted by issue number ascending for
// deterministic batch ordering.
//
// `gh issue list --paginate` is intentionally NOT used because
// `--paginate` is a `gh api` flag, not a `gh issue list` flag — the
// unsupported combination would silently fail at runtime and make
// the new harvest path a no-op in production.
func (c *CLIClient) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return nil, err
	}

	path := fmt.Sprintf("repos/%s/%s/issues?state=open&per_page=100", owner, repo)
	out, err := c.readCommand(ctx, "gh api issues", "api", path, "--paginate")
	if err != nil {
		return nil, fmt.Errorf("gh api issues: %w", err)
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}

	var payloads []issueListPayload
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []issueListPayload
		if err := dec.Decode(&page); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("parse issues: %w", err)
		}
		payloads = append(payloads, page...)
	}

	issues := make([]Issue, 0, len(payloads))
	for _, payload := range payloads {
		// GitHub's REST endpoint returns both issues and pull
		// requests under /repos/{owner}/{repo}/issues; pull
		// requests carry a populated `pull_request` field while
		// issues carry `null`. Filter PRs out so the open-issue
		// scan only sees real issues.
		if payload.PullRequest != nil {
			continue
		}
		issues = append(issues, Issue{
			Number: payload.Number,
			State:  payload.State,
			Title:  payload.Title,
			Body:   payload.Body,
			Labels: labelNames(payload.Labels),
		})
	}
	sort.SliceStable(issues, func(i, j int) bool {
		return issues[i].Number < issues[j].Number
	})
	return issues, nil
}

// issueListPayload models the JSON shape returned by
// `GET /repos/{owner}/{repo}/issues`. `PullRequest` is a pointer so
// the nil-value (an actual issue) is distinguishable from an empty
// PR object (a real PR); see ListOpenIssues for the filter.
type issueListPayload struct {
	Number      int    `json:"number"`
	State       string `json:"state"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// PostIssueComment posts body as a new comment on the given issue via
// `gh issue comment <n> --body <body>`. Used by the Specification
// resolver's open-issue scan to persist auto-discovered children as
// a `<!-- sandman-discovered-children -->` marker comment so future
// runs see the candidates via the existing comment harvest and the
// operator can review or curate the auto-discovery (see ADR-0044).
// Post failures bubble up so the resolver can log a warning without
// aborting the expansion.
func (c *CLIClient) PostIssueComment(ctx context.Context, issueNumber int, body string) error {
	if issueNumber <= 0 {
		return fmt.Errorf("issue number must be positive, got %d", issueNumber)
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "issue", "comment", strconv.Itoa(issueNumber), "--body", body)
	if _, err := c.runCmd(callCtx, cmd, "gh issue comment"); err != nil {
		return fmt.Errorf("gh issue comment: %w", err)
	}
	return nil
}

// EditComment overwrites a PR conversation comment body via the GitHub REST API.
func (c *CLIClient) EditComment(ctx context.Context, commentID, body string) error {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "PATCH", fmt.Sprintf("repos/%s/%s/issues/comments/%s", owner, repo, commentID), "-f", fmt.Sprintf("body=%s", body))
	_, err = c.runCmd(callCtx, cmd, "gh api edit comment")
	if err != nil {
		return fmt.Errorf("gh api edit comment: %w", err)
	}
	return nil
}

// EditPRBody overwrites the PR description via the GitHub REST API.
func (c *CLIClient) EditPRBody(ctx context.Context, prNumber int, body string) error {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "PATCH", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, repo, prNumber), "-f", fmt.Sprintf("body=%s", body))
	_, err = c.runCmd(callCtx, cmd, "gh api edit pr")
	if err != nil {
		return fmt.Errorf("gh api edit pr: %w", err)
	}
	return nil
}

// AddCommentReaction adds a reaction to a PR conversation comment and returns the reaction ID.
func (c *CLIClient) AddCommentReaction(ctx context.Context, commentID, content string) (string, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return "", err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "POST", fmt.Sprintf("repos/%s/%s/issues/comments/%s/reactions", owner, repo, commentID), "-f", fmt.Sprintf("content=%s", content), "--jq", ".id")
	out, err := c.runCmd(callCtx, cmd, "gh api add comment reaction")
	if err != nil {
		return "", fmt.Errorf("gh api add comment reaction: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("gh api add comment reaction: empty reaction ID")
	}
	return id, nil
}

// AddIssueReaction adds a reaction to an issue or PR and returns the reaction ID.
func (c *CLIClient) AddIssueReaction(ctx context.Context, issueNumber int, content string) (string, error) {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return "", err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "POST", fmt.Sprintf("repos/%s/%s/issues/%d/reactions", owner, repo, issueNumber), "-f", fmt.Sprintf("content=%s", content), "--jq", ".id")
	out, err := c.runCmd(callCtx, cmd, "gh api add issue reaction")
	if err != nil {
		return "", fmt.Errorf("gh api add issue reaction: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("gh api add issue reaction: empty reaction ID")
	}
	return id, nil
}

// RemoveCommentReaction removes a reaction from a PR conversation comment.
func (c *CLIClient) RemoveCommentReaction(ctx context.Context, commentID, reactionID string) error {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "DELETE", fmt.Sprintf("repos/%s/%s/issues/comments/%s/reactions/%s", owner, repo, commentID, reactionID))
	_, err = c.runCmd(callCtx, cmd, "gh api remove comment reaction")
	if err != nil {
		return fmt.Errorf("gh api remove comment reaction: %w", err)
	}
	return nil
}

// RemoveIssueReaction removes a reaction from an issue or PR.
func (c *CLIClient) RemoveIssueReaction(ctx context.Context, issueNumber int, reactionID string) error {
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "api", "-X", "DELETE", fmt.Sprintf("repos/%s/%s/issues/%d/reactions/%s", owner, repo, issueNumber, reactionID))
	_, err = c.runCmd(callCtx, cmd, "gh api remove issue reaction")
	if err != nil {
		return fmt.Errorf("gh api remove issue reaction: %w", err)
	}
	return nil
}

// ClosePR closes a pull request without merging it.
func (c *CLIClient) ClosePR(ctx context.Context, prNumber int) error {
	if prNumber <= 0 {
		return fmt.Errorf("pr number must be positive, got %d", prNumber)
	}
	owner, repo, err := c.resolveRepo(ctx)
	if err != nil {
		return err
	}
	callCtx, cancel := c.boundContext(ctx)
	defer cancel()
	cmd := c.command(callCtx, "gh", "pr", "close", fmt.Sprintf("%d", prNumber), "--repo", fmt.Sprintf("%s/%s", owner, repo))
	_, err = c.runCmd(callCtx, cmd, "gh pr close")
	if err != nil {
		return fmt.Errorf("gh pr close: %w", err)
	}
	return nil
}

// Ensure CLIClient implements Client.
var _ Client = (*CLIClient)(nil)

// The managed review reads response authors' permissions through this
// capability; without it no response would count.
var _ CollaboratorPermissionReader = (*CLIClient)(nil)

// Ensure CLIClient keeps the optional capabilities that Specification discovery
// uses (ADR-0044).
var (
	_ OpenIssueLister    = (*CLIClient)(nil)
	_ IssueCommentPoster = (*CLIClient)(nil)
)
