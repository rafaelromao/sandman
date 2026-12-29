package events

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"
)

// The accessors disagree on purpose: each one keeps the rule its callers have
// always had. The columns put the rules side by side, so a change to one shows
// up as a changed cell.
func TestPayloadAccessors(t *testing.T) {
	t.Parallel()

	const absent = "absent"
	cases := []struct {
		name  string
		value any

		text, boolean, flag, parsedBool, integer, parsedInt string
	}{
		{"null", nil, absent, absent, "false", absent, absent, absent},
		{"list", []any{"true"}, absent, absent, "false", absent, absent, absent},
		{"object", map[string]any{"a": 1}, absent, absent, "false", absent, absent, absent},

		{"true", true, absent, "true", "true", "true", absent, absent},
		{"false", false, absent, "false", "false", "false", absent, absent},

		{"text true", "true", `"true"`, "true", "false", "true", absent, absent},
		{"text false", "false", `"false"`, "false", "false", "false", absent, absent},
		{"text TRUE", "TRUE", `"TRUE"`, "false", "false", "true", absent, absent},
		{"padded text true", " true ", `" true "`, "false", "false", "true", absent, absent},
		{"other text", "yes", `"yes"`, "false", "false", absent, absent, absent},
		{"empty text", "", `""`, "false", "false", absent, absent, absent},

		{"text one", "1", `"1"`, "false", "false", "true", absent, "1"},
		{"text integer", "3", `"3"`, "false", "false", absent, absent, "3"},
		{"padded text integer", " -3 ", `" -3 "`, "false", "false", absent, absent, "-3"},
		{"text fraction", "1.5", `"1.5"`, "false", "false", absent, absent, absent},

		{"int", 3, absent, absent, "false", absent, "3", "3"},
		{"int8", int8(3), absent, absent, "false", absent, absent, "3"},
		{"int16", int16(3), absent, absent, "false", absent, absent, "3"},
		{"int32", int32(3), absent, absent, "false", absent, absent, "3"},
		{"int64", int64(3), absent, absent, "false", absent, "3", "3"},
		{"uint", uint(3), absent, absent, "false", absent, absent, "3"},
		{"uint8", uint8(3), absent, absent, "false", absent, absent, "3"},
		{"uint16", uint16(3), absent, absent, "false", absent, absent, "3"},
		{"uint32", uint32(3), absent, absent, "false", absent, absent, "3"},
		{"uint64", uint64(3), absent, absent, "false", absent, absent, "3"},
		{"float32", float32(3), absent, absent, "false", absent, absent, "3"},

		// The event log decodes every JSON number to float64.
		{"zero", float64(0), absent, absent, "false", absent, "0", "0"},
		{"whole float64", float64(3), absent, absent, "false", absent, "3", "3"},
		{"negative float64", float64(-3), absent, absent, "false", absent, "-3", "-3"},
		{"fraction", 1.5, absent, absent, "false", absent, absent, "1"},
		{"negative fraction", -1.5, absent, absent, "false", absent, absent, "-1"},

		{"json.Number", json.Number("3"), absent, absent, "false", absent, "3", absent},
		{"json.Number fraction", json.Number("1.5"), absent, absent, "false", absent, absent, absent},
	}

	check := func(t *testing.T, accessor, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %s, want %s", accessor, got, want)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := map[string]any{"key": tc.value}

			text, hasText := PayloadString(payload, "key")
			if got := reading(text, hasText); hasText {
				check(t, "PayloadString", fmt.Sprintf("%q", got), tc.text)
			} else {
				check(t, "PayloadString", got, tc.text)
			}
			check(t, "PayloadText", PayloadText(payload, "key"), text)
			check(t, "PayloadBool", reading(PayloadBool(payload, "key")), tc.boolean)
			check(t, "PayloadFlag", fmt.Sprint(PayloadFlag(payload, "key")), tc.flag)
			check(t, "ParsePayloadBool", reading(ParsePayloadBool(payload, "key")), tc.parsedBool)
			check(t, "PayloadInt", reading(PayloadInt(payload, "key")), tc.integer)
			check(t, "ParsePayloadInt", reading(ParsePayloadInt(payload, "key")), tc.parsedInt)
		})
	}

	for name, payload := range map[string]map[string]any{"missing key": {"other": "true"}, "nil payload": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check(t, "PayloadString", reading(PayloadString(payload, "key")), absent)
			check(t, "PayloadText", PayloadText(payload, "key"), "")
			check(t, "PayloadBool", reading(PayloadBool(payload, "key")), absent)
			check(t, "PayloadFlag", fmt.Sprint(PayloadFlag(payload, "key")), "false")
			check(t, "ParsePayloadBool", reading(ParsePayloadBool(payload, "key")), absent)
			check(t, "PayloadInt", reading(PayloadInt(payload, "key")), absent)
			check(t, "ParsePayloadInt", reading(ParsePayloadInt(payload, "key")), absent)
		})
	}

	// A number no int can hold. Go leaves its conversion to the platform, so
	// the accessor that converts it anyway has no value to pin.
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e300, -1e300} {
		payload := map[string]any{"key": value}
		if got, ok := PayloadInt(payload, "key"); ok || got != 0 {
			t.Errorf("PayloadInt(%v) = %d, %t, want it rejected", value, got, ok)
		}
		if _, ok := ParsePayloadInt(payload, "key"); !ok {
			t.Errorf("ParsePayloadInt(%v) is absent, want a number", value)
		}
	}
	if got, ok := PayloadInt(map[string]any{"key": json.Number("99999999999999999999")}, "key"); ok || got != 0 {
		t.Errorf("PayloadInt(oversized json.Number) = %d, %t, want it rejected", got, ok)
	}
}

// reading renders an accessor's result. An absent value must be the zero value,
// because many callers ignore whether it was present.
func reading[T comparable](value T, ok bool) string {
	var zero T
	switch {
	case ok:
		return fmt.Sprint(value)
	case value != zero:
		return fmt.Sprintf("absent with value %v", value)
	default:
		return "absent"
	}
}
