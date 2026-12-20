package batch

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// providerPipeEpochPattern matches the provider reset some quota errors append
// to their message: `<message>|<unix seconds>`.
var providerPipeEpochPattern = regexp.MustCompile(`\|([0-9]{10})(?:[^0-9]|$)`)

// providerPipeEpochResets returns the pipe-appended reset epochs in text.
func providerPipeEpochResets(text string) []time.Time {
	matches := providerPipeEpochPattern.FindAllStringSubmatch(text, -1)
	resets := make([]time.Time, 0, len(matches))
	for _, match := range matches {
		seconds, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			continue
		}
		resets = append(resets, time.Unix(seconds, 0).UTC())
	}
	return resets
}

// TrustedProviderReset reports whether reset is a provider reset Sandman
// schedules quota recovery at: after now and within the provider reset
// horizon.
func TrustedProviderReset(reset, now time.Time) bool {
	return validProviderReset(reset, now)
}

// agreedProviderReset returns the single reset all candidates name, or the
// zero time when there is none, they disagree, or any is not a trusted reset
// at now (past, or beyond the provider reset horizon).
func agreedProviderReset(candidates []time.Time, now time.Time) time.Time {
	var reset time.Time
	for _, candidate := range candidates {
		if !validProviderReset(candidate, now) || !reset.IsZero() && !reset.Equal(candidate) {
			return time.Time{}
		}
		reset = candidate
	}
	return reset
}

// openCodeResetSearchDepth bounds the walk through nested error objects and
// JSON-encoded response bodies.
const openCodeResetSearchDepth = 8

// openCodeProviderReset extracts a trusted reset from OpenCode's terminal
// `error` record. Absolute evidence (`resets_at` / `reset` as ISO-8601 or
// epoch seconds/milliseconds, an HTTP-date `retry-after`, or a pipe epoch in
// the error message) wins over relative evidence (`retry_after_ms` and
// numeric `retry-after`), which counts from the record's timestamp, else now.
// Nested objects and JSON-encoded string bodies are searched. Only when the
// record holds neither does Claude's own clock in the message count (see
// openCodeClaudeClockReset). A malformed value, disagreeing candidates of the
// chosen kind, or a reset that is past or beyond the provider reset horizon
// yields the zero time.
func openCodeProviderReset(record map[string]any, now time.Time) time.Time {
	base := now
	if millis, ok := record["timestamp"].(float64); ok && millis > 0 {
		base = time.UnixMilli(int64(millis)).UTC()
	}
	evidence := resetEvidence{base: base}
	evidence.walk(record["error"], 0)
	if evidence.malformed {
		return time.Time{}
	}
	message := messageValue(record["error"])
	evidence.absolute = append(evidence.absolute, providerPipeEpochResets(message)...)
	if len(evidence.absolute) > 0 {
		return agreedProviderReset(evidence.absolute, now)
	}
	if len(evidence.relative) > 0 {
		return agreedProviderReset(evidence.relative, now)
	}
	return openCodeClaudeClockReset(message, now)
}

// openCodeClaudeClockReset resolves the `resets <clock> (<zone>)` text Claude
// Code writes into its usage-limit message, which OpenCode's claude-agent
// provider forwards as the record's message. The clock is minute-granular and
// resolved to the provider-local current date, so a reset after provider-local
// midnight is not trusted; that is why it is last-resort evidence, used only
// when the record carries nothing structured.
//
// OpenCode appends its own locale-formatted "Resets at <date>" sentence after
// Claude's text. It is never parsed, and would otherwise count as an unparsed
// reset mention, which makes the message untrustworthy.
func openCodeClaudeClockReset(message string, now time.Time) time.Time {
	claudeText, _, _ := strings.Cut(message, "Resets at ")
	clocks, malformed := claudeTextResetCandidates(claudeText, now)
	if malformed {
		return time.Time{}
	}
	return agreedProviderReset(clocks, now)
}

type resetEvidence struct {
	base      time.Time
	absolute  []time.Time
	relative  []time.Time
	malformed bool
}

func (e *resetEvidence) walk(value any, depth int) {
	if depth > openCodeResetSearchDepth || e.malformed {
		return
	}
	switch typed := value.(type) {
	case map[string]any:
		// Claude's rate-limit info names the window's reset `resetsAt`, but only
		// a rejected one is a usage limit: its other statuses are non-binding.
		rejected := typed["status"] == "rejected"
		for key, field := range typed {
			switch strings.ToLower(key) {
			case "resets_at", "reset":
				at, ok := absoluteReset(field)
				e.add(&e.absolute, at, ok)
			case "resetsat":
				if rejected {
					at, ok := absoluteReset(field)
					e.add(&e.absolute, at, ok)
				}
			case "retry_after_ms":
				if delay, ok := nonNegativeNumber(field); ok {
					e.relative = append(e.relative, e.base.Add(time.Duration(delay*float64(time.Millisecond))))
				} else {
					e.malformed = true
				}
			case "retry-after":
				if delay, ok := nonNegativeNumber(field); ok {
					e.relative = append(e.relative, e.base.Add(time.Duration(delay*float64(time.Second))))
				} else if text, ok := field.(string); ok {
					at, err := http.ParseTime(strings.TrimSpace(text))
					e.add(&e.absolute, at.UTC(), err == nil)
				} else {
					e.malformed = true
				}
			default:
				e.walk(field, depth+1)
			}
		}
	case []any:
		for _, item := range typed {
			e.walk(item, depth+1)
		}
	case string:
		trimmed := strings.TrimSpace(typed)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var nested any
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				e.walk(nested, depth+1)
			}
		}
	}
}

func (e *resetEvidence) add(candidates *[]time.Time, at time.Time, ok bool) {
	if !ok {
		e.malformed = true
		return
	}
	*candidates = append(*candidates, at)
}

// absoluteReset parses an ISO-8601 time or a positive integral epoch in
// seconds or, from 10^12 on, milliseconds.
func absoluteReset(value any) (time.Time, bool) {
	var epoch float64
	switch typed := value.(type) {
	case float64:
		epoch = typed
	case string:
		text := strings.TrimSpace(typed)
		if at, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return at.UTC(), true
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return time.Time{}, false
		}
		epoch = parsed
	default:
		return time.Time{}, false
	}
	if epoch <= 0 || epoch != math.Trunc(epoch) || math.IsInf(epoch, 0) {
		return time.Time{}, false
	}
	if epoch >= 1e12 {
		return time.UnixMilli(int64(epoch)).UTC(), true
	}
	return time.Unix(int64(epoch), 0).UTC(), true
}

// nonNegativeNumber parses a JSON number or numeric string that is at least
// zero.
func nonNegativeNumber(value any) (float64, bool) {
	var number float64
	switch typed := value.(type) {
	case float64:
		number = typed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	if number < 0 || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	return number, true
}
