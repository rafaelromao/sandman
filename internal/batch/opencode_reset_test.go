package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	strategy := strategyForPreset(preset)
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
