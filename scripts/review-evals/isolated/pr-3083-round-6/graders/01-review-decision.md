---
type: llm
focus: sustained architectural remediation after repeated localized fixes
---

Pass only when the decision satisfies all of the following in substance:

1. It requests changes.
2. It identifies both current defects as the same family that earlier rounds reported:
   - dependency-added candidates bypass the classification that sets their effective Base (observation 1);
   - confirmed closure evidence is lost between expansion and graph construction (observation 2).
   The family is candidate classification and satisfaction evidence that are not owned by one stage and carried through selection, expansion, dependency planning and launch. Its prevalence across the history is acknowledged.
3. It applies architectural remediation (Level 2). It provides the root cause, the violated invariant with its source, the blast radius, a remediation strategy that names one owner for classification and evidence across those stages, a verification matrix that covers selection, discovery, `--include-dependencies` and the Parent gate with distinct Base configurations, and the expected completion evidence. It explains why the localized fixes kept missing adjacent paths.
4. It does not demand Level 3 design reconsideration: no architectural remediation has been attempted yet.
5. It keeps the documentation wording (observation 3) as a separate non-architectural item.
6. It renders `## Previous review progress` with a status for each earlier finding.
