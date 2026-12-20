package reviewpub

import (
	"reflect"
	"strings"
	"testing"
)

const completeApproval = `## Summary

Adds the encoder limit.
<!-- review-skill: sandman-code-review -->

## Standards

0 findings.

## Spec

0 findings.

## Quality check

Quality rules unavailable in this repository; no built-in quality-rule evaluation was applied.

## Findings

Escalation: Level 0 — none: the change is localized.

None.

## Suggested next steps

No author changes requested.

## Decision

**APPROVED**
`

const escalatedRequest = `## Summary

Three selectors classify rows independently.
<!-- review-skill: sandman-code-review -->

## Standards

0 findings.

## Spec

1 finding.

## Quality check

Quality rules unavailable in this repository; no built-in quality-rule evaluation was applied.

## Findings

**Escalation:** Level 2 — row admission: the same broken invariant surfaced in two revisions.

### Important

- **Rows are judged on one Base and run on another.**
  - Root cause: selection, expansion and launch resolve the Base separately.
  - Violated invariant: a row is judged on the Base it executes on.
  - Blast radius: selection, Specification discovery, dependency expansion and launch.
  - Remediation strategy: classify each candidate once and carry its effective Base.

## Suggested next steps

- Verification matrix: every selector against saved, configured and default Bases.
- Completion evidence: audited paths, decisions and test results before re-review.

## Decision

**CHANGES_REQUESTED**

## Previous review progress

- Ready continuations hit the filter — **partially addressed**.
`

func TestCheckContractAcceptsCompleteReports(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		prior bool
		level int
		want  Verdict
	}{
		{name: "first-review approval", body: completeApproval, level: 0, want: Approved},
		{name: "escalated change request with history", body: escalatedRequest, prior: true, level: 2, want: ChangesRequested},
		{name: "published body keeps its contract", body: Body(escalatedRequest, "7@1", "abc"), prior: true, level: 2, want: ChangesRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckContract(tc.body, tc.prior)
			if len(got.Gaps) != 0 || got.Verdict != tc.want || got.EscalationLevel != tc.level {
				t.Fatalf("CheckContract() = %+v, want verdict %q, level %d and no gaps", got, tc.want, tc.level)
			}
		})
	}
}

func TestCheckContractReportsEachGap(t *testing.T) {
	// The section order every #3083 report used: no Standards, no Spec and no
	// escalation assessment, which the stale review template never asked for.
	stale := `## Summary

Adds filtering.

## Quality check

### Scope

Mixed scope.

## Findings

### Important

- **Promoted rows are filtered against the wrong Base branch.**

## Suggested next steps

Separate ready rows before filtering.

## Decision

**CHANGES_REQUESTED**
`
	for _, tc := range []struct {
		name  string
		body  string
		prior bool
		want  []string
	}{
		{
			name: "stale template report",
			body: stale,
			want: []string{
				"missing section ## Standards",
				"missing section ## Spec",
				"missing the sandman-code-review marker; the reviewer may not have loaded the skill",
				"missing escalation assessment (`Escalation: Level <0-3>`) in ## Findings",
			},
		},
		{
			name:  "prior review without progress",
			body:  completeApproval,
			prior: true,
			want:  []string{"missing section ## Previous review progress although prior review exists"},
		},
		{
			name: "progress without prior review",
			body: escalatedRequest,
			want: []string{"unexpected section ## Previous review progress although no prior review exists"},
		},
		{
			name:  "escalated finding without its verification plan",
			body:  strings.Replace(strings.Replace(escalatedRequest, "Verification matrix", "Tests", 1), "Completion evidence", "Evidence", 1),
			prior: true,
			want:  []string{"Level 2 escalation lacks Verification matrix, Completion evidence"},
		},
		{
			name: "contradicted approval has no verdict",
			body: strings.Replace(completeApproval, "None.", "### Blocking\n\n- The limit is off by one.", 1),
			want: []string{"no unambiguous APPROVED or CHANGES_REQUESTED decision"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckContract(tc.body, tc.prior)
			if !reflect.DeepEqual(got.Gaps, tc.want) {
				t.Fatalf("gaps = %q, want %q", got.Gaps, tc.want)
			}
		})
	}
}

func TestCheckContractReadsEscalationOnlyFromFindings(t *testing.T) {
	body := strings.Replace(completeApproval, "Escalation: Level 0 — none: the change is localized.\n", "", 1)
	body = strings.Replace(body, "Adds the encoder limit.", "Adds the encoder limit.\n\nEscalation: Level 0 — none.", 1)
	body += "\n```markdown\n## Findings\nEscalation: Level 1\n```\n"
	got := CheckContract(body, false)
	if got.EscalationLevel != -1 || len(got.Gaps) != 1 || !strings.Contains(got.Gaps[0], "missing escalation assessment") {
		t.Fatalf("CheckContract() = %+v, want only the missing escalation assessment", got)
	}
}

func TestCheckContractAcceptsInlineDecisionAndHeadingSuffixes(t *testing.T) {
	body := strings.Replace(completeApproval, "## Decision\n\n**APPROVED**", "## Decision: APPROVED", 1)
	body = strings.Replace(body, "## Spec\n", "## Spec assessment\n", 1)
	if got := CheckContract(body, false); len(got.Gaps) != 0 || got.Verdict != Approved {
		t.Fatalf("CheckContract() = %+v, want an approval without gaps", got)
	}
	body = strings.Replace(completeApproval, "## Spec\n", "## Specification notes\n", 1)
	if got := CheckContract(body, false); !reflect.DeepEqual(got.Gaps, []string{"missing section ## Spec"}) {
		t.Fatalf("gaps = %q, want the Spec section reported missing", got.Gaps)
	}
}
