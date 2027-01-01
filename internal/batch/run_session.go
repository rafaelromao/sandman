package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/hostgit"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// runSessionOptions bundles the test-injection hooks consumed by runSession
// (including the context detector literals and Task writer), together with the
// shared baseBranchSyncMu mutex that gates syncBaseBranch. The function and
// timeout fields exist so tests in this package can override behaviour that
// would otherwise touch the network, run real git, or sleep for the production
// timeout. The baseBranchSyncMu pointer is initialised once per Orchestrator
// in NewOrchestrator and shared across all sessions via this struct's value
// copy at construction time, so that concurrent calls to syncBaseBranch
// serialise on the same mutex. If baseBranchSyncMu is ever converted from a
// pointer to a value type, update runSingle / runPromptOnlySingle to share it
// explicitly — otherwise serialisation will silently break.
type runSessionOptions struct {
	// repairHost skips git preparation only for the independent repair adapter.
	repairHost                 bool
	waitOwnerPulse             func(string) <-chan time.Time
	now                        func() time.Time
	baseBranchSync             func(repoPath, sourceBranch string) error
	reviewHeadFetch            func(context.Context, string, int, string) error
	baseBranchSyncMu           *sync.Mutex
	contextRolloverLiterals    []string
	contextRolloverLiteralsSet bool
	taskWriter                 func(string, []byte, os.FileMode) error
	retryReset                 func(ctx context.Context, sb sandbox.Sandbox, branch, baseBranch string) error
	killTimeout                time.Duration
	currentHead                func(workDir string) (string, error)
	lookupOpenPR               func(branch string) (exists bool, number int, mergeable string, err error)
	logRetryMarker             func(logPath string, attempt, maxRetries int) error
	// lifecyclePollPlan and lifecycleWait keep foreground lifecycle observation
	// deterministic in tests. Production uses the implementation review plan
	// and a context-aware timer when these hooks are unset.
	lifecyclePollPlan    []time.Duration
	lifecycleWait        func(context.Context, time.Duration) error
	awaitWait            func(context.Context, time.Duration) error
	startWaiterQueued    func(bool)
	foregroundLifecycle  bool
	releaseAwaitCapacity bool
	// awaitResumeMax bounds in-session agent relaunches triggered by a
	// resume-worthy PR gate (ready-to-merge / actionable-feedback) within
	// one session. Zero uses the default (3); when the cap is exhausted the
	// run fails with a remediation-budget diagnostic rather than waiting on
	// already-resolved or implementor-owned work.
	// Re-invocation starts a fresh session, so the cap resets per session.
	awaitResumeMax int
	// Review registration seams keep the completion boundary deterministic in
	// batch tests while production uses the file-backed store and wall clock.
	reviewRegistrationStore reviewRegistrationStore
	reviewRegistrationNow   func() time.Time
}

// runSession owns the per-AgentRun state and lifecycle for a single issue
// (or prompt-only) execution. It is private to the orchestrator package and
// is built by runSingle / runPromptOnlySingle. A session is short-lived: it
// lives for one execute call and is discarded on return.
type runSession struct {
	// explicitAbort records a selected abort decision, so its terminal is a
	// run.aborted whatever the state of the context it is applied under.
	explicitAbort bool
	reviewHeadSHA string
	deps          runDeps
	coord         runCoordination
	commander     daemon.IssueCommander

	// Inputs captured from the runSingle / runPromptOnlySingle call site.
	issueNumber               int
	issueState                string
	cfg                       *config.Config
	agentName                 string
	agentCfg                  config.Agent
	variant                   string
	mode                      IssueMode
	previousRunIDs            map[int]string
	previousRunBatchIDs       map[int]string
	reuseSession              bool
	compactTask               bool // forced Task compaction for the next implementation launch, which consumes it
	quotaAllowance            usageLimitAllowance
	outcomeTable              continuityTable
	identityResolver          *gitIdentityResolver
	branches                  map[int]string
	renderCfg                 prompt.RenderConfig
	entryResumePromptPrepared bool
	outputWriter              io.Writer
	sbFactory                 SandboxFactory
	containerAlloc            containerAllocator
	// credentials is the leased container's credential reconcile, set when
	// the row acquires its container; nil outside container mode.
	credentials                *credentialSync
	baseBranch                 string
	externalBlockers           []int
	parallel                   int
	startDelay                 time.Duration
	retries                    int
	pendingOrdinaryRetry       *ordinaryRetryState
	runIdleTimeout             int
	sandboxMode                string
	containerCapacity          int
	containerCapacitySet       bool
	maxContainers              int
	maxContainersSet           bool
	dangerouslySkipPermissions bool
	strandedReconcile          bool
	// parentCtx is the RunBatch ctx. The supervisor in execute
	// uses it to decide whether the session is being externally
	// aborted (parent ctx fired) versus ending normally (parent
	// ctx alive). ctx (the parameter to execute) is the per-issue
	// ctx, which is cancelled in both cases — by external abort
	// AND by the deferred issueCancel on normal return — so it
	// cannot be used to distinguish the two.
	parentCtx context.Context

	// runID is an optional batch-level identifier for prompt-only runs.
	// When non-empty, it is used as the run directory name and as the
	// RunID in run.started events instead of an auto-generated fallback.
	runID string

	// batchID is the per-batch directory name used to scope the run folder
	// under <batchesDir>/<batchID>/runs/<runID>. For issue-driven runs it is
	// supplied by RunBatch from the selected issue set; for prompt-only runs it
	// comes from (batchTS, batchShortID). Empty is treated as a guard failure by
	// the execute path (returns AgentRunResult{Status: "failure", ...}).
	batchID string

	// batchDir is batchID's frozen directory when the caller resolved one;
	// empty means the canonical <batchesDir>/<batchID>.
	batchDir string

	// batchTS and batchShortID are the timestamp and short-id components
	// of the auto-generated batch id for prompt-only runs. Used to
	// construct the per-row RunID in run.started events when runID is
	// empty.
	batchTS      string
	batchShortID string

	// runTS and runShortID are the timestamp and short-id components of
	// the auto-generated batch id for issue-driven runs. Populated from
	// batch.Request.RunTS / RunShortID by runSingle; consumed by
	// buildRunID in execute to produce the per-row RunID for
	// run.started / run.continued events.
	runTS      string
	runShortID string

	// userProvidedRunID is the original user-provided --run-id value
	// (empty if not provided). Used to construct the subject for the
	// per-row RunID in run.started events.
	userProvidedRunID string

	// review, prNumber and reviewFocus mark the session as a review-agent
	// run. They are sourced from batch.Request and propagated into the
	// run.started and run.finished event payloads so the event log and
	// portal can distinguish review runs from implementation runs. They
	// are only set on prompt-only sessions; issue-driven sessions always
	// leave them at zero values.
	review       bool
	prNumber     int
	reviewFocus  string
	portalHidden bool
	// qualityRulesFile is the host-absolute path of the
	// `.sandman/reviews/quality-rules.md` file the daemon has just
	// materialised. The session copies the file into the per-row
	// worktree at `.sandman/reviews/quality-rules.md` after the sandbox
	// starts, so the relative path the review prompt points at resolves
	// inside the agent's CWD. Empty for non-review runs.
	qualityRulesFile string

	// opts carries the test-injection hooks copied from
	// Orchestrator.runSessionOpts at session construction. Zero-valued in
	// production; populated by tests to drive the per-session behaviour.
	opts runSessionOptions

	reviewRegistrationStore     reviewRegistrationStore
	reviewRegistrationNow       func() time.Time
	reviewAttemptStartedAt      time.Time
	reviewRegistrationAttempted bool
	reviewRegistrationObserved  bool

	// lastResumeSignature is the resume signature that launched the current
	// lifecycle relaunch (or entry resume). A decision that repeats it after
	// the relaunch is a stall.
	lastResumeSignature string
	// lastResumeRound is the last non-feedback request/head repair round.
	// It is separate from the stall signature because CI stalls intentionally
	// ignore review-request response changes.
	lastResumeRound string
	// pendingResumeSignature is the signature of the latest resume decision;
	// it becomes lastResumeSignature when the session relaunches on it.
	pendingResumeSignature string
	// pendingResumeRound becomes lastResumeRound when the selected resume launches.
	pendingResumeRound string
	// pendingMergeConflictRequest is the merge-conflict request the current
	// continuity decision resolved; it becomes known only if the decision
	// acts on it.
	pendingMergeConflictRequest string
	// knownMergeConflictRequests holds, per merge-conflict head, the last
	// signature this session observed with a delegated review request, so an
	// observation that omits the request resolves to it (#3051).
	knownMergeConflictRequests map[string]string
	// latestMergeConflictSignature is the newest merge-conflict review identity
	// the session knows; every wait and relaunch it writes records it.
	latestMergeConflictSignature string
	// backMergedHead is the last BEHIND head a relaunch was sent to back-merge;
	// pendingBackMergeHead is the one the current decision would send.
	backMergedHead       string
	pendingBackMergeHead string
	// decisionPRHead is the pull-request head the latest lifecycle decision
	// observed; it identifies progress in a resume signature.
	decisionPRHead string
	// finalOwnedWorkAttempt reports that the current attempt is the last
	// ordinary attempt, so owned work nothing can advance may wait.
	finalOwnedWorkAttempt bool
	// owedReviewRequest is the evidence of an attempt that ended without the
	// configured review request. The ordinary retry that has to deliver it
	// carries the evidence in its Task.
	owedReviewRequest map[string]any

	// resumeCount counts non-feedback relaunches within this executor entry.
	resumeCount int
	// feedbackAllowance survives scheduler re-entry in the same active row.
	feedbackAllowance *reviewFeedbackAllowance

	modelProgress func()
	usageLimit    func()

	// lifecyclePRSnapshot carries the last live PR observation made by the
	// closing-reference guard into the authoritative lifecycle decision. This
	// avoids a second lookup that could observe a different lifecycle state.
	lifecyclePRSnapshot      *github.PR
	lifecycleAlreadyResolved bool
	lifecycleTerminal        bool
}

func (s *runSession) worktreeDir() string {
	if s.deps.layout.RepoRoot != "" {
		return s.deps.layout.WorktreeDir
	}
	if s.cfg != nil {
		return strings.TrimSpace(s.cfg.WorktreeDir)
	}
	return ""
}

// copyQualityRulesIntoWorktree copies the host-materialised
// `.sandman/reviews/quality-rules.md` (the daemon's authoritative copy) into
// the per-row review worktree so the agent can read it at the relative
// path the review prompt points at. Called after wt.Start succeeds, only
// for review runs.
//
// The file copy is best-effort: a missing source is logged and skipped so
// the agent can still render the canonical "Quality rules unavailable in
// this repository" verdict. Write errors are also non-fatal — the prompt
// already documents the absent-file fallback.
func (s *runSession) copyQualityRulesIntoWorktree(branch string) error {
	if !s.review {
		return nil
	}
	src := strings.TrimSpace(s.qualityRulesFile)
	if src == "" {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", src, err)
	}
	wtPath := filepath.Join(s.worktreeDir(), branch)
	targetDir := filepath.Join(wtPath, ".sandman", "reviews")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", targetDir, err)
	}
	target := filepath.Join(targetDir, "quality-rules.md")
	if err := atomicfs.WriteAtomic(target, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}
	return nil
}

// repoRoot is the repository root every repository operation of the session
// is rooted at: the batch layout's root, which a Request may set apart from
// the process directory.
func (s *runSession) repoRoot() string {
	if root := s.deps.layout.RepoRoot; root != "" {
		return root
	}
	return "."
}

// runFolderFor returns the per-run folder path under the batch for the
// given per-row runID. Replaces the legacy join that collapsed to
// <batchesDir>/runs/<runID> when s.runID was empty (issue-driven runs).
// When s.batchID is empty (e.g. legacy callers that did not pass
// runTS/runShortID), it falls back to deriving a batchID from runID so
// the path is still scoped under a per-batch directory rather than
// dropping the batchID segment entirely.
func (s *runSession) runFolderFor(runID string) string {
	batchID := s.batchID
	if batchID == "" {
		batchID = batchIDFromRunID(runID)
	}
	if batchID == "" {
		return filepath.Join(s.deps.layout.BatchesDir, "runs", runID)
	}
	return s.batchLocation(batchID).Run(runID).Dir
}

// batchLocation returns the session Batch's frozen location, or the
// canonical location of any other batchID.
func (s *runSession) batchLocation(batchID string) paths.BatchLocation {
	if batchID == s.batchID && s.batchDir != "" {
		return paths.BatchLocation{ID: batchID, Dir: s.batchDir}
	}
	return s.deps.layout.LocateBatch(batchID, "")
}

// runLogPathFor returns the per-row run.log path. Mirrors runFolderFor
// so the path always routes through paths.Layout for a known batchID.
func (s *runSession) runLogPathFor(runID string) string {
	batchID := s.batchID
	if batchID == "" {
		batchID = batchIDFromRunID(runID)
	}
	if batchID == "" {
		return filepath.Join(s.deps.layout.BatchesDir, "runs", runID, "run.log")
	}
	return s.batchLocation(batchID).Run(runID).LogPath()
}

// batchIDFromRunID derives a stable batch directory name from a
// per-row runID. The new runID format is `<ts>-<shortid>-<subject>`
// (runid.NewRunID); we strip the subject suffix to recover the batch
// prefix. For legacy runIDs without that prefix, the whole runID is
// returned so the path still has a batchID segment.
func batchIDFromRunID(runID string) string {
	if runID == "" {
		return ""
	}
	dashCount := 0
	for i := 0; i < len(runID); i++ {
		if runID[i] == '-' {
			dashCount++
			if dashCount == 2 {
				return runID[:i]
			}
		}
	}
	return runID
}

// snapshotOriginalTask copies the worktree's live task.md into the new
// per-row run folder as a historical snapshot before the agent overwrites
// it with the continuation prompt. Used by ModeContinue so
// the prior task wording survives in <runFolder>/task.md for the
// operator to revisit later. The function is best-effort: a missing
// source file (already warned about upstream) is treated as a no-op
// rather than a fatal error.
func snapshotOriginalTask(worktreeDir, runFolder string) error {
	if strings.TrimSpace(worktreeDir) == "" || strings.TrimSpace(runFolder) == "" {
		return fmt.Errorf("worktree dir or run folder is empty")
	}
	src := paths.WorktreeTaskPath(worktreeDir)
	content, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read source task.md: %w", err)
	}
	if err := os.MkdirAll(runFolder, 0o700); err != nil {
		return fmt.Errorf("create run folder: %w", err)
	}
	dst := filepath.Join(runFolder, "task.md")
	// Historical Tasks may contain private prompt text.
	if err := atomicfs.WriteAtomic(dst, content, 0o600); err != nil {
		return fmt.Errorf("write snapshot task.md: %w", err)
	}
	return nil
}

func hasExactTaskStatus(taskContent, status string) bool {
	for _, line := range strings.Split(taskContent, "\n") {
		if strings.TrimSpace(line) == status {
			return true
		}
	}
	return false
}

// startOptsFor builds the SandboxStart value for one row's Start(opts),
// resolving the row-specific git identity and packaging it with the
// per-row mode flags plus the batch-constant stranded-reconcile.
//
// On identity-resolution failure, returns (SandboxStart{}, AgentRunResult{
// Status:"failure", Branch: branch, [IssueNumber/Issue if applicable]}, false).
// The lifecycle handles the !ok branch before calling wt.Start(opts),
// preserving the existing mode-specific failure
// semantics (was orchestrator.go:1965-1974 in the applyOverrideAndIdentity
// era; byte-identical in the characterization net).
func (s *runSession) startOptsFor(branch string) (sandbox.SandboxStart, AgentRunResult, bool) {
	if s.opts.repairHost {
		return sandbox.SandboxStart{}, AgentRunResult{}, true
	}
	identity, err := s.identityResolver.resolve()
	if err != nil {
		fmt.Fprintf(s.deps.errorLog, "error: resolve git identity for issue %d: %v\n", s.issueNumber, err)
		result := AgentRunResult{Status: "failure", Branch: branch}
		if !s.isIssueDriven() {
			result.OperationalError = fmt.Errorf("resolve git identity: %w", err)
		}
		if s.issueNumber > 0 {
			result.IssueNumber = s.issueNumber
			result.Issue = issueRef(s.issueNumber)
		}
		return sandbox.SandboxStart{}, result, false
	}
	return sandbox.SandboxStart{
		Override:          s.mode == ModeOverride,
		Continue:          s.mode == ModeContinue,
		StrandedReconcile: s.strandedReconcile,
		Identity:          sandbox.SandboxIdentity{Name: identity.Name, Email: identity.Email},
	}, AgentRunResult{}, true
}

// withHeartbeat runs fn under the run-idle-timeout watchdog when
// s.runIdleTimeout > 0; any non-success result is rewritten to "aborted".
func (s *runSession) withHeartbeat(ctx context.Context, runID string, attempt int, logPath string, wt sandbox.Sandbox, fn func() AgentRunResult) (AgentRunResult, bool) {
	if s.runIdleTimeout <= 0 {
		return fn(), false
	}
	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()
	heartbeatDone := make(chan struct{})
	var abortedByHeartbeat bool

	heartbeat := &Heartbeat{
		LogPath:      logPath,
		IdleTimeout:  time.Duration(s.runIdleTimeout) * time.Second,
		TickInterval: s.deps.heartbeatTickInterval,
	}
	heartbeat.OnIdle = func(idle time.Duration) {
		abortedByHeartbeat = true
		if s.deps.eventLog != nil {
			_ = s.deps.eventLog.Log(events.Event{
				Type:      events.TypeRunIdleTimeout,
				Timestamp: time.Now(),
				RunID:     runID,
				Issue:     s.issueNumber,
				IssueRef:  issueRef(s.issueNumber),
				Payload: map[string]any{
					"issue":                s.issueNumber,
					"idle_seconds":         idle.Seconds(),
					"idle_timeout_seconds": s.runIdleTimeout,
					"attempt":              attempt + 1,
					"reason":               string(runIdleTimeoutReason),
					"last_log_lines":       readTailLines(logPath, 3),
				},
			})
		}
	}
	go func() {
		defer close(heartbeatDone)
		_ = heartbeat.Run(heartbeatCtx, func() error {
			if p := wt.Process(); p != nil {
				return p.Kill()
			}
			return nil
		})
	}()

	result := fn()
	cancelHeartbeat()
	<-heartbeatDone
	if abortedByHeartbeat && !events.RunStatusFromPayload(result.Status).IsSuccess() {
		result.Status = "aborted"
	}
	return result, abortedByHeartbeat
}

// withClosingReferenceGuard repairs an open PR as soon as it becomes visible
// during an issue run. This keeps an agent from merging a body that only uses
// a non-closing reference such as "Refs #42". A merged PR is never edited:
// its closing reference is verified at completion, not repaired after the fact.
func (s *runSession) withClosingReferenceGuard(ctx context.Context, branch string, fn func() AgentRunResult) AgentRunResult {
	if s.issueNumber <= 0 || s.deps.github.client == nil || strings.TrimSpace(branch) == "" {
		return fn()
	}

	interval := s.deps.closingGuardTickInterval
	if interval <= 0 {
		interval = time.Second
	}
	guardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait := interval
		for {
			outcome, observedPR := repairOpenPRClosingReferenceWithSnapshot(guardCtx, s.deps.github.client, branch, s.issueNumber, s.deps.errorLog)
			if observedPR != nil {
				s.lifecyclePRSnapshot = observedPR
			}
			if outcome == closingGuardProtected || outcome == closingGuardTerminal {
				return
			}
			// A PR cannot be repaired before it exists. Back off while it is
			// absent, but preserve the configured cadence for lookup failures.
			if (outcome == closingGuardAbsent || outcome == closingGuardRetry) && wait < 30*time.Second {
				wait *= 2
				if wait > 30*time.Second {
					wait = 30 * time.Second
				}
			}
			timer := time.NewTimer(wait)
			select {
			case <-guardCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	result := fn()
	cancel()
	<-done
	return result
}

type closingGuardOutcome int

const (
	closingGuardRetry closingGuardOutcome = iota
	closingGuardAbsent
	closingGuardProtected
	closingGuardTerminal
)

// repairOpenPRClosingReference repairs closing intent only while the PR is
// open. It rechecks after the edit because an edit that lands after the merge
// arrives too late to repair the reference; completion verification handles
// that case.
func repairOpenPRClosingReference(ctx context.Context, client github.Client, branch string, issueNumber int, errorLog io.Writer) closingGuardOutcome {
	outcome, _ := repairOpenPRClosingReferenceWithSnapshot(ctx, client, branch, issueNumber, errorLog)
	return outcome
}

func repairOpenPRClosingReferenceWithSnapshot(ctx context.Context, client github.Client, branch string, issueNumber int, errorLog io.Writer) (closingGuardOutcome, *github.PR) {
	pr, err := client.FindPRByBranch(ctx, branch)
	if err != nil {
		if github.IsRateLimited(err) {
			return closingGuardTerminal, nil
		}
		return closingGuardRetry, nil
	}
	if pr == nil {
		return closingGuardAbsent, nil
	}
	if !strings.EqualFold(pr.State, "open") || pr.Merged {
		return closingGuardTerminal, pr
	}
	body, changed := github.EnsureClosingReference(pr.Body, issueNumber)
	if !changed {
		return closingGuardProtected, pr
	}
	if err := client.EditPRBody(ctx, pr.Number, body); err != nil {
		if errorLog != nil {
			fmt.Fprintf(errorLog, "error: repair closing reference for PR #%d and issue %d: %v\n", pr.Number, issueNumber, err)
		}
		return closingGuardRetry, pr
	}
	updated, err := client.FindPRByBranch(ctx, branch)
	if err != nil {
		return closingGuardRetry, pr
	}
	if updated == nil {
		return closingGuardAbsent, pr
	}
	if updated.Merged || !strings.EqualFold(updated.State, "open") {
		if errorLog != nil {
			fmt.Fprintf(errorLog, "error: PR #%d merged while repairing closing reference for issue %d\n", pr.Number, issueNumber)
		}
		return closingGuardTerminal, updated
	}
	if updated.ClosesIssue(issueNumber) {
		return closingGuardProtected, updated
	}
	return closingGuardRetry, updated
}

// emitAwait writes a non-terminal run.await event and returns the
// await status. Unlike emitTerminal, it does not mark the run as
// finished — the run stays active and can be resumed later.
func (s *runSession) emitAwait(ctx context.Context, runID string, result AgentRunResult, extras map[string]any) string {
	if s.deps.eventLog == nil {
		return "await"
	}
	event := events.Event{
		Type:      events.TypeRunAwait,
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     s.issueNumber,
		Payload: map[string]any{
			"await":         true,
			"branch":        result.Branch,
			"base_branch":   s.baseBranch,
			"retries_total": s.retries,
		},
	}
	if s.issueNumber > 0 {
		event.IssueRef = issueRef(s.issueNumber)
	}
	if s.portalHidden {
		event.Payload["portal_hidden"] = true
	}
	if partial, _ := extras[partialLedgerKey].(bool); partial {
		// A ledger built without the Run's history is merged into the
		// retained one; if history is still unreadable it is kept as is.
		if resolved, known, err := latestContinuityEvidence(s.deps.eventLog, runID); err == nil {
			extras = mergePartialLedger(resolved, known, extras)
		}
	}
	for k, v := range extras {
		event.Payload[k] = v
	}
	delete(event.Payload, partialLedgerKey)
	// Every wait records the newest merge-conflict review identity the
	// session knows, so a restart resolves a request-less observation to the
	// newest round however the session continued (#3051).
	if s.latestMergeConflictSignature != "" {
		event.Payload[mergeConflictSignatureKey] = s.latestMergeConflictSignature
	}
	// The await reason mirrors the gate reason when the caller did not
	// provide an explicit await_reason, so RunState.AwaitReason() and
	// the run.await payload always agree.
	if _, ok := event.Payload["await_reason"]; !ok {
		if gate, ok := event.Payload["gate"].(string); ok && gate != "" {
			event.Payload["await_reason"] = gate
		}
	}
	labels := s.issueStatusLabels()
	wasHold := labels != nil && waitWasHold(s.deps.eventLog, runID)
	_ = s.deps.eventLog.Log(event)
	labels.holdTransition(ctx, s.issueNumber, wasHold, continuityHoldPayload(event.Payload))
	return "await"
}

// emitTerminal writes the terminal run event (run.finished or run.aborted),
// rewrites the on-disk run.json snapshot so its status matches the terminal
// event, and returns the normalised status so the caller can use it without
// recomputing. Errors updating the snapshot are logged but do not change the
// run outcome. The event-log write is skipped when the orchestrator has no
// event log.
//
// extras carries extra run.finished payload keys that the caller wants to
// merge into the event (e.g. "blocker", "pr_number", "merge_conflict" — see
// issue #1684). Passing nil is fine; the standard payload keys
// ("status", "branch", "base_branch", "retries_total", etc.) are always set
// by this function.
//
// Before normalising the terminal event, emitTerminal performs a defensive
// post-check: if the agent's branch has an open PR whose mergeable state is
// `CONFLICTING`, the terminal event payload carries `merge_conflict: true`
// and the PR number. The result is reclassified as a lifecycle failure.
func (s *runSession) normalizeTerminalResult(result AgentRunResult, extras map[string]any) (AgentRunResult, map[string]any) {
	if conflictExtras, ok := s.detectConflictingPR(result.Branch); ok {
		result.Status = "failure"
		if extras == nil {
			extras = map[string]any{}
		}
		for k, v := range conflictExtras {
			extras[k] = v
		}
	}
	return result, extras
}

// emitTerminal writes a terminal event without changing the sandbox. Callers
// that own a sandbox should use finishTerminal so the event reflects cleanup.
func (s *runSession) emitTerminal(ctx context.Context, runID string, result AgentRunResult, extras map[string]any) string {
	result, extras = s.normalizeTerminalResult(result, extras)
	return s.emitNormalizedTerminal(ctx, runID, result, extras)
}

func (s *runSession) emitNormalizedTerminal(ctx context.Context, runID string, result AgentRunResult, extras map[string]any) string {
	terminalEventType, terminalStatus := terminalRunEvent(ctx, result.Status)
	if s.explicitAbort {
		terminalEventType, terminalStatus = events.TypeRunAborted, "aborted"
	}
	s.updateRunManifestStatus(runID, batchindex.RunManifestStatus(terminalStatus))
	// The label follows the normalized terminal status, after the event: it
	// projects the transition and never gates it.
	defer s.projectTerminalLabels(ctx, terminalStatus)
	if s.deps.eventLog == nil {
		return terminalStatus
	}
	retriesDone := result.RetriesTotal - 1
	if retriesDone < 0 {
		retriesDone = 0
	}
	worktreeState := "preserved"
	if state, ok := extras["worktree_state"].(string); ok && state != "" {
		worktreeState = state
	}
	event := events.Event{
		Type:      terminalEventType,
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     s.issueNumber,
		Payload: map[string]any{
			"status":         terminalStatus,
			"branch":         result.Branch,
			"base_branch":    s.baseBranch,
			"worktree_state": worktreeState,
			"retries_total":  s.retries,
			"retries_done":   retriesDone,
		},
	}
	if s.issueNumber > 0 {
		event.IssueRef = issueRef(s.issueNumber)
	}
	if s.review {
		event.Payload["review"] = true
		event.Payload["pr_number"] = s.prNumber
		event.Payload["review_focus"] = s.reviewFocus
		if s.issueNumber > 0 {
			event.Payload["issue_number"] = s.issueNumber
		}
	}
	if s.portalHidden {
		event.Payload["portal_hidden"] = true
	}
	for k, v := range extras {
		// Await/resume evidence may reach a terminal adapter after observation
		// or a legacy session cap. Keep the cause as diagnostics, not readiness.
		if k == "await" || k == "await_reason" {
			continue
		}
		if k == "gate" {
			if _, present := extras["external_gate"]; !present {
				event.Payload["external_gate"] = v
			}
			continue
		}
		event.Payload[k] = v
	}
	_ = s.deps.eventLog.Log(event)
	return terminalStatus
}

// finishTerminal cleans successful runs before recording their terminal event
// so worktree_state describes the actual on-disk result.
func (s *runSession) finishTerminal(ctx context.Context, runID string, result AgentRunResult, extras map[string]any, wt sandbox.Sandbox, branch string) string {
	result, extras = s.normalizeTerminalResult(result, extras)
	return s.finishDecidedTerminal(ctx, runID, result, extras, wt, branch)
}

func (s *runSession) finishDecidedTerminal(ctx context.Context, runID string, result AgentRunResult, extras map[string]any, wt sandbox.Sandbox, branch string) string {
	_, terminalStatus := terminalRunEvent(ctx, result.Status)
	worktreeState := "preserved"
	if terminalStatus == "success" && !s.review && !s.opts.repairHost && (s.cfg == nil || s.cfg.EffectiveCleanupWorktrees()) {
		restoreErr := wt.RestoreHostPaths()
		if restoreErr != nil && s.deps.errorLog != nil {
			fmt.Fprintf(s.deps.errorLog, "warning: restore host paths for succeeded run %d: %v\n", s.issueNumber, restoreErr)
		}
		stopErr := wt.Stop()
		if stopErr != nil && s.deps.errorLog != nil {
			fmt.Fprintf(s.deps.errorLog, "warning: auto-clean worktree %s for succeeded run %d: %v\n", branch, s.issueNumber, stopErr)
		}
		worktreeRemoved := false
		if workDir := wt.WorkDir(); workDir != "" {
			_, statErr := os.Stat(workDir)
			worktreeRemoved = os.IsNotExist(statErr)
		}
		if (restoreErr == nil && stopErr == nil) || worktreeRemoved {
			worktreeState = "cleaned"
		}
		if cleanupErr := errors.Join(restoreErr, stopErr); cleanupErr != nil {
			if extras == nil {
				extras = make(map[string]any)
			}
			extras["cleanup_error"] = cleanupErr.Error()
		}
	}
	if extras == nil {
		extras = make(map[string]any)
	}
	extras["worktree_state"] = worktreeState
	return s.emitNormalizedTerminal(ctx, runID, result, extras)
}

// emitEarlyFailure logs a terminal run.finished event (status "failure") for
// an early-return path in execute() that exits before run.started is emitted.
// Without this event, the portal keeps the run in its last projected state
// (typically "queued"), and dependent runs see a silently-set failure status
// with no corresponding event in the log. See issue #2136.
//
// The error detail is also written to errorLog (stderr) by the caller; this
// event additionally persists the underlying error in the payload under
// `error_message` so the operator can read it back from .sandman/events.jsonl
// after the fact. Without this, the only place the underlying message
// survives is the live stderr at run time — a regression that bit run
// 260721104202-24a8-2316 (and its sibling rows 2317/2318/2319 in batch
// 260721104202-24a8-2318+11), where `wt.Start` failed mid-batch and the
// operator had no on-disk breadcrumb to diagnose why.
//
// This does NOT emit run.started — the run never started the agent — so
// ProjectRunStates folds run.finished directly, transitioning the run from
// "queued" to a terminal "failure" status. Safe to call when no run manifest
// exists yet (the manifest is written later in execute()).
//
// reason should be a short diagnostic string identifying the failure point
// (e.g. "fetch issue", "start sandbox"). underlyingErr, when non-nil, is
// preserved verbatim under `error_message` so the operator can recover the
// actionable diagnostic from the persisted event log.
func (s *runSession) emitEarlyFailure(reason, branch string, underlyingErr error) {
	// An early failure is a terminal failure like any other: the label
	// follows the event.
	defer s.projectTerminalLabels(context.Background(), "failure")
	if s.deps.eventLog == nil {
		return
	}
	runID := s.issueRunID()
	payload := map[string]any{
		"status":        "failure",
		"branch":        branch,
		"base_branch":   s.baseBranch,
		"retries_total": s.retries,
		"retries_done":  0,
		"early_failure": true,
		"error":         reason,
	}
	if underlyingErr != nil {
		payload["error_message"] = underlyingErr.Error()
	}
	_ = s.deps.eventLog.Log(events.Event{
		Type:      events.TypeRunFinished,
		Timestamp: time.Now(),
		RunID:     runID,
		Issue:     s.issueNumber,
		IssueRef:  issueRef(s.issueNumber),
		Payload:   payload,
	})
}

// detectConflictingPR inspects the branch's open PR and, when its mergeable
// state is `CONFLICTING`, returns a payload extras map with
// `merge_conflict: true` and `pr_number` set, plus a `true` ok flag.
//
// Errors from the underlying `gh pr list` lookup are logged to `errorLog`
// but treated as a soft pass-through: a transient gh failure must not
// silently flip a real success into a fake failure. See issue #1684.
func (s *runSession) detectConflictingPR(branch string) (map[string]any, bool) {
	if strings.TrimSpace(branch) == "" {
		return nil, false
	}
	exists, prNumber, mergeable, err := s.opts.openPR(branch)
	if err != nil {
		fmt.Fprintf(s.deps.errorLog, "warning: lookup open PR for branch %q: %v\n", branch, err)
		return nil, false
	}
	if !exists {
		return nil, false
	}
	if strings.EqualFold(mergeable, "CONFLICTING") {
		fmt.Fprintf(s.deps.errorLog, "error: branch %q has CONFLICTING open PR #%d\n", branch, prNumber)
		return map[string]any{"merge_conflict": true, "pr_number": prNumber}, true
	}
	return nil, false
}

// runVerifyPath is the seam the orchestrator uses to invoke the
// verify chain. Production code uses DefaultVerifyPath; tests
// inject a VerifyPathFunc literal to drive outcomes without touching
// real git or GitHub.
func runVerifyPath(verifyPath VerifyPathFunc, in VerifyInput) (VerifyOutcome, []OracleCheck) {
	if verifyPath != nil {
		return verifyPath(in)
	}
	return DefaultVerifyPath()(in)
}

// lookupPRForVerify fetches the branch's open PR via the orchestrator's
// GitHub client so the T4 cheap gate has a snapshot to read. The
// fetched PR carries the slice-1 review fields (ReviewDecision,
// MergeStateStatus, StatusCheckRollup). Failures are soft: a transient
// `gh` error returns nil so the verify path falls through to T1 with
// `T4 == abstain`, matching the "transient errors must not block
// the run" contract used elsewhere in the orchestrator.
func lookupPRForVerify(ctx context.Context, githubClient github.Client, errorLog io.Writer, branch string) *github.PR {
	if githubClient == nil || strings.TrimSpace(branch) == "" {
		return nil
	}
	pr, err := githubClient.FindPRByBranch(ctx, branch)
	if err != nil {
		if errorLog != nil {
			fmt.Fprintf(errorLog, "warning: lookup PR for verify path on branch %q: %v\n", branch, err)
		}
		return nil
	}
	return pr
}

// mergeVerificationExtras folds a verify outcome into the terminal
// event payload under the `verification` key. The function only ever
// writes `verification.outcome` and `verification.checks`; it does
// not touch the `blocker` key (the conservative backstop writes
// `blocker` directly into the same map, so the two layers compose
// without overwriting each other). When called twice — once with
// partial oracle checks and again with the conservative backstop —
// the resulting payload carries both `verification` and `blocker`.
func mergeVerificationExtras(existing map[string]any, outcome VerifyOutcome, checks []OracleCheck) map[string]any {
	if len(checks) == 0 {
		return existing
	}
	out := map[string]any{}
	for k, v := range existing {
		out[k] = v
	}
	outcomeStr := "NoSignal"
	switch outcome {
	case VerifyVerified:
		outcomeStr = "Verified"
	case VerifyFailed:
		outcomeStr = "Failed"
	}
	verification := map[string]any{
		"outcome": outcomeStr,
		"checks":  oracleChecksToAny(checks),
	}
	out["verification"] = verification
	return out
}

func mergeCompletionFailureExtras(existing map[string]any, issueNumber int) map[string]any {
	if existing == nil {
		existing = make(map[string]any)
	}
	existing["completion"] = map[string]any{
		"reason":         string(mergedWithoutClosingReferenceReason),
		"expected_issue": issueNumber,
	}
	return existing
}

// mergeBlockerExtras folds the conservative-backstop blocker payload
// into the terminal event map. It is a small wrapper that allocates
// a fresh map only when the caller hasn't yet, so it composes cleanly
// with `mergeVerificationExtras` when both layers run.
func mergeBlockerExtras(existing, blocker map[string]any) map[string]any {
	if len(blocker) == 0 {
		return existing
	}
	out := existing
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range blocker {
		out[k] = v
	}
	return out
}

func oracleChecksToAny(checks []OracleCheck) []any {
	out := make([]any, 0, len(checks))
	for _, c := range checks {
		entry := map[string]any{
			"name": c.Name,
		}
		for k, v := range c.Details {
			entry[k] = v
		}
		out = append(out, entry)
	}
	return out
}

// hasBlockingOpenPR returns true when the branch currently has an open PR
// AND the run is being short-circuited to success via the `alreadyResolved`
// marker. On hit, it returns a payload extras map with
// `blocker: "open-pr-blocks-already-resolved"` and the PR number. See
// issue #1684.
//
// Errors from `gh pr list` are logged but treated as a soft pass: a
// transient failure should not flip a real success into a fake failure.
func (s *runSession) hasBlockingOpenPR(branch string) (map[string]any, bool) {
	if strings.TrimSpace(branch) == "" {
		return nil, false
	}
	exists, prNumber, _, err := s.opts.openPR(branch)
	if err != nil {
		fmt.Fprintf(s.deps.errorLog, "warning: lookup open PR for branch %q: %v\n", branch, err)
		return nil, false
	}
	if !exists {
		return nil, false
	}
	fmt.Fprintf(s.deps.errorLog, "error: branch %q has open PR #%d blocking alreadyResolved short-circuit; overriding run status to failure\n", branch, prNumber)
	return map[string]any{"blocker": "open-pr-blocks-already-resolved", "pr_number": prNumber}, true
}

// updateRunManifestStatus rewrites the run.json snapshot with the terminal
// status. Failures are logged to errorLog and ignored; the event log remains
// authoritative.
func (s *runSession) updateRunManifestStatus(runID string, status batchindex.RunManifestStatus) {
	batchDir := s.batchLocation(s.batchID).Dir
	if s.batchID == "" {
		batchDir = s.deps.layout.BatchesDir
	}
	if err := daemon.UpdateRunManifestStatus(batchDir, runID, status); err != nil {
		fmt.Fprintf(s.deps.errorLog, "error: update run manifest status for run %s: %v\n", runID, err)
	}
}

// runOnce runs the retry loop for a session. mergeRequired gates the
// issue-driven flavour's checkPRMerged check (the sole success signal);
// prepareAttempt returns (_, &errResult) to short-circuit. A short-circuit
// result with Status="success" (e.g. the pre-retry guard on a merged PR)
// propagates as a started run so the terminal success event is emitted;
// any other short-circuit status propagates as a non-started failure.
//
// The returned `terminalExtras` carries extra payload keys the terminal
// event should merge in (e.g. "blocker" / "pr_number" when an open PR
// blocks the run from being declared success — see issue #1684). It may
// be nil. Started mirrors the second return value of the original
// signature.
func (s *runSession) runOnce(
	ctx context.Context,
	issue *github.Issue,
	branch string,
	wt sandbox.Sandbox,
	logPath string,
	runID string,
	mergeRequired bool,
	prepareAttempt func(attempt int, previous AgentRunResult) (prompt.RenderConfig, *AgentRunResult),
) (AgentRunResult, map[string]any, bool) {
	if s.renderCfg.PromptFile == "" {
		s.renderCfg.PromptFile = filepath.Join(s.repoRoot(), ".sandman", "prompt.md")
	}
	if s.renderCfg.RenderedPromptFile == "" {
		s.renderCfg.RenderedPromptFile = paths.RelativeTaskPath()
	}

	attempts := s.retries + 1
	firstAttempt := 0
	var result AgentRunResult
	var abortedByHeartbeat bool
	s.lifecycleTerminal = false
	if s.pendingOrdinaryRetry != nil {
		state := *s.pendingOrdinaryRetry
		attempts = min(attempts, state.MaxAttempts)
		firstAttempt = state.AttemptsCompleted
		result.Status = state.PreviousStatus
		result.RetriesTotal = state.AttemptsCompleted
	}

	factory := s.deps.runnableFactory
	if factory == nil {
		factory = defaultRunnableFactory{}
	}

	var terminalExtras map[string]any
	ownedWorkRetry := false
	// oracleVerifiedOnBase records that the verification oracle proved the
	// work on the Base branch; that proof supersedes the closed-work probe.
	oracleVerifiedOnBase := false
loop:
	for attempt := firstAttempt; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			result.Status = "aborted"
			result.ContextExhausted = false
			break loop
		}
		if attempt > 0 {
			terminalExtras = nil
			// Session reuse is a launch choice, not retry state. Retries and
			// context-rollover recovery always start a fresh conversation.
			s.reuseSession = false
			// An operator cancellation must win before recovery can replace the
			// Task or start a fresh session.
			if result.ContextExhausted && ctx.Err() != nil {
				result.ContextExhausted = false
				break loop
			}
			if result.ContextExhausted {
				// Container sandboxes leave worktree metadata addressed inside the
				// container after Exec. Restore it before the recovery Task is
				// written; ContainerSandbox.Exec reapplies container paths for the
				// next command.
				if err := wt.RestoreHostPaths(); err != nil {
					fmt.Fprintf(s.deps.errorLog, "error: restore host paths before context recovery: %v\n", err)
					result.Status = "failure"
					break loop
				}
			}
		}
		attemptRenderCfg, errResult := prepareAttempt(attempt, result)
		if ctx.Err() != nil {
			result.Status = "aborted"
			result.ContextExhausted = false
			break loop
		}
		if errResult != nil {
			return *errResult, nil, events.RunStatusFromPayload(errResult.Status).IsSuccess()
		}
		// prepareAttempt builds a recovery Task from the preserved Task. Check
		// again after that work so cancellation cannot launch its replacement.
		if result.ContextExhausted && ctx.Err() != nil {
			result.ContextExhausted = false
			break loop
		}

		if attempt > 0 {
			reason := mapRetryReason(result.Status, abortedByHeartbeat, s.parentCtx)
			if result.ContextExhausted {
				reason = contextExhaustedRetryReason
			}
			if ownedWorkRetry {
				// The agent exited cleanly; the lifecycle selected work the
				// implementor still owns. Keep it distinguishable from a crash.
				reason = ownedWorkRetryReason
			}
			ownedWorkRetry = false
			logRetry(s.deps.eventLog, runID, branch, attempt+1, attempts, result.Status, reason, logPath, s.issueNumber)
		}

		var runnable Runnable
		// When launching a continuation, copy the original
		// task.md that lives in the worktree into the new per-row run
		// folder as a sibling of run.json / run.log. The worktree file
		// is about to be overwritten by the continuation prompt; this
		// snapshot preserves the prior wording as a historical artifact
		// for the operator to revisit. The copy is best-effort: if the
		// worktree's task.md is missing (already warned about upstream)
		// we silently skip the snapshot — the operator still has the
		// live run.log and event log to reconstruct state. The
		// runFolder is the same path the AgentRun (or any other
		// Runnable implementation that respects the per-row folder)
		// would write to, so the snapshot lands alongside run.json /
		// run.log regardless of which Runnable factory is in use.
		if s.mode == ModeContinue {
			runFolder := s.runFolderFor(runID)
			if runFolder != "" {
				if err := snapshotOriginalTask(wt.WorkDir(), runFolder); err != nil {
					fmt.Fprintf(s.deps.errorLog, "warning: snapshot task.md for continuation run %s: %v\n", runID, err)
				}
			}
		}
		var alreadyResolved bool
	relaunch:
		// In-session resume loop (issue #2595): the agent may be relaunched
		// within the same attempt when the PR gate turns resume-worthy
		// (ready-to-merge / actionable-feedback) after a clean completion.
		// A resume relaunch reuses the attempt index — no run.retry, no
		// retry branch reset, no snapshot — and carries the request-scoped
		// review evidence in the prompt. The per-session resume cap
		// (awaitResumeMax) bounds the loop; exhaustion is terminal failure
		// on the same gate instead of a synthetic await.
		for {
			runnable = factory.NewRunnable(issue, branch, wt)
			if agentRun, ok := runnable.(*AgentRun); ok {
				agentRun.env = s.agentCfg.Env
				agentRun.credentials = s.credentials
				agentRun.preset = s.agentCfg.Preset
				agentRun.now = s.runtimeNow
				agentRun.contextRolloverLiterals = append([]string(nil), s.opts.contextRolloverLiterals...)
				agentRun.quotaVocabulary = QuotaVocabularyLoader(s.deps.layout)
				agentRun.taskCompactBytes = s.cfg.EffectiveTaskCompactBytes()
				agentRun.forceTaskCompaction = s.compactTask
				if s.opts.taskWriter != nil {
					agentRun.taskWriter = s.opts.taskWriter
				}
				agentRun.model = s.agentCfg.Model
				agentRun.modelProvider = s.agentCfg.ModelProvider
				agentRun.modelName = s.agentCfg.ModelName
				agentRun.variant = s.variant
				agentRun.permissionMode = s.agentCfg.PermissionMode
				agentRun.baseBranch = s.baseBranch
				agentRun.runID = runID
				agentRun.review = s.review
				agentRun.outputWriter = s.outputWriter
				agentRun.dangerouslySkipPermissions = &s.dangerouslySkipPermissions
				if s.opts.repairHost {
					agentRun.editScope = repairEditScope
				}
				agentRun.sessionName = "Sandman " + runID + ": "
				agentRun.runFolder = s.runFolderFor(runID)
				agentRun.batchID = s.batchID
				agentRun.previousRunID = s.previousRunIDs[s.issueNumber]
				agentRun.previousBatchID = s.previousRunBatchIDs[s.issueNumber]
				agentRun.reuseSession = s.reuseSession
				agentRun.sessionWarning = s.deps.errorLog
			}
			if reporter, ok := runnable.(interface{ setQuotaSignals(func(), func()) }); ok {
				reporter.setQuotaSignals(s.modelProgress, s.usageLimit)
			}

			s.reviewRegistrationAttempted = false
			s.reviewRegistrationObserved = false
			if s.reviewAttemptStartedAt.IsZero() {
				// The request window is session-scoped: a trigger delivered by
				// an earlier attempt or relaunch of this session stays visible
				// to later ones, which must not post a duplicate.
				s.reviewAttemptStartedAt = s.reviewNow()
			}
			s.lifecyclePRSnapshot = nil
			if s.feedbackAllowance != nil {
				s.feedbackAllowance.hasLaunched = true
			}
			result, abortedByHeartbeat = s.withHeartbeat(ctx, runID, attempt, logPath, wt, func() AgentRunResult {
				return s.withClosingReferenceGuard(ctx, branch, func() AgentRunResult {
					return runnable.Run(ctx, s.deps.renderer, s.agentCfg.Command, attemptRenderCfg)
				})
			})
			if result.launcherStarted {
				s.compactTask = false
			}
			if result.Issue == nil && s.issueNumber > 0 {
				result.Issue = issueRef(s.issueNumber)
			}
			if result.IssueNumber == 0 && s.issueNumber > 0 {
				result.IssueNumber = s.issueNumber
			}
			result.RetriesTotal = attempt + 1

			taskPath := paths.WorktreeTaskPath(wt.WorkDir())
			taskContent, _, _ := ReadTaskContent(taskPath)
			alreadyResolved = hasExactTaskStatus(taskContent, "## Status: already resolved")
			s.lifecycleAlreadyResolved = alreadyResolved
			if s.isIssueDriven() && ctx.Err() == nil {
				hostPathsReady := s.restoreHostPathsBeforeExternalGate(wt)
				s.finalOwnedWorkAttempt = attempt+1 >= attempts
				verdict := newLifecycleObserver(s).Observe(ctx, lifecycleObservationRequest{
					WorkDir: wt.WorkDir(), Branch: branch, RunID: runID,
					HostPathsReady: hostPathsReady, AttemptStatus: result.Status, UsageLimitReached: result.UsageLimitReached, AfterAgentAttempt: true,
					CIRerunAction: result.ciRerunAction,
					OrdinaryRetry: &ordinaryRetryState{PreviousStatus: result.Status, AttemptsCompleted: attempt + 1, MaxAttempts: attempts},
				})
				if verdict.handled() {
					if stop := s.operatorStopFor(result); stop != nil && verdict.Action != lifecycleSuccess && verdict.Action != lifecycleAborted {
						// The agent could not act, and a resume, await
						// re-entry or retry would fail the same way.
						// Like the usage-limit rule below, this consumes the
						// selected action: terminal success and abort stand,
						// and every action that would relaunch the agent
						// becomes the stop's terminal failure.
						terminalExtras = s.finishOperatorStop(&result, terminalExtras, stop)
						break loop
					}
					if result.UsageLimitReached && !result.ContextExhausted && (verdict.Action == lifecycleResume || verdict.Action == lifecycleAwait) {
						// A provider refusal did not perform the selected PR work.
						// Leave non-terminal gate arbitration to quota recovery and,
						// after its polling allowance, configured ordinary retries.
						// Authoritative terminal decisions (including merged success)
						// still take precedence below.
						break relaunch
					}
					if verdict.Action != lifecycleAwait && verdict.ImplementorWork {
						// A clean but incomplete handoff is owned work, not an
						// external await or a separate lifecycle-resume budget.
						// Use the configured ordinary retry budget to perform it.
						result.Status = "failure"
						ownedWorkRetry = true
						if s.reviewRequestOwed(verdict.Evidence) {
							s.owedReviewRequest = verdict.Evidence
						}
						terminalExtras = cloneLifecycleExtras(verdict.Evidence)
						delete(terminalExtras, "await")
						delete(terminalExtras, "gate")
						continue loop
					}
					if verdict.terminal() {
						// A terminal lifecycle decision is authoritative. Do not
						// let the legacy post-decision PR arbitration replace it.
						s.lifecycleTerminal = true
						result.Status = verdict.status()
						terminalExtras = mergeBlockerExtras(terminalExtras, verdict.Evidence)
						break loop
					}
					observe := verdict.Action == lifecycleAwait
					if observe {
						if !s.opts.foregroundLifecycle {
							s.emitAwait(ctx, runID, result, verdict.Evidence)
							result.Status = verdict.status()
							break loop
						}
						s.emitAwait(ctx, runID, result, verdict.Evidence)
						verdict = newLifecycleObserver(s).waitForTransition(ctx, lifecycleObservationRequest{
							WorkDir: wt.WorkDir(), Branch: branch, RunID: runID,
							HostPathsReady: hostPathsReady, AttemptStatus: result.Status, UsageLimitReached: result.UsageLimitReached,
						}, result, verdict)
					}
					if verdict.Kind == lifecycleVerdictOrdinaryRetry {
						// Recovery found no lifecycle action to replace the failed
						// attempt. Return to the configured ordinary retry loop rather
						// than terminalizing as an idle-gate failure.
						result.Status = "failure"
						terminalExtras = nil
						continue loop
					}
					if verdict.Action == lifecycleResume {
						// The continuity decision already turned a stalled or
						// exhausted relaunch into a wait or a terminal
						// failure; a resume here is a relaunch to perform.
						resumePrompt, resume, taskErr := s.resumePromptFromGate(ctx, wt, branch, runID, verdict)
						if taskErr != nil {
							fmt.Fprintf(s.deps.errorLog, "error: read continuation Task for issue %d: %v\n", s.issueNumber, taskErr)
							s.lifecycleTerminal = true
							result.Status = "failure"
							terminalExtras = map[string]any{"task_error": taskErr.Error()}
							break loop
						}
						if resume {
							s.reuseSession = true
							s.previousRunIDs = map[int]string{s.issueNumber: runID}
							s.previousRunBatchIDs = map[int]string{s.issueNumber: s.batchID}
							attemptRenderCfg.TaskPrompt = resumePrompt
							continue relaunch
						}
						verdict = newLifecycleObserver(s).resumeUnavailable(ctx, verdict,
							"inspect the current pull-request remediation evidence and continue in a fresh session")
					}
					s.lifecycleTerminal = verdict.terminal()
					result.Status = verdict.status()
					terminalExtras = mergeBlockerExtras(terminalExtras, verdict.Evidence)
					break loop
				}
			}
			break relaunch
		}
		if stop := s.operatorStopFor(result); stop != nil && !s.lifecycleTerminal && ctx.Err() == nil {
			terminalExtras = s.finishOperatorStop(&result, terminalExtras, stop)
			break loop
		}
		if mergeRequired {
			mergeCheck := checkMergedPRForIssue(ctx, s.deps.github.client, s.deps.github.implementedPRs, branch, s.issueNumber, s.baseBranch)
			if events.RunStatusFromPayload(result.Status).IsAborted() {
				continue
			}
			if mergeCheck.decision.action == lifecycleFailure {
				terminalExtras = mergeLifecycleDiagnostics(terminalExtras, lifecycleFailureExtras(mergeCheck.decision, s.issueNumber))
				s.lifecycleTerminal = true
				result.Status = "failure"
				break
			}
			if events.RunStatusFromPayload(result.Status).IsSuccess() && mergedPRMissingClosingReference(ctx, s.deps.github.client, branch, s.issueNumber) {
				terminalExtras = mergeCompletionFailureExtras(terminalExtras, s.issueNumber)
				s.lifecycleTerminal = true
				result.Status = "failure"
				break
			}
			if mergeCheck.decision.action == lifecycleSuccess || alreadyResolved {
				if ctx.Err() != nil {
					break
				}
				if alreadyResolved {
					pr := lookupPRForVerify(ctx, s.deps.github.client, s.deps.errorLog, branch)
					outcome, checks := runVerifyPath(s.deps.verifyPath, VerifyInput{Context: ctx, Issue: issue, Branch: branch, BaseBranch: s.baseBranch, WorkDir: wt.WorkDir(), Sandbox: wt, PR: pr})
					if outcome != VerifyNoSignal {
						terminalExtras = mergeVerificationExtras(terminalExtras, outcome, checks)
						if outcome == VerifyFailed {
							result.Status = "failure"
							break
						}
						// VerifyVerified: drop the conservative backstop;
						// the oracle proved the issue is already resolved.
						// The work item itself is left as the team's delivery
						// flow found it.
						oracleVerifiedOnBase = true
						result.Status = "success"
						break
					}
					// VerifyNoSignal: record the chain's checks (if any)
					// so the operator can see why we abstained, then
					// fall through to the conservative backstop. The
					// blocker payload and pr_number fields are
					// preserved verbatim.
					if len(checks) > 0 {
						terminalExtras = mergeVerificationExtras(terminalExtras, outcome, checks)
					}
					if extras, blocked := s.hasBlockingOpenPR(branch); blocked {
						terminalExtras = mergeBlockerExtras(terminalExtras, extras)
						result.Status = "failure"
						break
					}
				}
				result.Status = "success"
				break
			}
			if github.IsIssueClosed(issue) {
				if events.RunStatusFromPayload(result.Status).IsSuccess() {
					break
				}
			}
			result.Status = "failure"
		} else {
			if events.RunStatusFromPayload(result.Status).IsSuccess() || alreadyResolved {
				if issue != nil && s.deps.github.client != nil {
					mergeCheck := checkMergedPRForIssue(ctx, s.deps.github.client, s.deps.github.implementedPRs, branch, s.issueNumber, s.baseBranch)
					if mergeCheck.decision.action == lifecycleFailure {
						terminalExtras = mergeLifecycleDiagnostics(terminalExtras, lifecycleFailureExtras(mergeCheck.decision, s.issueNumber))
						s.lifecycleTerminal = true
						result.Status = "failure"
						break
					}
					if events.RunStatusFromPayload(result.Status).IsSuccess() && mergedPRMissingClosingReference(ctx, s.deps.github.client, branch, s.issueNumber) {
						terminalExtras = mergeCompletionFailureExtras(terminalExtras, s.issueNumber)
						s.lifecycleTerminal = true
						result.Status = "failure"
						break
					}
					if mergeCheck.decision.action == lifecycleSuccess || alreadyResolved {
						if alreadyResolved {
							pr := lookupPRForVerify(ctx, s.deps.github.client, s.deps.errorLog, branch)
							outcome, checks := runVerifyPath(s.deps.verifyPath, VerifyInput{Context: ctx, Issue: issue, Branch: branch, BaseBranch: s.baseBranch, WorkDir: wt.WorkDir(), Sandbox: wt, PR: pr})
							if outcome != VerifyNoSignal {
								terminalExtras = mergeVerificationExtras(terminalExtras, outcome, checks)
								if outcome == VerifyFailed {
									result.Status = "failure"
									break
								}
								oracleVerifiedOnBase = true
								result.Status = "success"
								break
							}
							if len(checks) > 0 {
								terminalExtras = mergeVerificationExtras(terminalExtras, outcome, checks)
							}
							if extras, blocked := s.hasBlockingOpenPR(branch); blocked {
								terminalExtras = mergeBlockerExtras(terminalExtras, extras)
								result.Status = "failure"
								break
							}
							result.Status = "success"
						}
						break
					}
					if events.RunStatusFromPayload(result.Status).IsSuccess() && ctx.Err() == nil {
						hostPathsReady := s.restoreHostPathsBeforeExternalGate(wt)
						verdict := newLifecycleObserver(s).Observe(ctx, lifecycleObservationRequest{
							WorkDir: wt.WorkDir(), Branch: branch, RunID: runID,
							HostPathsReady: hostPathsReady, AttemptStatus: "success",
						})
						if verdict.handled() {
							// This legacy verification fallback is past the in-session
							// resume point. The observer owns the resume-to-failure
							// override, and preserves its structured next action.
							verdict = newLifecycleObserver(s).failUnperformedResume(verdict,
								implementorActionRequiredReason,
								"resume the implementation to complete current pull-request feedback or merge work")
							s.lifecycleTerminal = verdict.terminal()
							result.Status = verdict.status()
							terminalExtras = mergeBlockerExtras(terminalExtras, verdict.Evidence)
							break loop
						}
					}
					result.Status = "failure"
				} else {
					break
				}
			}
		}
		if s.usageLimitLifecycleDecision(result).Action != lifecycleNone {
			// An admitted quota wait preserves ordinary retries. Once the
			// polling allowance is consumed, those fresh attempts remain usable.
			break loop
		}
	}
	if events.RunStatusFromPayload(result.Status).IsSuccess() && ctx.Err() == nil && !oracleVerifiedOnBase {
		if extras := s.closedWorkAbsentFromBase(ctx, issue, branch); extras != nil {
			terminalExtras = mergeLifecycleDiagnostics(terminalExtras, extras)
			s.lifecycleTerminal = true
			result.Status = "failure"
		}
	}
	if result.UsageLimitReached && !result.ContextExhausted &&
		!events.RunStatusFromPayload(result.Status).IsSuccess() {
		terminalExtras = mergeLifecycleDiagnostics(terminalExtras, map[string]any{
			"reason":      string(agentUsageLimitReason),
			"next_action": "retry with an agent provider that has available capacity or resume after its usage limit resets",
		})
	}

	if result.ContextExhausted {
		if terminalExtras == nil {
			terminalExtras = make(map[string]any)
		}
		terminalExtras["context_exhausted"] = true
	}
	return result, terminalExtras, true
}

// operatorStop is the terminal diagnostic of a launch that no resume, await
// re-entry or retry can fix until the operator acts.
type operatorStop struct {
	reason     reason
	nextAction string
}

// operatorStopFor returns the stop of a launch the agent strategy ended
// because its session started in a read-only permission mode or could not
// authenticate, or nil.
func (s *runSession) operatorStopFor(result AgentRunResult) *operatorStop {
	switch {
	case errors.Is(result.OperationalError, ErrUnattendedPermissionMode):
		return &operatorStop{
			reason:     agentPermissionModeReason,
			nextAction: "set the agent's permission_mode to a mode the administrator allows, or change the agent settings that start sessions in a read-only mode, then rerun",
		}
	case errors.Is(result.OperationalError, ErrAgentQuotaVocabulary):
		return &operatorStop{
			reason:     agentQuotaPhrasesReason,
			nextAction: "fix .sandman/agent-quota.md as the error describes, or delete it to restore the shipped phrases, then resume with sandman run --continue",
		}
	case errors.Is(result.OperationalError, ErrAgentAuthentication):
		action := "sign the agent in again on the host"
		if preset, ok := config.BuiltInAgentPresets[s.agentCfg.Preset]; ok && preset.SignInRemedy != "" {
			action = preset.SignInRemedy
		}
		return &operatorStop{
			reason:     agentAuthenticationReason,
			nextAction: action + ", then resume with sandman run --continue",
		}
	}
	return nil
}

// finishOperatorStop makes an operator stop the run's terminal failure. No
// ordinary retry, resume or await re-entry follows: each would fail the same
// way until the operator changes the agent's settings or credentials.
func (s *runSession) finishOperatorStop(result *AgentRunResult, extras map[string]any, stop *operatorStop) map[string]any {
	result.Status = "failure"
	s.lifecycleTerminal = true
	fmt.Fprintf(s.deps.errorLog, "error: run %s stopped: %v\n", s.runID, result.OperationalError)
	return mergeLifecycleDiagnostics(extras, map[string]any{
		"reason":      string(stop.reason),
		"error":       result.OperationalError.Error(),
		"next_action": stop.nextAction,
	})
}

func (s *runSession) shouldAwaitUsageLimit(result AgentRunResult) bool {
	return s.usageLimitLifecycleDecision(result).Action == lifecycleAwait
}

func (s *runSession) usageLimitLifecycleDecision(result AgentRunResult) lifecycleVerdict {
	eligible := s.isIssueDriven() &&
		AwaitsUsageLimit(s.agentCfg.Preset) &&
		result.UsageLimitReached &&
		!result.ContextExhausted &&
		!events.RunStatusFromPayload(result.Status).IsSuccess() &&
		s.quotaAllowance.canWait()
	if !eligible {
		return lifecycleVerdict{}
	}
	return quotaLifecycleDecision(s.continuityOutcomeTable())
}

func (s *runSession) continuityOutcomeTable() continuityTable {
	if s != nil && s.outcomeTable != nil {
		return s.outcomeTable
	}
	return continuityOutcomes
}

func (s *runSession) restoreHostPathsBeforeExternalGate(wt sandbox.Sandbox) bool {
	if err := wt.RestoreHostPaths(); err != nil {
		fmt.Fprintf(s.deps.errorLog, "warning: restore host paths before external gate: %v\n", err)
		return false
	}
	return true
}

// prepareIssueAttempt preserves issue-specific merged-PR checks, Task recovery,
// and retry reset policy; execution and terminal persistence belong to execute.
func (s *runSession) prepareIssueAttempt(ctx context.Context, branch string, wt sandbox.Sandbox, logPath string, attempt int, previous AgentRunResult) (prompt.RenderConfig, *AgentRunResult) {
	attemptRenderCfg := s.renderCfg
	if attempt == 0 && s.mode == ModeContinue && !s.entryResumePromptPrepared {
		// A runtime-owned re-entry starts this executor at attempt zero, but
		// the worktree Task remains agent-owned durable progress. Refresh it
		// instead of replaying the immutable batch-start rendering configuration.
		taskPath := paths.WorktreeTaskPath(wt.WorkDir())
		taskContent, err := ReadContinuationTaskContent(taskPath)
		if err != nil {
			result := s.lifecycleEarlyFailure("read continuation Task", branch, s.issueRunID(), err)
			return attemptRenderCfg, &result
		}
		attemptRenderCfg.TaskPrompt = prompt.ContinuationTaskPromptWithReviewSettings(
			taskContent, s.renderCfg.ReviewCommand, s.renderCfg.ReviewCommandSet, s.renderCfg.ReviewTimeout,
		)
		attemptRenderCfg.RenderedPromptFile = paths.RelativeTaskPath()
	}
	if attempt > 0 {
		// Pre-retry guard: if the PR was merged between attempts (e.g. the
		// agent merged it on attempt 0 but exited non-zero due to a
		// transient error), short-circuit to success without launching
		// the agent again, resetting the branch, or re-rendering the
		// prompt. The merged PR is the sole success signal for
		// issue-driven runs (see #860). Prompt-only runs use a separate
		// retry preparation helper without this guard.
		mergeCheck := checkMergedPRForIssue(ctx, s.deps.github.client, s.deps.github.implementedPRs, branch, s.issueNumber, s.baseBranch)
		if mergeCheck.decision.action == lifecycleFailure {
			result := AgentRunResult{
				IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber),
				Status: "failure", Branch: branch, RetriesTotal: attempt,
			}
			s.lifecycleTerminal = true
			result.Status = s.finishDecidedTerminal(ctx, s.issueRunID(), result, lifecycleFailureExtras(mergeCheck.decision, s.issueNumber), wt, branch)
			return attemptRenderCfg, &result
		}
		if mergeCheck.decision.action == lifecycleSuccess {
			// Preserve the historical empty-task artifact when a managed PR
			// resolves the retry before the replacement session launches.
			taskPath := paths.WorktreeTaskPath(wt.WorkDir())
			if _, err := os.Stat(taskPath); os.IsNotExist(err) {
				if err := atomicfs.WriteAtomic(taskPath, []byte(EmptyTaskTemplate), 0o644); err != nil {
					fmt.Fprintf(s.deps.errorLog, "warning: write empty task for resolved issue %d: %v\n", s.issueNumber, err)
				}
			}
			return attemptRenderCfg, &AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "success", Branch: branch, RetriesTotal: attempt}
		}
		taskPath := paths.WorktreeTaskPath(wt.WorkDir())
		openPR, prLookupErr := findOpenPRByBranch(ctx, s.deps.github.client, branch)
		// Preserve the task content (or use the empty template if missing)
		// and place the continuation freshness guard after persisted state. The agent
		// revalidates the task document's ## Next Step against live state. The openPR value is only
		// used below to decide whether to reset the branch — the agent
		// receives the same task content regardless of open-PR state.
		taskContent, taskExists, err := ReadTaskContent(taskPath)
		if err != nil {
			if s.mode == ModeContinue {
				result := s.lifecycleEarlyFailure("read continuation Task", branch, s.issueRunID(), err)
				return attemptRenderCfg, &result
			}
			fmt.Fprintf(s.deps.errorLog, "error: read task for issue %d: %v\n", s.issueNumber, err)
			return attemptRenderCfg, &AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "failure", Branch: branch, RetriesTotal: attempt}
		}
		if s.mode == ModeContinue && !taskExists {
			result := s.lifecycleEarlyFailure("read continuation Task", branch, s.issueRunID(), fmt.Errorf("continuation Task %q is missing", taskPath))
			return attemptRenderCfg, &result
		}
		if previous.ContextExhausted {
			attemptRenderCfg.TaskPrompt = prompt.ContextRecoveryTaskPromptWithReviewSettings(
				taskContent, s.renderCfg.ReviewCommand, s.renderCfg.ReviewCommandSet, s.renderCfg.ReviewTimeout,
			)
			attemptRenderCfg.ContextRecovery = true
		} else {
			// Without owed evidence this is the plain continuation prompt.
			owed := s.owedReviewRequest
			taskContent = s.supersedeSavedStep(wt.WorkDir(), taskContent, owed)
			attemptRenderCfg.TaskPrompt = s.resumePromptFor(taskContent, owed, s.renderCfg.ReviewTimeout, false)
		}
		s.owedReviewRequest = nil
		attemptRenderCfg.RenderedPromptFile = paths.RelativeTaskPath()
		if !taskExists && openPR == nil && !previous.ContextExhausted {
			if prLookupErr != nil {
				fmt.Fprintf(s.deps.errorLog, "error: lookup PR for issue %d: %v\n", s.issueNumber, prLookupErr)

				return attemptRenderCfg, &AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "failure", Branch: branch, RetriesTotal: attempt}
			}
			if err := resetRetryBranch(s.deps.runSessionOpts, ctx, wt, branch, s.baseBranch); err != nil {
				fmt.Fprintf(s.deps.errorLog, "error: reset retry branch for issue %d: %v\n", s.issueNumber, err)
				return attemptRenderCfg, &AgentRunResult{IssueNumber: s.issueNumber, Issue: issueRef(s.issueNumber), Status: "failure", Branch: branch, RetriesTotal: attempt}
			}
		}
		if err := s.opts.markRetry(logPath, attempt, s.retries); err != nil {
			if s.deps.errorLog != nil {
				fmt.Fprintf(s.deps.errorLog, "warning: write retry marker for issue %d: %v\n", s.issueNumber, err)
			}
		}
	}
	return attemptRenderCfg, nil

}

// reconcileWorktreeBranch returns the worktree's HEAD to the issue branch
// when it has drifted onto some other ref (e.g. after `gh pr merge --squash
// --delete-branch` leaves the worktree on the local base branch, or when
// the worktree ends up on a detached HEAD). The PR merge itself succeeded
// on GitHub, so any failure here is logged as a warning and the run still
// returns success.
func (s *runSession) reconcileWorktreeBranch(wt sandbox.Sandbox, branch string) {
	workDir := wt.WorkDir()
	if workDir == "" {
		return
	}
	// Guard: if the worktree directory is not a valid git directory
	// (e.g. its .git file points to a stale/removed worktree
	// registration), skip the checkout to avoid the
	// "not a git repository: (null)" error. See #1189.
	if !sandbox.IsGitDir(workDir) {
		fmt.Fprintf(s.deps.errorLog, "warning: reconcile worktree branch: worktree at %q is not a valid git directory; skipping checkout\n", workDir)
		return
	}
	expectedRef := "refs/heads/" + branch
	if currentRef, err := sandbox.CurrentBranchRef(workDir); err == nil && currentRef == expectedRef {
		return
	}
	if !sandbox.BranchExists(wt.RepoPath(), branch) {
		fmt.Fprintf(s.deps.errorLog, "warning: reconcile worktree branch: branch %q was deleted; next run will recreate it\n", branch)
		return
	}
	cmd := hostgit.Command(wt.RepoPath(), "-C", workDir, "checkout", "-f", branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(s.deps.errorLog, "warning: reconcile worktree branch: git checkout -f %s: %v\n%s\n", branch, err, out)
		return
	}
}

// verifyNoRemainingProcesses checks that no process whose command line
// contains the given runID is still alive. This is a safety-net
// verification (issue #2605 acceptance criterion #2) that runs after the
// primary cleanup in waitCmd and after the terminal event is appended.
// Failures are logged as warnings; the run outcome is not changed.
func (s *runSession) verifyNoRemainingProcesses(runID string) {
	if runID == "" {
		return
	}
	out, err := exec.Command("ps", "ax").CombinedOutput()
	if err != nil {
		fmt.Fprintf(s.deps.errorLog, "warning: verify no remaining processes: ps failed: %v\n", err)
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, runID) {
			fmt.Fprintf(s.deps.errorLog, "warning: verify no remaining processes: found lingering process for run %s: %s\n", runID, strings.TrimSpace(line))
		}
	}
}

// preparePromptAttempt keeps prompt-only/review reset and continuation policy
// separate from the common resource lifecycle.
func (s *runSession) preparePromptAttempt(ctx context.Context, branch string, wt sandbox.Sandbox, logPath string, attempt int, previous AgentRunResult) (prompt.RenderConfig, *AgentRunResult) {
	if attempt > 0 {
		if !previous.ContextExhausted {
			checkout := s.baseBranch
			if s.reviewHeadSHA != "" {
				checkout = s.reviewHeadSHA
			}
			if err := resetRetryBranch(s.deps.runSessionOpts, ctx, wt, branch, checkout); err != nil {
				fmt.Fprintf(s.deps.errorLog, "error: reset retry branch for prompt-only run: %v\n", err)
				return prompt.RenderConfig{}, &AgentRunResult{Status: "failure", Branch: branch, RetriesTotal: attempt, Review: s.review, RunID: s.runID}
			}
		}
		if err := s.opts.markRetry(logPath, attempt, s.retries); err != nil {
			if s.deps.errorLog != nil {
				fmt.Fprintf(s.deps.errorLog, "warning: write retry marker for prompt-only run: %v\n", err)
			}
		}
	}
	attemptCfg := s.renderCfg
	if s.reviewHeadSHA != "" {
		if err := sandbox.VerifyReviewHead(ctx, wt, s.reviewHeadSHA); err != nil {
			return prompt.RenderConfig{}, &AgentRunResult{Status: "failure", Branch: branch, Review: s.review, RunID: s.runID, OperationalError: err}
		}
	}
	if s.mode == ModeContinue || attempt > 0 {
		taskPath := paths.WorktreeTaskPath(wt.WorkDir())
		var taskContent string
		var taskExists bool
		var err error
		if s.mode == ModeContinue {
			taskContent, err = ReadContinuationTaskContent(taskPath)
			if err != nil {
				result := s.lifecycleEarlyFailure("read continuation Task", branch, s.runID, err)
				return prompt.RenderConfig{}, &result
			}
			taskExists = true
		} else {
			taskContent, taskExists, err = ReadTaskContent(taskPath)
			if err != nil {
				fmt.Fprintf(s.deps.errorLog, "error: read prompt-only task for continuation: %v\n", err)
			}
		}
		if err == nil && (taskExists || taskContent != "") {
			if taskContent == "" {
				taskContent = EmptyTaskTemplate
			}
			if previous.ContextExhausted {
				attemptCfg.TaskPrompt = prompt.ContextRecoveryTaskPromptWithReviewSettings(
					taskContent, s.renderCfg.ReviewCommand, s.renderCfg.ReviewCommandSet, s.renderCfg.ReviewTimeout,
				)
				attemptCfg.ContextRecovery = true
			} else {
				attemptCfg.TaskPrompt = prompt.ContinuationTaskPromptWithReviewSettings(
					taskContent, s.renderCfg.ReviewCommand, s.renderCfg.ReviewCommandSet, s.renderCfg.ReviewTimeout,
				)
			}
			attemptCfg.RenderedPromptFile = paths.RelativeTaskPath()
		}
	}
	return attemptCfg, nil
}
