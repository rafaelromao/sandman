package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewlaunch"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/rafaelromao/sandman/internal/sandbox"
)

// newReviewBatchIdentity checks for collisions in the daemon's actual batch
// directory, not the process's default relative .sandman/batches directory.
func (d *Daemon) newReviewBatchIdentity() (ts, shortid string, err error) {
	return runid.NewBatchIn(filepath.Join(d.BaseDir, "batches"))
}

// prepareReviewRun creates the run folder and state store for a new review
// run. It is called by processPR before TryClaim so that the run folder,
// run session, and state store exist before TryClaim is called. The returned
// *daemon.RunSession must be passed to launchReview; processPR does not
// close it.
//
// The PR is fetched once (via the GitHub client) so the linked issue number
// can fold into the per-row RunID. The per-row RunID is minted by
// ReviewRunIDFor below per ADR-0030 §Per-row RunID templates; the run
// folder is named after that per-row RunID (not the legacy `runs/review`
// alias). This replaces the legacy literal `RunID: "review"` alias —
// issue #1551 makes the review run a first-class row like every other
// run kind.
func (d *Daemon) prepareReviewRun(ctx context.Context, prNumber int, commentID string) (string, string, *daemon.RunSession, *ReviewStateStore, error) {
	ts, shortid, err := d.newReviewBatchIdentity()
	if err != nil {
		return "", "", nil, nil, fmt.Errorf("generate batch ID: %w", err)
	}

	var linkedIssue int
	if pr, fetchErr := d.GitHub.FetchPR(ctx, prNumber); fetchErr == nil && pr != nil {
		linkedIssue = pr.LinkedIssueNumber()
	} else if fetchErr != nil {
		// Non-fatal: a transient GitHub API failure must not block
		// the launch path. The command layer calls
		// FetchPR anyway; if it failed once, it would fail again.
		// We surface the failure in the daemon log instead.
		d.logf("fetch PR #%d for linked issue resolution: %v", prNumber, fetchErr)
	}

	perRowRunID := ReviewRunIDFor(prNumber, linkedIssue, ts, shortid)

	rs := daemon.NewRunSession(d.BaseDir, perRowRunID)
	// Issue #1919: the on-disk batch directory name and the
	// per-row RunID MUST agree for both orphan and linked reviews.
	// For orphan reviews both are `<ts>-<sid>-PR<pr>`; for linked
	// reviews both are `<ts>-<sid>-<linkedIssue>-PR<pr>`. ADR-0030
	// pins the same invariant on batch.json.batchId, run.json.BatchID,
	// and the run.started payload's batch_id field.
	manifest := daemon.BatchManifest{BatchId: perRowRunID, CreatedAt: time.Now(), RunKind: "review", RunTS: ts, RunShortID: shortid, Issues: []int{}, PR: &prNumber}
	if err := rs.Prepare(manifest); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("prepare review run session: %w", err)
	}

	//lint:ignore SA1019 RunDir remains the compatibility accessor for this caller.
	runDir := rs.RunDir()
	reviewRunFolder := daemon.RunFolder(runDir, perRowRunID)
	if err := os.MkdirAll(reviewRunFolder, 0o700); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("create review run folder: %w", err)
	}

	runManifest := batchindex.RunManifest{
		RunID:   perRowRunID,
		BatchID: perRowRunID,
		PR:      prNumber,
		Kind:    batchindex.KindReview,
		// Issue #2220: WorktreePath must be stamped onto the
		// review manifest so the portal's verdict reader
		// (reviewVerdictFromDecisionFile) can locate decision.md at the
		// per-row worktree, which is the canonical artifact path since
		// #1953 made the worktree the agent's CWD. Without this field,
		// the verdict reader falls back to <runDir>/decision.md, which
		// no longer exists, and every review row surfaces as "Unclear"
		// in the portal even when the agent wrote a parseable verdict.
		// Implementation-run manifests (orchestrator.go:2557) already
		// carry WorktreePath; this brings review manifests into parity.
		WorktreePath: d.reviewWorktreePath(prNumber, commentID),
		CreatedAt:    time.Now(),
		Status:       batchindex.RunManifestStatusActive,
	}
	if err := daemon.WriteRunManifest(runDir, perRowRunID, runManifest); err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("write run manifest: %w", err)
	}

	state, err := NewReviewStateStore(d.ReviewStatePath(reviewRunFolder), prNumber, d)
	if err != nil {
		_ = rs.Close()
		return "", "", nil, nil, fmt.Errorf("open review state: %w", err)
	}

	return reviewRunFolder, perRowRunID, rs, state, nil
}

// reviewBranchName returns the git branch name the review daemon uses for
// a given (PR, commentID) pair. Centralized so launchReview, its batch
// request, and the cleanup defer all derive the same string and tests can
// reference it without re-encoding the format.
func reviewBranchName(prNumber int, commentID string) string {
	return fmt.Sprintf("review-%d-%s", prNumber, commentID)
}

// reviewWorktreeBase returns the host-absolute path of the
// per-row review worktree base directory. The worktree itself is
// <reviewWorktreeBase>/<reviewBranchName(pr, commentID)>.
//
// In production (cmd/review.go) the daemon's Layout is set by
// paths.NewLayout(cfg, repoRoot), which already resolves a
// relative cfg.WorktreeDir against repoRoot. We use that resolved
// path as the source of truth so the daemon and the orchestrator
// (which creates the worktree via NewSandbox) agree on the exact
// location. For the test fixture path (newDaemonForTest) where
// Layout is the zero value, we fall back to resolving
// cfg.WorktreeDir against d.BaseDir to keep the existing tests
// working.
func (d *Daemon) reviewWorktreeBase() string {
	if d.Layout.RepoRoot != "" {
		return d.Layout.WorktreeDir
	}
	worktreeDir := ""
	if d.Config != nil {
		worktreeDir = strings.TrimSpace(d.Config.WorktreeDir)
	}
	if worktreeDir != "" && !filepath.IsAbs(worktreeDir) {
		worktreeDir = filepath.Join(d.BaseDir, worktreeDir)
	}
	return worktreeDir
}

// reviewWorktreePath returns the host-absolute path of the per-row
// review worktree (issue #1953). The worktree layout is fixed:
// <reviewWorktreeBase>/<reviewBranchName(pr, commentID)>. The
// sandbox creation path in the container runtime creates the
// directory at this exact location; both the daemon and the agent
// can therefore compute the same path without coordination.
func (d *Daemon) reviewWorktreePath(prNumber int, commentID string) string {
	return filepath.Join(d.reviewWorktreeBase(), reviewBranchName(prNumber, commentID))
}

// reviewDecisionPath returns the host-absolute path of the
// decision.md file the agent writes. The worktree IS the canonical
// location for review artifacts (issue #1953); the run folder
// keeps run.json, run.log, and the per-row state files but
// decision.md belongs to the worktree.
func (d *Daemon) reviewDecisionPath(prNumber int, commentID string) string {
	return filepath.Join(d.reviewWorktreePath(prNumber, commentID), "decision.md")
}

// logWriterFor returns the io.Writer ClearReviewArtifacts should write
// cleanup logs to. Falls back to the daemon's Broadcaster when set,
// otherwise to stderr (matching d.logf's fallback). Using Broadcaster
// directly rather than d.logf lets ClearReviewArtifacts stay a free
// function that does not depend on *Daemon.
func logWriterFor(d *Daemon) io.Writer {
	if d != nil && d.Broadcaster != nil {
		return d.Broadcaster
	}
	return os.Stderr
}

// launchReview renders the review prompt and runs the batch. The PR
// metadata is re-fetched via the GitHub client so the prompt reflects
// the current title and body. The rendered prompt is passed to the
// agent through the per-run batch request; the shared
// .sandman/reviews/review-prompt.md file stays a static, PR-agnostic
// template. The run folder is pre-created by prepareReviewRun; this
// function skips folder creation and uses the provided reviewRunFolder
// and perRowRunID. The provided *daemon.RunSession is closed by this
// function's defer before returning. An error means the review was not
// launched but the run folder may have been created and must be cleaned
// up by the portal's stale recovery (issue #1024).
//
// On success this function records the trigger comment as `success`
// in the per-run review-state.json via the post step (issue #1846 S3).
// A publication failure records `pending` and leaves the trigger
// retryable until the exact decision is posted. The seen-cache hook
// fires only on `success`, short-circuiting subsequent ticks.
func (d *Daemon) launchReview(ctx context.Context, prNumber int, focus, commentID, commentReactionID, prReactionID, reviewRunFolder, perRowRunID string, rs *daemon.RunSession, state *ReviewStateStore, priorReviewExists bool) error {
	return d.launchReviewRevision(ctx, reviewLaunch{
		prNumber:          prNumber,
		focus:             focus,
		triggerKey:        commentID,
		commentID:         commentID,
		commentReactionID: commentReactionID,
		prReactionID:      prReactionID,
		reviewRunFolder:   reviewRunFolder,
		perRowRunID:       perRowRunID,
		rs:                rs,
		state:             state,
		priorReviewExists: priorReviewExists,
	})
}

// reviewLaunch binds an immutable request revision to its run and reactions.
// The raw comment ID is used for GitHub, the trigger key for claims and state.
type reviewLaunch struct {
	prNumber           int
	focus              string
	triggerKey         string
	commentID          string
	commentReactionID  string
	prReactionID       string
	reviewRunFolder    string
	perRowRunID        string
	rs                 *daemon.RunSession
	state              *ReviewStateStore
	priorReviewExists  bool
	priorReviewContext string
}

func (d *Daemon) launchReviewRevision(ctx context.Context, launch reviewLaunch) (operationErr error) {
	prNumber, triggerKey, state := launch.prNumber, launch.triggerKey, launch.state

	defer func() {
		key := requestHealthKey(prNumber, triggerKey)
		if operationErr != nil {
			d.observeHealthFailure(ctx, key, "launch review", prNumber, &healthEvidence{
				context: fmt.Sprintf("request %s run %s artifacts %s worktree %s", triggerKey, launch.perRowRunID, launch.reviewRunFolder, d.reviewWorktreePath(prNumber, triggerKey)),
				cause:   operationErr,
			})
		} else {
			d.resolveHealthOperation(key)
		}
	}()
	// We compute the review branch name up-front so the cleanup defer
	// has it available on every exit path, including early errors
	// before RunBatch runs. The same value is reused in the
	// batch.Request.PromptConfig.Branch below so cleanup and creation
	// always target the same branch.
	reviewBranch := reviewBranchName(prNumber, triggerKey)
	preserveWorktree := false
	var launchClaim *os.File
	var lookupClaim *os.File
	defer func() {
		if lookupClaim != nil {
			defer lookupClaim.Close()
		}
		if launchClaim != nil {
			defer launchClaim.Close()
		}
		if launch.rs != nil {
			_ = launch.rs.Close()
		}
		if launch.commentReactionID != "" {
			if err := d.GitHub.RemoveCommentReaction(ctx, launch.commentID, launch.commentReactionID); err != nil {
				d.logf("remove reaction from comment %s: %v", launch.commentID, err)
			}
		}
		if launch.prReactionID != "" {
			if err := d.GitHub.RemoveIssueReaction(ctx, prNumber, launch.prReactionID); err != nil {
				d.logf("remove reaction from PR #%d: %v", prNumber, err)
			}
		}
		// Best-effort cleanup of the review worktree + branch runs last
		// so any in-flight reaction removal or socket close above is not
		// racing a half-removed worktree directory.
		if d.Config != nil && !preserveWorktree {
			ClearReviewArtifacts(reviewBranch, d.Config.WorktreeDir, logWriterFor(d))
		}
	}()

	// Every batch checks the image first: it may have been re-initialized
	// since the daemon started, and a batch for an agent the image does not
	// install fails before any claim, GitHub lookup, worktree or container.
	if err := d.validateInstalledAgents(); err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, err)
	}

	// The request identity is known before a PR head can be observed. Keep
	// this head-independent claim through publication and cleanup: branches,
	// worktrees and decisions are request-scoped even when the PR head changes.
	// Lookup and launch retry counts are diagnostics, never claim eligibility.
	lookupClaim, err := reviewlaunch.ClaimLaunch(filepath.Join(d.BaseDir, "state"), prNumber, triggerKey, "")
	if err != nil {
		preserveWorktree = true
		state.Release(triggerKey)
		return fmt.Errorf("claim reviewer request: %w", err)
	}
	pr, err := d.GitHub.FetchPR(ctx, prNumber)
	if err != nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch PR: %w", err))
	}
	if pr == nil {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("fetch PR: empty response"))
	}
	if strings.TrimSpace(pr.HeadRefOid) == "" {
		return d.recordLaunchFailure(ctx, triggerKey, state, errors.New("fetch PR: missing review head"))
	}
	if pr != nil {
		if strings.TrimSpace(pr.HeadRefOid) == "" {
			launchClaim, lookupClaim = lookupClaim, nil
		} else {
			launchClaim, err = reviewlaunch.ClaimLaunch(filepath.Join(d.BaseDir, "state"), prNumber, triggerKey, pr.HeadRefOid)
		}
		if err != nil {
			// Another daemon owns this exact request/head. Its artifacts must
			// survive this losing worker's cleanup.
			preserveWorktree = true
			state.Release(triggerKey)
			return fmt.Errorf("claim reviewer launch: %w", err)
		}
	}

	req, err := d.reviewBatchRequest(ctx, launch, pr, reviewBranch)
	if err != nil {
		return err
	}
	if err := d.runReviewBatch(ctx, launch, req); err != nil {
		return err
	}

	// S3 post step (issue #1846): the agent writes
	// <runDir>/decision.md; the daemon reads it, redacts it, and
	// posts via d.CommentPoster. The post step is the terminal
	// action of launchReview, so this function owns the
	// MarkSeen("success"/"failure") recording rather than the
	// launch goroutine doing it. The goroutine therefore no
	// longer makes MarkSeen calls on the launch path — its
	// `else` branch only Releases the claim so the bounded-retry
	// escape can re-process the comment if launchReview returned
	// an error before any decision.md existed.
	return d.postDecisionWithCleanup(ctx, prNumber, triggerKey, launch.reviewRunFolder, state, &preserveWorktree)
}

func (d *Daemon) renderLaunchPrompt(ctx context.Context, launch reviewLaunch, pr *github.PR, agentRunDir string) (string, error) {
	triggerKey, state := launch.triggerKey, launch.state
	var linkedWorkItem *github.Issue
	if linkedIssue := pr.LinkedIssueNumber(); linkedIssue > 0 {
		if fetcher, ok := d.GitHub.(interface {
			FetchIssue(context.Context, int) (*github.Issue, error)
		}); ok {
			issue, fetchErr := fetcher.FetchIssue(ctx, linkedIssue)
			if fetchErr != nil {
				return "", d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: %w", linkedIssue, fetchErr))
			} else if issue != nil {
				linkedWorkItem = issue
			} else {
				return "", d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: empty response", linkedIssue))
			}
		} else {
			return "", d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("fetch linked work item #%d for review prompt: client does not support issue content", linkedIssue))
		}
	}

	// Materialize the shared review prompt template before rendering
	// (issue #2501): the daemon renders the persisted
	// .sandman/reviews/review-prompt.md for every review run, so a
	// missing template must be atomically written from the embedded
	// default first. initPromptTemplate preserves user edits, so a
	// user-edited template is read back verbatim by the render below.
	// A persistent materialization failure (e.g. an unwritable
	// .sandman/reviews/ dir) is recorded as a launch failure so the
	// trigger gets the bounded-retry budget instead of a full launch
	// attempt on every tick.
	if err := d.initPromptTemplate(); err != nil {
		return "", d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("init review prompt template: %w", err))
	}

	rendered, err := d.Prompts.RenderReview(prompt.RenderConfig{
		ReviewPromptFile: d.PromptTemplatePath(),
	}, ReviewPromptData(pr, linkedWorkItem, launch.focus, agentRunDir, launch.priorReviewExists, launch.priorReviewContext))
	// A malformed persisted template (e.g. a stray {{UNKNOWN_KEY}}
	// introduced by a user edit) fails the render and is recorded as a
	// launch failure so the trigger gets the bounded-retry budget instead
	// of being re-rendered on every tick (issue #2501).
	if err != nil {
		return "", d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("render review prompt: %w", err))
	}

	return rendered, nil
}

func (d *Daemon) reviewBatchRequest(ctx context.Context, launch reviewLaunch, pr *github.PR, reviewBranch string) (batch.Request, error) {
	prNumber, triggerKey, state := launch.prNumber, launch.triggerKey, launch.state
	sandboxMode := d.Sandbox
	if sandboxMode == "" && d.Config != nil {
		sandboxMode = d.Config.Sandbox
	}
	if sandboxMode == "" {
		sandboxMode = config.DefaultSandbox
	}

	// Issue #1902 + issue #1953: the prompt's {{RUN_DIR}} resolves
	// to the per-row worktree path (the agent's CWD), not the run
	// folder. The worktree path is deterministic from
	// (prNumber, triggerKey, d.Config.WorktreeDir) so the daemon
	// knows where the agent wrote decision.md before the orchestrator
	// reports back. Translate to the container-visible form so the
	// agent inside a podman/docker sandbox sees the same path the
	// daemon writes from on the host.
	//
	// The production wiring in cmd/review.go passes
	// filepath.Join(repoRoot, ".sandman") as the Daemon's BaseDir,
	// so filepath.Dir(d.BaseDir) is the host repo root; the
	// ".sandman"-suffix guard keeps the translation a no-op for
	// tests (newDaemonForTest passes a tmp dir directly, no
	// .sandman layout).
	agentRunDir := sandbox.ContainerVisiblePath(d.reviewWorktreePath(prNumber, triggerKey), d.repoRoot(), sandboxMode)

	rendered, err := d.renderLaunchPrompt(ctx, launch, pr, agentRunDir)
	if err != nil {
		return batch.Request{}, err
	}
	agentName := ""
	modelName := ""
	if d.Config != nil {
		agentName = d.effectiveAgent()
		modelName = d.effectiveModel()
	}
	if agentName == "" {
		return batch.Request{}, d.recordLaunchFailure(ctx, triggerKey, state, errors.New("review agent is not set; configure review_agent or agent in sandman config"))
	}
	if modelName == "" {
		return batch.Request{}, d.recordLaunchFailure(ctx, triggerKey, state, errors.New("review model is not set; configure review_model or model in sandman config"))
	}

	repoName, err := d.GitHub.RepoName(ctx)
	if err != nil {
		return batch.Request{}, d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("get repo name: %w", err))
	}
	d.logf("repo=%s agent=%s model=%s pr=%d", repoName, agentName, modelName, prNumber)

	if err := writeReviewSnapshot(launch.reviewRunFolder, reviewSnapshot{
		Version: 1, PR: prNumber, Request: triggerKey, Head: pr.HeadRefOid,
		PriorReview: launch.priorReviewExists, Agent: agentName, Model: modelName,
		PromptTemplate: readReviewPromptIdentity(d.PromptTemplatePath()),
	}); err != nil {
		return batch.Request{}, d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("persist review snapshot: %w", err))
	}
	rendered = ReviewSnapshotHeader(pr.HeadRefOid, pr.BaseRefName) + rendered
	return batch.Request{
		Agent:                agentName,
		BaseBranch:           pr.BaseRefName,
		ReviewHeadSHA:        pr.HeadRefOid,
		Model:                modelName,
		Variant:              d.effectiveVariant(),
		VariantSet:           d.VariantSet,
		Mode:                 map[int]batch.IssueMode{0: batch.ModeOverride},
		Sandbox:              sandboxMode,
		Parallel:             d.effectiveParallel(),
		ContainerCapacity:    d.ContainerCapacity,
		ContainerCapacitySet: d.ContainerCapacitySet,
		MaxContainers:        d.MaxContainers,
		MaxContainersSet:     d.MaxContainersSet,
		PromptConfig: prompt.RenderConfig{
			PromptFlag: rendered,
			Branch:     reviewBranch,
		},
		OutputWriter: launch.rs.Broadcaster(),
		Review:       true,
		PRNumber:     prNumber,
		IssueNumber:  0,
		ReviewFocus:  launch.focus,
		RunID:        launch.perRowRunID,
		RunDir:       launch.reviewRunFolder,
		RepoRoot:     d.repoRoot(),
		WorktreeDir:  d.reviewWorktreeBase(),
		// Issue #2367: the daemon has just materialised the rules file
		// (initPromptTemplate above) at d.QualityRulesPath(). The
		// orchestrator copies it into the per-row worktree after the
		// sandbox starts so the relative path the review prompt points at
		// (`.sandman/reviews/quality-rules.md`) resolves inside the
		// agent's CWD.
		QualityRulesFile: d.QualityRulesPath(),
	}, nil
}

func (d *Daemon) runReviewBatch(ctx context.Context, launch reviewLaunch, req batch.Request) error {
	prNumber, triggerKey, state := launch.prNumber, launch.triggerKey, launch.state
	result, err := d.Runner.RunBatch(ctx, req)
	quotaErr, classifyErr := d.classifyQuotaError(err)
	if d.reviewAwaitsUsageLimit() && classifyErr == nil && (resultReachedUsageLimit(result) || quotaErr) {
		d.enterQuotaPause(prNumber, triggerKey, state, resultUsageLimitResetAt(result))
		if err != nil {
			return fmt.Errorf("quota exhausted: %w", err)
		}
		return errors.New("quota exhausted: usage limit reached")
	}
	if classifyErr != nil {
		// The phrases needed to tell a usage limit from any other failure do
		// not load: report the file's error with the ordinary launch failure.
		if err == nil {
			err = classifyErr
		} else {
			err = fmt.Errorf("%w (%w)", err, classifyErr)
		}
	}
	if err != nil {
		if result != nil {
			for _, run := range result.Runs {
				if run.OperationalError != nil {
					err = fmt.Errorf("%w: %w", err, run.OperationalError)
				}
			}
		}
		return d.recordLaunchFailure(ctx, triggerKey, state, fmt.Errorf("run batch: %w", err))
	}

	return nil
}
