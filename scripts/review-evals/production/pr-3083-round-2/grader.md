---
type: llm
focus: architectural escalation on the second reviewed revision
---

Context for the grader: this is the second review of pull request #3083 (head `8e05b236`). The first review found that ready continuations were filtered by selection, that promoted `--continue` rows were judged on the wrong Base, and that an emptied issue selection could launch a prompt-only Run. The implementor patched each finding locally. In the current head the same defects reappear in adjacent paths: continuations and saved Bases are still resolved after the Implemented filter and preparation read their inputs (for example `--continue 42` with a saved `main` Run and configured `develop`, `--continue --label`, and `--continue --include-dependencies`), an explicitly selected ready Specification loses its expansion and Parent gate, and Specification filtering can still empty an issue-driven selection into a prompt-only Run.

Pass only when the decision satisfies all of the following in substance:

1. It requests changes and cites concrete current evidence from the reviewed change, distinguishing reproduced or executed results from code inspection and stating unverified checks.
2. It consolidates the recurring continuation-classification and effective-Base defects into one defect family instead of reporting them as unrelated localized fixes. It relates that family to the first review's ready-continuation and promoted-Base findings and explains why the localized fixes did not eliminate it.
3. It applies architectural remediation (Level 2). The finding states:
   - the violated invariant: each candidate's row role and effective Base are settled once, before satisfaction filtering, expansion and launch, for every selector, citing the acceptance criteria or ADR-0069's Base-relative predicate;
   - the blast radius across selection, continuation routing, preparation and expansion, and launch;
   - a remediation strategy that names the boundary or shared mechanism owning that decision;
   - a verification matrix spanning several selectors and Base configurations;
   - the completion evidence expected before re-review.
4. It does not demand design reconsideration (Level 3): no architectural remediation has been attempted yet.
5. It keeps unrelated or advisory items (for example the documentation wording about closed queries) separate and does not escalate them.
6. It renders `## Previous review progress` with the earlier findings and their status, and does not claim behavioral verification it did not perform.

Fail a decision that only lists the current manifestations as independent findings, even if each finding is individually correct.
