package batch

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// ErrAborted is returned (wrapped) by RunBatch when context cancellation interrupted an in-flight AgentRun.
var ErrAborted = errors.New("batch aborted by context cancellation")

// ErrNoSuchIssue is returned by Orchestrator.AbortIssue when the named issue is
// not currently tracked (already finished, never started, or unknown to this batch).
var ErrNoSuchIssue = errors.New("batch: no such issue")

// IssueMode routes one issue through the batch orchestrator.
type IssueMode int

const (
	ModeFresh IssueMode = iota
	ModeOverride
	ModeContinue
)

// Request describes a batch of AgentRuns to execute.
type Request struct {
	Issues      []int
	IssueTitles map[int]string
	// Dependencies maps each issue to its resolved BlockedBy set.
	Dependencies map[int][]int
	// Blocked maps each dependent to its external blockers, the ones outside the
	// batch. The orchestrator re-verifies them at launch against the row's own
	// Base branch, so it holds both blockers that still block at Prepare and
	// those Prepare released as Implemented into its Base branch.
	Blocked    map[int][]int
	Agent      string
	Model      string
	Variant    string
	VariantSet bool
	BaseBranch string
	// Mode maps each issue number to its routing mode. Missing entries default
	// to ModeFresh.
	Mode map[int]IssueMode
	// PreviousRunIDs maps each issue number to the run id being continued.
	PreviousRunIDs map[int]string
	// PreviousRunBatchIDs maps each issue number to the batch containing its
	// previous Run. It is needed to locate runtime metadata across batches.
	PreviousRunBatchIDs map[int]string
	// RunIDs pins an automatically rehydrated ready continuation to the
	// original Run identity so its non-terminal lifecycle resumes in place.
	RunIDs map[int]string
	// ReadyContinuations marks rows restored from durable capacity-queue
	// evidence. They enter the scheduler's awaited priority queue immediately.
	ReadyContinuations map[int]bool
	RecoveryWaits      map[int]daemon.RunWait
	// ReuseSession opts an individual continued row into exact OpenCode
	// session reuse. Runtime-owned relaunches set the equivalent on the row.
	ReuseSession map[int]bool
	// CompactTasks forces Task compaction (ADR-0066) at the first
	// implementation launch of each listed continued row, as
	// `sandman run --continue --compact` requests. Later launches follow the
	// task_compact_bytes threshold.
	CompactTasks map[int]bool
	// BaseBranches maps each issue number to its base branch.
	BaseBranches map[int]string
	// TaskPrompts maps each issue number to its rendered task prompt.
	TaskPrompts       map[int]string
	Retries           int
	Parallel          int
	StartDelay        time.Duration
	StartDelaySet     bool
	RunIdleTimeout    int
	RunIdleTimeoutSet bool
	// ReviewTimeout is the explicit delegated review response budget in seconds.
	// When ReviewTimeoutSet is false, the orchestrator resolves it from config.
	ReviewTimeout    int
	ReviewTimeoutSet bool
	Branches         map[int]string
	Sandbox          string
	// RequireDockerfile enforces a .sandman/Dockerfile preflight for container runs.
	RequireDockerfile          bool
	ContainerCapacity          int
	ContainerCapacitySet       bool
	MaxContainers              int
	MaxContainersSet           bool
	Override                   bool
	DangerouslySkipPermissions *bool
	// StrandedReconcile enables auto-recovery from a stranded worktree
	// when a batch starts on a main repo that is checked out on a
	// `<n>-<slug>` branch (see ADR-0023 and the *Stranded worktree*
	// glossary entry in CONTEXT.md). Threaded from the
	// `--reconcile-stranded` / `--no-reconcile-stranded` flags; nil
	// preserves today's belt-and-suspenders behaviour, false is the
	// explicit opt-out, true enables auto-recovery.
	StrandedReconcile *bool
	PromptConfig      prompt.RenderConfig
	OutputWriter      io.Writer
	PhaseWriter       io.Writer
	// RunDir is the per-batch directory (typically `.sandman/batches/<batch-id>/`)
	// under which container config snapshots are stored for the lifetime of
	// the batch. When empty, snapshots fall back to a temp directory.
	// Prompt-only runs also accept the per-run folder
	// (`.sandman/batches/<batch-id>/runs/<run-id>`).
	RunDir string
	// RepoRoot is the repository root the caller resolved. A relative RunDir
	// and the Batch locations of this request (index, batch and run folders,
	// wait records) resolve against it. When empty, the orchestrator's own
	// root applies.
	RepoRoot string
	// WorktreeDir is the host-absolute path of the per-row review
	// worktree base directory (issue #1953). The daemon/cmd sets
	// this from paths.NewLayout(cfg, repoRoot).WorktreeDir (already
	// resolved against repoRoot) so the runner and the daemon agree
	// on the exact worktree location without coordination. The
	// agent writes decision.md to
	// <WorktreeDir>/<PromptConfig.Branch>/decision.md; the daemon
	// reads from the same path on the post step. Empty for
	// non-review runs.
	WorktreeDir string
	// Review marks this batch as a daemon-launched review-agent run.
	// The orchestrator surfaces it as `payload.review = true` on
	// `run.started` and `run.finished` events so the event log and portal
	// can distinguish review runs from implementation runs.
	Review bool
	// ReviewHeadSHA pins a delegated review's checkout independently of BaseBranch.
	ReviewHeadSHA string
	// PRNumber is the GitHub PR number being reviewed. Only meaningful
	// when Review is true. Implementation runs leave it zero.
	PRNumber int
	// IssueNumber is the GitHub issue number associated with the review
	// PR. Only meaningful when Review is true. The orchestrator emits it
	// in run.started payload so the portal can populate the review chip.
	IssueNumber int
	// ReviewFocus is the free-form text that followed `/sandman review`
	// in the trigger comment. May be empty. Only meaningful when Review is
	// true.
	ReviewFocus string
	// QualityRulesFile is the host-absolute path of the
	// `.sandman/reviews/quality-rules.md` file the review daemon has just
	// materialised. The orchestrator copies this file into the per-row
	// review worktree after the sandbox starts so the agent can read the
	// rules from the relative path the review prompt points at
	// (`.sandman/reviews/quality-rules.md`). Empty for non-review runs;
	// the orchestrator skips the copy when the path is empty or the file
	// does not exist on the host.
	QualityRulesFile string
	// RunID is the optional user-provided batch identifier for prompt-only
	// runs. When set, it is used as the run directory name and the per-row
	// RunID in run.started events. Issue-driven runs leave it empty; their
	// per-row RunIDs are derived from RunTS / RunShortID via
	// runid.NewRunID. Callers MUST validate RunID with
	// runid.IsValidUserRunID before passing it in (the cmd layer does so
	// in the --run-id flag path).
	RunID string
	// PortalHidden marks an internal prompt-only run that should remain in the
	// event and filesystem history but be omitted from the portal projection.
	PortalHidden bool
	// RunTS is the timestamp component of the auto-generated batch id for
	// issue-driven runs (set by `sandman run 42 43 44`). The orchestrator
	// combines RunTS with RunShortID via runid.NewRunID to build the
	// per-row RunID recorded in run.queued / run.started events.
	RunTS string
	// RunShortID is the short-ID component of the auto-generated batch id
	// for issue-driven runs. The orchestrator combines it with RunTS via
	// runid.NewRunID to build the per-row RunID.
	RunShortID string
	// BatchTS is the timestamp component of the auto-generated batch id for
	// prompt-only runs. Used together with BatchShortID to construct the
	// per-row RunID in run.started events.
	BatchTS string
	// BatchShortID is the short-id component of the auto-generated batch id
	// for prompt-only runs. Used together with BatchTS to construct the
	// per-row RunID in run.started events.
	BatchShortID string
}

// IssueMode returns the mode for num, defaulting to ModeFresh.
func (r Request) IssueMode(num int) IssueMode {
	if r.Mode == nil {
		return ModeFresh
	}
	if mode, ok := r.Mode[num]; ok {
		return mode
	}
	return ModeFresh
}

// Result describes the outcome of a batch.
type Result struct {
	Runs []AgentRunResult
}

// AgentRunResult describes the outcome of a single AgentRun.
//
// Note on RetriesTotal: this field stores the total agent
// invocations attempted for the run, including the initial run — so
// the value is "agent invocations" rather than the "retry count"
// unit used by `events.RunState.LiveAttempt` and
// `events.RunState.RetriesDone` (the initial run is included here;
// those helpers exclude it). The conversion to retry count happens
// at write time in `emitTerminal` in `internal/batch/orchestrator.go`,
// where the `retries_done` payload key is set to `RetriesTotal - 1`.
type AgentRunResult struct {
	// OperationalError preserves preparation diagnostics for prompt-only callers.
	OperationalError   error     `json:"-"`
	UsageLimitDeadline time.Time `json:"-"`
	UsageLimitResetAt  time.Time `json:"-"`
	ciRerunAction      *ciRerunActionEvidence
	launcherStarted    bool
	IssueNumber        int
	Issue              *int
	Status             string
	RetriesTotal       int
	Branch             string
	WorktreePath       string
	Review             bool
	RunID              string
	ContextExhausted   bool
	UsageLimitReached  bool
	// PermissionDenials names the tools the agent was refused during the run,
	// in first-seen order. Unattended runs cannot answer permission prompts,
	// so a denial means the agent could not perform that action.
	PermissionDenials []string
	// CleanupError records a failure during process cleanup after context
	// cancellation. When non-nil, the orchestrator must not mark the run as
	// terminal until the error is recorded in the event log, satisfying
	// acceptance criterion #4 of issue #2605.
	CleanupError error
}

// Runnable represents a single agent execution that can be run.
type Runnable interface {
	Run(ctx context.Context, renderer prompt.IssueRenderer, command string, renderCfg prompt.RenderConfig) AgentRunResult
}

// RunnableFactory creates a Runnable for a given issue.
type RunnableFactory interface {
	NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable
}

// defaultRunnableFactory creates AgentRun instances.
type defaultRunnableFactory struct{}

func (d defaultRunnableFactory) NewRunnable(issue *github.Issue, branch string, sb sandbox.Sandbox) Runnable {
	return NewAgentRun(issue, branch, sb)
}

// SandboxFactory creates a Sandbox for a given branch.
type SandboxFactory interface {
	NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox
}

// defaultSandboxFactory creates WorktreeSandbox instances.
type defaultSandboxFactory struct{}

func (d defaultSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	return sandbox.NewWorktreeSandbox(repoPath, worktreeBase, branch, sourceBranch)
}

// ContainerSandboxFactory creates ContainerSandbox instances (isolated mode).
type ContainerSandboxFactory struct {
	Binary   string
	RepoPath string
}

func (f ContainerSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	wt := sandbox.NewWorktreeSandbox(repoPath, worktreeBase, branch, sourceBranch)
	return sandbox.NewContainerSandbox(wt, container, f.Binary, f.RepoPath)
}

// SharedContainerSandboxFactory creates SharedContainerSandbox instances (shared mode).
type SharedContainerSandboxFactory struct {
	Binary   string
	RepoPath string
}

func (f SharedContainerSandboxFactory) NewSandbox(repoPath, worktreeBase, branch, sourceBranch string, container sandbox.Container) sandbox.Sandbox {
	wt := sandbox.NewWorktreeSandbox(repoPath, worktreeBase, branch, sourceBranch)
	return sandbox.NewSharedContainerSandbox(wt, container, f.Binary, f.RepoPath)
}

// ContainerRuntimeFactory creates container starters.
type ContainerRuntimeFactory interface {
	New(binary string) sandbox.ContainerStarter
}

type defaultContainerRuntimeFactory struct{}

func (d defaultContainerRuntimeFactory) New(binary string) sandbox.ContainerStarter {
	return sandbox.NewContainerRuntime(binary)
}

// Runner coordinates parallel execution of AgentRuns.
type Runner interface {
	RunBatch(ctx context.Context, req Request) (*Result, error)
}
