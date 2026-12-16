package review

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewquota"
)

type quotaProbeRunner struct {
	mu           sync.Mutex
	reviewResult *batch.Result
	probeResult  *batch.Result
	reviewErr    error
	probeErr     error
	reviewCalls  int
	probeCalls   int
	requests     []batch.Request
}

func (r *quotaProbeRunner) RunBatch(ctx context.Context, req batch.Request) (*batch.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
	if req.PromptConfig.PromptFlag == "quota-probe" {
		r.probeCalls++
		if r.probeResult != nil || r.probeErr != nil {
			return r.probeResult, r.probeErr
		}
		return &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}, nil
	}
	r.reviewCalls++
	if r.reviewResult != nil || r.reviewErr != nil {
		return r.reviewResult, r.reviewErr
	}
	return &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}, nil
}

func TestReviewQuotaPauseSetsTenMinuteGate(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	// Without trusted reset evidence the pause uses the ten-minute fallback;
	// TestReviewQuotaProbeIsDueAtTheProviderReset covers a reported reset.
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{
			UsageLimitReached: true, Status: "failure",
		}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != 1 {
		t.Fatalf("review calls = %d, want 1", runner.reviewCalls)
	}
	if !d.IsQuotaPaused() {
		t.Fatal("expected quota paused after OpenCode usage-limit")
	}
	wantUntil := now.Add(10 * time.Minute)
	if got := d.QuotaPausedUntil(); !got.Equal(wantUntil) {
		t.Fatalf("paused until = %v, want %v", got, wantUntil)
	}
	key := reviewTriggerKey(github.PRComment{ID: "c1", CreatedAt: now})
	if got := d.NextAttemptAt(42, key); !got.Equal(wantUntil) {
		t.Fatalf("next attempt = %v, want %v", got, wantUntil)
	}
	if d.slotHeldCount() != 0 {
		t.Fatalf("slot held count = %d, want 0", d.slotHeldCount())
	}
	// Second tick before probe due should not launch review nor probe
	now2 := now.Add(5 * time.Minute)
	d.Clock = func() time.Time { return now2 }
	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != 1 {
		t.Fatalf("second tick before probe due should not launch review, got %d", runner.reviewCalls)
	}
	if runner.probeCalls != 0 {
		t.Fatalf("probe calls = %d, want 0 before interval", runner.probeCalls)
	}
}

func TestReviewQuotaProbeWhilePaused(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
		probeResult:  &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != 1 || runner.probeCalls != 0 {
		t.Fatalf("initial: review %d probe %d", runner.reviewCalls, runner.probeCalls)
	}
	// Advance to probe due, still quota exhausted
	now = now.Add(10 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if runner.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1 at interval", runner.probeCalls)
	}
	if runner.reviewCalls != 1 {
		t.Fatalf("review should stay paused, got %d", runner.reviewCalls)
	}
	if !d.IsQuotaPaused() {
		t.Fatal("should remain paused when probe still reports quota")
	}
	// Probe request should be promptonly ephemeral
	foundProbe := false
	for _, req := range runner.requests {
		if req.PromptConfig.PromptFlag == "quota-probe" {
			foundProbe = true
			if req.Review {
				t.Error("probe should not be Review")
			}
			if req.PRNumber != 0 {
				t.Errorf("probe PRNumber = %d, want 0", req.PRNumber)
			}
			if !req.PortalHidden {
				t.Error("quota probe should be hidden from the portal")
			}
		}
	}
	if !foundProbe {
		t.Fatal("probe request not found")
	}
	// Next probe after another 10m should also run, still paused
	now = now.Add(10 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if runner.probeCalls != 2 {
		t.Fatalf("second probe calls = %d, want 2", runner.probeCalls)
	}
	if !d.IsQuotaPaused() {
		t.Fatal("should remain paused after second probe failure")
	}
}

func TestReviewQuotaProbeSuccessResumes(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
		probeResult:  &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: false, Status: "success"}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	// The recovery probe clears the gate but does not launch a review in its tick.
	runner.reviewResult = &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}
	now = now.Add(10 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if runner.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1", runner.probeCalls)
	}
	if d.IsQuotaPaused() {
		t.Fatal("should clear pause after probe success")
	}
	if runner.reviewCalls != 1 {
		t.Fatalf("recovery probe tick launched %d reviews, want none", runner.reviewCalls-1)
	}

	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != 2 {
		t.Fatalf("next tick review calls = %d, want 2", runner.reviewCalls)
	}
}

func TestReviewQuotaProbeErrorKeepsPause(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
		probeResult:  &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
		probeErr:     errors.New("prompt-only run failed"),
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	now = now.Add(10 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if !d.IsQuotaPaused() {
		t.Fatal("quota result returned with prompt-only error must keep the pause")
	}
	if runner.reviewCalls != 1 {
		t.Fatalf("review calls = %d, want 1 while quota probe fails", runner.reviewCalls)
	}

	// A generic probe failure also cannot prove quota recovery.
	runner.probeResult = nil
	now = now.Add(10 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if !d.IsQuotaPaused() {
		t.Fatal("indeterminate prompt-only error must keep the pause")
	}
}

func TestReviewQuotaPauseSurvivesRestart(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	initialRunner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
	}
	d, _, baseDir := newDaemonForTest(t, gh, initialRunner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"
	tickAndWait(t, d, context.Background())

	probeRunner := &quotaProbeRunner{
		probeResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
	}
	restarted := New(baseDir, gh, &prompt.Engine{}, probeRunner, cfg, &lockedBuffer{}, 0, false, nil)
	restarted.Clock = func() time.Time { return now.Add(15 * time.Minute) }
	restarted.quotaProbeInterval = 10 * time.Minute
	restarted.authenticatedLogin = "sandman"
	tickAndWait(t, restarted, context.Background())
	if !restarted.IsQuotaPaused() {
		t.Fatal("restart should retain the global quota pause until a probe succeeds")
	}
	if probeRunner.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1 after expired gate", probeRunner.probeCalls)
	}
	if probeRunner.reviewCalls != 0 {
		t.Fatalf("review calls = %d, want 0 before quota recovery", probeRunner.reviewCalls)
	}
	active, err := reviewquota.Read(restarted.reviewsDir())
	if err != nil || !active.Paused || !active.StartedAt.Equal(now) || len(active.CompletedPauses) != 0 {
		t.Fatalf("failed probe after restart did not retain the original pause: %+v, %v", active, err)
	}

	probeRunner.probeResult = &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}
	recoveredAt := now.Add(25 * time.Minute)
	restarted.Clock = func() time.Time { return recoveredAt }
	tickAndWait(t, restarted, context.Background())
	cleared, err := reviewquota.Read(restarted.reviewsDir())
	if err != nil || cleared.Paused || len(cleared.CompletedPauses) != 1 ||
		!cleared.CompletedPauses[0].StartedAt.Equal(now) || !cleared.CompletedPauses[0].RecoveredAt.Equal(recoveredAt) {
		t.Fatalf("clean probe did not atomically close the original pause: %+v, %v", cleared, err)
	}
	if probeRunner.reviewCalls != 0 {
		t.Fatal("expected the recovered pause to be readable before the next review launch")
	}

	restartedAgain := New(baseDir, gh, &prompt.Engine{}, probeRunner, cfg, &lockedBuffer{}, 0, false, nil)
	if err := restartedAgain.loadQuotaPause(); err != nil {
		t.Fatal(err)
	}
	nextPause := recoveredAt.Add(time.Minute)
	restartedAgain.Clock = func() time.Time { return nextPause }
	restartedAgain.enterQuotaPause(42, "c1", nil, time.Time{})
	next, err := reviewquota.Read(restartedAgain.reviewsDir())
	if err != nil || !next.Paused || !next.StartedAt.Equal(nextPause) || len(next.CompletedPauses) != 1 ||
		!next.CompletedPauses[0].RecoveredAt.Equal(recoveredAt) {
		t.Fatalf("new pause overwrote prior recovery evidence: %+v, %v", next, err)
	}
}

func TestReviewQuotaClockRollbackDoesNotPoisonLaterRequests(t *testing.T) {
	origin := time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return origin.Add(time.Duration(minute) * time.Minute) }
	now := origin
	d, _, baseDir := newDaemonForTest(t, &fakeGH{}, &quotaProbeRunner{}, &config.Config{})
	d.Clock = func() time.Time { return now }
	recordPause := func(daemon *Daemon, from, to int) {
		now = at(from)
		daemon.enterQuotaPause(42, "c1", nil, time.Time{})
		now = at(to)
		daemon.clearQuotaPause()
	}
	recordPause(d, -10, 0)
	recordPause(d, -4, 6) // Only the time starting from minute 0 is unambiguous.
	recordPause(d, 1, 5)  // No trustworthy time beyond the previous recovery.

	restarted := New(baseDir, &fakeGH{}, &prompt.Engine{}, &quotaProbeRunner{}, &config.Config{}, &lockedBuffer{}, 0, false, nil)
	restarted.Clock = func() time.Time { return now }
	if err := restarted.loadQuotaPause(); err != nil {
		t.Fatal(err)
	}
	recordPause(restarted, 19, 60)
	state, err := reviewquota.Read(restarted.reviewsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ started, deadline, want int }{
		{started: -12, deadline: 18, want: 75}, // 10 + 6 + 41 minutes, no double credit.
		{started: 7, deadline: 37, want: 78},   // The later request gets its own 41 minutes.
	} {
		if got, paused := state.Clock(at(tc.started), at(tc.deadline), at(61)); paused || !got.Equal(at(tc.want)) {
			t.Errorf("request started at %v: deadline %v, paused=%t; want %v", at(tc.started), got, paused, at(tc.want))
		}
	}
	if len(state.CompletedPauses) != 3 || !state.CompletedPauses[1].StartedAt.Equal(at(0)) {
		t.Fatalf("expected the rollback to create only the unambiguous interval: %+v", state.CompletedPauses)
	}
}

func TestReviewOpenCodeDirectQuotaErrorDetection(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name       string
		err        error
		wantPaused bool
	}{
		{name: "normalized usage limit", err: errors.New("Error: The usage limit has been reached"), wantPaused: true},
		{name: "unrelated mention", err: errors.New("retry failed after prior usage limit has been reached"), wantPaused: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gh := &fakeGH{
				prs: []github.PR{{Number: 42, State: "open"}},
				comments: map[int][]github.PRComment{
					42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
				},
				prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
			}
			runner := &quotaProbeRunner{reviewErr: tt.err}
			cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
			d, _, _ := newDaemonForTest(t, gh, runner, cfg)
			d.Clock = func() time.Time { return now }
			d.quotaProbeInterval = 10 * time.Minute
			d.authenticatedLogin = "sandman"

			tickAndWait(t, d, context.Background())
			if got := d.IsQuotaPaused(); got != tt.wantPaused {
				t.Fatalf("quota paused = %v, want %v", got, tt.wantPaused)
			}
		})
	}
}

func TestReviewNonOpenCodeDoesNotTriggerQuotaPause(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	// Use error path with quota literal to trigger the launch-failure branch
	runner := &quotaProbeRunner{
		reviewErr: fmt.Errorf("Error: The usage limit has been reached"),
	}
	cfg := &config.Config{DefaultReviewAgent: "other", DefaultReviewModel: "m", AgentProviders: map[string]config.Agent{"other": {Preset: "custom", Command: "other"}}}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.Agent = "other"
	d.Model = "other/model"
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if d.IsQuotaPaused() {
		t.Fatal("non-opencode should not trigger quota pause")
	}
	// Should have used normal exponential backoff, not quota 10m
	key := reviewTriggerKey(github.PRComment{ID: "c1", CreatedAt: now})
	got := d.NextAttemptAt(42, key)
	if got.IsZero() {
		t.Fatal("expected normal backoff gate, got zero")
	}
	if got.Equal(now.Add(10 * time.Minute)) {
		t.Error("non-opencode should not use 10m quota gate")
	}
}

func TestReviewQuotaPauseGatesParallelPRs(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 1, State: "open"}, {Number: 2, State: "open"}},
		comments: map[int][]github.PRComment{
			1: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
			2: {{ID: "c2", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{
			1: {Number: 1, Title: "T1", Body: "B1"},
			2: {Number: 2, Title: "T2", Body: "B2"},
		},
	}
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
		probeResult:  &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, Status: "failure"}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m", DefaultReviewParallel: 2}
	d, _, _ := newDaemonForTestWithParallel(t, gh, runner, cfg, 2, true)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	// Both PRs launch in parallel before quota pause is observed; both will report quota
	if !d.IsQuotaPaused() {
		t.Fatal("expected quota paused after first review quota failure")
	}
	initialReviews := runner.reviewCalls
	if initialReviews != 2 {
		t.Fatalf("initial reviews = %d, want 2 (parallel 2, both hit quota)", initialReviews)
	}
	// Next tick before probe due should not launch more reviews
	now2 := now.Add(5 * time.Minute)
	d.Clock = func() time.Time { return now2 }
	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != initialReviews {
		t.Fatalf("parallel PR should be gated while quota paused, got %d extra reviews", runner.reviewCalls-initialReviews)
	}
	if runner.probeCalls != 0 {
		t.Fatalf("probe should not run before interval, got %d", runner.probeCalls)
	}
}

func TestReviewOrdinaryFailureDoesNotTriggerQuotaPause(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	gh := &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
	runner := &quotaProbeRunner{
		reviewResult: &batch.Result{Runs: []batch.AgentRunResult{{Status: "failure"}}},
	}
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if d.IsQuotaPaused() {
		t.Fatal("ordinary failure should not trigger quota pause")
	}
	if runner.probeCalls != 0 {
		t.Fatalf("probe calls = %d, want 0 for ordinary failure", runner.probeCalls)
	}
}
