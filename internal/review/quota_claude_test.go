package review

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/reviewquota"
)

// claudeReviewUsageLimitResult uses the real Claude Code result framing (see
// the batch package's claudeRealAuthFailureResult) with the documented
// subscription-limit message.
const claudeReviewUsageLimitResult = `{"duration_api_ms":0,"stop_reason":"stop_sequence","session_id":"00000000-0000-4000-8000-000000000001","total_cost_usd":0,"usage":{"output_tokens_details":{"thinking_tokens":0},"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":"","iterations":[],"speed":"standard"},"modelUsage":{},"permission_denials":[],"terminal_reason":"api_error","fast_mode_state":"off","is_error":true,"num_turns":1,"subtype":"success","api_error_status":429,"result":"You've hit your session limit · resets 3pm (America/Sao_Paulo)","type":"result","duration_ms":203,"uuid":"00000000-0000-4000-8000-000000000002","queued_turn_count":0,"result_index":0}`

func TestReviewQuotaGateFollowsTheReviewAgentStrategy(t *testing.T) {
	cfg := &config.Config{
		DefaultAgent:       "opencode",
		DefaultReviewModel: "m",
		Agents: map[string]config.Agent{
			"other":    {Preset: "custom", Command: "other"},
			"reviewer": {Preset: "claude"},
		},
	}
	tests := []struct {
		agent      string
		err        error
		wantGate   bool
		wantQuotaE bool
	}{
		{agent: "opencode", err: errors.New("Error: The usage limit has been reached"), wantGate: true, wantQuotaE: true},
		{agent: "opencode", err: errors.New(claudeReviewUsageLimitResult), wantGate: true, wantQuotaE: false},
		{agent: "claude", err: errors.New(claudeReviewUsageLimitResult), wantGate: true, wantQuotaE: true},
		{agent: "claude", err: errors.New("Error: The usage limit has been reached"), wantGate: true, wantQuotaE: false},
		{agent: "other", err: errors.New("Error: The usage limit has been reached"), wantGate: false, wantQuotaE: false},
		{agent: "reviewer", err: errors.New(claudeReviewUsageLimitResult), wantGate: true, wantQuotaE: true},
	}
	for _, tt := range tests {
		d := &Daemon{Config: cfg, Agent: tt.agent}
		if got := d.reviewAwaitsUsageLimit(); got != tt.wantGate {
			t.Errorf("agent %q: reviewAwaitsUsageLimit = %t, want %t", tt.agent, got, tt.wantGate)
		}
		if got := d.isQuotaError(tt.err); got != tt.wantQuotaE {
			t.Errorf("agent %q: isQuotaError(%q) = %t, want %t", tt.agent, tt.err, got, tt.wantQuotaE)
		}
	}
}

func TestReviewEffectiveModelDoesNotCrossPresets(t *testing.T) {
	cfg := &config.Config{
		DefaultAgent:       "opencode",
		DefaultReviewModel: "opencode/big-pickle",
		Agents:             map[string]config.Agent{"fast-review": {Preset: "opencode", Model: "opencode/fast"}},
	}
	tests := []struct {
		name  string
		agent string
		model string
		want  string
	}{
		{name: "configured review agent", want: "opencode/big-pickle"},
		{name: "override on the same preset", agent: "fast-review", want: "opencode/big-pickle"},
		{name: "override on another preset", agent: "claude", want: ""},
		{name: "override with explicit model", agent: "claude", model: "opus", want: "opus"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Daemon{Config: cfg, Agent: tt.agent, Model: tt.model}
			if got := d.effectiveModel(); got != tt.want {
				t.Fatalf("effectiveModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReviewEffectiveModelFollowsDifferentAgentWhenUnset(t *testing.T) {
	d := &Daemon{Config: &config.Config{DefaultAgent: "opencode"}, Agent: "claude"}
	if got := d.effectiveModel(); got != "sonnet" {
		t.Fatalf("effectiveModel() = %q, want selected claude preset default %q", got, "sonnet")
	}
}

func TestReviewClaudeQuotaPauseClearsAfterCleanProbe(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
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
	cfg := &config.Config{DefaultAgent: "claude", DefaultReviewModel: "sonnet"}
	d, _, _ := newDaemonForTest(t, gh, runner, cfg)
	d.Clock = func() time.Time { return now }
	d.quotaProbeInterval = 10 * time.Minute
	d.authenticatedLogin = "sandman"

	tickAndWait(t, d, context.Background())
	if !d.IsQuotaPaused() {
		t.Fatal("expected quota paused after a claude usage-limit review")
	}
	if paused := readQuotaPauseFlag(t, d); !paused {
		t.Fatal("quota-pause.json does not record the pause")
	}
	if got := runner.requests[0]; got.Agent != "claude" || got.Model != "sonnet" {
		t.Fatalf("review request agent/model = %q/%q, want claude/sonnet", got.Agent, got.Model)
	}

	runner.reviewResult = &batch.Result{Runs: []batch.AgentRunResult{{Status: "success"}}}
	// The confirmed request's default observation deadline is 30 minutes.
	// Quota recovery after 31 minutes must still admit the original review.
	now = now.Add(31 * time.Minute)
	d.Clock = func() time.Time { return now }
	tickAndWait(t, d, context.Background())
	if runner.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1", runner.probeCalls)
	}
	if d.IsQuotaPaused() {
		t.Fatal("clean probe did not clear the claude quota pause")
	}
	if paused := readQuotaPauseFlag(t, d); paused {
		t.Fatal("quota-pause.json still records the pause after a clean probe")
	}
	// The clean probe clears the daemon-wide pause; the following tick must
	// resume the retained trigger instead of aging it out with the parent's
	// observation deadline.
	tickAndWait(t, d, context.Background())
	if runner.reviewCalls != 2 {
		t.Fatalf("quota-delayed review calls = %d, want original review retried after recovery", runner.reviewCalls)
	}
}

func readQuotaPauseFlag(t *testing.T, d *Daemon) bool {
	t.Helper()
	state, err := reviewquota.Read(d.reviewsDir())
	if err != nil {
		t.Fatalf("read quota-pause.json: %v", err)
	}
	return state.Paused
}
