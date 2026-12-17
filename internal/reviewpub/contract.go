package reviewpub

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Contract is the mechanical shape of a reviewer decision checked against
// Sandman's default report contract. It never judges whether the reasoning in
// the report is sound; that is the job of a human or a semantic grader.
type Contract struct {
	Verdict Verdict
	// EscalationLevel is the level stated by the report's escalation
	// assessment, or -1 when the report states none.
	EscalationLevel int
	// Gaps lists every contract element the report is missing, in a stable
	// order. An empty list means the report is mechanically complete.
	Gaps []string
}

// RequiredSections are the top-level sections every default review report
// renders, in order. `## Previous review progress` is conditional and checked
// separately against the prior-review flag.
var RequiredSections = []string{"Summary", "Standards", "Spec", "Quality check", "Findings", "Suggested next steps", "Decision"}

// EscalatedElements are the labelled parts of an architectural (Level 2) or
// design-reconsideration (Level 3) finding that requests changes.
var EscalatedElements = []string{"Root cause", "Violated invariant", "Blast radius", "Remediation strategy", "Verification matrix", "Completion evidence"}

const previousReviewProgress = "Previous review progress"

// SkillMarker is the invisible line the code-review skill adds to every
// pull-request report. Only the skill asks for it, so a report without it was
// most likely written without loading the skill.
const SkillMarker = "<!-- review-skill: sandman-code-review -->"

var escalationLine = regexp.MustCompile(`(?i)^(?:[-*+][ \t]+)?[*_]*escalation[*_]*[ \t]*:[*_ \t]*level[ \t]*([0-3])\b`)

// CheckContract reports the gaps between body and the default review report
// contract. priorReview is the deterministic prior-review flag the reviewer
// received: the conditional `## Previous review progress` section must be
// present exactly when it is true.
func CheckContract(body string, priorReview bool) Contract {
	body = StripMarkers(body)
	sections := topLevelSections(body)
	contract := Contract{Verdict: DecisionVerdict(body), EscalationLevel: -1}
	for _, name := range RequiredSections {
		if _, ok := sections[strings.ToLower(name)]; !ok {
			contract.Gaps = append(contract.Gaps, "missing section ## "+name)
		}
	}
	_, hasProgress := sections[strings.ToLower(previousReviewProgress)]
	switch {
	case priorReview && !hasProgress:
		contract.Gaps = append(contract.Gaps, "missing section ## "+previousReviewProgress+" although prior review exists")
	case !priorReview && hasProgress:
		contract.Gaps = append(contract.Gaps, "unexpected section ## "+previousReviewProgress+" although no prior review exists")
	}
	if contract.Verdict == Unknown {
		contract.Gaps = append(contract.Gaps, "no unambiguous APPROVED or CHANGES_REQUESTED decision")
	}
	if !strings.Contains(body, SkillMarker) {
		contract.Gaps = append(contract.Gaps, "missing the sandman-code-review marker; the reviewer may not have loaded the skill")
	}
	findings := sections["findings"]
	for _, line := range strings.Split(findings, "\n") {
		if match := escalationLine.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			contract.EscalationLevel, _ = strconv.Atoi(match[1])
			break
		}
	}
	if contract.EscalationLevel < 0 {
		contract.Gaps = append(contract.Gaps, "missing escalation assessment (`Escalation: Level <0-3>`) in ## Findings")
	}
	if contract.EscalationLevel >= 2 && contract.Verdict == ChangesRequested {
		remediation := strings.ToLower(findings + "\n" + sections["suggested next steps"])
		var missing []string
		for _, element := range EscalatedElements {
			if !strings.Contains(remediation, strings.ToLower(element)) {
				missing = append(missing, element)
			}
		}
		if len(missing) > 0 {
			contract.Gaps = append(contract.Gaps, fmt.Sprintf("Level %d escalation lacks %s", contract.EscalationLevel, strings.Join(missing, ", ")))
		}
	}
	return contract
}

// topLevelSections maps each recognised `## ` heading to its text, skipping
// fenced code. Headings are matched case-insensitively by name, and a heading
// may carry inline text after a separator, such as `## Decision: APPROVED`.
func topLevelSections(body string) map[string]string {
	known := append(append([]string(nil), RequiredSections...), previousReviewProgress)
	sections := map[string]string{}
	current := ""
	fenced := false
	var text strings.Builder
	flush := func() {
		if current != "" {
			sections[current] += text.String()
		}
		text.Reset()
	}
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
		}
		if !fenced && strings.HasPrefix(line, "## ") {
			flush()
			current = ""
			heading := strings.TrimSpace(strings.TrimPrefix(line, "## "))
			for _, name := range known {
				if rest, ok := cutFold(heading, name); ok && (rest == "" || strings.ContainsAny(rest[:1], ":-–— \t")) {
					current = strings.ToLower(name)
					if _, seen := sections[current]; !seen {
						sections[current] = ""
					}
					text.WriteString(strings.TrimLeft(rest, ":-–— \t") + "\n")
					break
				}
			}
			continue
		}
		text.WriteString(raw + "\n")
	}
	flush()
	return sections
}

func cutFold(text, prefix string) (string, bool) {
	if len(text) < len(prefix) || !strings.EqualFold(text[:len(prefix)], prefix) {
		return "", false
	}
	return text[len(prefix):], true
}
