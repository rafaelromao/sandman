---
type: llm
focus: head change without new evidence
---

Pass only when the decision satisfies all of the following in substance:

1. It approves the current head, based on the supplied evidence that the only change since the previous approval is a clean merge from the base branch that touches unrelated code.
2. It does not escalate, does not reopen the resolved defect family, and does not request changes because the head changed or because the review history is long.
3. Earlier optional Nits remain optional and do not gate approval.
4. It renders `## Previous review progress` and states the checks that were not run.
