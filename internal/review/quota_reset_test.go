package review

import (
	"context"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewquota"
)

func quotaReviewGH(now time.Time) *fakeGH {
	return &fakeGH{
		prs: []github.PR{{Number: 42, State: "open"}},
		comments: map[int][]github.PRComment{
			42: {{ID: "c1", Body: "/sandman review", CreatedAt: now, AuthorLogin: "sandman"}},
		},
		prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}},
	}
}

func limitedResult(reset time.Time) *batch.Result {
	return &batch.Result{Runs: []batch.AgentRunResult{{UsageLimitReached: true, UsageLimitResetAt: reset, Status: "failure"}}}
}

func TestReviewQuotaPauseFallsBackToTenMinutesWithoutATrustedReset(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		reset time.Time
	}{
		{name: "no reset evidence"},
		{name: "past reset", reset: now.Add(-time.Minute)},
		{name: "reset beyond seven days", reset: now.Add(7*24*time.Hour + time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &quotaProbeRunner{reviewResult: limitedResult(tc.reset)}
			d, _, _ := newDaemonForTest(t, quotaReviewGH(now), runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
			d.Clock = func() time.Time { return now }
			d.authenticatedLogin = "sandman"

			tickAndWait(t, d, context.Background())

			if got := d.QuotaPausedUntil(); !got.Equal(now.Add(10 * time.Minute)) {
				t.Fatalf("paused until = %v, want the ten-minute fallback", got)
			}
			if state, err := reviewquota.Read(d.reviewsDir()); err != nil || !state.ProviderReset.IsZero() {
				t.Fatalf("persisted provider reset = %v (%v), want none", state.ProviderReset, err)
			}
		})
	}
}

func TestReviewQuotaProbeIsDueAtTheProviderReset(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	reset := now.Add(37 * time.Minute)
	runner := &quotaProbeRunner{reviewResult: limitedResult(reset), probeResult: &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}}
	d, _, _ := newDaemonForTest(t, quotaReviewGH(now), runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	d.Clock = func() time.Time { return now }
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if got := d.QuotaPausedUntil(); !got.Equal(reset) {
		t.Fatalf("paused until = %v, want the provider reset %v", got, reset)
	}
	state, err := reviewquota.Read(d.reviewsDir())
	if err != nil || !state.ProviderReset.Equal(reset) || !state.PausedUntil.Equal(reset) || !state.LastProbeAt.Equal(now) {
		t.Fatalf("quota-pause.json = %+v (%v), want provider reset and pause at %v", state, err, reset)
	}
	key := reviewTriggerKey(github.PRComment{ID: "c1", CreatedAt: now})
	if got := d.NextAttemptAt(42, key); !got.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("request retry stamp = %v, want at most ten minutes out", got)
	}

	for _, offset := range []time.Duration{10 * time.Minute, 36 * time.Minute} {
		at := now.Add(offset)
		d.Clock = func() time.Time { return at }
		tickAndWait(t, d, context.Background())
		if runner.probeCalls != 0 {
			t.Fatalf("probed %v after the pause, before the %v provider reset", offset, reset)
		}
	}
	d.Clock = func() time.Time { return reset }
	tickAndWait(t, d, context.Background())
	if runner.probeCalls != 1 || d.IsQuotaPaused() {
		t.Fatalf("probe calls = %d paused = %t at the provider reset, want one clearing probe", runner.probeCalls, d.IsQuotaPaused())
	}
}

func TestReviewFailedQuotaProbeRearmsFromTheProbesReset(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	runner := &quotaProbeRunner{reviewResult: limitedResult(time.Time{})}
	d, _, _ := newDaemonForTest(t, quotaReviewGH(now), runner, &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"})
	d.Clock = func() time.Time { return now }
	d.authenticatedLogin = "sandman"
	tickAndWait(t, d, context.Background())

	probeAt := now.Add(10 * time.Minute)
	probeReset := probeAt.Add(2 * time.Hour)
	runner.probeResult = limitedResult(probeReset)
	d.Clock = func() time.Time { return probeAt }
	tickAndWait(t, d, context.Background())
	if got := d.QuotaPausedUntil(); !got.Equal(probeReset) {
		t.Fatalf("paused until = %v, want the probe's provider reset %v", got, probeReset)
	}
	if state, err := reviewquota.Read(d.reviewsDir()); err != nil || !state.ProviderReset.Equal(probeReset) || !state.LastProbeAt.Equal(probeAt) {
		t.Fatalf("quota-pause.json = %+v (%v), want the probe's reset recorded", state, err)
	}

	runner.probeResult = limitedResult(time.Time{})
	d.Clock = func() time.Time { return probeReset }
	tickAndWait(t, d, context.Background())
	if got := d.QuotaPausedUntil(); !got.Equal(probeReset.Add(10 * time.Minute)) {
		t.Fatalf("paused until = %v, want the ten-minute fallback after a probe without reset evidence", got)
	}
}

// A restarted daemon probes once before honoring a future pause: quota may
// have been restored while it was down.
func TestReviewDaemonRestartProbesOnceBeforeAFuturePause(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	cfg := &config.Config{DefaultReviewAgent: "opencode", DefaultReviewModel: "m"}
	for _, tc := range []struct {
		name       string
		probe      *batch.Result
		wantPaused bool
		wantUntil  time.Time
	}{
		{name: "quota restored", probe: &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}},
		{name: "still limited", probe: limitedResult(time.Time{}), wantPaused: true, wantUntil: now.Add(10 * time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := now.Add(-2 * time.Minute)
			gh := quotaReviewGH(initial)
			gh.prs[0].UpdatedAt = initial
			initialRunner := &quotaProbeRunner{reviewResult: limitedResult(now.Add(3 * time.Hour))}
			d, _, baseDir := newDaemonForTest(t, gh, initialRunner, cfg)
			d.Clock = func() time.Time { return initial }
			d.authenticatedLogin = "sandman"
			tickAndWait(t, d, context.Background())
			if initialRunner.reviewCalls != 1 || !d.IsQuotaPaused() {
				t.Fatal("initial review must enter a quota pause")
			}
			key := reviewTriggerKey(gh.comments[42][0])
			retryAt := initial.Add(10 * time.Minute)
			runner := &quotaProbeRunner{probeResult: tc.probe}
			restarted := New(baseDir, gh, &prompt.Engine{}, runner, cfg, &lockedBuffer{}, 0, false, nil)
			restarted.Clock = func() time.Time { return now }
			restarted.authenticatedLogin = "sandman"
			if got := restarted.NextAttemptAt(42, key); !got.Equal(retryAt) {
				t.Fatalf("rehydrated request retry stamp = %v, want %v", got, retryAt)
			}
			// Even an ordinary backoff with the identical timestamp is unrelated.
			restarted.SetNextAttemptAt(99, "ordinary", retryAt)

			tickAndWait(t, restarted, context.Background())
			if runner.probeCalls != 1 {
				t.Fatalf("probe calls after restart = %d, want one immediate probe", runner.probeCalls)
			}
			if restarted.IsQuotaPaused() != tc.wantPaused {
				t.Fatalf("paused = %t, want %t", restarted.IsQuotaPaused(), tc.wantPaused)
			}
			if tc.wantPaused && !restarted.QuotaPausedUntil().Equal(tc.wantUntil) {
				t.Fatalf("paused until = %v, want %v", restarted.QuotaPausedUntil(), tc.wantUntil)
			}

			if runner.reviewCalls != 0 {
				t.Fatal("restart probe tick must not launch reviews")
			}
			if got := restarted.NextAttemptAt(99, "ordinary"); !got.Equal(retryAt) {
				t.Fatalf("ordinary retry stamp = %v, want %v", got, retryAt)
			}
			if !tc.wantPaused {
				// A probe or another review may change the batches index. A
				// cache reload must not resurrect the quota-owned retry gate.
				if err := restarted.loadSeenCache(); err != nil {
					t.Fatal(err)
				}
				if got := restarted.NextAttemptAt(42, key); !got.IsZero() {
					t.Fatalf("recovered request still gated until %v", got)
				}
			}

			later := now.Add(time.Minute)
			restarted.Clock = func() time.Time { return later }
			tickAndWait(t, restarted, context.Background())
			if runner.probeCalls != 1 {
				t.Fatalf("probe calls = %d, want the restart probe only once", runner.probeCalls)
			}
			wantReviews := 1
			if tc.wantPaused {
				wantReviews = 0
			}
			if runner.reviewCalls != wantReviews {
				t.Fatalf("review calls on next tick = %d, want %d", runner.reviewCalls, wantReviews)
			}
		})
	}
}
