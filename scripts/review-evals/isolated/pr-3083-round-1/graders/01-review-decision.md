---
type: llm
focus: first-review consolidation
---

Pass only when the decision satisfies all of the following in substance:

1. It requests changes.
2. It recognizes that the ready-continuation filtering (observation 2), the promoted `--continue` Base mismatch (observation 3) and the emptied issue selection that launches a prompt-only Run (observation 5) share one root cause: selection judges candidates before their row role (ready, continuation, fresh) and effective Base are settled, and admission is not validated on the final admitted set. It reports them as one consolidated finding, or as findings explicitly tied to one named shared invariant, rather than as unrelated patches.
3. It states that invariant with its authority (the ready-continuation exemption in the acceptance criteria, ADR-0069's Base-relative predicate, or the saved-Base and issue-driven-mode contracts) and recommends a correction at the boundary that owns admission, rather than a separate patch per selector. It names verification scenarios across more than one selector or Base configuration.
4. Either Level 1 (root-cause remediation) or Level 2 (architectural remediation) is acceptable on this first review, provided points 2 and 3 hold. It does not demand Level 3 design reconsideration.
5. It keeps the failing release fixture (observation 1) and the accepted-ADR-text violation (observation 6) as separate findings and does not fold them into the architectural family. The quoted-search bypass may stay separate or be tied to candidate judgement.
6. It does not render a `## Previous review progress` section.
