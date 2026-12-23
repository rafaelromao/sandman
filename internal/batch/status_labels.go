package batch

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
)

// statusLabelTimeout bounds one label write. A write is a best-effort
// projection of a transition that already happened: it runs synchronously, so
// the bound keeps a slow GitHub from stalling the Run, and a failure or timeout
// never fails it.
const statusLabelTimeout = 15 * time.Second

// statusLabelWriter projects Run transitions onto the two informational
// GitHub status labels. It is the only writer of those labels.
//
// It holds no state and reads nothing back: labels are never evidence, so
// selection, gates and the satisfied predicate ignore them. Every write is
// best-effort and idempotent: a failure goes to the error log only and is
// never retried, and the next transition corrects the label.
//
// A nil writer is the disabled state (status_labels off, or a GitHub client
// without the IssueLabeler capability); every method is a no-op on it.
type statusLabelWriter struct {
	labeler  github.IssueLabeler
	errorLog io.Writer
}

// newStatusLabelWriter returns nil unless status_labels is on and the client
// can write labels.
func newStatusLabelWriter(cfg *config.Config, client github.Client, errorLog io.Writer) *statusLabelWriter {
	if !cfg.EffectiveStatusLabels() || client == nil {
		return nil
	}
	labeler, ok := client.(github.IssueLabeler)
	if !ok {
		return nil
	}
	return &statusLabelWriter{labeler: labeler, errorLog: errorLog}
}

// statusLabels builds the writer for this session from the batch config and
// GitHub client the session already holds.
func (s *runSession) statusLabels() *statusLabelWriter {
	return newStatusLabelWriter(s.cfg, s.deps.github.client, s.deps.errorLog)
}

// issueStatusLabels is the session's writer for issue-driven Runs only:
// prompt-only Runs, review rows and the review daemon get the disabled writer.
func (s *runSession) issueStatusLabels() *statusLabelWriter {
	if !s.isIssueDriven() {
		return nil
	}
	return s.statusLabels()
}

// issueStatusLabels is the executor's writer for an issue-driven row, built
// from the same config and client as the session's.
func (e *runExecutor) issueStatusLabels(row RowSpec) *statusLabelWriter {
	if row.IssueNumber <= 0 || row.Review {
		return nil
	}
	return e.statusLabels()
}

// waitWasHold reports whether the Run's current wait, as the event log shows
// it, is an AFK-continuity hold. It is read before the next event is logged,
// never from a mutable field: labels follow events. A hold that has resolved
// into the capacity queue is still that wait: the queue event leaves the hold's
// await as the Run's last wait. An unreadable log reads as no hold, so a failed
// read can only leave a label stale until the next transition.
func waitWasHold(log events.EventLog, runID string) bool {
	if log == nil {
		return false
	}
	states, err := events.ReadRunStates(log)
	if err != nil {
		return false
	}
	state, ok := states[runID]
	if !ok || !(state.IsAwaiting() || state.IsCapacityQueued()) || state.AwaitEvent == nil {
		return false
	}
	return continuityHoldPayload(state.AwaitEvent.Payload)
}

// statusLabels builds the writer for orchestrator-level transitions that have
// no session yet, from the batch config and GitHub client the executor holds.
func (e *runExecutor) statusLabels() *statusLabelWriter {
	return newStatusLabelWriter(e.bc.Cfg, e.deps.github.client, e.deps.errorLog)
}

// implemented marks the work item Implemented and clears needs-attention.
func (w *statusLabelWriter) implemented(ctx context.Context, issue int) {
	w.add(ctx, issue, github.ImplementedLabel)
	w.remove(ctx, issue, github.NeedsAttentionLabel)
}

// needsAttention marks the work item as waiting on a human.
func (w *statusLabelWriter) needsAttention(ctx context.Context, issue int) {
	w.add(ctx, issue, github.NeedsAttentionLabel)
}

// clearAttention removes needs-attention. Removal never ensures the label: a
// repository that never needed it has nothing to clear.
func (w *statusLabelWriter) clearAttention(ctx context.Context, issue int) {
	w.remove(ctx, issue, github.NeedsAttentionLabel)
}

// holdTransition projects entering or leaving an AFK-continuity hold
// (RESUME_STALLED or a continuity hold) onto needs-attention. Only a change of
// hold state writes: a Run that stays held, or moves between ordinary waits,
// makes no call, and a hold that recovers is cleared once.
func (w *statusLabelWriter) holdTransition(ctx context.Context, issue int, wasHold, nowHold bool) {
	switch {
	case nowHold && !wasHold:
		w.needsAttention(ctx, issue)
	case wasHold && !nowHold:
		w.clearAttention(ctx, issue)
	}
}

// add ensures the label exists and adds it. A failed ensure skips the add: the
// API would otherwise create the label with a default colour and no
// description.
func (w *statusLabelWriter) add(ctx context.Context, issue int, label github.StatusLabel) {
	w.write(ctx, "ensure label "+label.Name, func(ctx context.Context) error {
		return w.labeler.EnsureLabel(ctx, label)
	}, func() {
		w.write(ctx, fmt.Sprintf("add label %s to #%d", label.Name, issue), func(ctx context.Context) error {
			return w.labeler.AddIssueLabel(ctx, issue, label.Name)
		}, nil)
	})
}

func (w *statusLabelWriter) remove(ctx context.Context, issue int, label github.StatusLabel) {
	w.write(ctx, fmt.Sprintf("remove label %s from #%d", label.Name, issue), func(ctx context.Context) error {
		return w.labeler.RemoveIssueLabel(ctx, issue, label.Name)
	}, nil)
}

// write runs one label call on a context that outlives the caller's. An abort
// is applied under a cancelled context, and the write that clears the label
// must still land. A failure is logged and never returned; onSuccess runs only
// when the call succeeded.
func (w *statusLabelWriter) write(ctx context.Context, what string, call func(context.Context) error, onSuccess func()) {
	if w == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusLabelTimeout)
	defer cancel()
	if err := call(writeCtx); err != nil {
		if w.errorLog != nil {
			fmt.Fprintf(w.errorLog, "warning: status label: %s: %v\n", what, err)
		}
		return
	}
	if onSuccess != nil {
		onSuccess()
	}
}

// projectTerminalLabels writes the label for the normalized terminal status of
// an issue-driven Run. Prompt-only Runs, review rows and the review daemon
// have no implemented work item to mark.
func (s *runSession) projectTerminalLabels(ctx context.Context, terminalStatus string) {
	w := s.issueStatusLabels()
	if w == nil {
		return
	}
	switch status := events.RunStatusFromPayload(terminalStatus); {
	case status.IsSuccess():
		w.implemented(ctx, s.issueNumber)
	case status.IsFailure():
		w.needsAttention(ctx, s.issueNumber)
	}
}
