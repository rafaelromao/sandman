package batch

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// Status label calls as the recording client reports them. The tests assert
// on these strings so each transition reads as the table in the issue.
const (
	ensureImplemented    = "ensure sandman:implemented"
	ensureNeedsAttention = "ensure sandman:needs-attention"
)

func addImplemented(issue int) string { return fmt.Sprintf("add #%d sandman:implemented", issue) }
func addNeedsAttention(issue int) string {
	return fmt.Sprintf("add #%d sandman:needs-attention", issue)
}
func removeNeedsAttention(issue int) string {
	return fmt.Sprintf("remove #%d sandman:needs-attention", issue)
}
func removeImplemented(issue int) string {
	return fmt.Sprintf("remove #%d sandman:implemented", issue)
}

type labelCall struct {
	call string
	// ctxErr is the context error the call saw. The runtime must write labels
	// on a context that survives cancellation, or an abort could never clear
	// the label.
	ctxErr error
	// afterTerminal reports whether a terminal event was already logged when
	// the call arrived: labels project the event, they never gate it.
	afterTerminal bool
}

// labelRecordingClient is the documented fake GitHub client plus the optional
// status label capability. It records every call in order and can fail them on
// demand.
type labelRecordingClient struct {
	*fakeGitHubClient
	log *spyEventLog

	mu    sync.Mutex
	calls []labelCall
	// failOn makes every call whose description it contains fail.
	failOn string
}

func (c *labelRecordingClient) record(ctx context.Context, call string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	afterTerminal := false
	if c.log != nil {
		for _, event := range c.log.snapshot() {
			if event.Type == "run.finished" || event.Type == "run.aborted" {
				afterTerminal = true
			}
		}
	}
	c.calls = append(c.calls, labelCall{call: call, ctxErr: ctx.Err(), afterTerminal: afterTerminal})
	if c.failOn != "" && call == c.failOn {
		return fmt.Errorf("simulated label failure: %s", call)
	}
	return nil
}

func (c *labelRecordingClient) AddIssueLabel(ctx context.Context, issue int, name string) error {
	return c.record(ctx, fmt.Sprintf("add #%d %s", issue, name))
}

func (c *labelRecordingClient) RemoveIssueLabel(ctx context.Context, issue int, name string) error {
	return c.record(ctx, fmt.Sprintf("remove #%d %s", issue, name))
}

func (c *labelRecordingClient) EnsureLabel(ctx context.Context, label github.StatusLabel) error {
	return c.record(ctx, "ensure "+label.Name)
}

func (c *labelRecordingClient) callNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.calls))
	for _, call := range c.calls {
		names = append(names, call.call)
	}
	return names
}

var _ github.IssueLabeler = (*labelRecordingClient)(nil)

func statusLabelsOn() *bool {
	on := true
	return &on
}

func statusLabelsConfig(statusLabels *bool) *config.Config {
	return &config.Config{
		Agent:          "test-agent",
		Sandbox:        "worktree",
		WorktreeDir:    ".sandman/worktrees",
		StatusLabels:   statusLabels,
		Git:            config.GitConfig{BaseBranch: "main"},
		AgentProviders: map[string]config.Agent{"test-agent": {Command: "true"}},
	}
}

// newLabelRun builds an orchestrator over a real git repository whose issue 42
// has a merged pull request, so a plain run finishes `success`.
func newLabelRun(t *testing.T, statusLabels *bool) (*Orchestrator, *labelRecordingClient, *spyEventLog) {
	t.Helper()
	dir := testenv.MkdirShort(t, "sm-labels-")
	t.Chdir(dir)
	initGitRepo(t, dir)

	spyLog := &spyEventLog{}
	client := &labelRecordingClient{
		fakeGitHubClient: &fakeGitHubClient{
			issues: map[int]*github.Issue{42: {Number: 42, Title: "Fix bug"}},
			prs:    map[string]*github.PR{"42-fix-bug": mergedPR("42-fix-bug", "")},
		},
		log: spyLog,
	}
	o := NewOrchestrator(client, &noopRenderer{}, &fakeConfigStore{config: statusLabelsConfig(statusLabels)}, spyLog)
	return o, client, spyLog
}

func TestStatusLabels_TerminalSuccessMarksImplementedAndClearsNeedsAttention(t *testing.T) {
	o, client, _ := newLabelRun(t, statusLabelsOn())

	if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}

	got := client.callNames()
	want := []string{ensureImplemented, addImplemented(42), removeNeedsAttention(42)}
	if len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
		t.Fatalf("label calls = %v, want a terminal tail of %v", got, want)
	}
	if slices.Contains(got, removeImplemented(42)) {
		t.Fatalf("Sandman removed %s: it never does", "sandman:implemented")
	}
	terminal := client.calls[len(client.calls)-len(want):]
	for _, call := range terminal {
		if !call.afterTerminal {
			t.Errorf("%q was written before the terminal event: labels must never gate the event", call.call)
		}
		if call.ctxErr != nil {
			t.Errorf("%q saw a cancelled context: %v", call.call, call.ctxErr)
		}
	}
}

func TestStatusLabels_DisabledMakesNoLabelCalls(t *testing.T) {
	off := false
	for name, setting := range map[string]*bool{"unset": nil, "false": &off} {
		t.Run(name, func(t *testing.T) {
			o, client, _ := newLabelRun(t, setting)

			if _, err := o.RunBatch(context.Background(), Request{Issues: []int{42}}); err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if got := client.callNames(); len(got) != 0 {
				t.Fatalf("status_labels %s made label calls: %v", name, got)
			}
		})
	}
}
