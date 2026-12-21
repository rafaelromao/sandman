// Package reviewpub owns the machine-readable contract of a review decision
// published by Sandman's own review daemon: the publication identity that
// binds the published comment to one review request (trigger revision) and
// one reviewed head, and the verdict the daemon read from the reviewer's
// closed-set `## Decision` token.
//
// The daemon writes both; the implementation lifecycle reads them. A verdict
// is additive evidence: bodies without a publication identity, or with an
// unknown verdict, keep being interpreted by the lifecycle's prose rules.
package reviewpub

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Verdict is the reviewer's closed-set decision.
type Verdict string

const (
	Unknown          Verdict = ""
	Approved         Verdict = "approved"
	ChangesRequested Verdict = "changes_requested"
)

const identityPrefix = "<!-- sandman-publication:"

var (
	identityLine = regexp.MustCompile(`(?m)^[ \t]*<!-- sandman-publication:([0-9a-f]{64}) -->[ \t]*$`)
	verdictLine  = regexp.MustCompile(`(?m)^[ \t]*<!-- sandman-verdict:(approved|changes_requested) -->[ \t]*$`)
	// A finding group or item labelled Blocking/Important, e.g. "### Important",
	// "- Blocking: …" or "- **Important** — …".
	severityItem = regexp.MustCompile(`(?i)^(?:#{1,6}|[-*+]|\d+[.)])?[ \t]*[*_]*(?:blocking|important)\b`)
	// A complete tally with no severe findings is not itself a finding.
	emptySeverityTally = regexp.MustCompile(`(?i)^Blocking:[ \t]*0\.[ \t]+Important:[ \t]*0\.[ \t]+Nit:[ \t]*[0-9]+\.$`)
)

// TriggerKey identifies one immutable revision of a review trigger comment.
// It is the request half of the publication identity.
func TriggerKey(commentID string, updatedAt time.Time) string {
	commentID = strings.TrimSpace(commentID)
	if updatedAt.IsZero() {
		return commentID
	}
	return fmt.Sprintf("%s@%d", commentID, updatedAt.UTC().UnixNano())
}

// Identity is the invisible publication identity line (with its trailing
// newline) for a decision answering triggerKey at head.
func Identity(triggerKey, head string) string {
	identity := sha256.Sum256([]byte(triggerKey + "\x00" + strings.ToLower(strings.TrimSpace(head))))
	return identityPrefix + fmt.Sprintf("%x", identity[:]) + " -->\n"
}

// Body renders a published decision: the decision text unchanged, the
// verdict marker when the decision carries a closed-set verdict, and the
// publication identity as the final line.
func Body(decision, triggerKey, head string) string {
	if verdictLine.MatchString(decision) || identityLine.MatchString(decision) {
		// The reviewer cannot pre-stamp its own trailer.
		decision = StripMarkers(decision)
	}
	body := strings.TrimRight(decision, "\n") + "\n\n"
	if marker := Marker(DecisionVerdict(decision)); marker != "" {
		body += marker + "\n"
	}
	return body + Identity(triggerKey, head)
}

// Marker is the machine-readable verdict line, or "" for an unknown verdict.
func Marker(verdict Verdict) string {
	if verdict != Approved && verdict != ChangesRequested {
		return ""
	}
	return "<!-- sandman-verdict:" + string(verdict) + " -->"
}

// Published reports whether body ends with a daemon publication identity.
//
// It is deliberately strict: unlike PublishedVerdict it does not tolerate a
// host-appended footer block. The delegated-review gates that call it
// (request-scoped response classification, the review timeout evidence and
// informal feedback) keep their evidence rules byte-for-byte; only blind
// review reads publications through the tolerant predicates.
func Published(body string) bool {
	_, ok := publishedVerdict(body)
	return ok
}

// Answers reports whether body is the daemon's publication for exactly the
// trigger revision triggerKey at head.
func Answers(body, triggerKey, head string) bool {
	want := strings.TrimSpace(Identity(triggerKey, head))
	for _, line := range identityLine.FindAllString(body, -1) {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// PublishedVerdict returns the verdict of a daemon publication: its verdict
// marker when present, otherwise its closed-set Decision token. ok is false
// for a body that is not a daemon publication.
//
// A host-appended footer block (TrimHostSuffix) is not part of the
// publication: the verdict is read from what precedes it, so a managed sandbox
// that rewrites published comments does not turn an approval into an unknown
// verdict. The footer can never supply a trailer or identity of its own, and a
// host-rewritten publication is trusted only through its stamped trailer: the
// marker must sit directly before the identity line, with nothing between the
// trailer, the identity line and the block. Without the trailer the verdict is
// Unknown; the Decision-token fallback below is for bodies exactly as the
// daemon wrote them.
//
// Only the publication helper, which holds the intended body, can tell that the
// text before the trailer is unmodified. These predicates judge the shape.
func PublishedVerdict(body string) (Verdict, bool) {
	trimmed, hostFooter := TrimHostSuffix(body)
	if hostFooter {
		return trailerVerdict(trimmed)
	}
	return publishedVerdict(body)
}

// PublishedVerdictExact is PublishedVerdict without host-footer tolerance: the
// verdict of a publication exactly as stored. The delegated-review gates read
// daemon publications through it, so a footer a host appended to a daemon
// report neither turns it into a published verdict nor into an approval
// override; the delegated evidence rules do not change with this tolerance.
func PublishedVerdictExact(body string) (Verdict, bool) {
	return publishedVerdict(body)
}

// publishedVerdict is PublishedVerdict without host-footer tolerance.
func publishedVerdict(body string) (Verdict, bool) {
	verdict, published := trailerVerdict(body)
	if !published || verdict != Unknown {
		return verdict, published
	}
	return DecisionVerdict(StripMarkers(body)), true
}

// trailerVerdict reads only the daemon's trailer: the marker line directly
// before the final identity line. A marker anywhere else is quoted or forged
// text. A publication without the trailer has the Unknown verdict.
func trailerVerdict(body string) (Verdict, bool) {
	lines := nonEmptyLines(body)
	if len(lines) == 0 || !identityLine.MatchString(lines[len(lines)-1]) {
		return Unknown, false
	}
	if len(lines) >= 2 {
		if match := verdictLine.FindStringSubmatch(lines[len(lines)-2]); match != nil {
			return Verdict(match[1]), true
		}
	}
	return Unknown, true
}

func nonEmptyLines(body string) []string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// ReportVerdict identifies a Sandman review report among prior pull-request
// comments: report is true when a line carries a publication identity, and
// verdict is the last verdict marker line, if any. It labels review history
// for the next reviewer and is never approval evidence; the blind review
// helper applies the same line rules.
func ReportVerdict(body string) (verdict Verdict, report bool) {
	for _, line := range strings.Split(body, "\n") {
		if identityLine.MatchString(line) {
			report = true
		}
		if match := verdictLine.FindStringSubmatch(line); match != nil {
			verdict = Verdict(match[1])
		}
	}
	return verdict, report
}

// StripMarkers removes the invisible publication lines from body.
func StripMarkers(body string) string {
	return verdictLine.ReplaceAllString(identityLine.ReplaceAllString(body, ""), "")
}

// DecisionVerdict reads the single `## Decision` section of a review report.
// Only the closed tokens APPROVED and CHANGES_REQUESTED, alone on the
// decision line, are verdicts. An APPROVED decision whose Findings label a
// Blocking or Important finding contradicts itself and is Unknown, so the
// prose rules decide; explicit empty entries such as "Blocking findings: none"
// are not findings.
func DecisionVerdict(body string) Verdict {
	verdict := Unknown
	decisions := 0
	contradicted := false
	section := ""
	pendingDecision := false
	pendingGroup := false
	findingsLevel := 0
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			level := len(line) - len(strings.TrimLeft(line, "#"))
			heading := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if section == "findings" && severityItem.MatchString(heading) {
				// A severity group nested under Findings stays in that section;
				// it is a finding unless its first entry says there is none.
				pendingGroup = true
				continue
			}
			if name, _ := splitHeading(heading); section == "findings" && level > findingsLevel && !strings.EqualFold(name, "decision") {
				// Any deeper heading (for example "### Spec") stays inside
				// Findings, so its labelled findings still count.
				if pendingGroup {
					contradicted = true
					pendingGroup = false
				}
				continue
			}
			if pendingGroup {
				contradicted = true
			}
			section, pendingDecision, pendingGroup = "", false, false
			switch name, inline := splitHeading(heading); strings.ToLower(name) {
			case "decision":
				section = "decision"
				decisions++
				if inline != "" {
					verdict = decisionToken(inline)
				} else {
					pendingDecision = true
				}
			case "findings":
				section = "findings"
				findingsLevel = level
			}
			continue
		}
		if line == "" {
			continue
		}
		switch section {
		case "decision":
			if pendingDecision {
				verdict = decisionToken(line)
				pendingDecision = false
			}
		case "findings":
			if pendingGroup {
				pendingGroup = false
				if !emptyFinding(line) {
					contradicted = true
				}
				continue
			}
			if emptySeverityTally.MatchString(line) {
				continue
			}
			if loc := severityItem.FindStringIndex(line); loc != nil {
				rest := line[loc[1]:]
				if strings.Trim(rest, "*_:-–— \t") == "" {
					// A bare label introduces its entries.
					pendingGroup = true
				} else if !emptyFinding(rest) {
					contradicted = true
				}
			}
		}
	}
	if pendingGroup {
		contradicted = true
	}
	if decisions != 1 {
		return Unknown
	}
	if verdict == Approved && contradicted {
		// An APPROVED decision beside a labelled severe finding is unsure:
		// the trailer carries no verdict and the prose rules decide.
		return Unknown
	}
	return verdict
}

// emptyFinding reports an explicit empty severity entry such as
// "Blocking: none" or a group whose only entry is "None.".
func emptyFinding(text string) bool {
	text = strings.ToLower(strings.TrimSpace(text))
	for {
		trimmed := strings.TrimSpace(strings.Trim(text, "*_:-–—/()[] \t."))
		for _, word := range []string{"blocking", "important", "findings", "finding", "issues", "issue", "items", "item", "or", "and"} {
			if strings.HasPrefix(trimmed, word) && (len(trimmed) == len(word) || strings.ContainsAny(trimmed[len(word):len(word)+1], " :-–—/()*_.,")) {
				trimmed = trimmed[len(word):]
			}
		}
		trimmed = strings.TrimSpace(strings.Trim(trimmed, "*_:-–—/()[] \t.,"))
		if trimmed == text {
			break
		}
		text = trimmed
	}
	switch text {
	case "none", "n/a", "0", "", "no", "nothing":
		return true
	}
	return false
}

func splitHeading(heading string) (string, string) {
	for _, name := range []string{"Decision", "Findings"} {
		if len(heading) < len(name) || !strings.EqualFold(heading[:len(name)], name) {
			continue
		}
		rest := heading[len(name):]
		if rest == "" {
			return name, ""
		}
		if strings.ContainsAny(rest[:1], ":-\t ") {
			return name, strings.TrimSpace(strings.TrimLeft(rest, ":-\t "))
		}
	}
	// Severity groups nested under a Findings heading stay in that section.
	return heading, ""
}

func decisionToken(text string) Verdict {
	token := strings.Trim(strings.TrimSpace(text), "*_` .")
	switch strings.ToUpper(token) {
	case "APPROVED":
		return Approved
	case "CHANGES_REQUESTED":
		return ChangesRequested
	}
	return Unknown
}
