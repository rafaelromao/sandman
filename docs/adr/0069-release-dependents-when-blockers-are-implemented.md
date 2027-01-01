# ADR-0069: Release dependents when their blockers are implemented, not closed

## Status

accepted

## Context

ADR-0054 gated every dependent AgentRun on its blockers being `closed` on GitHub:
a successful in-batch blocker whose issue was still open finished its dependent
as `blocked`, and an external blocker counted only once it was closed. Selection
and Specification expansion skipped closed issues, and the Parent completion gate
waited for children to be closed. ADR-0061 then tried to make that gate
satisfiable on non-default bases by having Sandman close work items itself.

Both decisions treat GitHub issue closure as the meaning of "done" and make
Sandman responsible for it. Many teams keep an issue open after its pull request
merges: until QA signs it off, until a feature branch reaches the default
branch, until the change is deployed. For them Sandman closed items their
delivery flow expects to stay open and refused to start dependents whose
blockers were merged but intentionally open. Feature-branch initiatives were
hit hardest, because GitHub never closes an issue from a pull request that
targets a non-default branch. ADR-0061 was reverted for exactly that reason
and is recorded as `rejected`.

The open or closed state of a work item belongs to the team's delivery flow. What
Sandman can observe and rely on is narrower and stronger: whether the work
item's implementation pull request merged into the Run's Base branch.

## Decision

Separate **Implemented** from **closed** and let Implemented satisfy a
dependency.

- **Implemented, not closed, satisfies BlockedBy.** A work item is Implemented
  when its implementation pull request merged into the AgentRun's Base branch,
  whatever its open or closed state (see **Implemented** and **Base branch** in
  `CONTEXT.md`). A blocker is satisfied relative to a Base branch when it is
  Implemented into that base, or when it is closed (any close reason).
- **In-batch release.** Inside a Batch, terminal `success` is the evidence and it
  alone releases a dependent. The orchestrator no longer re-reads the blocker's
  GitHub issue state at the dependent start decision, so a blocker kept open by
  the delivery flow does not hold its dependent. A blocker that finished
  `failure` or `blocked` still finishes the dependent as `blocked` with the same
  `blocked_by` payload, an `aborted` blocker still cascades `run.aborted` with
  `aborted_by`, and a blocker that has not finished keeps the dependent queued.
  This restores the in-batch rule of ADR-0016.
- **Parent completion gate.** The in-memory edges from a retained Specification
  to its children use the same rule: the Specification starts once every accepted
  child succeeds in the batch, even while the children are still open. ADR-0047's
  closed-child filter is refined accordingly: a child leaves the gate when it is
  satisfied (Implemented or closed), not only when it is closed.
- **Success is base-checked.** A Run's terminal `success` means its merged pull
  request carries the closing reference and targets the Run's Base branch (an
  unset Base branch is the repository's default branch). A merge into any other
  base is a permanent failure with `merged-pr-base-mismatch`, and a merged pull
  request whose base cannot be read is not accepted. This is what makes terminal
  `success` sufficient evidence of Implemented. A Run that reports its work item
  already resolved reaches `success` without a merge of its own, in one of two
  ways. When the verification oracle confirms the work against the Base branch,
  the evidence is read from the base itself. When the oracle abstains and no open
  pull request exists for the branch, the agent's own report stands, as it did
  before this decision. That second case is the only `success` that no check
  against the Base branch backs, and dependents are now released on it too,
  where the closure re-read used to hold them while the issue stayed open.
  Making an abstaining oracle non-success is a separate decision.
- **One satisfied predicate.** External blockers, the pre-launch external
  recheck, the Parent completion gate's child filter, Specification child
  filtering and issue selection use the same predicate (Implemented into the
  Base branch, or closed) instead of "closed". Inside a batch the terminal
  status stands in for the lookup.
- **Implemented lookup.** Recognising an Implemented work item outside the
  current batch needs one new GitHub client capability: for a Base branch and a
  set of work items, which merged pull request implements each item into that
  base. It uses one GraphQL request per bounded group of items, combining each
  item's native closing links (including closed pull requests) with pull
  requests that cross-reference it. A pull request counts only when it is
  merged, its base equals the Base branch, and it holds a native closing link
  to the item or carries a body closing reference to it under the existing
  closing-reference rules. This widens ADR-0049's narrow GraphQL exception from
  merged pull-request closing-reference enrichment to this lookup. ADR-0004
  stays authoritative for native dependency queries.
- **Sandman never closes work items or edits dependency relationships.** The
  GitHub client has no issue-closing capability, no skill closes an item, and the
  already-resolved path closes nothing. The pull request body keeps its closing
  reference as the link that identifies the work item the pull request
  implements; whether GitHub closes the item on a merge into the default branch
  is the repository's own "Auto-close issues with merged linked pull requests"
  setting, and closing keywords never go in commit messages. GitHub's native
  "Blocked" badge describes delivery, which the team owns, and Sandman leaves it
  alone.
- **No event changes.** No new event type or payload field. `run.blocked` and
  `run.aborted` keep their payloads, and a lookup error fails closed exactly
  where the former closure checks failed closed.

Delivery is incremental. The in-batch release and the Parent completion gate
land first, because terminal `success` already carries the evidence. The
remaining changes are tracked under #2977: #2982 adds the Implemented lookup
and the shared satisfied predicate for external blockers (landed: dependency
resolution and the pre-launch recheck use it), and #2983 applies that predicate
to selection and to Specification child expansion. Until it lands, that path
keeps its `closed` check. Making an abstaining verification
oracle non-success, named under "Success is base-checked", has no issue of its
own; it is recorded here as a deliberate separate decision, not as deferred
work this change depends on.

> **Later change (annotated 2026-12-13, #2983):** Selection and Specification
> expansion now skip Implemented work items as well as closed ones; ready
> continuations remain exempt.

ADR-0054 is superseded by this ADR. ADR-0061 stays `rejected`. ADR-0016's
in-batch rule is restored; ADR-0054's external-blocker closure check is replaced
by the shared predicate for dependency resolution and the pre-launch recheck
(#2982) and remains in force only for the paths #2983 has yet to change.

> **Later change (annotated 2026-12-13, #2983):** Selection and Specification
> expansion now use the satisfied predicate for fresh work.

> **Later change (annotated 2026-12-16, #2983):** Every candidate, whether
> selected, discovered as a Specification child or added by
> `--include-dependencies`, is judged against the Base branch its Run would
> execute on, and one request Base serves every row without a Base of its own.
> Selection settles that request Base before it judges or expands anything,
> and launch uses it unchanged. Whether a candidate needs a Run of its own is
> decided on its own Base; whether it releases a dependent is decided on the
> dependent's Base, so `--include-dependencies` leaves out a blocker that is
> Implemented where it would run but not where its dependent runs, and the
> dependent stays blocked. A closure a live read confirms during the command
> satisfies a work item on every Base, even where an older issue snapshot
> still reads it as open; absence from an open-issue search is not such a
> confirmation. The pre-launch recheck still reads GitHub again.

> **Later change (annotated 2027-01-01, #3250):** A branch can receive work
> through another branch, or be recreated without work once merged into it.
> The shared predicate still requires a merged pull request in the same
> repository with a native closing link or a closing reference in its body.
> It checks the current remote Base branch for that pull request's merge
> result. An ancestor or equal commit counts even after a revert. This keeps
> later edits from scheduling the original work again; track rework separately.
> Without ancestry, a clean replay of the complete, nonempty change must leave
> the Base tree unchanged. This recognizes cherry-picks, split changes and
> larger squashes. Conflicts and partial matches do not qualify.
>
> The change replayed is the pull request head's, from its merge base with the
> merge result's first parent: GitHub's `baseRefOid` can stay behind when the
> base moves before the merge.
>
> The pre-launch check reads the dependent's remote Base again. Unavailable
> evidence fails the lookup, unless another pull request for the same work item
> proves inclusion. Closed issues, in-batch `success`, ready continuations and
> the strict target check for a Run's own pull request
> (`merged-pr-base-mismatch`) keep their existing rules.

> **Later change (annotated 2027-01-01, #3255):** A dependency or a Run is
> judged by whether the implementation code is on the Run's Base branch, not by
> the branch a pull request targeted or by the issue being closed. A Run's own
> merged closing pull request that targets another branch now succeeds when the
> issue is Implemented on the Run's Base; it fails with `merged-pr-base-mismatch`
> only when the code is not there or the lookup cannot be read, and the
> completion diagnostic then carries `evidence_error`. A Run that ends `success`
> on a closed work item without a merged pull request of its own is judged like a
> closed blocker, unless the verification oracle verified the work on the Base. A
> closed external blocker
> is satisfied when no merged pull request closes it (nothing to check), or one
> of them targeted the Base (trusted without reading history), or the change is
> Implemented on the Base; otherwise it keeps the dependent blocked and
> `--include-dependencies` does not run it. Closed Specification children
> outside the batch gate their parent by the same rule. Selection and
> Specification expansion still skip closed work items.

## Consequences

### Positive

- A dependent starts as soon as its in-batch blockers succeed, regardless of
  GitHub closure latency or a deliberately open blocker issue.
- Dependency chains work on feature branches: a blocker merged into the feature
  branch releases its dependents before the feature branch reaches the default
  branch.
- The team's QA, release and deployment gates stay authoritative over the
  work item's open or closed state.
- Dependency outcomes stay terminal and diagnosable: a blocked row always carries
  `blocked_by` (or `aborted_by`) and `batch_id`.

### Negative

- A dependent starts even when a human wanted to hold it by leaving the blocker
  issue open. That intent has to be expressed by not co-scheduling the dependent,
  or by a real failure of the blocker.
- Correctness of the release now rests entirely on `success` meaning Implemented;
  the base check in completion verification must stay strict.
- Once the shared predicate reaches selection, rework on an already Implemented
  work item will go into a new work item, because Sandman will skip Implemented
  items the way it skips closed ones. Until then selection still skips only
  closed items.

  > **Later change (annotated 2026-12-13, #2983):** Rework now goes into a new
  > work item; fresh Implemented items are skipped during selection and expansion.

- GitHub's "Blocked" badge can persist on a dependent after Sandman has started
  it, until the team closes the blocker.

### Neutral

- Regression coverage for the in-batch release lives in
  `TestRunBatch_InBatchBlockerSuccessWithOpenIssue_LaunchesDependent`,
  `TestRunBatch_InBatchBlockerSuccessReleasesDependentWhenIssueOpen`,
  `TestRunBatch_RetainedSpecificationStartsAfterOpenChildrenSucceed` and
  `TestWaitingContract_DependencyAdmissionRequiresTerminalSuccessOnly` in
  `internal/batch`, and `TestRun_PreparedGraphReleasesParentsAfterChildSuccessWithOpenIssue`
  in `internal/cmd`. The failure, blocked, aborted and queued-until-terminal
  suites are unchanged, and `TestDependencyBlockEvidenceSurvivesOverrideE2E` now
  grounds its blocked evidence in a blocker that finished `failure`.
- `CONTEXT.md` BlockedBy, In-batch blocker and Parent completion gate, the run
  state machine, and the monitoring, workflows and commands guides describe the
  new rule.
