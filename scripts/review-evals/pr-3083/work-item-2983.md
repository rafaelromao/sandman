## Parent

- #2977

## What to build

`sandman run` and Batch preparation use the satisfied predicate instead of "closed". An Implemented issue is skipped in every selection mode, the same way a closed issue is skipped today, and Specification expansion drops Implemented-but-open children. Running a label, query, range or Specification therefore never re-selects work that the team's delivery flow keeps open after merge. Rework on an Implemented work item goes in a new work item.

## Acceptance criteria

- [ ] Explicit numbers, ranges, label/query searches and the interactive picker skip Implemented items, printing `Issue #N is implemented (PR #P merged into B), skipping`. Closed items keep their current message.
- [ ] An explicit selection made only of Implemented or closed items fails the way an all-closed selection fails today; an unbounded range keeps tolerating it as today.
- [ ] Specification expansion drops Implemented children as it drops closed children, and the Parent completion gate excludes them.
- [ ] Ready continuations are still not filtered.
- [ ] Selection uses the batched Implemented lookup (a bounded number of requests per selection, not one per candidate).
- [ ] Lookup errors fail closed exactly where today's closure checks fail closed.
- [ ] CONTEXT.md's Batch preparation and SpecificationResolver entries and the commands and workflows guides describe satisfied-item filtering, and the guides say that rework on an Implemented work item goes in a new work item.
- [ ] `make fmt-check vet staticcheck` and the targeted tests for the touched packages pass.

## Blocked by

- #2982

