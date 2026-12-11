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

// statusLabelTimeout bounds one label write. Label writes are a best-effort
// projection of a transition that already happened, so they must never hold
// the Run up.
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
	return newStatusLabelWriter(s.cfg, s.deps.githubClient, s.deps.errorLog)
}

// statusLabels builds the writer for orchestrator-level transitions that have
// no session yet, from the batch config and GitHub client the executor holds.
func (e *runExecutor) statusLabels() *statusLabelWriter {
	return newStatusLabelWriter(e.bc.Cfg, e.deps.githubClient, e.deps.errorLog)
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
	if !s.isIssueDriven() {
		return
	}
	w := s.statusLabels()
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
