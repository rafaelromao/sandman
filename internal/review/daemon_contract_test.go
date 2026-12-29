package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// staleReviewReport has the section order every #3083 report used: no
// Standards, no Spec, no escalation assessment and no skill marker.
const staleReviewReport = `## Summary

Adds filtering.

## Quality check

Manual review.

## Findings

### Important

- **Promoted rows are filtered against the wrong Base branch.**

## Suggested next steps

Separate ready rows before filtering.

## Decision

**CHANGES_REQUESTED**
`

// TestDaemon_IncompatibleReviewPromptRefusesLaunch pins #3124: a customized
// review prompt that would withhold the review contract (acceptance criteria,
// prior-review history and the skill instruction) never reaches a reviewer.
// The launch fails with a diagnostic naming the missing elements and the
// customization is left untouched.
func TestDaemon_IncompatibleReviewPromptRefusesLaunch(t *testing.T) {
	now := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs:      []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{42: {Number: 42, Title: "PR 42", Body: "Closes #7", HeadRefOid: "abc", BaseRefName: "main"}},
	}
	runner := &capturedRequest{}
	d, logs, _ := newDaemonForTest(t, gh, runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "opencode/foo"})
	d.Clock = func() time.Time { return now.Add(-time.Minute) }
	reviewsDir := filepath.Join(d.BaseDir, "reviews")
	if err := os.MkdirAll(reviewsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := []byte("# PR Review\nReview #{{PR_NUMBER}}: {{PR_TITLE}}\n{{PR_BODY}}\nFlag {{PRIOR_REVIEW_EXISTS}}.\nFetch prior comments with gh api.\nWrite {{RUN_DIR}}/decision.md.\n")
	path := filepath.Join(reviewsDir, "review-prompt.md")
	if err := os.WriteFile(path, stale, 0o644); err != nil {
		t.Fatal(err)
	}

	tickAndWait(t, d, context.Background())

	if runner.calls != 0 {
		t.Fatalf("RunBatch calls = %d, want 0 for an incompatible review prompt", runner.calls)
	}
	for _, want := range []string{"incompatible review prompt", "{{ACCEPTANCE_CRITERIA}}", "{{PRIOR_REVIEW_CONTEXT}}", "sandman-code-review", "sandman init"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("launch diagnostic must mention %q, got:\n%s", want, logs.String())
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(stale) {
		t.Fatalf("customized review prompt must stay untouched: %q, %v", got, err)
	}
}

// TestDaemon_RecordsReviewContractWithoutChangingPublication pins #3124: the
// daemon records how a decision matches the report contract, together with
// the reviewer and template identity, and still publishes the reviewer's
// decision exactly as written.
func TestDaemon_RecordsReviewContractWithoutChangingPublication(t *testing.T) {
	const prNumber, commentID = 3083, "c-contract"
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "contract", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: staleReviewReport}
	poster := &fakeCommentPoster{}
	d, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster
	stageReviewWorktree(t, worktreeDir, reviewBranchName(prNumber, commentID))

	tickAndWait(t, d, context.Background())

	if poster.Calls() != 1 || !strings.Contains(poster.body, "**CHANGES_REQUESTED**") || !strings.Contains(poster.body, "<!-- sandman-verdict:changes_requested -->") {
		t.Fatalf("decision must be published unchanged with its verdict; calls=%d body:\n%s", poster.Calls(), poster.body)
	}
	runDir := filepath.Join(dir, "batches", findReviewBatchID(t, dir), "runs", findReviewRunID(t, dir))
	data, err := os.ReadFile(filepath.Join(runDir, reviewContractName))
	if err != nil {
		t.Fatalf("read %s: %v", reviewContractName, err)
	}
	var record reviewContractRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	wantGaps := []string{
		"missing section ## Standards",
		"missing section ## Spec",
		"missing the sandman-code-review marker; the reviewer may not have loaded the skill",
		"missing escalation assessment (`Escalation: Level <0-3>`) in ## Findings",
	}
	if record.PR != prNumber || record.Request != commentID || record.Verdict != "changes_requested" ||
		record.EscalationLevel != -1 || record.PriorReview || !reflect.DeepEqual(record.Gaps, wantGaps) {
		t.Fatalf("review contract record = %+v", record)
	}
	if record.Agent != "opencode" || record.Model != "m" {
		t.Fatalf("reviewer identity = %q/%q, want opencode/m", record.Agent, record.Model)
	}
	if record.PromptTemplate == nil || record.PromptTemplate.Origin != prompt.ReviewPromptDefault || len(record.PromptTemplate.SHA256) != 64 {
		t.Fatalf("prompt template identity = %+v, want the current default", record.PromptTemplate)
	}
}

// TestPriorReviewContextLabelsReviewRounds pins #3124: the authoritative
// history numbers Sandman review reports in order with their verdicts, so a
// reviewer can follow escalation across rounds without reconstructing it.
func TestPriorReviewContextLabelsReviewRounds(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 12, 13, hour, 0, 0, 0, time.UTC) }
	first := reviewpub.Body("## Decision\n\n**CHANGES_REQUESTED**\n", "1@1", "aaa")
	unknown := reviewpub.Body("## Decision\n\nPending.\n", "2@1", "bbb")
	second := reviewpub.Body("## Decision\n\n**APPROVED**\n", "3@1", "ccc")
	exists, history, err := PriorReviewContext(context.Background(), []github.PRComment{
		{Body: second, AuthorLogin: "maintainer", CreatedAt: at(5)},
		{Body: "/sandman review", AuthorLogin: "maintainer", CreatedAt: at(1)},
		{Body: first, AuthorLogin: "maintainer", CreatedAt: at(2)},
		{Body: "Round 7: one admission instead of three classifiers", AuthorLogin: "maintainer", CreatedAt: at(3)},
		{Body: unknown, AuthorLogin: "maintainer", CreatedAt: at(4)},
	}, nil, nil, fakePermissions{"maintainer": "maintain"})
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("prior review must exist")
	}
	var labels []string
	for _, line := range strings.Split(history, "\n") {
		if strings.HasPrefix(line, "### ") {
			labels = append(labels, line)
		}
	}
	want := []string{
		"### Sandman review report 1: CHANGES_REQUESTED (2026-12-13T02:00:00Z)",
		"### Comment (2026-12-13T03:00:00Z)",
		"### Sandman review report 2: verdict unknown (2026-12-13T04:00:00Z)",
		"### Sandman review report 3: APPROVED (2026-12-13T05:00:00Z)",
	}
	if !reflect.DeepEqual(labels, want) {
		t.Fatalf("history labels = %q, want %q", labels, want)
	}
}

// Only authors with write access reach the reviewer (ADR-0074). The rest are
// counted, each distinct author is looked up once, and a failed lookup yields
// no history.
func TestPriorReviewContextDropsAuthorsWithoutWriteAccess(t *testing.T) {
	permissions := &countingPermissions{fakePermissions: fakePermissions{
		"admin": "admin", "keeper": "maintain", "writer": "write", "corp_writer": "write",
		"triager": "triage", "reader": "read", "nobody": "none",
	}}
	var comments []github.PRComment
	for i, login := range []string{"admin", "keeper", "writer", "Writer", "corp_writer", "triager", "reader", "reader", "nobody", "lint[bot]", ""} {
		comments = append(comments, github.PRComment{
			Body: "from <" + login + ">", AuthorLogin: login, CreatedAt: time.Date(2026, 12, 13, i, 0, 0, 0, time.UTC),
		})
	}
	exists, history, err := PriorReviewContext(context.Background(), comments, nil,
		[]github.PRReviewComment{{Path: "a.go", Body: "from <reader>", AuthorLogin: "reader"}}, permissions)
	if err != nil || !exists {
		t.Fatalf("exists = %t, err = %v", exists, err)
	}
	for _, login := range []string{"admin", "keeper", "writer", "Writer", "corp_writer"} {
		if !strings.Contains(history, "from <"+login+">") {
			t.Errorf("entry from %q is missing:\n%s", login, history)
		}
	}
	for _, login := range []string{"triager", "reader", "nobody", "lint[bot]", ""} {
		if strings.Contains(history, "from <"+login+">") {
			t.Errorf("entry from %q reached the reviewer:\n%s", login, history)
		}
	}
	if !strings.HasSuffix(history, "\n\n---\n\n7 entries from authors without write access were ignored.") {
		t.Errorf("history does not end with the ignored count:\n%s", history)
	}
	if len(permissions.calls) != 7 {
		t.Errorf("permission lookups = %v, want one per distinct author", permissions.calls)
	}

	one := []github.PRComment{{Body: "outsider", AuthorLogin: "reader"}}
	exists, history, err = PriorReviewContext(context.Background(), one, nil, nil, permissions)
	if err != nil || exists || history != "1 entry from an author without write access was ignored." {
		t.Errorf("only ignored entries: exists = %t, history = %q, err = %v", exists, history, err)
	}

	unknown := append(comments, github.PRComment{Body: "x", AuthorLogin: "unlisted"})
	for name, reader := range map[string]github.CollaboratorPermissionReader{
		"failed lookup": permissions, "no permission": fakePermissions{"admin": ""}, "unsupported client": nil,
	} {
		exists, history, err := PriorReviewContext(context.Background(), unknown, nil, nil, reader)
		if !errors.Is(err, errPriorReviewAuthorLookup) || exists || history != "" {
			t.Errorf("%s: exists = %t, history = %q, err = %v; want a refusal", name, exists, history, err)
		}
	}
}

type countingPermissions struct {
	fakePermissions
	calls []string
}

func (p *countingPermissions) CollaboratorPermission(ctx context.Context, login string) (string, error) {
	p.calls = append(p.calls, login)
	return p.fakePermissions.CollaboratorPermission(ctx, login)
}
