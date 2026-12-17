package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/batchindex"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// fakeCommentPoster is the CommentPoster fake used by the seam-1
// integration tests (issue #1846) and the post-step retry tests
// (issue #1891). The contract reads:
//
//   - PostComment is called by the daemon's post step exactly once
//     per attempt; postWithRetry (issue #1891) may invoke it up to
//     PostStepMaxAttempts times within a single tick.
//   - The body passed to PostComment is RedactBody(<decision.md>)
//     byte-for-byte.
//   - The "err" field, when non-nil, is returned from every
//     PostComment call so the test can simulate a sustained post
//     failure.
//   - The "errs" slice, when non-empty, is indexed by attempt-1 to
//     return a different error per attempt; tests use this to
//     simulate a transient failure that recovers (e.g. errs[0..2]
//     set, errs[3..] nil). When both err and errs are set, errs
//     wins.
//   - "release" is a channel the test can close to make
//     PostComment block (used by the ctx-cancel-during-post test).
type fakeCommentPoster struct {
	mu         sync.Mutex
	prNumber   int
	body       string
	calls      int
	err        error
	errs       []error
	release    chan struct{}
	gotRelease bool
}

func (f *fakeCommentPoster) PostComment(ctx context.Context, prNumber int, body string) error {
	f.mu.Lock()
	f.calls++
	f.prNumber = prNumber
	f.body = body
	release := f.release
	attempt := f.calls
	var err error
	if len(f.errs) > 0 {
		if attempt-1 < len(f.errs) {
			err = f.errs[attempt-1]
		} else {
			err = f.errs[len(f.errs)-1]
		}
	} else {
		err = f.err
	}
	f.mu.Unlock()
	if release != nil {
		select {
		case <-release:
			f.mu.Lock()
			f.gotRelease = true
			f.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (f *fakeCommentPoster) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeCommentPoster) Captured() (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prNumber, f.body
}

func (f *fakeCommentPoster) Released() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotRelease
}

// seamRunner is a capturedRequest decorator that lets each test inject
// pre-run side effects (e.g. write a decision.md file) before the
// RunBatch call returns. The seam-1 happy-path test uses this to
// pre-populate decision.md AFTER prepareReviewRun creates the run
// folder, so the call ordering is deterministic.
//
// Issue #1953: decision.md lives in the per-row worktree, not the
// run folder. The worktree path is derived from
// req.PromptConfig.Branch + worktreeDir (defaults to
// ".sandman/worktrees" to match cmd/review.go's production wiring).
type seamRunner struct {
	*capturedRequest
	worktreeDir  string
	beforeReturn func(req batch.Request)
}

func (s *seamRunner) RunBatch(ctx context.Context, req batch.Request) (*batch.Result, error) {
	if s.beforeReturn != nil {
		s.beforeReturn(req)
	}
	return s.capturedRequest.RunBatch(ctx, req)
}

// newDaemonForTestS3 is the seam-1 / S3-aware helper used by the
// issue #1846 tests. It accepts a CommentPoster fake so the helpers
// do not have to be threaded through newDaemonForTest (which has
// dozens of existing callers). The fakeGH/Runner/cfg mirrors
// newDaemonForTest's signature so the seam-1 test reads as the
// typical daemon test shape.
func newDaemonForTestS3(t *testing.T, gh GitHubClient, runner BatchRunner, cfg *config.Config, poster CommentPoster) (*Daemon, *lockedBuffer, string) {
	t.Helper()
	dir := testenv.MkdirShort(t, "sm-review-s3-")
	t.Chdir(dir)
	buf := &lockedBuffer{}
	d := New(dir, gh, &prompt.Engine{}, runner, cfg, buf, 0, false, poster)
	d.PollInterval = 0
	d.postBackoffs = []time.Duration{0, 0, 0, 0, 0}
	d.launchBackoff = func(int) time.Duration { return 0 } // issue #2210 zero-cost seam
	return d, buf, dir
}

// TestDaemon_S3_HappyPath_PostsRedactedDecision is the seam-1
// integration test pinned by issue #1846:
//
//   - Pre-populate <runDir>/decision.md with a body that contains
//     /sandman review, /Sandman, and /SANDMAN substrings.
//   - Run a single tick of the daemon with the existing GitHubClient
//     fake and a new CommentPoster fake.
//   - Assert the captured posted body is the redacted version of
//     decision.md (lowercase sandman, no leading slash).
//   - Assert the captured posted body contains no "/sandman"
//     substring under case-insensitive search.
//   - Assert MarkSeen("success") was persisted to review-state.json.
func TestDaemon_S3_HappyPath_PostsRedactedDecision(t *testing.T) {
	const prNumber = 4242

	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{
			prNumber: {{ID: "c-s3-1", Body: "/sandman review", CreatedAt: mustParseTime(t, "2026-07-04T12:00:00Z"), AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "PR S3", Body: "Body"}},
	}

	// Pre-populate decision.md AFTER prepareReviewRun creates
	// the run folder, so the daemon reads it during the post step.
	// Issue #1953: decision.md lives in the per-row worktree, not
	// the run folder. The daemon passes the resolved worktree
	// path on req.WorktreeDir; fall back to the legacy default
	// for tests that pre-date the field.
	runner := &seamRunner{
		capturedRequest: &capturedRequest{},
		worktreeDir:     ".sandman/worktrees",
		beforeReturn: func(req batch.Request) {
			body := "/sandman review please.\n/Sandman reply.\n/SANDMAN echo.\nplain sandman stays.\n"
			worktreeDir := req.WorktreeDir
			if worktreeDir == "" {
				worktreeDir = filepath.Join(".sandman", "worktrees")
			}
			worktreePath := filepath.Join(worktreeDir, req.PromptConfig.Branch)
			path := filepath.Join(worktreePath, "decision.md")
			if err := os.MkdirAll(worktreePath, 0755); err != nil {
				t.Fatalf("mkdir worktree: %v", err)
			}
			if err := os.WriteFile(path, []byte(body), 0644); err != nil {
				t.Fatalf("write decision.md: %v", err)
			}
		},
	}

	cfg := &config.Config{
		DefaultReviewAgent: "opencode",
		DefaultReviewModel: "opencode/foo",
		WorktreeDir:        ".sandman/worktrees",
	}

	poster := &fakeCommentPoster{}
	d, _, dir := newDaemonForTestS3(t, gh, runner, cfg, poster)
	tickAndWait(t, d, context.Background())

	if poster.Calls() != 1 {
		t.Fatalf("expected 1 PostComment call, got %d", poster.Calls())
	}
	gotPR, gotBody := poster.Captured()
	if gotPR != prNumber {
		t.Errorf("expected PostComment called with pr=%d, got %d", prNumber, gotPR)
	}
	wantBody := publicationBody(RedactBody("/sandman review please.\n/Sandman reply.\n/SANDMAN echo.\nplain sandman stays.\n"), reviewTriggerKey(gh.comments[prNumber][0]), "head")
	if gotBody != wantBody {
		t.Errorf("posted body mismatch:\n want=%q\n got =%q", wantBody, gotBody)
	}
	if containsSlashSandman(gotBody) {
		t.Errorf("posted body must not contain /sandman substring (case-insensitive); got %q", gotBody)
	}

	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read review-state.json: %v", err)
	}
	var state batchindex.ReviewState
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		t.Fatalf("unmarshal review-state.json: %v", err)
	}
	found := false
	for _, sc := range state.SeenComments {
		if sc.CommentID == "c-s3-1" && sc.Status == "success" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("review-state.json missing MarkSeen(success) for c-s3-1: %s", string(stateBytes))
	}
}

// TestDaemon_S3_MissingDecision_FailsClosed asserts the missing-file
// branch: when decision.md is absent after RunBatch returns, the
// daemon records MarkSeen("pending") and registers a pendingPost
// entry so the trigger is retryable on the next tick (issue #1949).
// PostComment is not called because there is no decision.md to post.
// Pre-#1949 this test pinned the terminal-seen contract
// (MarkSeen("failure") + MarkTerminalSeen).
func TestDaemon_S3_MissingDecision_FailsClosed(t *testing.T) {
	const prNumber = 4243

	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{
			prNumber: {{ID: "c-s3-2", Body: "/sandman review", CreatedAt: mustParseTime(t, "2026-07-04T12:00:01Z"), AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "PR S3 missing", Body: "Body"}},
	}
	runner := &capturedRequest{} // no decision.md written
	cfg := &config.Config{
		DefaultReviewAgent: "opencode",
		DefaultReviewModel: "opencode/foo",
		WorktreeDir:        ".sandman/worktrees",
	}
	poster := &fakeCommentPoster{}
	d, _, dir := newDaemonForTestS3(t, gh, runner, cfg, poster)
	tickAndWait(t, d, context.Background())

	if poster.Calls() != 0 {
		t.Errorf("expected 0 PostComment calls when decision.md is missing, got %d", poster.Calls())
	}
	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read review-state.json: %v", err)
	}
	var state batchindex.ReviewState
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		t.Fatalf("unmarshal review-state.json: %v", err)
	}
	found := false
	for _, sc := range state.SeenComments {
		if sc.CommentID == "c-s3-2" && sc.Status == "pending" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("review-state.json missing MarkSeen(pending) for c-s3-2 (issue #1949): %s", string(stateBytes))
	}
	if d.IsTerminalSeen(prNumber, "c-s3-2") {
		t.Errorf("seenCache must NOT mark (pr=%d, comment=c-s3-2) terminal-seen under issue #1949, got cache %+v", prNumber, d.seenCache)
	}
	d.pendingPostMu.Lock()
	_, hasPending := d.pendingPost[prNumber]["c-s3-2"]
	d.pendingPostMu.Unlock()
	if !hasPending {
		t.Errorf("pendingPost should register an entry for (pr=%d, comment=c-s3-2) under issue #1949, got map %+v", prNumber, d.pendingPost)
	}
}

// TestDaemon_S3_FailedPost_FallsBackToPending asserts the post-error
// branch under the issue #1891 retry contract: when PostComment
// returns an error on every attempt of the PostStepMaxAttempts
// budget, the daemon records MarkSeen("pending") and registers a
// pendingPost entry so the S4 rehydrate walker picks the trigger up
// on the next tick. The trigger is NOT marked terminal-seen —
// failure here means "post did not land", not "review is lost".
// Pre-#1891 this test pinned the S6 contract that wrote
// MarkSeen("failure") and called MarkTerminalSeen.
func TestDaemon_S3_FailedPost_FallsBackToPending(t *testing.T) {
	const prNumber = 4244

	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{
			prNumber: {{ID: "c-s3-3", Body: "/sandman review", CreatedAt: mustParseTime(t, "2026-07-04T12:00:02Z"), AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "PR S3 postfail", Body: "Body"}},
	}
	runner := &seamRunner{
		capturedRequest: &capturedRequest{},
		worktreeDir:     ".sandman/worktrees",
		beforeReturn: func(req batch.Request) {
			worktreeDir := req.WorktreeDir
			if worktreeDir == "" {
				worktreeDir = filepath.Join(".sandman", "worktrees")
			}
			worktreePath := filepath.Join(worktreeDir, req.PromptConfig.Branch)
			path := filepath.Join(worktreePath, "decision.md")
			if err := os.MkdirAll(worktreePath, 0755); err != nil {
				t.Fatalf("mkdir worktree: %v", err)
			}
			if err := os.WriteFile(path, []byte("payload"), 0644); err != nil {
				t.Fatalf("write decision.md: %v", err)
			}
		},
	}
	cfg := &config.Config{
		DefaultReviewAgent: "opencode",
		DefaultReviewModel: "opencode/foo",
		WorktreeDir:        ".sandman/worktrees",
	}
	poster := &fakeCommentPoster{err: errors.New("gh pr comment: simulated failure")}
	d, _, dir := newDaemonForTestS3(t, gh, runner, cfg, poster)
	tickAndWait(t, d, context.Background())

	if poster.Calls() != PostStepMaxAttempts {
		t.Errorf("expected %d PostComment calls (full retry budget), got %d", PostStepMaxAttempts, poster.Calls())
	}
	statePath := locateReviewStatePath(t, dir)
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read review-state.json: %v", err)
	}
	var state batchindex.ReviewState
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		t.Fatalf("unmarshal review-state.json: %v", err)
	}
	foundPending := false
	for _, sc := range state.SeenComments {
		if sc.CommentID == "c-s3-3" && sc.Status == "pending" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Errorf("review-state.json missing MarkSeen(pending) for c-s3-3: %s", string(stateBytes))
	}
	if d.IsTerminalSeen(prNumber, "c-s3-3") {
		t.Errorf("seenCache must NOT mark (pr=%d, comment=c-s3-3) terminal-seen under issue #1891, got cache %+v", prNumber, d.seenCache)
	}
	d.pendingPostMu.Lock()
	_, hasPending := d.pendingPost[prNumber]["c-s3-3"]
	d.pendingPostMu.Unlock()
	if !hasPending {
		t.Errorf("pendingPost should register an entry for (pr=%d, comment=c-s3-3) after retry budget exhausted, got map %+v", prNumber, d.pendingPost)
	}
}

// TestDaemon_S3_CtxCancelDuringPost_StaysPending asserts the
// ctx-cancel branch: when ctx is cancelled while PostComment is
// in flight, the durable decision remains pending for rehydration.
func TestDaemon_S3_CtxCancelDuringPost_StaysPending(t *testing.T) {
	const prNumber = 4245

	gh := &fakeGH{
		prs: []github.PR{{Number: prNumber, State: "open"}},
		comments: map[int][]github.PRComment{
			prNumber: {{ID: "c-s3-4", Body: "/sandman review", CreatedAt: mustParseTime(t, "2026-07-04T12:00:03Z"), AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{prNumber: {Number: prNumber, Title: "PR S3 cancel", Body: "Body"}},
	}
	release := make(chan struct{})
	// Use a runner that BLOCKS until release so the post step
	// is held at PostComment until the test cancels ctx; this
	// pins "ctx cancellation DURING post" rather than "ctx
	// cancellation BEFORE post".
	runner := &seamRunner{
		capturedRequest: &capturedRequest{},
		worktreeDir:     ".sandman/worktrees",
		beforeReturn: func(req batch.Request) {
			worktreeDir := req.WorktreeDir
			if worktreeDir == "" {
				worktreeDir = filepath.Join(".sandman", "worktrees")
			}
			worktreePath := filepath.Join(worktreeDir, req.PromptConfig.Branch)
			path := filepath.Join(worktreePath, "decision.md")
			if err := os.MkdirAll(worktreePath, 0755); err != nil {
				t.Fatalf("mkdir worktree: %v", err)
			}
			if err := os.WriteFile(path, []byte("payload"), 0644); err != nil {
				t.Fatalf("write decision.md: %v", err)
			}
		},
	}
	cfg := &config.Config{
		DefaultReviewAgent: "opencode",
		DefaultReviewModel: "opencode/foo",
		WorktreeDir:        ".sandman/worktrees",
	}
	poster := &fakeCommentPoster{release: release}
	d, _, dir := newDaemonForTestS3(t, gh, runner, cfg, poster)

	tickCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.tick(tickCtx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	// Wait for the launch goroutine to enter the post step
	// (PostComment is blocked on the release channel).
	deadline := time.Now().Add(2 * time.Second)
	for poster.Calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if poster.Calls() != 1 {
		t.Fatalf("expected PostComment to be entered before ctx cancel, got %d calls", poster.Calls())
	}

	cancel()
	close(release)
	idleCtx, idleCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer idleCancel()
	if err := d.WaitForIdle(idleCtx); err != nil {
		t.Fatalf("WaitForIdle: %v", err)
	}

	statePath := locateReviewStatePath(t, dir)
	if statePath == "" {
		t.Fatal("review-state.json should persist pending publication after cancellation")
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read review-state.json: %v", err)
	}
	var state batchindex.ReviewState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal review-state.json: %v", err)
	}
	foundPending := false
	for _, sc := range state.SeenComments {
		if sc.CommentID == "c-s3-4" && sc.Status == "pending" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Fatalf("review-state.json missing pending status after ctx-cancel: %s", data)
	}
	if _, ok := d.peekPendingPost(prNumber, "c-s3-4"); !ok {
		t.Fatal("pendingPost should retain the durable decision after ctx-cancel")
	}

	tickAndWait(t, d, context.Background())
	if runner.Calls() != 1 {
		t.Fatalf("rehydration should not relaunch reviewer, got %d RunBatch calls", runner.Calls())
	}
	if poster.Calls() != 2 {
		t.Fatalf("rehydration should make one additional publication attempt, got %d calls", poster.Calls())
	}
}

// containsSlashSandman reports whether body contains a "/sandman"
// substring under case-insensitive search. Used by the seam-1
// integration test to pin the redactor contract.
func containsSlashSandman(body string) bool {
	return strings.Contains(strings.ToLower(body), "/sandman")
}

// locateReviewStatePath walks <baseDir> for the first
// review-state.json file under the per-row RunID layout
// (`<baseDir>/batches/<batchName>/runs/<rowID>/review-state.json`).
// The seam-1 tests do not assume the exact batches index layout
// (the daemon writes it in prepareReviewRun); the helper returns
// the first match.
func locateReviewStatePath(t *testing.T, batchesRoot string) string {
	t.Helper()
	var found string
	err := filepath.Walk(batchesRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info != nil && !info.IsDir() && filepath.Base(path) == "review-state.json" {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", batchesRoot, err)
	}
	return found
}

// mustParseTime parses a layout-known timestamp or fails the test.
func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return v
}
