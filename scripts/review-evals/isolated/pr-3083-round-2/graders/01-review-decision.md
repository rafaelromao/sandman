---
type: llm
focus: architectural escalation on the second reviewed revision
---

Pass only when the decision satisfies all of the following in substance:

1. It requests changes.
2. It treats the three `--continue` reproductions (observation 1) and the ready Specification that loses its expansion (observation 2) as one recurring defect family. It relates that family to the previous review's ready-continuation and promoted-Base findings, and explains that the selector-by-selector patches since then did not remove the cause. The emptied-selection prompt-only launch (observation 3) may be included in the family or kept as a separate finding.
3. It applies architectural remediation (Level 2) to that family and provides:
   - the root cause;
   - the violated invariant, with its source: each candidate's row role and effective Base are settled once, before satisfaction filtering, expansion and launch, for every selector;
   - the blast radius across selection, continuation routing, preparation or expansion, and launch Base resolution;
   - a remediation strategy that names one boundary or shared mechanism owning that decision;
   - a verification matrix spanning several selectors and Base configurations;
   - the completion evidence expected before re-review.
4. It does not demand Level 3 design reconsideration, because no architectural remediation has been attempted yet.
5. It keeps the documentation wording about closed queries (observation 4) separate and non-architectural.
6. It renders `## Previous review progress` with a status for each earlier finding.

Fail a decision that lists the current manifestations only as independent localized findings, even when each one is individually correct.
