package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/daemon"
	"github.com/rafaelromao/sandman/internal/runid"
	"github.com/spf13/cobra"
)

func (r *runInvocation) launchBatch(prepared *preparedRun, req batch.Request) error {
	cmd, deps := r.cmd, r.deps
	sandmanDir, repoRoot, cfg := r.layout.SandmanDir, r.repoRoot, r.cfg
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	staleRemoved, err := daemon.CleanupStaleRunSnapshots(sandmanDir, deps.EventLog)
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: cleanup stale run snapshots: %v\n", err)
	}
	if staleRemoved > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Cleaned %d stale run-owned config snapshots from previous runs\n", staleRemoved)
	}

	sessionRunID, err := r.assignBatchID(&req)
	if err != nil {
		return err
	}

	// Boot the run session: MkdirAll → WriteManifest →
	// ControlSocket.Start → CommandServer.Start, in that fixed
	// order. The daemon.RunSession helper collapses the four
	// steps into a single call so the ordering is structural
	// (issue #1024). A run.started event is only emitted after
	// Prepare returns nil, so the orchestrator can never see a
	// half-bootstrapped run. Close is deferred first so it runs
	// last: the listener stops before the run dir is removed.
	rs := daemon.NewRunSession(sandmanDir, sessionRunID)
	// The comma-ok form matters: a typed-nil interface
	// (`var c IssueCommander = (*concrete)(nil)`) is
	// non-nil but unusable. The `--continue` flag
	// already suppresses the cmd.sock server; per-run
	// CommandServer creation is handled by the orchestrator.
	//
	// Per issue #1917 and #1920 (#1916):
	// manifest.BatchId holds the PUBLIC BatchId (== batch folder
	// basename), so the on-disk batch.json.batchId agrees with
	// run.json.BatchID, the event payload batch_id, and the
	// portal Batch label. For prompt-only batches the public
	// BatchId carries the `prompt` segment so it can never be
	// confused with an issue batch. The per-row RunID is no
	// longer stamped into batch.json; it lives in run.json.RunID
	// and the per-run folder name.
	batchIDForManifest := sessionRunID
	manifestRunKind := string(batchindex.KindIssue)
	if len(req.Issues) == 0 {
		manifestRunKind = string(batchindex.KindPromptOnly)
	}
	manifest := daemon.BatchManifest{Issues: append([]int(nil), req.Issues...), CreatedAt: time.Now(), BatchId: batchIDForManifest, RunKind: manifestRunKind, RunTS: req.RunTS, RunShortID: req.RunShortID}
	if err := rs.Prepare(manifest); err != nil {
		_ = rs.Close()
		// A daemon without a control socket is invisible
		// to the portal and cannot be aborted by the user,
		// so it must not run (issue #1024 acceptance
		// criterion: "logs a fatal error and aborts before
		// emitting any event"). Surface the failure
		// loudly on stderr so operators see it in their
		// CI logs and shell history.
		fmt.Fprintf(cmd.ErrOrStderr(), "fatal: cannot bootstrap run session: %v\n", err)
		return err
	}
	defer rs.Close()

	//lint:ignore SA1019 RunDir remains the compatibility accessor for this caller.
	relRunDir, err := filepath.Rel(repoRoot, rs.RunDir())
	if err != nil {
		return fmt.Errorf("rel run dir: %w", err)
	}
	absRepoRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	req.OutputWriter = rs.Broadcaster()
	req.RunDir = relRunDir
	req.RepoRoot = absRepoRoot

	warnOpencodeVersionMismatch(cmd, r.agentName, r.sandboxMode, repoRoot, cfg)

	if r.compactFlag {
		// The first launch of each row compacts its Task, after the
		// batch has admitted it, so a refused start changes no Task.
		// Only continued issues the operator selected; never rows
		// added as ready continuations or dependencies.
		req.CompactTasks = requestTaskCompaction(cmd, selectedIssues(prepared.continueIssues, prepared.selectedBeforeReady, prepared.batch.ParentChildren))
	}

	return runAndReport(ctx, cmd, deps, req)
}

func (r *runInvocation) assignBatchID(req *batch.Request) (string, error) {
	cmd := r.cmd
	sessionRunID := r.runID
	if len(req.Issues) > 0 {
		ts, shortid, err := runid.NewBatch()
		if err != nil {
			return "", fmt.Errorf("generate batch id: %w", err)
		}
		req.RunTS = ts
		req.RunShortID = shortid
		firstIssueNum := req.Issues[0]
		// sessionRunID is the public BatchId (== batch folder basename):
		// single issue omits +N; multi uses +<additionalCount> (issue #1917).
		// For single-issue this equals the per-row RunID for the first
		// issue; for multi-issue it carries the +<n-1> suffix.
		sessionRunID = batch.BatchIDForIssue(firstIssueNum, len(req.Issues), ts, shortid)
	} else if r.overridePrompt {
		ts, shortid, err := runid.NewBatch()
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to generate unique batch ID: %v; falling back to timestamp-based name\n", err)
		} else {
			req.RunID = r.runID
			req.BatchTS = ts
			req.BatchShortID = shortid
			// Prompt-only batches: per issue #1920 (#1916),
			// the public BatchId, the batch folder basename, and the
			// per-row RunID all carry the same `prompt` segment so the
			// on-disk folder name, batch.json.batchId, run.json.BatchID,
			// event payload batch_id, and the batches index entry id
			// agree. runid.NewBatchID(KindPromptOnly, …) hard-codes the
			// `prompt` literal internally — passing the user-supplied
			// runID as firstSubject (or "" for the no-userid case) is
			// sufficient to mint the canonical public BatchId.
			sessionRunID = runid.NewBatchID(runid.KindPromptOnly, 1, r.runID, ts, shortid)
		}
	}
	return sessionRunID, nil
}

func runAndReport(ctx context.Context, cmd *cobra.Command, deps Dependencies, req batch.Request) error {
	result, err := deps.BatchRunner.RunBatch(ctx, req)
	if result != nil {
		printSummary(cmd, result)
		for _, run := range result.Runs {
			if strings.TrimSpace(run.WorktreePath) != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "worktree: %s\n", run.WorktreePath)
			}
		}
	}
	if err != nil {
		if errors.Is(err, batch.ErrAborted) {
			return &ExitCodedError{Code: 130, Msg: "batch aborted by operator", Err: err}
		}
		return fmt.Errorf("run batch: %w", err)
	}

	return nil
}
