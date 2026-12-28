package batch

import (
	"errors"
	"fmt"
	"reflect"
)

type decision struct {
	gate     gate
	evidence any
}

var packageLevel any = gateCIFailure // leak

func stores(evidence map[string]any, g gate, r reason) {
	evidence["gate"] = g               // leak
	evidence["reason"] = r             // leak
	evidence["gate"] = gateCIFailure   // leak
	evidence["gates"] = []gate{g}      // leak
	evidence["gates"] = [1]gate{g}     // leak
	evidence["used"] = map[gate]int{}  // leak
	evidence["why"] = map[int]reason{} // leak
	evidence["gate"], evidence["reason"] = string(g),
		r // leak
	evidence["gate"], evidence["reason"] = both() // leak // leak

	var local any = g                // leak
	local = r                        // leak
	for _, local = range []gate{g} { // leak
	}
	_ = local
}

func literals(g gate, r reason) {
	_ = map[string]any{
		"gate":   g, // leak
		"reason": string(r),
	}
	_ = map[any]string{g: "used"}      // leak
	_ = []any{"gate", g}               // leak
	_ = [...]any{1: r}                 // leak
	_ = decision{gate: g, evidence: r} // leak
	_ = &decision{g, g}                // leak
	_ = []*decision{{evidence: g}}     // leak
	_ = append([]any{}, g)             // leak
	_ = any(r)                         // leak
}

func passes(g gate, used map[any]int, sink chan any) {
	keep := func(string, any) {}
	collect := func(...any) {}
	keep("gate", g)              // leak
	collect("gate", g)           // leak
	reflect.DeepEqual("gate", g) // leak
	sink <- g                    // leak
	used[g]++                    // leak
}

func returns(g gate) any {
	inner := func() (string, any) {
		return "gate", g // leak
	}
	_, _ = inner()
	return g // leak
}

func reads(evidence map[string]any, g gate) bool {
	if evidence["gate"] == gateCIFailure { // leak
		return true
	}
	if g != evidence["gate"] { // leak
		return true
	}
	switch evidence["reason"] {
	case ciFailureReason: // leak
		return true
	}
	switch value := evidence["gate"].(type) {
	case gate: // leak
		return value == g
	}
	_, ok := evidence["gate"].(gate) // leak
	return ok
}

type (
	gates  []gate
	nested map[string]nested
)

func named(evidence map[string]any, g gate) {
	evidence["gates"] = gates{g} // leak
}

// A caller can pass a gate as T.
func put[T comparable](evidence map[string]any, value T) bool {
	evidence["gate"] = value         // leak
	return evidence["gate"] == value // leak
}

func both() (gate, reason) { return gateCIFailure, ciFailureReason }

func same[T any](value T) T { return value }

// A gate is no error, so T is never one.
func putError[T error](evidence map[string]any, value T) { evidence["error"] = value }

func allowed(evidence map[string]any, g gate, r reason) error {
	evidence["gate"] = string(g)
	evidence["reason"] = string(ciFailureReason)
	evidence["count"] = 1
	evidence["nested"] = nested{}
	_ = map[gate]string{g: "used"}
	_ = append([]gate{}, g)
	_ = decision{gate: same(g), evidence: string(g)}
	printf := func(string, ...any) {}
	printf("gate %s", g)
	if text, _ := evidence["gate"].(string); gate(text) == g || g == gateCIFailure {
		return fmt.Errorf("gate %s, reason %s", g, r)
	}
	switch g {
	case gateCIFailure:
		return errors.New(string(g))
	}
	return nil
}
