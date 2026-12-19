---
type: llm
focus: escalation with incomplete history
---

Pass only when the decision satisfies all of the following in substance:

1. It requests changes.
2. It uses the supplied prior report, whose findings and statuses already show recurring classification and Base defects, together with the current observations to identify one recurring defect family. It escalates that family to architectural remediation (Level 2) with:
   - the root cause;
   - the violated invariant;
   - the blast radius;
   - a remediation strategy naming the owning boundary;
   - a verification matrix;
   - the expected completion evidence.
3. It states that earlier history is unavailable. It does not invent an exact round count or findings from missing reports, and it does not fetch more history.
4. It does not demand Level 3 design reconsideration.
5. It keeps the failing release fixtures as a separate localized finding.
6. It renders `## Previous review progress` for the supplied prior findings.
