# Workflows

## Running specific issues

```bash
sandman run 42 43
```

Runs agents for issues #42 and #43. Issues run concurrently up to the `--parallel` limit.

## Running issue ranges

```bash
sandman run 42:45
```

Selects issues #42 through #45 — both bounds inclusive. Sandman resolves the requested issue numbers locally and can combine them with label/query filters:

```bash
sandman run 42:45 --label bug
```

Combines the range with a label filter while keeping only the requested issues.

You can also combine label and query filters directly:

```bash
sandman run --label bug --query "author:me"
```

Also supports omitting the lower bound to start from 1:

```bash
sandman run :10
```

Or an upper bound for open-ended ranges:

```bash
sandman run 42:
```

## Running by label

```bash
sandman run --label ready-for-agent
```

Selects all open issues with the given label and runs agents for each. Combine with positional arguments for a narrower selection:

```bash
sandman run 42:45 --label bug
```

## Running by query

```bash
sandman run --query "label:bug is:open"
```

Selects issues matching a GitHub search query. Any valid GitHub issue search query works.

## Skipping work items that are already done

Every selection mode skips a work item that no longer needs a Run: explicit numbers, ranges, `--label`, `--query` and the interactive picker, and the children of a Specification when Sandman expands it. Two kinds are skipped:

- **Closed** work items print `Issue #42 is closed, skipping`.
- **Implemented** work items, whose implementation is already present on the current remote tip of the Run's Base branch while the issue is still open, print `Issue #42 is implemented (PR #70 merged into main), skipping`. Inclusion is judged by evidence, not by branch names. A merged same-repository pull request that holds a native closing link to the work item or a body closing reference qualifies when its actual merge result is an ancestor of or equal to the Base tip; a later revert does not invalidate that historical evidence, while the source branch tip or an unmerged pull request head does not count. Otherwise the entire nonempty change qualifies only when replaying it on that Base is conflict-free and leaves the tree identical, which also covers cherry-picks, split commits and squash promotions; a partial application, a conflict, or a match on just the last commit of a multi-commit pull request does not qualify.

```bash
sandman run 41 42 43
```

If #41 is closed and #42 is Implemented, only #43 runs.

A selection that names only closed or Implemented work items fails with `all explicit issues are closed or implemented`, the same way a selection of only closed work items always has. An open-ended range such as `42:` tolerates it, and a label or query that finds nothing left reports `no issues selected`. The picker does not list Implemented work items. Closed results of a `--query` asking for `is:closed` or `state:closed` remain selectable; any open results are still filtered. The exception is a selection in which Sandman expands a Specification into new children: the closure check of that expansion covers the whole selection and drops every closed work item, so only open work runs.

A Specification keeps running when some of its children are skipped: a child whose implementation is already present on the Specification's Base branch under the evidence rules above, or a closed child whose closure that Base trusts — no merged pull request closed it, one that closed it targeted the Base, or the change is Implemented into that Base — leaves the batch and the Specification's completion gate stops waiting for it. A closed child whose closure that Base does not trust, or a child whose implementation is present only on another Base branch, such as a continued child saved on another Base, still holds the Specification back. If every child is skipped and none holds it back, the Specification runs on its own.

Each work item is judged against the current remote tip of the Base branch its Run would execute on. Continued rows keep their saved Base unless `--base-branch` replaces it, and ready continuations keep the Base of the Run they resume. Every other row, fresh or promoted from `--continue` to `--override`, executes on the request Base: the `--base-branch` flag; else, without `--continue`, `git.base_branch`; else the Base every selected row saved from its earlier Run, when they all saved the same one; else `git.base_branch`; else the repository's default branch, read at most once. A selection that only resumes earlier Runs on their own Bases never reads the default branch. Sandman settles the request Base from the selection before it judges or expands anything, so the Specification children and dependencies it adds later execute on that same Base. If Git or GitHub evidence is unavailable, or cannot say whether a work item's implementation is already present on that Base, or cannot name the default branch (set `git.base_branch` or pass `--base-branch`), the command fails instead of guessing, surfacing the underlying error. Ready continuations that resume earlier Runs are never filtered.

Because Sandman skips Implemented work items the way it skips closed ones, rework on an Implemented work item goes in a new work item.

## Running without an issue

```bash
sandman run --base-branch main --prompt "Return only OK."
```

When `sandman run` uses `--prompt` or `--template` without any issue selectors and the final prompt omits `{{ISSUE_NUMBER}}`, `{{ISSUE_TITLE}}`, and `{{ISSUE_BODY}}`, Sandman runs in prompt-only mode: it skips GitHub issue lookup, records `issue: null` in events and history, syncs the selected base branch before the run starts, and names the branch `<slug>-<timestamp>`.

## Watching runs in the browser

```bash
sandman portal
```

`sandman portal` gives you a repo-scoped view of current and recent runs. It rescans `.sandman/batches/` on each poll, so multiple Sandman instances in the same repository show up as they start. This is useful when you want to watch live output, review logs, and compare runs without jumping between terminals.

## Continuing a previous run

```bash
sandman run --continue 42
```

Reuses the existing branch for issue #42 and the stored `.sandman/task.md` from its worktree. Tunables (agent, model, parallel, retries, sandbox, container tunables, review command) come from current CLI flags / config defaults; `--prompt` and `--template` supplied alongside `--continue` do not replace the stored task, which remains the prompt source for the continued run.

## Managed review lifecycle

With the default (empty) review command, the implementor runs one blind review
round per head and publishes its report on the pull request; the runtime waits
only for current-head CI and trusts the newest current-head blind publication.
See [Blind review](reviews.md#blind-review-default) for the round, evidence and
runtime behavior. The rest of this section describes delegated review.

With a configured review command, `sandman run` delivers one guarded review
request and then owns the rest of the lifecycle. A parent run waits after the
request is confirmed, releasing execution capacity while the request is
observed. Current-head feedback resumes the same RunID for implementation;
after the changes are pushed, a new request starts a fresh review deadline.
Current-head approval plus green checks resumes merge work. A verified merge
finishes the parent without another agent launch, and dependents are admitted
as soon as the parent reaches terminal success, whether or not its work item
is still open.

Restart recovery reads the event log and wait record, revalidates the live
pull request and request-scoped evidence, and re-enters the same RunID. An
explicit abort ends the unfinished parent and its dependents and leaves no
recoverable continuation. Legacy review evidence is imported only when its
request and head match; the canonical record then becomes authoritative.

## Work item closure

Sandman never closes work items. A Run that finishes leaves the work item exactly
as your delivery flow left it, and that includes an already-resolved Run whose
completion was verified: it finishes with its verified outcome and the work item
stays open. The GitHub client Sandman uses has no way to close an issue.

Every pull request Sandman publishes still starts with a closing reference
(`Closes #N`, `Fixes #N` or `Resolves #N`). The reference links the pull
request to the work item it implements; Sandman requires it, repairs it on open
pull requests and verifies it at completion. Whether GitHub closes the work item
when the pull request merges into the default branch is the repository's own
**Auto-close issues with merged linked pull requests** setting, not Sandman's.
GitHub never closes an issue from a pull request that merges into another
branch, so a work item delivered through a feature branch stays open until your
flow closes it.

Teams that keep issues open after merge (until QA signs them off, until a feature
branch reaches the default branch, or until the change is deployed) turn that
setting off under Settings → General → Issues. Agents put closing keywords only
in the pull-request body, never in commit messages, so an issue does not close
later when a feature branch lands on the default branch through a merge commit
or a rebase.

## Status labels on work items

Because Sandman leaves work items open, an open issue does not tell you whether its pull request merged. Set `status_labels: true` (or answer yes in `sandman init`) and the runtime marks issue-driven work items for you:

- `sandman:implemented` is added when a Run finishes `success`: the implementation merged into the base branch. Sandman never removes it, and closing the work item stays up to your delivery flow.
- `sandman:needs-attention` is added when a Run fails, is blocked, or stalls in a continuity hold, and removed when the Run recovers, a new Run starts, the Run is aborted, or it later succeeds.

```bash
gh issue list --label sandman:needs-attention
gh issue list --label sandman:implemented --state open
```

The labels are informational and best-effort: Sandman never reads them back, so deleting or adding one by hand changes nothing about how it selects or finishes work. See [Configuration > Status labels](configuration.md#status-labels) for the full transition table.

## Cleaning up

```bash
sandman clean --all                 # Full cleanup: stale recovery + orphaned + archived + temp/image sweep
sandman clean --archived            # Remove archived batches
sandman clean --archived --dry-run  # Preview archived removals
sandman clean --stale               # Recover stale runs in dead batches (emits run.aborted)
sandman clean --orphaned            # Remove orphaned batch directories
```

`clean` always requires an explicit mode flag (`--all`, `--archived`, `--stale`, or `--orphaned`); bare `sandman clean --dry-run` is an error. `--stale` only emits `run.aborted` for unterminated runs in dead batches and does not archive batches.

Containers are stopped automatically when a batch completes. No dedicated container cleanup command is needed.

## BlockedBy-aware execution

Sandman can detect BlockedBy relationships between issues and execute them in the correct order.

### How BlockedBy detection works

Sandman discovers `BlockedBy` relationships from two sources:

1. **Body references** — blocker entries declared under a recognized H2 heading (`## Blocked by`, `## Depends on`, or `## Blocked-by`) using bullet or link entries; inline phrases like `blocked by #N` or `depends on #N` outside those headings are ignored
2. **GitHub REST API** — `gh api` issue and events responses that surface native blocker numbers

The union of both sources forms each issue's `BlockedBy` set. See [Issue body formats](issue-body-formats.md) for the heading-only contract and accepted bullet, link, and annotation shapes.

### Strict mode (default)

```bash
sandman run 42 43
```

If issue #43 is blocked by #42 but #42 is not in the batch, Sandman errors out:

```
Error: missing blockers: #42
```

### Auto-expand mode

```bash
sandman run --include-dependencies 100
```

Recursively includes all transitive blockers of issue #100. If #100 is blocked by #42, and #42 is blocked by #10, all three issues are included.

- Cycles are detected and produce an error with the cycle path

### Execution semantics

Once the dependency graph is resolved:

- **Blocked issues** only start when all their blockers are satisfied: an in-batch blocker is satisfied by its own `success`, which means its work is Implemented in the Base branch (its pull request merged, or the Run reported the work already resolved), even while its issue is still open; an external blocker is satisfied once its implementation is present on the current remote tip of the dependent's Base branch — a merged same-repository pull request holding a native closing link to it or a body closing reference whose actual merge result is an ancestor of or equal to that tip, or the complete nonempty change replayed conflict-free leaving the tree identical — even while the blocker is still open, or once it is closed on GitHub with a closure that Base trusts: no merged pull request closes it, one that closes it targeted that Base, or the change is Implemented into that Base; otherwise the dependent stays blocked and `--include-dependencies` does not run it. A blocker whose implementation is present only on another base, or not implemented and still open, keeps its dependent blocked. `--include-dependencies` pulls such a blocker into the batch when it still needs a Run on the Base branch it would execute on; one whose implementation is already present there, such as a continuation saved on another Base, is not run again and its dependent stays blocked. A work item the selection skipped is never pulled back in
- **Independent issues** run concurrently (up to `--parallel`)
- **Failed blockers** cause dependent issues to be marked as `blocked` (skipped)
- **Topological ordering** ensures blockers complete before dependents start
- **GitHub's "Blocked" badge** is not Sandman's gate. A dependent keeps the badge until the team closes the blocker (or removes the relationship), even after Sandman has launched it because the blocker is Implemented. Sandman never closes work items and never removes or edits dependency relationships; closing the blocker stays a team decision (see [ADR-0069](../adr/0069-release-dependents-when-blockers-are-implemented.md))
- **A row's own Base branch decides at launch.** Dependency resolution judges external blockers against the `--base-branch` flag or `git.base_branch`, else the repository default branch. A `--continue` or ready-continuation row keeps its saved Base branch, so the launch recheck judges each external blocker again against that Base: a blocker implemented only into the default branch can be released while the batch is resolved (so `--include-dependencies` does not pull it in) and still block that row at launch with `run.blocked`
- **Unreadable or failed evidence blocks the start.** If Git or GitHub evidence is unavailable, or cannot say whether an external blocker's implementation is present on the Base branch it is judged against, or cannot name the default branch (set `git.base_branch` or pass `--base-branch`), dependency resolution fails, or the launch ends as a `recheck blockers` early failure, rather than guessing, surfacing the underlying error

### Container scheduling examples

```bash
# Each agent in its own container
sandman run --container-capacity 1 42 43

# Up to 6 concurrent runs across up to 3 containers
sandman run --container-capacity 2 --max-containers 3 42 43 44 45 46

# Auto-mode container scaling
sandman config set max_containers 0
sandman run --parallel 8 42 43 44 45 46 47
```

Set `container_capacity` to `0` when you want the default container capacity behavior without pinning a per-container limit in config.
