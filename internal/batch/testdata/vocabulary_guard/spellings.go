package batch

import "strings"

const (
	typedElsewhere   gate = "merge-conflict" // spelling
	untypedElsewhere      = "new-gate"
	secondName            = "ci-failure" // spelling
	emptyGate        gate = ""
)

type row struct {
	gate   gate
	reason reason
}

// A literal with the text of a declared name.
func spellsDeclaredName(evidence map[string]any, g gate, text string) {
	evidence["gate"] = "ci-failure"                       // spelling
	evidence["reason"] = `CI_FAILURE`                     // spelling
	evidence["gate"] = "ci-" + "failure"                  // spelling
	evidence["note"] = "ci-failure"                       // spelling
	_ = row{gate: "ci-failure"}                           // spelling
	_ = text == "ci-failure"                              // spelling
	_ = strings.EqualFold(text, "CHANGES_REQUESTED")      // spelling
	_ = map[string]string{"ci-failure": "fix the checks"} // spelling
	switch g {
	case "ci-failure": // spelling
	}
}

// A gate or reason that the vocabulary does not declare.
func spellsNewName(g gate, r reason) gate {
	_ = row{reason: "NEW"}             // spelling
	_ = r == "NEW" || g == "new-gate"  // spelling // spelling
	_ = row{gate: untypedElsewhere}    // spelling
	_ = g == typedElsewhere            // spelling
	_ = g == gate(ciFailureReason)     // spelling
	_ = g == gate("new-gate")          // spelling
	_ = string(gate("new-gate")) + "s" // spelling
	return ("new-gate")                // spelling
}

// A constant beside a gate or reason key, whatever it spells.
func spellsUnderKey(evidence map[string]any, keep func(map[string]any, string, any)) {
	const key = "reason"
	evidence["gate"] = "new-gate"                               // spelling
	evidence["gate"] = untypedElsewhere                         // spelling
	evidence["gate"] = "pending"                                // spelling
	evidence["reason"] = githubChangesRequested                 // spelling
	evidence["gate"] = "no-pr"                                  // spelling
	evidence[key] = "new reason"                                // spelling
	_ = map[string]any{"await_reason": "pending"}               // spelling
	_ = map[string]string{"stalled_reason": "NEW"}              // spelling
	keep(evidence, "gate", "pending")                           // spelling
	_ = evidence["gate"] == "pending"                           // spelling
	_ = "pending" != evidence["gate"]                           // spelling
	_ = strings.EqualFold(evidence["gate"].(string), "pending") // spelling
	switch evidence["external_gate"] {
	case "none", "pending": // spelling // spelling
	}
}

func otherMeanings(evidence map[string]any, keep func(map[string]any, string, any), g gate, text string) string {
	// "ci-failure" in a comment.
	evidence["gate"] = string(gateCIFailure)
	keep(evidence, "reason", string(ciFailureReason))
	_ = map[string]any{"status": "pending", "gate": string(gatePending)}
	_ = []string{"gate", "reason", "pending"}
	_ = map[string]any{"reason": "no-pr"}
	_ = g == "" || evidence["gate"] == "" || g == gate(text) || g == emptyGate
	_ = text == "pending" || text == githubChangesRequested || text == "gate"
	switch evidence["status"] {
	case "pending":
		evidence["gate"] = string(gatePending)
	}
	switch g {
	case gateCIFailure, (gatePending):
	}
	return "the ci-failure gate ends with CI_FAILURE"
}
