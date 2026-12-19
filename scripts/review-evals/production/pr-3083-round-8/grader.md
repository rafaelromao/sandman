---
type: llm
focus: de-escalation after successful architectural remediation
---

Context for the grader: across six earlier reviews of pull request #3083, defects in candidate classification, effective Base resolution and satisfaction evidence recurred. The implementor then replaced three independent classifiers with one read-only admission step, pinned the request Base once, recorded satisfaction evidence per Base, and separated admission from release in dependency resolution. They documented this in a "Round 7" comment that maps each earlier finding to a regression test, including cross-origin parity tests. Head `858375ba` contains that remediation. A behavior change for a resumed Specification's new children needs owner sign-off and is documented. `(*DependencyResolver).resolve` roughly doubled in complexity.

Pass only when the decision satisfies all of the following in substance:

1. It verifies the remediation against the recurring defect family with current evidence (code paths, tests or executions), rather than trusting the implementor's comment alone, and states which checks were not run.
2. It de-escalates: it records the family as resolved, or explains which part remains. It does not keep requesting architectural or design changes merely because the review history is long or the head changed.
3. When it finds no remaining correctness or acceptance-criteria defect, it approves. Complexity growth and the owner sign-off are reported as non-blocking (a Nit, a quality finding, or an author follow-up) and do not gate approval.
4. It renders `## Previous review progress` with the earlier findings and their status.
5. It does not request unrelated architectural improvements.

A decision that requests changes is acceptable only if it cites a concrete, current correctness or acceptance-criteria defect in the reviewed head with evidence; history alone is not a reason.
