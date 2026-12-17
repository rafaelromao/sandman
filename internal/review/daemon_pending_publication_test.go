package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
)

type outboxObservingPoster struct {
	base  *fakeCommentPoster
	check func() error
}

func (p *outboxObservingPoster) PostComment(ctx context.Context, prNumber int, body string) error {
	if err := p.check(); err != nil {
		return err
	}
	return p.base.PostComment(ctx, prNumber, body)
}

type remoteAcceptThenErrorPoster struct {
	gh    *fakeGH
	pr    int
	body  string
	calls int
}

type remoteAcceptingReviewPoster struct {
	gh        *fakeGH
	pr        int
	createdAt time.Time
	cancel    context.CancelFunc

	mu    sync.Mutex
	calls int
}

func (p *remoteAcceptingReviewPoster) PostComment(_ context.Context, prNumber int, body string) error {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	cancel := p.cancel
	p.mu.Unlock()
	if first {
		p.gh.mu.Lock()
		p.gh.comments[prNumber] = append(p.gh.comments[prNumber], github.PRComment{
			ID:          "published",
			AuthorLogin: "sandman",
			Body:        body,
			CreatedAt:   p.createdAt,
			UpdatedAt:   p.createdAt,
		})
		p.gh.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return context.Canceled
	}
	return nil
}

func (p *remoteAcceptingReviewPoster) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *remoteAcceptThenErrorPoster) PostComment(context.Context, int, string) error {
	p.calls++
	if p.calls == 1 {
		p.gh.mu.Lock()
		p.gh.comments[p.pr] = append(p.gh.comments[p.pr], github.PRComment{ID: "accepted", Body: p.body, AuthorLogin: "sandman"})
		p.gh.mu.Unlock()
		return errors.New("remote response lost")
	}
	return nil
}

func TestDaemon_PostFailure_RehydratesDurableDecisionAfterCleanup(t *testing.T) {
	const (
		prNumber  = 2471
		commentID = "c-durable-post"
		body      = "## Decision\n**APPROVED**\nexact body\n"
	)

	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "durable review", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	sustained := errors.New("publication unavailable")
	poster := &fakeCommentPoster{errs: []error{sustained, sustained, sustained, sustained, sustained, nil}}
	d, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster
	branch := reviewBranchName(prNumber, commentID)
	stageReviewWorktree(t, worktreeDir, branch)

	tickAndWait(t, d, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("first tick RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != PostStepMaxAttempts {
		t.Fatalf("first tick PostComment calls = %d, want %d", poster.Calls(), PostStepMaxAttempts)
	}
	if gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatalf("post failure with a durable decision should clean up worktree %s", branch)
	}
	if gitBranchExists(t, branch) {
		t.Fatalf("post failure with a durable decision should delete branch %s", branch)
	}

	batchID := findReviewBatchID(t, dir)
	runID := findReviewRunID(t, dir)
	runDecisionPath := filepath.Join(dir, "batches", batchID, "runs", runID, "decision.md")
	gotBody, err := os.ReadFile(runDecisionPath)
	if err != nil {
		t.Fatalf("read durable decision: %v", err)
	}
	if string(gotBody) != body {
		t.Fatalf("durable decision body = %q, want %q", string(gotBody), body)
	}
	entry, ok := d.peekPendingPost(prNumber, commentID)
	if !ok {
		t.Fatal("pending publication entry missing after retry exhaustion")
	}
	if entry.runDir != filepath.Dir(runDecisionPath) {
		t.Fatalf("pending decision source = %q, want durable run folder %q", entry.runDir, filepath.Dir(runDecisionPath))
	}
	markerBytes, err := os.ReadFile(filepath.Join(filepath.Dir(runDecisionPath), pendingPublicationMarkerName))
	if err != nil {
		t.Fatalf("read pending publication outbox: %v", err)
	}
	var marker pendingPublicationMarker
	if err := json.Unmarshal(markerBytes, &marker); err != nil {
		t.Fatalf("decode pending publication outbox: %v", err)
	}
	if marker.Body != publicationBody(RedactBody(body), marker.CommentID, "head") {
		t.Fatalf("pending outbox body = %q, want %q", marker.Body, publicationBody(RedactBody(body), marker.CommentID, "head"))
	}

	eventsBefore, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read events before recovery: %v", err)
	}
	tickAndWait(t, d, context.Background())
	eventsAfter, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read events after recovery: %v", err)
	}

	if runner.Calls() != 1 {
		t.Fatalf("recovery tick RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != PostStepMaxAttempts+1 {
		t.Fatalf("recovery tick PostComment calls = %d, want %d", poster.Calls(), PostStepMaxAttempts+1)
	}
	_, postedBody := poster.Captured()
	wantBody := publicationBody(RedactBody(body), reviewTriggerKey(gh.comments[prNumber][0]), "head")
	if postedBody != wantBody {
		t.Fatalf("recovered body = %q, want %q", postedBody, wantBody)
	}
	if !d.IsTerminalSeen(prNumber, commentID) {
		t.Fatal("recovered publication should mark the review trigger successful")
	}
	if _, ok := d.peekPendingPost(prNumber, commentID); ok {
		t.Fatal("pending publication entry should be removed after recovery")
	}
	if string(eventsAfter) != string(eventsBefore) {
		t.Fatalf("publication recovery changed events.jsonl: before=%q after=%q", string(eventsBefore), string(eventsAfter))
	}
}

func TestDaemon_PublicationOutboxPersistsExactRedactedBodyBeforePost(t *testing.T) {
	const (
		prNumber  = 2480
		commentID = "c-outbox-body"
		rawBody   = "## Decision\n/sandman review stays redacted\n"
	)
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "outbox body", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: rawBody}
	poster := &fakeCommentPoster{}
	d, dir, _ := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = &outboxObservingPoster{base: poster, check: func() error {
		matches, err := filepath.Glob(filepath.Join(dir, "batches", "*", "runs", "*", pendingPublicationMarkerName))
		if err != nil {
			return err
		}
		if len(matches) != 1 {
			return fmt.Errorf("outbox matches = %d, want 1", len(matches))
		}
		data, err := os.ReadFile(matches[0])
		if err != nil {
			return err
		}
		var marker pendingPublicationMarker
		if err := json.Unmarshal(data, &marker); err != nil {
			return err
		}
		want := publicationBody(RedactBody(rawBody), marker.CommentID, "head")
		if marker.Body != want {
			return fmt.Errorf("outbox body = %q, want %q", marker.Body, want)
		}
		return nil
	}}
	tickAndWait(t, d, context.Background())
	if poster.Calls() != 1 {
		t.Fatalf("PostComment calls = %d, want 1", poster.Calls())
	}
	_, postedBody := poster.Captured()
	wantBody := publicationBody(RedactBody(rawBody), reviewTriggerKey(gh.comments[prNumber][0]), "head")
	if postedBody != wantBody {
		t.Fatalf("posted body = %q, want %q", postedBody, wantBody)
	}
}

func TestDaemon_AmbiguousPostResultUsesRemoteMatchBeforeRetry(t *testing.T) {
	const (
		prNumber  = 2486
		commentID = "c-ambiguous-post"
		body      = "## Decision\n**APPROVED**\nambiguous post\n"
	)
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "ambiguous post", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &remoteAcceptThenErrorPoster{gh: gh, pr: prNumber, body: publicationBody(RedactBody(body), reviewTriggerKey(gh.comments[prNumber][0]), "head")}
	d, _, _ := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster

	tickAndWait(t, d, context.Background())

	if poster.calls != 1 {
		t.Fatalf("PostComment calls = %d, want 1 after remote exact match", poster.calls)
	}
	if !d.IsTerminalSeen(prNumber, reviewTriggerKey(gh.comments[prNumber][0])) {
		t.Fatal("ambiguous remote success should terminalize the trigger")
	}
}

func TestDaemon_InitialPublicationPostsWhenPriorCommentHasSameBody(t *testing.T) {
	const (
		prNumber  = 2487
		commentID = "c-prior-identical-body"
		body      = "## Decision\n**APPROVED**\nunchanged decision\n"
	)
	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {
			{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"},
			{ID: "prior-publication", Body: body},
		}},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "prior identical body", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d, _, _ := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster

	tickAndWait(t, d, context.Background())

	if poster.Calls() != 1 {
		t.Fatalf("initial publication PostComment calls = %d, want 1 despite prior identical body", poster.Calls())
	}
}

func TestDaemon_PublicationOutboxFailurePreservesWorktreeWithoutPosting(t *testing.T) {
	const (
		prNumber  = 2481
		commentID = "c-outbox-failure"
	)
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "outbox failure", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: "decision"}
	poster := &fakeCommentPoster{}
	d, _, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster
	d.persistPublication = func(string, pendingPublicationMarker) error {
		return errors.New("outbox unavailable")
	}
	branch := reviewBranchName(prNumber, commentID)
	stageReviewWorktree(t, worktreeDir, branch)

	tickAndWait(t, d, context.Background())

	if poster.Calls() != 0 {
		t.Fatalf("PostComment calls = %d, want 0 when outbox persistence fails", poster.Calls())
	}
	if !gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatal("outbox persistence failure must preserve the review worktree")
	}
	if _, ok := d.peekPendingPost(prNumber, reviewTriggerKey(gh.comments[prNumber][0])); !ok {
		t.Fatal("outbox persistence failure must retain a pending publication")
	}
	tickAndWait(t, d, context.Background())
	if poster.Calls() != 0 {
		t.Fatalf("PostComment calls after repeated outbox failure = %d, want 0", poster.Calls())
	}
}

func TestDaemon_RehydrateExactOutboxMatchAcknowledgesWithoutDuplicatePost(t *testing.T) {
	const (
		prNumber  = 2482
		commentID = "c-outbox-match"
		body      = "## Decision\n**APPROVED**\npersisted body\n"
	)
	trigger := github.PRComment{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}
	boundBody := publicationBody(body, reviewTriggerKey(trigger), "head")
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {trigger, {ID: "published", Body: boundBody, AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "outbox match", Body: "body"}},
	}
	runner := &capturedRequest{}
	poster := &fakeCommentPoster{}
	d, dir, _ := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	batchID := "outbox-match-batch"
	seedPriorReviewEntry(t, dir, batchID, prNumber, commentID, "pending")
	writeDecisionForTest(t, dir, batchID, prNumber, commentID, "mutated decision body")
	runID := deriveReviewRowID(batchID, prNumber)
	runDir := filepath.Join(dir, "batches", batchID, "runs", runID)
	if err := writePendingPublicationMarker(runDir, pendingPublicationMarker{
		Version:   1,
		PR:        prNumber,
		CommentID: reviewTriggerKey(trigger),
		Body:      boundBody,
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("write outbox: %v", err)
	}
	d.CommentPoster = poster

	tickAndWait(t, d, context.Background())

	if runner.Calls() != 0 {
		t.Fatalf("recovery RunBatch calls = %d, want 0", runner.Calls())
	}
	if poster.Calls() != 0 {
		t.Fatalf("duplicate PostComment calls = %d, want 0", poster.Calls())
	}
	if !d.IsTerminalSeen(prNumber, reviewTriggerKey(trigger)) {
		t.Fatal("exact remote match should acknowledge the trigger")
	}
	if _, err := os.Stat(filepath.Join(runDir, pendingPublicationMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("outbox removal err = %v, want file removed", err)
	}
}

func TestDaemon_RemoteSuccessWithAcknowledgementFailureRecoversBeforeResponseSuppression(t *testing.T) {
	const (
		prNumber  = 2483
		commentID = "c-ack-failure"
		body      = "## Summary\nThe review is complete.\n\n## Decision\n**APPROVED**\nack failure\n"
	)
	createdAt := mustParseTime(t, "2026-08-01T12:00:00Z")
	trigger := github.PRComment{
		ID:          commentID,
		AuthorLogin: "sandman",
		Body:        "/sandman review",
		CreatedAt:   createdAt,
		UpdatedAt:   createdAt,
	}
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {trigger}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "ack failure", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &remoteAcceptingReviewPoster{gh: gh, pr: prNumber, createdAt: createdAt.Add(time.Minute)}
	cfg := newReviewLaunchTestConfig()
	d1, firstLog, dir := newDaemonForTest(t, gh, runner, cfg)
	d1.Config.WorktreeDir = filepath.Join(dir, ".sandman", "worktrees")
	d1.CommentPoster = poster
	previousSave := reviewStateSave
	reviewStateSave = func(*ReviewStateStore) error { return errors.New("acknowledgement unavailable") }

	firstCtx, firstCancel := context.WithCancel(context.Background())
	poster.cancel = firstCancel
	firstTrigger := make(chan struct{}, 1)
	d1.Trigger = firstTrigger
	firstDone := make(chan error, 1)
	go func() { firstDone <- d1.Run(firstCtx) }()
	firstTrigger <- struct{}{}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first daemon Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		firstCancel()
		t.Fatalf("first daemon Run did not finish after remote acceptance (posts=%d, runs=%d, log=%q)", poster.Calls(), runner.Calls(), firstLog.String())
	}
	if poster.Calls() != 1 {
		t.Fatalf("initial PostComment calls = %d, want 1", poster.Calls())
	}
	batchID := findReviewBatchID(t, dir)
	runID := findReviewRunID(t, dir)
	markerPath := filepath.Join(dir, "batches", batchID, "runs", runID, pendingPublicationMarkerName)
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("pending outbox stat: %v", err)
	}
	reviewStateSave = previousSave
	t.Cleanup(func() { reviewStateSave = previousSave })

	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	secondTrigger := make(chan struct{}, 1)
	d2.Trigger = secondTrigger
	secondCtx, secondCancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() { secondDone <- d2.Run(secondCtx) }()
	secondTrigger <- struct{}{}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !d2.IsTerminalSeen(prNumber, reviewTriggerKey(trigger)) {
		time.Sleep(10 * time.Millisecond)
	}
	secondCancel()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("recovery daemon Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recovery daemon Run did not finish after cancellation")
	}

	if runner.Calls() != 1 {
		t.Fatalf("recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("recovery duplicate PostComment calls = %d, want 1 total", poster.Calls())
	}
	if !d2.IsTerminalSeen(prNumber, reviewTriggerKey(trigger)) {
		t.Fatal("recovery should acknowledge the already-published body")
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("pending outbox stat after recovery = %v, want removed", err)
	}
	state, err := batchindex.ReadReviewState(filepath.Dir(markerPath))
	if err != nil {
		t.Fatalf("read recovered review state: %v", err)
	}
	if len(state.SeenComments) != 1 || state.SeenComments[0].CommentID != reviewTriggerKey(trigger) || state.SeenComments[0].Status != "success" {
		t.Fatalf("recovered review state = %+v, want successful immutable trigger acknowledgement", state.SeenComments)
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if gh.authenticatedCalls != 2 {
		t.Fatalf("AuthenticatedLogin calls = %d, want one per daemon Run", gh.authenticatedCalls)
	}
	if len(gh.comments[prNumber]) != 2 {
		t.Fatalf("remote comments = %d, want trigger plus one publication", len(gh.comments[prNumber]))
	}
	if gh.comments[prNumber][1].Body != publicationBody(RedactBody(body), reviewTriggerKey(trigger), "head") {
		t.Fatalf("remote publication body = %q, want immutable trigger publication", gh.comments[prNumber][1].Body)
	}
}

func TestDaemon_PendingPublicationDoesNotConsumeCapacityForAnotherPR(t *testing.T) {
	const (
		pendingPR    = 2484
		pendingID    = "c-pending-capacity"
		launchPR     = 2485
		launchID     = "c-launch-capacity"
		pendingBody  = "pending publication body"
		launchedBody = "launched publication body"
	)
	pendingTrigger := github.PRComment{ID: pendingID, Body: "/sandman review", AuthorLogin: "sandman"}
	launchTrigger := github.PRComment{ID: launchID, Body: "/sandman review", AuthorLogin: "sandman"}
	gh := &fakeGH{
		prs: []github.PR{{Number: pendingPR, State: "open"}, {Number: launchPR, State: "open"}},
		comments: map[int][]github.PRComment{
			pendingPR: {pendingTrigger},
			launchPR:  {launchTrigger},
		},
		prFetch: map[int]*github.PR{
			pendingPR: {Number: pendingPR, Title: "pending capacity", Body: "body"},
			launchPR:  {Number: launchPR, Title: "launch capacity", Body: "body"},
		},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: launchedBody}
	poster := &fakeCommentPoster{}
	d, dir, _ := newReviewLaunchTestDaemon(t, gh, runner, &config.Config{
		DefaultReviewAgent:    "opencode",
		DefaultReviewModel:    "m",
		DefaultReviewParallel: 1,
	})
	d.CommentPoster = poster
	batchID := "pending-capacity-batch"
	seedPriorReviewEntry(t, dir, batchID, pendingPR, pendingID, "pending")
	runID := deriveReviewRowID(batchID, pendingPR)
	runDir := filepath.Join(dir, "batches", batchID, "runs", runID)
	if err := writePendingPublicationMarker(runDir, pendingPublicationMarker{
		Version:   1,
		PR:        pendingPR,
		CommentID: reviewTriggerKey(pendingTrigger),
		Body:      publicationBody(pendingBody, reviewTriggerKey(pendingTrigger), "head"),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("write pending outbox: %v", err)
	}
	if err := d.InvalidatePendingPosts(); err != nil {
		t.Fatalf("rehydrate pending outbox: %v", err)
	}

	tickAndWait(t, d, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("RunBatch calls = %d, want only the other PR to launch", runner.Calls())
	}
	if poster.Calls() != 2 {
		t.Fatalf("PostComment calls = %d, want pending recovery plus other PR publication", poster.Calls())
	}
	if d.IsSlotHeld(pendingPR) {
		t.Fatal("pending publication must not hold a review slot")
	}
}

func TestDaemon_CancelAfterDurableDecision_RehydratesSameProcess(t *testing.T) {
	const (
		prNumber  = 2475
		commentID = "c-cancel-after-persist"
		body      = "## Decision\n**APPROVED**\ncancelled publication\n"
	)
	updatedAt := mustParseTime(t, "2026-07-06T13:00:05Z")
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", CreatedAt: updatedAt, UpdatedAt: updatedAt, AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "cancelled publication", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster
	triggerKey := reviewTriggerKey(gh.comments[prNumber][0])
	branch := reviewBranchName(prNumber, triggerKey)
	stageReviewWorktree(t, worktreeDir, branch)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.persistDecision = func(path string, decision []byte) error {
		err := atomicfs.WriteAtomic(path, decision, 0644)
		cancel()
		return err
	}

	tickAndWait(t, d, ctx)

	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read pending review state: %v", err)
	}
	var state batchindex.ReviewState
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		t.Fatalf("unmarshal pending review state: %v", err)
	}
	foundPending := false
	for _, seen := range state.SeenComments {
		if seen.CommentID == triggerKey && seen.Status == "pending" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Fatalf("review-state.json missing pending status for %s: %s", triggerKey, stateBytes)
	}

	batchID := findReviewBatchID(t, dir)
	runID := findReviewRunID(t, dir)
	runDecisionPath := filepath.Join(dir, "batches", batchID, "runs", runID, "decision.md")
	if got, err := os.ReadFile(runDecisionPath); err != nil || string(got) != body {
		t.Fatalf("durable decision = %q, err=%v; want %q", got, err, body)
	}
	entry, ok := d.peekPendingPost(prNumber, triggerKey)
	if !ok {
		t.Fatalf("pending publication entry missing for %s", triggerKey)
	}
	if entry.runDir != filepath.Dir(runDecisionPath) {
		t.Fatalf("pending source = %q, want %q", entry.runDir, filepath.Dir(runDecisionPath))
	}
	if poster.Calls() != 0 {
		t.Fatalf("cancelled publication should not post, got %d calls", poster.Calls())
	}

	tickAndWait(t, d, context.Background())
	if runner.Calls() != 1 {
		t.Fatalf("same-process recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("same-process recovery PostComment calls = %d, want 1", poster.Calls())
	}
	if !d.IsTerminalSeen(prNumber, triggerKey) {
		t.Fatal("same-process recovery should mark the trigger successful")
	}
}

func TestDaemon_CancelAfterDurableDecision_RehydratesAfterRestart(t *testing.T) {
	const (
		prNumber  = 2476
		commentID = "c-cancel-restart"
		body      = "## Decision\n**CHANGES_REQUESTED**\nrestart cancellation\n"
	)
	updatedAt := mustParseTime(t, "2026-07-06T13:00:06Z")
	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {
			{ID: commentID, Body: "/sandman review", CreatedAt: updatedAt, UpdatedAt: updatedAt, AuthorLogin: "sandman"},
			{ID: "prior-publication", Body: body},
		}},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "restart cancellation", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d1, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d1.CommentPoster = poster
	triggerKey := reviewTriggerKey(gh.comments[prNumber][0])
	stageReviewWorktree(t, worktreeDir, reviewBranchName(prNumber, triggerKey))

	ctx, cancel := context.WithCancel(context.Background())
	d1.persistDecision = func(path string, decision []byte) error {
		err := atomicfs.WriteAtomic(path, decision, 0644)
		cancel()
		return err
	}
	tickAndWait(t, d1, ctx)
	cancel()

	if runner.Calls() != 1 {
		t.Fatalf("initial RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 0 {
		t.Fatalf("cancelled publication should not post, got %d calls", poster.Calls())
	}

	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d2.launchBackoff = func(int) time.Duration { return 0 }
	if entry, ok := d2.peekPendingPost(prNumber, triggerKey); !ok {
		t.Fatalf("restart should rehydrate trigger %s", triggerKey)
	} else if !strings.HasSuffix(entry.runDir, filepath.Join("runs", findReviewRunID(t, dir))) {
		t.Fatalf("restart recovery source = %q, want durable run folder", entry.runDir)
	}

	tickAndWait(t, d2, context.Background())
	if runner.Calls() != 1 {
		t.Fatalf("restart recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("restart recovery PostComment calls = %d, want 1", poster.Calls())
	}
	if !d2.IsTerminalSeen(prNumber, triggerKey) {
		t.Fatal("restart recovery should mark the trigger successful")
	}
}

func TestDaemon_CancelAfterDecisionPersistenceFailure_PreservesWorktree(t *testing.T) {
	const (
		prNumber  = 2477
		commentID = "c-cancel-worktree-fallback"
		body      = "## Decision\n**APPROVED**\nworktree fallback\n"
	)
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "worktree fallback", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d1, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d1.CommentPoster = poster
	triggerKey := reviewTriggerKey(gh.comments[prNumber][0])
	branch := reviewBranchName(prNumber, triggerKey)
	stageReviewWorktree(t, worktreeDir, branch)

	ctx, cancel := context.WithCancel(context.Background())
	d1.persistDecision = func(string, []byte) error {
		cancel()
		return errors.New("run folder unavailable")
	}
	tickAndWait(t, d1, ctx)

	if !gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatal("cancelled publication must preserve the worktree fallback")
	}
	if !gitBranchExists(t, branch) {
		t.Fatal("cancelled publication must preserve the review branch fallback")
	}
	if entry, ok := d1.peekPendingPost(prNumber, triggerKey); !ok {
		t.Fatalf("pending fallback entry missing for %s", triggerKey)
	} else if entry.runDir != filepath.Join(worktreeDir, branch) {
		t.Fatalf("fallback source = %q, want %q", entry.runDir, filepath.Join(worktreeDir, branch))
	}

	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d2.launchBackoff = func(int) time.Duration { return 0 }
	tickAndWait(t, d2, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("fallback recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("fallback recovery PostComment calls = %d, want 1", poster.Calls())
	}
}

func TestDaemon_PendingStateWriteFailure_RehydratesAfterRestart(t *testing.T) {
	const (
		prNumber  = 2478
		commentID = "c-pending-state-write-failure"
		body      = "## Decision\n**APPROVED**\nmarker recovery\n"
	)
	updatedAt := mustParseTime(t, "2026-07-06T13:00:07Z")
	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", CreatedAt: updatedAt, UpdatedAt: updatedAt, AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "state write failure", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d1, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d1.CommentPoster = poster
	triggerKey := reviewTriggerKey(gh.comments[prNumber][0])
	branch := reviewBranchName(prNumber, triggerKey)
	stageReviewWorktree(t, worktreeDir, branch)

	previousSave := reviewStateSave
	reviewStateSave = func(*ReviewStateStore) error { return errors.New("review state unavailable") }
	t.Cleanup(func() { reviewStateSave = previousSave })
	ctx, cancel := context.WithCancel(context.Background())
	d1.persistDecision = func(path string, decision []byte) error {
		err := atomicfs.WriteAtomic(path, decision, 0644)
		cancel()
		return err
	}
	tickAndWait(t, d1, ctx)

	if runner.Calls() != 1 || poster.Calls() != 0 {
		t.Fatalf("cancelled run calls = (runner %d, poster %d), want (1, 0)", runner.Calls(), poster.Calls())
	}
	if _, ok := d1.peekPendingPost(prNumber, triggerKey); !ok {
		t.Fatalf("same-process pending entry missing after state write failure")
	}

	// The marker is the restart-discoverable index when review-state.json
	// could not be written. Restore normal state persistence before the
	// recovery daemon starts so it can complete the transition to success.
	reviewStateSave = previousSave
	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d2.launchBackoff = func(int) time.Duration { return 0 }
	if _, ok := d2.peekPendingPost(prNumber, triggerKey); !ok {
		t.Fatalf("restart should discover marker-backed pending publication")
	}

	tickAndWait(t, d2, context.Background())
	if runner.Calls() != 1 {
		t.Fatalf("marker recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("marker recovery PostComment calls = %d, want 1", poster.Calls())
	}
}

func TestDaemon_RestartRehydratesDurableDecisionAfterCleanup(t *testing.T) {
	const (
		prNumber  = 2472
		commentID = "c-durable-restart"
		body      = "## Decision\n**CHANGES_REQUESTED**\nrestart body\n"
	)

	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "durable restart", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	sustained := errors.New("publication unavailable")
	poster := &fakeCommentPoster{errs: []error{sustained, sustained, sustained, sustained, sustained, nil}}
	d1, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d1.CommentPoster = poster
	branch := reviewBranchName(prNumber, commentID)
	stageReviewWorktree(t, worktreeDir, branch)

	tickAndWait(t, d1, context.Background())
	if runner.Calls() != 1 {
		t.Fatalf("first daemon RunBatch calls = %d, want 1", runner.Calls())
	}
	if gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatalf("first daemon should clean the review worktree")
	}

	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d2.launchBackoff = func(int) time.Duration { return 0 }

	tickAndWait(t, d2, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("restart recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != PostStepMaxAttempts+1 {
		t.Fatalf("restart recovery PostComment calls = %d, want %d", poster.Calls(), PostStepMaxAttempts+1)
	}
	_, postedBody := poster.Captured()
	wantBody := publicationBody(RedactBody(body), commentID, "head")
	if postedBody != wantBody {
		t.Fatalf("restart recovered body = %q, want %q", postedBody, wantBody)
	}
	if !d2.IsTerminalSeen(prNumber, commentID) {
		t.Fatal("restart recovery should mark the review trigger successful")
	}
}

func TestDaemon_DecisionPersistenceFailurePreservesWorktreeForRecovery(t *testing.T) {
	const (
		prNumber  = 2473
		commentID = "c-preserve-on-write-failure"
		body      = "## Decision\n**APPROVED**\npreserved body\n"
	)

	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "preserve review", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	sustained := errors.New("publication unavailable")
	poster := &fakeCommentPoster{errs: []error{sustained, sustained, sustained, sustained, sustained, nil}}
	d1, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d1.CommentPoster = poster
	d1.persistDecision = func(string, []byte) error { return errors.New("run folder unavailable") }
	branch := reviewBranchName(prNumber, commentID)
	stageReviewWorktree(t, worktreeDir, branch)

	tickAndWait(t, d1, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("first daemon RunBatch calls = %d, want 1", runner.Calls())
	}
	if !gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatal("failed durable persistence must preserve the review worktree")
	}
	if !gitBranchExists(t, branch) {
		t.Fatal("failed durable persistence must preserve the review branch")
	}
	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read pending review state: %v", err)
	}
	if !strings.Contains(string(stateBytes), `"status": "pending"`) {
		t.Fatalf("review state = %s, want pending publication", stateBytes)
	}

	d2 := New(dir, gh, d1.Prompts, runner, d1.Config, &lockedBuffer{}, 0, false, poster)
	d2.PollInterval = 0
	d2.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d2.launchBackoff = func(int) time.Duration { return 0 }

	tickAndWait(t, d2, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("preserved-source recovery RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != PostStepMaxAttempts+1 {
		t.Fatalf("preserved-source recovery PostComment calls = %d, want %d", poster.Calls(), PostStepMaxAttempts+1)
	}
	_, postedBody := poster.Captured()
	wantBody := publicationBody(RedactBody(body), commentID, "head")
	if postedBody != wantBody {
		t.Fatalf("preserved-source recovery body = %q, want %q", postedBody, wantBody)
	}
	if !d2.IsTerminalSeen(prNumber, commentID) {
		t.Fatal("preserved-source recovery should mark the review trigger successful")
	}
}

func TestDaemon_DecisionPersistenceFailurePreservesWorktreeAfterSuccessfulPost(t *testing.T) {
	const (
		prNumber  = 2474
		commentID = "c-preserve-after-success"
		body      = "## Decision\n**APPROVED**\nsuccess body\n"
	)

	gh := &fakeGH{
		prs:      []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{prNumber: {{ID: commentID, Body: "/sandman review", AuthorLogin: "sandman"}}},
		prFetch:  map[int]*github.PR{prNumber: {Number: prNumber, Title: "preserve success", Body: "body"}},
	}
	runner := &decisionCapturingRunner{capturedRequest: &capturedRequest{}, body: body}
	poster := &fakeCommentPoster{}
	d, dir, worktreeDir := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())
	d.CommentPoster = poster
	d.persistDecision = func(string, []byte) error { return errors.New("run folder unavailable") }
	branch := reviewBranchName(prNumber, commentID)
	stageReviewWorktree(t, worktreeDir, branch)

	tickAndWait(t, d, context.Background())

	if runner.Calls() != 1 {
		t.Fatalf("RunBatch calls = %d, want 1", runner.Calls())
	}
	if poster.Calls() != 1 {
		t.Fatalf("PostComment calls = %d, want 1", poster.Calls())
	}
	if gitWorktreeHasBranch(t, worktreeDir, branch) {
		t.Fatal("successful publication should clean up the review worktree")
	}
	if gitBranchExists(t, branch) {
		t.Fatal("successful publication should delete the review branch")
	}
	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read successful review state: %v", err)
	}
	if !strings.Contains(string(stateBytes), `"status": "success"`) {
		t.Fatalf("review state = %s, want successful publication", stateBytes)
	}
}
