package events

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// The accessors below read one payload value each. A payload comes from memory
// or from a decoded log line, where every JSON number is a float64, and old or
// foreign lines can hold unexpected types. The accessors differ in what they
// make of those, and each caller depends on its own rule: do not swap one for
// another without checking the odd values in TestPayloadAccessors.

// PayloadString returns the text stored at key, and whether there is one.
func PayloadString(payload map[string]any, key string) (string, bool) {
	if payload == nil {
		return "", false
	}
	v, ok := payload[key]
	if !ok {
		return "", false
	}
	str, ok := v.(string)
	return str, ok
}

// PayloadText returns the text stored at key, or "" when there is none.
func PayloadText(payload map[string]any, key string) string {
	text, _ := PayloadString(payload, key)
	return text
}

// PayloadBool returns the boolean stored at key, and whether there is one. Any
// text counts as a boolean that is true only for "true".
func PayloadBool(payload map[string]any, key string) (bool, bool) {
	if payload == nil {
		return false, false
	}
	v, ok := payload[key]
	if !ok {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		return b == "true", true
	}
	return false, false
}

// PayloadFlag reports whether the boolean true is stored at key. Text never
// counts.
func PayloadFlag(payload map[string]any, key string) bool {
	flag, _ := payload[key].(bool)
	return flag
}

// ParsePayloadBool returns the boolean stored at key, or the one its text
// spells for strconv.ParseBool, and whether there is one.
func ParsePayloadBool(payload map[string]any, key string) (bool, bool) {
	if payload == nil {
		return false, false
	}
	v, ok := payload[key]
	if !ok {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(b))
		if err == nil {
			return parsed, true
		}
	}
	return false, false
}

// PayloadInt returns the whole number stored at key, and whether there is one.
// It rejects text, fractions and out-of-range numbers. The float64 2^63 slips
// through, because math.MaxInt rounds up to it in the comparison.
func PayloadInt(payload map[string]any, key string) (int, bool) {
	if payload == nil {
		return 0, false
	}
	v, ok := payload[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		if n > int64(math.MaxInt) || n < int64(math.MinInt) {
			return 0, false
		}
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		if n != math.Trunc(n) {
			return 0, false
		}
		if n > float64(math.MaxInt) || n < float64(math.MinInt) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		if i > int64(math.MaxInt) || i < int64(math.MinInt) {
			return 0, false
		}
		return int(i), true
	}
	return 0, false
}

// ParsePayloadInt returns the number stored at key, or the decimal one its text
// spells, and whether there is one. It cuts off a fraction, and it does not
// know json.Number, which the event log never produces.
func ParsePayloadInt(payload map[string]any, key string) (int, bool) {
	if payload == nil {
		return 0, false
	}
	v, ok := payload[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int8:
		return int(n), true
	case int16:
		return int(n), true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint8:
		return int(n), true
	case uint16:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case float32:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}
