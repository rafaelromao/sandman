package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// The shapes of the terminal error record OpenCode writes: a provider quota
// record that carries its message at the top, and an APIError record that
// nests it under `data`. The merged strategy reads both.
const (
	quotaRecordProviderQuota = "provider-quota"
	quotaRecordAPIError      = "api-error"
)

var quotaRecordShapes = []string{quotaRecordAPIError, quotaRecordProviderQuota}

// openCodeQuotaRecord renders a terminal OpenCode error record of the given
// shape carrying the shipped quota phrase, with extra fields merged into the
// record's error.
func openCodeQuotaRecord(t *testing.T, shape string, timestamp time.Time, message string, extra map[string]any) string {
	t.Helper()
	var inner map[string]any
	if shape == quotaRecordProviderQuota {
		inner = map[string]any{"type": "provider.quota", "message": message, "status": 429}
	} else {
		inner = map[string]any{"name": "APIError", "data": map[string]any{"message": message, "statusCode": 429}}
	}
	for key, value := range extra {
		inner[key] = value
	}
	record := map[string]any{"type": "error", "sessionID": "ses_x", "error": inner}
	if !timestamp.IsZero() {
		record["timestamp"] = timestamp.UnixMilli()
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func openCodeResetAt(t *testing.T, preset string, now time.Time, stream string) time.Time {
	t.Helper()
	strategy := strategyFor(preset)
	quota := shippedQuotaVocabulary(t)
	stdout, stderr := strategy.NewOutputParsers(io.Discard, quota)
	stdout.setDestination(io.Discard)
	stderr.setDestination(io.Discard)
	if _, err := io.WriteString(stdout, stream); err != nil {
		t.Fatal(err)
	}
	if err := stdout.Flush(); err != nil {
		t.Fatal(err)
	}
	return strategy.UsageLimitResetAt(stdout, stderr, now)
}

func TestOpenCodeStrategyExtractsATrustedProviderReset(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	eventAt := now.Add(-30 * time.Second)
	reset := now.Add(2*time.Hour + 15*time.Minute)
	const phrase = "The usage limit has been reached"
	epoch := strconv.FormatInt(reset.Unix(), 10)
	body := func(fields string) string { return `{"error":{"type":"usage_limit_reached",` + fields + `}}` }
	tests := []struct {
		name    string
		message string
		at      time.Time
		extra   map[string]any
		stream  string
		want    time.Time
	}{
		{name: "absolute resets_at epoch seconds", extra: map[string]any{"resets_at": reset.Unix()}, want: reset},
		{name: "absolute resets_at epoch milliseconds", extra: map[string]any{"resets_at": reset.UnixMilli()}, want: reset},
		{name: "absolute reset ISO-8601", extra: map[string]any{"reset": reset.Format(time.RFC3339)}, want: reset},
		{name: "absolute reset numeric string", extra: map[string]any{"reset": epoch}, want: reset},
		{name: "resets_at inside a JSON response body", extra: map[string]any{"response": map[string]any{"body": body(`"resets_at":` + epoch)}}, want: reset},
		{name: "resets_at inside a nested responseBody", extra: map[string]any{"data": map[string]any{"message": phrase, "responseBody": body(`"resets_at":` + epoch)}}, want: reset},
		{name: "relative retry_after_ms from the event timestamp", at: eventAt, extra: map[string]any{"retry_after_ms": (time.Hour).Milliseconds()}, want: eventAt.Add(time.Hour)},
		{name: "relative retry-after header seconds", at: eventAt, extra: map[string]any{"responseHeaders": map[string]any{"retry-after": "3600"}}, want: eventAt.Add(time.Hour)},
		{name: "relative retry-after without an event timestamp uses now", extra: map[string]any{"retry-after": 3600}, want: now.Add(time.Hour)},
		{name: "absolute retry-after HTTP date", extra: map[string]any{"responseHeaders": map[string]any{"retry-after": reset.Format(http.TimeFormat)}}, want: reset},
		{name: "provider pipe epoch in the error text", message: phrase + "|" + epoch, want: reset},
		{name: "absolute evidence wins over relative", at: eventAt, extra: map[string]any{"resets_at": reset.Unix(), "retry_after_ms": 1000}, want: reset},
		{name: "agreeing absolute candidates", message: phrase + "|" + epoch, extra: map[string]any{"resets_at": reset.Unix()}, want: reset},
		{name: "conflicting absolute candidates", extra: map[string]any{"resets_at": reset.Unix(), "response": map[string]any{"body": body(`"resets_at":` + strconv.FormatInt(reset.Add(time.Hour).Unix(), 10))}}},
		{name: "conflicting relative candidates", at: eventAt, extra: map[string]any{"retry_after_ms": 60000, "retry-after": 120}},
		{name: "past reset", extra: map[string]any{"resets_at": now.Add(-time.Minute).Unix()}},
		{name: "reset beyond seven days", extra: map[string]any{"resets_at": now.Add(7*24*time.Hour + time.Minute).Unix()}},
		{name: "malformed reset", extra: map[string]any{"resets_at": "tomorrow"}},
		{name: "malformed relative", extra: map[string]any{"retry_after_ms": "soon"}},
		{name: "no reset evidence"},
		{name: "reset on an error without a quota phrase", message: "Internal server error", extra: map[string]any{"resets_at": reset.Unix()}},
		{
			name:   "reset in tool output is not evidence",
			stream: `{"type":"tool_use","part":{"tool":"bash","state":{"status":"completed","output":"{\"resets_at\":` + epoch + `}"}}}` + "\n",
		},
		{
			name: "only the last error record counts",
			stream: `{"type":"error","error":{"data":{"message":"` + phrase + `"},"resets_at":` + epoch + `}}` + "\n" +
				`{"type":"error","error":{"data":{"message":"Internal server error"}}}` + "\n",
		},
	}
	for _, shape := range quotaRecordShapes {
		for _, tt := range tests {
			t.Run(shape+"/"+tt.name, func(t *testing.T) {
				message := tt.message
				if message == "" {
					message = phrase
				}
				stream := tt.stream
				if stream == "" {
					stream = openCodeQuotaRecord(t, shape, tt.at, message, tt.extra)
				}
				if got := openCodeResetAt(t, "opencode", now, stream); !got.Equal(tt.want) {
					t.Fatalf("reset = %v, want %v\nstream: %s", got, tt.want, stream)
				}
			})
		}
	}
}

func TestOpenCodeLaunchReportsTheProviderReset(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	reset := now.Add(45 * time.Minute)
	for _, shape := range quotaRecordShapes {
		t.Run(shape, func(t *testing.T) {
			root := t.TempDir()
			agent := config.BuiltInAgentPresets["opencode"].Agent("opencode")
			sb := &opencodeSequenceSandbox{fakeSandbox: fakeSandbox{workDir: filepath.Join(root, "worktree")}, results: []opencodeExecResult{{
				stdout: openCodeQuotaRecord(t, shape, time.Time{}, "The usage limit has been reached", map[string]any{"resets_at": reset.Unix()}),
				err:    errors.New("exit status 1"),
			}}}
			run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Quota"}, "42-quota", sb, paths.NewLayout(&config.Config{}, root))
			run.preset = agent.Preset
			run.runFolder = filepath.Join(root, "run")
			run.outputWriter = &bytes.Buffer{}
			run.now = func() time.Time { return now }

			result := run.Run(context.Background(), &spyRenderer{result: "task"}, agent.Command, prompt.RenderConfig{})

			if !result.UsageLimitReached || !result.UsageLimitResetAt.Equal(reset) {
				t.Fatalf("usage limit = %t, reset = %v; want true, %v", result.UsageLimitReached, result.UsageLimitResetAt, reset)
			}
		})
	}
}

func TestOpenCodeResetSchedulesTheNextQuotaWait(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	reset := now.Add(90 * time.Minute)
	stream := openCodeQuotaRecord(t, "opencode", time.Time{}, "The usage limit has been reached", map[string]any{"resets_at": reset.Unix()})
	got := openCodeResetAt(t, "opencode", now, stream)

	if wait := (usageLimitAllowance{}).startProbe(now).withProviderReset(got).nextWait(now); wait != 90*time.Minute {
		t.Fatalf("next wait = %v, want the 90-minute provider reset", wait)
	}
	if wait := (usageLimitAllowance{}).startProbe(now).withProviderReset(time.Time{}).nextWait(now); wait != usageLimitPollInterval {
		t.Fatalf("fallback wait = %v, want %v", wait, usageLimitPollInterval)
	}
	exhausting := (usageLimitAllowance{waited: usageLimitRetryWindow - time.Hour}).startProbe(now).withProviderReset(got)
	if wait := exhausting.nextWait(now); wait != time.Hour {
		t.Fatalf("capped wait = %v, want the remaining one-hour allowance", wait)
	}
}

// claudeAgentFixture returns a record OpenCode wrote when a claude-agent model
// hit Claude's usage limit; internal/batch/testdata/opencode-claude-agent/README.md
// says how each was captured.
func claudeAgentFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "opencode-claude-agent", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// claudeAgentResetAt is the instant of the captured records' reset: 3pm in
// America/Sao_Paulo on 2026-09-26.
var claudeAgentResetAt = time.Date(2026, time.September, 26, 18, 0, 0, 0, time.UTC)

// claudeAgentRunClock is shortly after the captured records were written, four
// hours before their reset.
var claudeAgentRunClock = time.Date(2026, time.September, 26, 14, 0, 30, 0, time.UTC)

func TestOpenCodeLaunchSchedulesAClaudeAgentUsageLimitAtClaudesReset(t *testing.T) {
	root := t.TempDir()
	agent := config.BuiltInAgentPresets["opencode"].Agent("opencode")
	sb := &opencodeSequenceSandbox{fakeSandbox: fakeSandbox{workDir: filepath.Join(root, "worktree")}, results: []opencodeExecResult{{
		stdout: claudeAgentFixture(t, "opencode-2.5.1-session-limit.jsonl"),
		err:    errors.New("exit status 1"),
	}}}
	run := NewAgentRunWithLayout(&github.Issue{Number: 42, Title: "Quota"}, "42-quota", sb, paths.NewLayout(&config.Config{}, root))
	run.preset = agent.Preset
	run.runFolder = filepath.Join(root, "run")
	run.outputWriter = &bytes.Buffer{}
	run.now = func() time.Time { return claudeAgentRunClock }

	result := run.Run(context.Background(), &spyRenderer{result: "task"}, agent.Command, prompt.RenderConfig{})

	if !result.UsageLimitReached || !result.UsageLimitResetAt.Equal(claudeAgentResetAt) {
		t.Fatalf("usage limit = %t, reset = %v; want true, %v", result.UsageLimitReached, result.UsageLimitResetAt, claudeAgentResetAt)
	}
}

func TestOpenCodeStrategyReadsClaudesResetFromTheCapturedRecords(t *testing.T) {
	tests := []struct {
		fixture string
		want    time.Time
	}{
		{"opencode-2.5.1-session-limit.jsonl", claudeAgentResetAt},
		{"opencode-2.5.1-session-limit-clock-only.jsonl", claudeAgentResetAt},
		{"opencode-2.5.1-legacy-pipe-epoch.jsonl", claudeAgentResetAt},
		{"opencode-2.5.1-weekly-limit-no-reset.jsonl", time.Time{}},
		{"opencode-2.6.6-session-limit.jsonl", claudeAgentResetAt},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, claudeAgentFixture(t, tt.fixture)); !got.Equal(tt.want) {
				t.Fatalf("reset = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOpenCodeStrategyAppliesClaudesClockOnlyWhenItIsTrustworthy(t *testing.T) {
	const session = "You've hit your session limit"
	tests := []struct {
		name    string
		message string
		want    time.Time
	}{
		{name: "clock with an explicit zone", message: session + " · resets 3pm (America/Sao_Paulo)", want: claudeAgentResetAt},
		{name: "clock with minutes", message: session + " · resets 3:30pm (America/Sao_Paulo)", want: claudeAgentResetAt.Add(30 * time.Minute)},
		{name: "clock in UTC", message: session + " · resets 3pm (UTC)", want: time.Date(2026, time.September, 26, 15, 0, 0, 0, time.UTC)},
		{name: "OpenCode's trailing en-US sentence is not parsed", message: session + " · resets 3pm (America/Sao_Paulo) Resets at 9/26/2026, 6:00:00 PM UTC.", want: claudeAgentResetAt},
		{name: "OpenCode's trailing non-US sentence is not parsed", message: session + " · resets 3pm (America/Sao_Paulo) Resets at 26.09.2026, 18:00:00 UTC.", want: claudeAgentResetAt},
		{name: "clock already past in the provider zone is not rolled forward", message: session + " · resets 11am (America/Sao_Paulo)"},
		{name: "unknown zone", message: session + " · resets 3pm (Mars/Olympus)"},
		{name: "another reset mention next to the clock", message: session + " · resets 3pm (America/Sao_Paulo); the weekly limit resets Friday"},
		{name: "weekday wording has no clock to read", message: "You've hit your weekly limit · resets Fri 3pm (America/Sao_Paulo)"},
		{name: "no reset named", message: "You've hit your weekly limit"},
		{name: "clock on an error without a quota phrase", message: "Internal server error · resets 3pm (America/Sao_Paulo)"},
	}
	for _, shape := range quotaRecordShapes {
		for _, tt := range tests {
			t.Run(shape+"/"+tt.name, func(t *testing.T) {
				stream := openCodeQuotaRecord(t, shape, time.Time{}, tt.message, nil)
				if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(tt.want) {
					t.Fatalf("reset = %v, want %v\nstream: %s", got, tt.want, stream)
				}
			})
		}
	}
}

// claudeRateLimitBody renders the JSON body OpenCode 2.6.6 attaches to a
// claude-agent usage-limit record: Claude's rate-limit info, as a string.
func claudeRateLimitBody(status string, resetsAt any) string {
	data, err := json.Marshal(map[string]any{"status": status, "resetsAt": resetsAt, "rateLimitType": "five_hour"})
	if err != nil {
		panic(err)
	}
	return string(data)
}

func TestOpenCodeStrategyReadsClaudesStructuredReset(t *testing.T) {
	const session = "You've hit your session limit"
	body := claudeRateLimitBody("rejected", claudeAgentResetAt.Unix())
	for _, shape := range quotaRecordShapes {
		t.Run(shape, func(t *testing.T) {
			stream := openCodeQuotaRecord(t, shape, time.Time{}, session, map[string]any{"response": map[string]any{"body": body}})
			if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(claudeAgentResetAt) {
				t.Fatalf("reset = %v, want %v\nstream: %s", got, claudeAgentResetAt, stream)
			}
		})
	}
}

// Claude's clock is minute-granular and resolved to the provider-local current
// date, so it is evidence only when nothing structured exists: a reset after
// provider-local midnight must not discard a valid structured instant.
func TestOpenCodeStrategyPrefersClaudesStructuredResetOverItsClock(t *testing.T) {
	body := claudeRateLimitBody("rejected", claudeAgentResetAt.Unix())
	for name, message := range map[string]string{
		"clock resolving to the past":     "You've hit your session limit · resets 11am (America/Sao_Paulo)",
		"clock resolving to another hour": "You've hit your session limit · resets 4pm (America/Sao_Paulo)",
		"clock and OpenCode's sentence":   "You've hit your session limit · resets 3pm (America/Sao_Paulo) Resets at 9/26/2026, 6:00:00 PM UTC.",
	} {
		t.Run(name, func(t *testing.T) {
			stream := openCodeQuotaRecord(t, quotaRecordProviderQuota, time.Time{}, message, map[string]any{"response": map[string]any{"body": body}})
			if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(claudeAgentResetAt) {
				t.Fatalf("reset = %v, want the structured %v\nstream: %s", got, claudeAgentResetAt, stream)
			}
		})
	}
}

// Only a rejected rate limit is a usage limit: the other statuses Claude
// reports carry non-binding windows, so their resetsAt is not a reset.
func TestOpenCodeStrategyIgnoresResetsAtOfAnyRateLimitThatIsNotRejected(t *testing.T) {
	const session = "You've hit your session limit"
	later := claudeAgentResetAt.Add(time.Hour).Unix()
	withoutStatus, err := json.Marshal(map[string]any{"resetsAt": later})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		body    string
		message string
		want    time.Time
	}{
		{name: "warning without a clock", body: claudeRateLimitBody("allowed_warning", later), message: session},
		{name: "allowed without a clock", body: claudeRateLimitBody("allowed", later), message: session},
		{name: "no status without a clock", body: string(withoutStatus), message: session},
		{name: "warning leaves the clock to decide", body: claudeRateLimitBody("allowed_warning", later), message: session + " · resets 3pm (America/Sao_Paulo)", want: claudeAgentResetAt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := openCodeQuotaRecord(t, quotaRecordProviderQuota, time.Time{}, tt.message, map[string]any{"response": map[string]any{"body": tt.body}})
			if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(tt.want) {
				t.Fatalf("reset = %v, want %v\nstream: %s", got, tt.want, stream)
			}
		})
	}
}

func TestOpenCodeStrategyFallsBackWhenClaudesStructuredResetIsUntrustworthy(t *testing.T) {
	const (
		session = "You've hit your session limit"
		clock   = session + " · resets 3pm (America/Sao_Paulo)"
	)
	rejected := func(resetsAt any) string { return claudeRateLimitBody("rejected", resetsAt) }
	pipe := func(at time.Time) string { return session + "|" + strconv.FormatInt(at.Unix(), 10) }
	tests := []struct {
		name    string
		body    string
		message string
		want    time.Time
	}{
		{name: "rejected without a reset supplies nothing", body: `{"status":"rejected"}`, message: session},
		{name: "rejected without a reset leaves the clock to decide", body: `{"status":"rejected"}`, message: clock, want: claudeAgentResetAt},
		{name: "non-numeric reset", body: rejected("tomorrow"), message: session},
		{name: "fractional reset", body: rejected(float64(claudeAgentResetAt.Unix()) + 0.5), message: session},
		{name: "zero reset", body: rejected(0), message: session},
		{name: "negative reset", body: rejected(-1), message: session},
		{name: "past reset", body: rejected(claudeAgentRunClock.Add(-time.Minute).Unix()), message: session},
		{name: "reset beyond seven days", body: rejected(claudeAgentRunClock.Add(7*24*time.Hour + time.Minute).Unix()), message: session},
		{name: "reset conflicting with a pipe epoch", body: rejected(claudeAgentResetAt.Unix()), message: pipe(claudeAgentResetAt.Add(time.Hour))},
		{name: "reset agreeing with a pipe epoch", body: rejected(claudeAgentResetAt.Unix()), message: pipe(claudeAgentResetAt), want: claudeAgentResetAt},
		// An untrustworthy structured reset must not hand the decision to the clock.
		{name: "past reset next to a valid clock", body: rejected(claudeAgentRunClock.Add(-time.Minute).Unix()), message: clock},
		{name: "reset beyond seven days next to a valid clock", body: rejected(claudeAgentRunClock.Add(7*24*time.Hour + time.Minute).Unix()), message: clock},
		{name: "malformed reset next to a valid clock", body: rejected("tomorrow"), message: clock},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := openCodeQuotaRecord(t, quotaRecordProviderQuota, time.Time{}, tt.message, map[string]any{"response": map[string]any{"body": tt.body}})
			if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(tt.want) {
				t.Fatalf("reset = %v, want %v\nstream: %s", got, tt.want, stream)
			}
		})
	}
}

// Claude's clock is last-resort evidence, so another provider's own evidence is
// unaffected by prose, and prose alone schedules nothing.
func TestOpenCodeStrategyKeepsOtherProvidersEvidenceNextToProse(t *testing.T) {
	reset := claudeAgentRunClock.Add(2 * time.Hour)
	const prose = "The usage limit has been reached. Your limit resets in 3 hours"
	tests := []struct {
		name    string
		message string
		extra   map[string]any
		want    time.Time
	}{
		{name: "resets_at beside reset prose", message: prose, extra: map[string]any{"resets_at": reset.Unix()}, want: reset},
		{name: "retry-after beside reset prose", message: prose, extra: map[string]any{"retry-after": 7200}, want: claudeAgentRunClock.Add(2 * time.Hour)},
		{name: "reset prose alone", message: prose},
		// A zero delay read as evidence would hide the clock behind a reset that is not after now.
		{name: "camelCase retryAfterMs zero is not evidence", message: "You've hit your session limit · resets 3pm (America/Sao_Paulo)", extra: map[string]any{"retryAfterMs": 0}, want: claudeAgentResetAt},
	}
	for _, shape := range quotaRecordShapes {
		for _, tt := range tests {
			t.Run(shape+"/"+tt.name, func(t *testing.T) {
				stream := openCodeQuotaRecord(t, shape, time.Time{}, tt.message, tt.extra)
				if got := openCodeResetAt(t, "opencode", claudeAgentRunClock, stream); !got.Equal(tt.want) {
					t.Fatalf("reset = %v, want %v\nstream: %s", got, tt.want, stream)
				}
			})
		}
	}
}
