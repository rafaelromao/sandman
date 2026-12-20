## What surface is this PR modifying?

- [x] Go code
- [ ] Agent docs / prompts
- [x] Domain docs / ADRs
- [ ] Build / CI infrastructure
- [ ] Other

## Summary

`sandman run` and Batch preparation now use the satisfied predicate from ADR-0069 (closed **or** Implemented) wherever they used "closed", so a work item whose closing pull request already merged into the Base branch is skipped instead of getting a new Run.

```text
sandman run <selection>
  Base branch settled first                       # --base-branch, else git.base_branch (not under --continue), else default
  one ImplementedFilter (memoised, live client)
  select
    explicit numbers / ranges   closed filter -> filter.Skip        (all satisfied -> ErrAllExplicitClosed; unbounded range tolerates it)
    range extension             judge only numbers not already judged
    label / query               filter.Skip on the result           (--query asking for is:closed / state:closed is exempt)
    interactive picker          list pre-filtered by filter.Skip
    merged + ready continuations  never filtered
  Batch preparation
    SpecificationResolver expands Specification
    FilterSatisfiedIssuesAfterExpansion
      closed filter (unchanged)
      filter.Skip on children discovery introduced only
    Parent completion gate ignores dropped children (ParentChildren provenance kept)
```

```diff
 batch/
+├── implemented_filter.go                  # ImplementedFilter.Skip: grouped lookup, memoised, fails closed
 ├── blocker_satisfaction.go                # records the implementing PR for the skip message
 └── preparation.go                         # FilterSatisfiedIssues, FilterSatisfiedIssuesAfterExpansion
```

- Skip message: `Issue #N is implemented (PR #P merged into B), skipping`. Closed items keep `Issue #N is closed, skipping`.
- A selection left empty only by closed or Implemented items fails with `all explicit issues are closed or implemented` (same sentinel as before, `errors.Is`-compatible).
- Lookups are batched through one `FindImplementingPRs` call per stage and remembered, and closed items are never looked up. A lookup error aborts the command; nothing whose state is unknown is selected.
- Docs: `CONTEXT.md` (Batch preparation, SpecificationResolver), `docs/usage/commands.md`, `docs/usage/workflows.md` (rework on an Implemented work item goes in a new work item), and ADR-0069 / ADR-0054 / ADR-0047 cross-references.

## Related Issue

Closes #2983

Part of #2977; builds on #2982 (already merged).

## Verification

Local, on this branch head (`ba2694b7`, observed 2026-12-13 17:36Z):

- `make fmt-check vet staticcheck` — clean.
- `go test ./internal/batch ./internal/cmd ./internal/github -count=1` — all three packages `ok`.
- `go run scripts/check_adr_index.go` — `PASS: ADR index is structurally sound`.
- New tests were written red-green, one slice per commit:
  - `internal/batch/implemented_filter_test.go`: skip message, other-base kept, default branch read once, no candidates means no call, a client without the lookup keeps everything, fail-closed, memoisation across calls.
  - `internal/batch/preparation_satisfied_test.go`: closed message first and never looked up, all-satisfied selection fails, fail-closed, per-issue fetch fallback.
  - `internal/batch/preparation_expansion_satisfied_test.go`: Implemented child dropped and gate excludes it, all-Implemented expansion is a single row, typed numbers not looked up, closed child not looked up, lookup error fails, ready continuations unfiltered.
  - `internal/cmd/run_satisfied_selection_test.go`: explicit numbers, all-satisfied failure, unbounded ranges, label/query modes, the `is:closed` / `state:closed` exemption (and `-is:closed` / `label:"is:closed"` still filtered), picker, Specification expansion, lookup failure, ready continuation.
  - `internal/cmd/run_continue_merged_test.go`: `--continue` keeps a merged continuation beside an Implemented item and judges it against the default branch.
- Existing external-blocker tests now expect the extra selection-stage lookup (3 lookups instead of 2); their error assertion names the cause.
- Not run: `make check` and the full regression suite (`SANDMAN_FULL_REGRESSION`). Per `AGENTS.md`, this change ran the pre-commit gate plus targeted tests for the affected packages.
- Local e2e shim check: `go vet -tags e2e ./internal/cmd` — clean. podman is not installed here, so the container e2e `TestOpencodeSubagentPermissionAllowAll` was **not run locally**. Instead a throwaway test (removed, not committed) rendered each of the three fake `gh` shims (host, parallel, container) and issued the exact `gh api graphql -f owner=… -f repo=… -f query=…` call `FindImplementingPRs` sends: each answered `{"data":{"repository":{}}}`, and a REST path still resolved as before.
- External CI, earlier head `322341cc` (run 49009868564): **failed**. `build (ubuntu-latest)` failed at the step "Fake subagent container permissions" in `TestOpencodeSubagentPermissionAllowAll` with `check implemented work items: find implementing pull requests: gh api graphql: exit status 1`, and `quality-gate` failed because of it. The other eight checks passed. Cause: the e2e fake `gh` shims in `prflow_e2e_test.go` only handled REST paths, so they rejected the new selection-stage lookup. Fixed in `ba2694b7`: the shims answer `api graphql` with an empty repository (no implementing pull request). The step "Blind-review default container compatibility" was skipped behind that failure; it runs `podman run`, not `sandman run`, so the lookup does not reach it.
- External CI for `ba2694b7`: not yet observed.

## Merge Danger

**Door:** two-way. Nothing is persisted; reverting the PR restores closed-only filtering.

**Blast Radius:** run selection. Anything that selects work items through `sandman run` now makes one extra GitHub lookup per stage (bounded, batched) and exits non-zero if GitHub cannot answer it, where before it did not ask.

Behaviour worth a reviewer's eye:

- Under `--continue` the Base branch is not taken from `git.base_branch`, so the default branch applies (unchanged rule, now visible through the selection filter).
- A `--query` containing the exact token `is:closed` or `state:closed` skips the final Implemented pass on purpose.
- `cachedGitHubClient` does not forward the lookup, so selection uses the live client.
- Any other test fixture with its own fake `gh` that rejects unknown `api` calls will now fail at selection until it answers `api graphql`; the three shims in `prflow_e2e_test.go` already do.

## Additional Notes

`CHANGELOG.md` is derived by Release Please from the merged `feat` commit, so it is not edited here.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

<a href="https://github.com/rafaelromao/sandman"><img src="https://raw.githubusercontent.com/rafaelromao/sandman/main/assets/badge-built-with-sandman.svg" alt="Built with Sandman" width="154" /></a>

