package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/shellenv"
)

// launchOutput reports launcher start before forwarding output, even when
// the subprocess writes before its start callback runs.
type launchOutput struct {
	writer  io.Writer
	started func()
}

func (w launchOutput) Write(p []byte) (int, error) {
	w.started()
	return w.writer.Write(p)
}

// AgentRun orchestrates the lifecycle of a single agent execution for an issue.
type AgentRun struct {
	issue                      *github.Issue
	branch                     string
	baseBranch                 string
	runID                      string
	batchID                    string
	previousBatchID            string
	previousRunID              string
	reuseSession               bool
	review                     bool
	preset                     string
	model                      string
	modelProvider              string
	modelName                  string
	variant                    string
	dangerouslySkipPermissions *bool
	// editScope is the directory, relative to the working directory, that an
	// unattended launch may edit without prompting ("" for none). Skipped
	// permissions already allow everything, so they render no scope.
	editScope string
	// permissionMode is the operator-configured agent permission mode ("" for
	// the preset's built-in permission handling).
	permissionMode          string
	opencodePermissionMode  string
	sessionName             string
	sandbox                 sandbox.Sandbox
	status                  string
	contextExhausted        bool
	usageLimitReached       bool
	usageLimitResetAt       time.Time
	ciRerunAction           *ciRerunActionEvidence
	permissionDenials       []string
	modelProgress           func()
	usageLimit              func()
	cleanupError            error // distinct cleanup failure from context cancellation
	operationalError        error
	contextRolloverLiterals []string
	// quotaVocabulary loads the usage-limit phrases for one launch. It runs
	// before every launch so edits to the phrase file apply without a
	// restart. The orchestrator sets it from the batch layout on every
	// *AgentRun, whichever RunnableFactory built it; only tests that run an
	// AgentRun directly leave it nil, which uses the shipped default.
	quotaVocabulary func() (agentquota.Vocabulary, error)
	// taskCompactBytes is the size above which an implementation launch
	// compacts its continuation Task; 0 disables compaction.
	taskCompactBytes int
	// forceTaskCompaction compacts this launch's Task whatever its size, as
	// `sandman run --continue --compact` requests for a row's first launch.
	forceTaskCompaction bool
	launcherStarted     bool
	env                 map[string]string
	outputWriter        io.Writer
	layout              paths.Layout
	runFolder           string
	taskWriter          func(string, []byte, os.FileMode) error
	// archiveWriter creates Task history archives without replacing any
	// file; nil means atomicfs.WriteAtomicNew.
	archiveWriter  func(*os.Root, string, []byte, os.FileMode) error
	sessionWarning io.Writer
	now            func() time.Time
	// credentials reconciles rotating agent credentials between the host and
	// the batch config snapshot around every launch; nil for none.
	credentials *credentialSync
}

// NewAgentRun creates an AgentRun for the given issue, branch, and sandbox.
// The run uses a Layout rooted at the current working directory, matching
// the pre-Layout behaviour for callers that have not migrated yet.
func NewAgentRun(issue *github.Issue, branch string, sandbox sandbox.Sandbox) *AgentRun {
	return NewAgentRunWithLayout(issue, branch, sandbox, paths.NewLayout(&config.Config{}, "."))
}

// NewAgentRunWithLayout creates an AgentRun that resolves its log directory
// and filename through the supplied paths.Layout, so the run is rooted at
// the layout's RepoRoot regardless of the current working directory.
func NewAgentRunWithLayout(issue *github.Issue, branch string, sandbox sandbox.Sandbox, layout paths.Layout) *AgentRun {
	return &AgentRun{
		issue:      issue,
		branch:     branch,
		sandbox:    sandbox,
		status:     "success",
		layout:     layout,
		taskWriter: atomicfs.WriteAtomic,
	}
}

// Prepare renders the prompt for the issue and writes it to the sandbox.
func (r *AgentRun) Prepare(renderer prompt.IssueRenderer, cfg prompt.RenderConfig) error {
	issue := r.issueData()
	data := prompt.IssueData{
		Number:       issue.Number,
		Title:        issue.Title,
		Body:         issue.Body,
		SourceBranch: r.branch,
		BaseBranch:   r.baseBranch,
	}
	var rendered, nonce string
	var err error
	if marker, ok := renderer.(interface {
		RenderMarked(prompt.RenderConfig, prompt.IssueData, string) (string, error)
	}); ok && r.issue != nil && !r.review {
		if nonce, err = newTaskNonce(); err == nil {
			rendered, err = marker.RenderMarked(cfg, data, nonce)
		}
	} else {
		rendered, err = renderer.Render(cfg, data)
	}
	if err != nil {
		return fmt.Errorf("render prompt: %w", err)
	}
	if !r.review {
		rendered = prompt.EnsureReviewTimeoutContext(rendered, cfg.ReviewTimeout)
		rendered = prompt.EnsureManagedTaskContext(rendered)
	}

	if err := r.sandbox.WritePrompt(rendered); err != nil {
		return fmt.Errorf("write prompt: %w", err)
	}
	r.recordTaskNonce(nonce)
	return nil
}

// Execute runs the agent command inside the sandbox, writing prefixed output to the given writers
// and to the run folder's run.log (constant filename, O_APPEND preserved).
//
// When the sandbox reports a cleanup failure (via *sandbox.CleanupError),
// Execute propagates it through the returned error so Run can record it
// on the AgentRunResult (issue #2605 acceptance criterion #4).
func (r *AgentRun) Execute(ctx context.Context, command string, stdout, stderr io.Writer) error {
	logFile, err := r.openRunLog()
	if err != nil {
		return err
	}
	defer logFile.Close()
	return r.execute(ctx, command, stdout, stderr, nil, nil, logFile, nil)
}

func (r *AgentRun) setQuotaSignals(modelProgress, usageLimit func()) {
	r.modelProgress = modelProgress
	r.usageLimit = usageLimit
}

func (r *AgentRun) openRunLog() (*os.File, error) {
	runFolder := r.runFolder
	if runFolder == "" {
		runFolder = r.sandbox.WorkDir()
	}
	if runFolder == "" {
		return nil, fmt.Errorf("runFolder not set")
	}
	if err := os.MkdirAll(runFolder, 0755); err != nil {
		return nil, fmt.Errorf("create run folder: %w", err)
	}
	logPath := filepath.Join(runFolder, "run.log")
	logFile, err := atomicfs.OpenAppend(logPath, 0644)
	if err != nil {
		return nil, fmt.Errorf("create log file: %w", err)
	}
	return logFile, nil
}

func (r *AgentRun) execute(ctx context.Context, command string, stdout, stderr io.Writer, parsedStdout, parsedStderr outputParser, logFile *os.File, started func()) error {
	if r.outputWriter != nil {
		stdout = io.MultiWriter(stdout, r.outputWriter)
		stderr = io.MultiWriter(stderr, r.outputWriter)
	}

	prefixedOut := NewLinePrefixWriter(r.prefixLabel(), stdout)
	prefixedErr := NewLinePrefixWriter(r.prefixLabel(), stderr)
	logPrefixedOut := NewLinePrefixWriter(r.prefixLabel(), logFile)
	logPrefixedErr := NewLinePrefixWriter(r.prefixLabel(), logFile)

	combinedOut := io.MultiWriter(prefixedOut, logPrefixedOut)
	combinedErr := io.MultiWriter(prefixedErr, logPrefixedErr)
	// Sandman's own warnings bypass the agent output parsers.
	warnings := combinedErr
	touchLog := func() {
		now := time.Now()
		_ = os.Chtimes(logFile.Name(), now, now)
	}
	for _, parser := range []outputParser{parsedStdout, parsedStderr} {
		if observer, ok := parser.(progressObserver); ok {
			observer.setProgress(touchLog)
		}
		if observer, ok := parser.(modelProgressObserver); ok {
			observer.setModelProgress(r.modelProgress)
		}
		if observer, ok := parser.(usageLimitObserver); ok {
			observer.setUsageLimit(r.usageLimit)
		}
	}
	if parsedStdout != nil {
		parsedStdout.setDestination(combinedOut)
		combinedOut = parsedStdout
	}
	if parsedStderr != nil {
		parsedStderr.setDestination(combinedErr)
		combinedErr = parsedStderr
	}

	r.reconcileCredentials(warnings)
	var execErr error
	if launcher, ok := r.sandbox.(interface {
		ExecWithStart(context.Context, string, io.Writer, io.Writer, func()) error
	}); ok && started != nil {
		execErr = launcher.ExecWithStart(ctx, command, launchOutput{combinedOut, started}, launchOutput{combinedErr, started}, started)
	} else {
		execErr = r.sandbox.Exec(ctx, command, combinedOut, combinedErr)
	}
	flushOutputParsers(parsedStdout, parsedStderr)
	r.reconcileCredentials(warnings)
	_ = prefixedOut.Flush()
	_ = prefixedErr.Flush()
	_ = logPrefixedOut.Flush()
	_ = logPrefixedErr.Flush()
	if execErr != nil {
		return fmt.Errorf("execute agent: %w", execErr)
	}
	return nil
}

// Run executes the full lifecycle of the AgentRun and returns the result.
//
// The rendered prompt file path is worktree-relative. When the caller does
// not supply a RenderedPromptFile, the default is `./.sandman/task.md` —
// the agent reads this file from inside the worktree, not from the host
// repo's `.sandman/`. The path is intentionally literal because the
// worktree has its own `.sandman/` directory that the layout does not own.
func (r *AgentRun) Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult {
	r.launcherStarted = false
	r.ciRerunAction = nil
	r.usageLimitResetAt = time.Time{}
	renderedPromptFile := renderCfg.RenderedPromptFile
	if renderedPromptFile == "" {
		renderedPromptFile = filepath.Join(".", ".sandman", "task.md")
	}

	if renderCfg.TaskPrompt == "" {
		if err := r.Prepare(renderer, renderCfg); err != nil {
			r.status = "failure"
			return r.Result()
		}
	}

	// The strategy is the only source of agent-specific behaviour for the
	// launch; see agentStrategy.
	strategy := strategyFor(r.preset, command)
	quota, err := r.loadQuotaVocabulary()
	if err != nil {
		// A phrase file that does not load would misclassify the launch's
		// provider limit, so nothing starts until the operator fixes it.
		r.status = "failure"
		r.operationalError = err
		return r.Result()
	}
	priorSession, useContinue := strategy.PrepareLaunch(r)
	skipPermissions := r.dangerouslySkipPermissions != nil && *r.dangerouslySkipPermissions
	editScope := r.editScope
	if skipPermissions {
		editScope = ""
	}
	// A command-line permission the strategy renders (an edit scope or a
	// configured mode) is the launch's whole permission policy, so it
	// replaces skipping permission prompts.
	permissionFlag := strategy.PermissionFlag(r.permissionMode, editScope)
	if permissionFlag != "" {
		skipPermissions = false
	}
	render := func(sessionID string, continueFlag bool) (string, error) {
		sessionFlag := ""
		if sessionID != "" {
			sessionFlag = shellenv.Quote(sessionID)
		}
		return RenderCommand(command, CommandData{
			PromptFile:                 renderedPromptFile,
			ModelFlag:                  strategy.ModelFlag(strings.TrimSpace(r.model), r.variant),
			VariantFlag:                strategy.VariantFlag(r.variant),
			ModelProvider:              r.modelProvider,
			ModelName:                  r.modelName,
			DangerouslySkipPermissions: skipPermissions,
			PermissionFlag:             permissionFlag,
			SessionName:                r.sessionName,
			SessionFlag:                sessionFlag,
			ContinueFlag:               continueFlag,
		})
	}
	renderedCmd, err := render(priorSession, useContinue)
	if err != nil {
		r.status = "failure"
		return r.Result()
	}
	renderedCmd, err = r.prependEnv(strategy, renderedCmd)
	if err != nil {
		// The typed *shellenv.InvalidKeyError from shellenv.Build is
		// intentionally not surfaced to the run result: the run is
		// marked "failure" with a generic status. A future caller
		// that wants per-key error reporting can inspect the typed
		// error returned by prependEnv directly.
		r.status = "failure"
		return r.Result()
	}

	logFile, err := r.openRunLog()
	if err != nil {
		r.status = "failure"
		return r.Result()
	}
	defer logFile.Close()

	var archivePath, compactionSummary string
	var originalTask []byte
	var originalTaskErr error
	taskPath := filepath.Join(r.sandbox.WorkDir(), renderedPromptFile)
	if taskPrompt := renderCfg.TaskPrompt; taskPrompt != "" {
		if ctx.Err() != nil {
			r.status = "aborted"
			return r.Result()
		}
		if !r.review {
			taskPrompt = prompt.EnsureReviewTimeoutContext(taskPrompt, renderCfg.ReviewTimeout)
			taskPrompt = prompt.EnsureManagedTaskContext(taskPrompt)
		}
		if r.compactsTask() {
			originalTask, originalTaskErr = os.ReadFile(taskPath)
			if originalTaskErr == nil || os.IsNotExist(originalTaskErr) {
				taskPrompt, archivePath, compactionSummary = r.compactTask(taskPrompt, renderCfg, logFile)
			}
		}
		// An abort while compacting commits nothing.
		if ctx.Err() != nil {
			if archivePath != "" {
				r.removeUnusedTaskArchive(logFile, archivePath)
			}
			r.status = "aborted"
			return r.Result()
		}
		if err := r.writeTaskPrompt(renderedPromptFile, taskPrompt); err != nil {
			if archivePath != "" {
				r.logCompaction(logFile, fmt.Sprintf("task not compacted: %v", err))
				r.removeUnusedTaskArchive(logFile, archivePath)
			}
			// Preserve the rollover cause so the ordinary retry uses the
			// unchanged checkpoint rather than a generic continuation prompt.
			r.contextExhausted = renderCfg.ContextRecovery
			r.status = "failure"
			return r.Result()
		}
	}

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	detector := strategy.ContextRolloverDetector(r.contextRolloverLiterals, func() {
		if ctx.Err() == nil {
			cancelAttempt()
		}
	})
	usageLines := newUsageLimitStreams(strategy.UsageLimitRule(quota), r.usageLimit)
	// Unparsed records are classified only for a launch that serves no work
	// item (a review, the quota probe or another prompt-only run): a
	// recognised limit would change an implementation Run's admission and
	// lifecycle selection.
	var usageRecords usageLimitStreams
	if r.issue == nil {
		usageRecords = newUsageLimitStreams(strategy.UsageLimitRecordRule(quota), r.usageLimit)
	}
	stdout := io.Writer(os.Stdout)
	stderr := io.Writer(os.Stderr)
	if detector != nil {
		stdout = io.MultiWriter(stdout, detector)
		stderr = io.MultiWriter(stderr, detector)
	}
	for _, streams := range []usageLimitStreams{usageLines, usageRecords} {
		if streams.stdout != nil {
			stdout = io.MultiWriter(stdout, streams.stdout)
			stderr = io.MultiWriter(stderr, streams.stderr)
		}
	}
	parsedStdout, parsedStderr := strategy.NewOutputParsers(r.warningWriter(), quota)
	persistSessionsAsObserved(strategy, r, parsedStdout, parsedStderr)
	for _, parser := range []outputParser{parsedStdout, parsedStderr} {
		if guard, ok := parser.(permissionModeGuard); ok {
			guard.setPermissionModeStop(func() {
				if ctx.Err() == nil {
					cancelAttempt()
				}
			})
		}
	}
	var reportCompaction func()
	if compactionSummary != "" {
		reportCompaction = sync.OnceFunc(func() { r.logCompaction(logFile, compactionSummary) })
	}
	var execErr error
	if err := ctx.Err(); err != nil {
		// Nothing is launched after an abort.
		execErr = fmt.Errorf("%w: %w", sandbox.ErrExecNotStarted, err)
	} else {
		execErr = r.execute(attemptCtx, renderedCmd, stdout, stderr, parsedStdout, parsedStderr, logFile, reportCompaction)
	}
	r.launcherStarted = !errors.Is(execErr, sandbox.ErrExecNotStarted)
	// A refused launch that was asked to compact leaves the previous Task,
	// whether or not anything moved, and so does an abort before the launch
	// that compacted. Otherwise an automatic compaction stays, like the
	// composed Task it replaces: the next attempt reads from it what this one
	// was told.
	if errors.Is(execErr, sandbox.ErrExecNotStarted) && renderCfg.TaskPrompt != "" && r.compactsTask() &&
		(r.forceTaskCompaction || archivePath != "" && ctx.Err() != nil) &&
		(originalTaskErr == nil || os.IsNotExist(originalTaskErr)) {
		var rollbackErr error
		if os.IsNotExist(originalTaskErr) {
			rollbackErr = os.Remove(taskPath)
		} else {
			rollbackErr = r.writeTaskPrompt(renderedPromptFile, string(originalTask))
		}
		if rollbackErr != nil {
			fmt.Fprintf(logFile, "restore Task after refused launch: %v\n", rollbackErr)
		} else {
			r.logCompaction(logFile, "task not compacted: the launcher did not start; previous Task restored")
			if archivePath != "" {
				r.removeUnusedTaskArchive(logFile, archivePath)
			}
		}
	} else if reportCompaction != nil {
		reportCompaction()
	}
	if !r.launcherStarted && ctx.Err() != nil {
		r.status = "aborted"
		return r.Result()
	}
	r.ciRerunAction = strategy.CIRerunAction(parsedStdout, parsedStderr)
	r.permissionDenials = parsersPermissionDenials(parsedStdout, parsedStderr)
	if stopped := parsersReadOnlyPermissionMode(parsedStdout, parsedStderr); stopped != nil && ctx.Err() == nil {
		// A session in a read-only permission mode cannot do the run's work,
		// and a relaunch would start in the same mode: stop before its first
		// turn and report why.
		r.status = "failure"
		r.operationalError = stopped
		var cleanupErr *sandbox.CleanupError
		if errors.As(execErr, &cleanupErr) {
			r.cleanupError = cleanupErr.CleanupFail
		}
		return r.Result()
	}
	if detector != nil {
		detector.Flush()
	}
	usageLines.Flush()
	usageRecords.Flush()
	if detector != nil && detector.Triggered() {
		r.contextExhausted = true
		r.status = "failure"
		// Extract any cleanup failure so the orchestrator can record it
		// before marking the run as terminal (issue #2605 criterion #4).
		var cleanupErr *sandbox.CleanupError
		if errors.As(execErr, &cleanupErr) {
			r.cleanupError = cleanupErr.CleanupFail
		}
		return r.Result()
	}
	fallbackUsed := false
	if strategy.RetryAfterMissingSession(r, priorSession, execErr, parsedStdout, parsedStderr) {
		if ctx.Err() == nil && attemptCtx.Err() == nil {
			renderedCmd, err = render("", true)
			if err == nil {
				renderedCmd, err = r.prependEnv(strategy, renderedCmd)
			}
			if err == nil {
				fallbackUsed = true
				fallbackOut, fallbackErr := strategy.NewOutputParsers(r.warningWriter(), quota)
				persistSessionsAsObserved(strategy, r, fallbackOut, fallbackErr)
				execErr = r.execute(attemptCtx, renderedCmd, stdout, stderr, fallbackOut, fallbackErr, logFile, nil)
				r.ciRerunAction = strategy.CIRerunAction(fallbackOut, fallbackErr)
				r.permissionDenials = parsersPermissionDenials(parsedStdout, parsedStderr, fallbackOut, fallbackErr)
				parsedStdout, parsedStderr = fallbackOut, fallbackErr
				strategy.PersistSession(r, fallbackOut, fallbackErr)
			}
		}
	}
	if !fallbackUsed {
		strategy.PersistSession(r, parsedStdout, parsedStderr)
	}
	if execErr != nil && ctx.Err() == nil && parsersFailedAuthentication(parsedStdout, parsedStderr) {
		// The launch reconciled its credentials with the host when it ended,
		// so a refresh the host made meanwhile is in place: a launch that has
		// credentials to reconcile gets one relaunch. Without them, as with a
		// long-lived token, a relaunch would fail the same way. The relaunch
		// is a plain retry of the same command; only its authentication
		// outcome is classified here, and any other failure takes the
		// ordinary paths below.
		if r.credentials != nil && attemptCtx.Err() == nil {
			relaunchOut, relaunchErr := strategy.NewOutputParsers(r.warningWriter(), quota)
			persistSessionsAsObserved(strategy, r, relaunchOut, relaunchErr)
			execErr = r.execute(attemptCtx, renderedCmd, stdout, stderr, relaunchOut, relaunchErr, logFile, nil)
			r.ciRerunAction = strategy.CIRerunAction(relaunchOut, relaunchErr)
			r.permissionDenials = parsersPermissionDenials(parsedStdout, parsedStderr, relaunchOut, relaunchErr)
			parsedStdout, parsedStderr = relaunchOut, relaunchErr
			strategy.PersistSession(r, relaunchOut, relaunchErr)
		}
		if execErr != nil && ctx.Err() == nil && parsersFailedAuthentication(parsedStdout, parsedStderr) {
			r.status = "failure"
			r.operationalError = ErrAgentAuthentication
			var cleanupErr *sandbox.CleanupError
			if errors.As(execErr, &cleanupErr) {
				r.cleanupError = cleanupErr.CleanupFail
			}
			return r.Result()
		}
	}
	if usageRecords.Triggered() && ctx.Err() == nil {
		// A wrapper around the agent can exit zero after the provider
		// refused the launch, so the record counts whatever the status.
		r.usageLimitReached = true
		r.status = "failure"
		return r.Result()
	}
	if execErr != nil {
		r.usageLimitReached = ctx.Err() == nil &&
			(usageLines.Triggered() || parsersReachedUsageLimit(parsedStdout, parsedStderr))
		r.usageLimitResetAt = strategy.UsageLimitResetAt(parsedStdout, parsedStderr, r.runtimeNow())
		r.status = "failure"
		return r.Result()
	}
	r.usageLimitResetAt = strategy.UsageLimitResetAt(parsedStdout, parsedStderr, r.runtimeNow())
	return r.Result()
}

// reconcileCredentials brings the launch's credential copies into agreement
// with the host. A failure leaves both copies untouched and only warns: the
// launch itself reports whether its credentials still authenticate.
func (r *AgentRun) reconcileCredentials(warnings io.Writer) {
	if err := r.credentials.Reconcile(); err != nil {
		fmt.Fprintf(warnings, "warning: agent credentials: %v\n", err)
	}
}

func (r *AgentRun) warningWriter() io.Writer {
	return r.sessionWarning
}

func (r *AgentRun) warnSession(err error) {
	if err != nil && r.warningWriter() != nil {
		fmt.Fprintf(r.warningWriter(), "warning: agent session metadata: %v\n", err)
	}
}

func (r *AgentRun) persistSession(kind agentSessionKind, sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	path := ""
	if r.runFolder != "" {
		path = filepath.Join(r.runFolder, agentSessionFile)
	} else if r.batchID != "" && r.runID != "" {
		path = r.layout.RunSessionPath(r.batchID, r.runID)
	} else {
		r.warnSession(errors.New("current Run metadata path is unavailable"))
		return
	}
	if err := writeAgentSession(path, kind, sessionID); err != nil {
		r.warnSession(err)
	}
}

// prependEnv returns command prefixed with `export KEY=VALUE; ...` entries
// for the environment the strategy exports for this launch (for example, the
// OpenCode strategy drops its built-in OPENCODE_PERMISSION allow-list from
// runs that keep permission prompts). The *shellenv.InvalidKeyError returned
// by shellenv.Build is propagated unchanged so the caller can surface a
// typed failure.
func (r *AgentRun) prependEnv(strategy agentStrategy, command string) (string, error) {
	env := make(map[string]string, len(r.env)+2)
	for key, value := range r.env {
		env[key] = value
	}
	env = strategy.LaunchEnv(env, r.opencodePermissionMode, command)
	if guard, ok := r.sandbox.(sandbox.AgentGitGuardProvider); ok {
		guardDir, err := guard.AgentGitGuardPath()
		if err != nil {
			return "", fmt.Errorf("prepare agent Git guard: %w", err)
		}
		if path, configured := env["PATH"]; configured {
			env["PATH"] = guardDir + string(os.PathListSeparator) + path
		}
		env["SANDMAN_GIT_GUARD_DIR"] = guardDir
	}
	if len(env) == 0 {
		return command, nil
	}
	return shellenv.Build(env, command)
}

func (r *AgentRun) writeTaskPrompt(renderedPromptFile, content string) error {
	promptPath := filepath.Join(r.sandbox.WorkDir(), renderedPromptFile)
	if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err != nil {
		return fmt.Errorf("create prompt dir: %w", err)
	}
	taskWriter := r.taskWriter
	if taskWriter == nil {
		taskWriter = atomicfs.WriteAtomic
	}
	if err := taskWriter(promptPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("write prompt: %w", err)
	}
	return nil
}

// Result returns the current outcome of the AgentRun.
func (r *AgentRun) Result() AgentRunResult {
	issue := r.issueData()
	var issueRefPtr *int
	if r.issue != nil {
		issueRefPtr = issueRef(issue.Number)
	}
	return AgentRunResult{
		IssueNumber:       issue.Number,
		Issue:             issueRefPtr,
		Status:            r.status,
		Branch:            r.branch,
		WorktreePath:      r.sandbox.WorkDir(),
		ContextExhausted:  r.contextExhausted,
		UsageLimitReached: r.usageLimitReached,
		UsageLimitResetAt: r.usageLimitResetAt,
		PermissionDenials: r.permissionDenials,
		CleanupError:      r.cleanupError,
		OperationalError:  r.operationalError,
		ciRerunAction:     r.ciRerunAction,
		launcherStarted:   r.launcherStarted,
	}
}

// loadQuotaVocabulary returns the launch's usage-limit phrases. A load
// failure wraps ErrAgentQuotaVocabulary with the file's actionable error.
func (r *AgentRun) loadQuotaVocabulary() (agentquota.Vocabulary, error) {
	if r.quotaVocabulary == nil {
		return agentquota.Default(), nil
	}
	quota, err := r.quotaVocabulary()
	if err != nil {
		return agentquota.Vocabulary{}, fmt.Errorf("%w: %w", ErrAgentQuotaVocabulary, err)
	}
	return quota, nil
}

func (r *AgentRun) runtimeNow() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now().UTC()
}

func (r *AgentRun) issueData() github.Issue {
	if r.issue != nil {
		return *r.issue
	}
	return github.Issue{}
}

func (r *AgentRun) prefixLabel() string {
	return r.runID
}
