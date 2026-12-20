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
  Base for fresh rows settled first                # --base-branch, else git.base_branch, else default; continuations retain saved Base
  one memoised ImplementedFilter per effective Base (live client)
  select
    explicit numbers / ranges   closed filter -> filter.Skip        (all satisfied -> ErrAllExplicitClosed; unbounded range tolerates it)
    range extension             judge only numbers not already judged
    label / query               filter.Skip on the result           (closed query results retained; open results filtered)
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
- Selection lookups are batched by effective Base per stage and remembered, and closed items are never looked up. A lookup error aborts the command; nothing whose state is unknown is selected.
- Docs: `CONTEXT.md` (Batch preparation, SpecificationResolver), `docs/usage/commands.md`, `docs/usage/workflows.md` (rework on an Implemented work item goes in a new work item), and ADR-0069 / ADR-0054 / ADR-0047 cross-references.

Review remediation preserves ready continuations across direct selection, search, picker and Specification expansion, aligns promoted rows with their configured Base, filters open results of mixed or quoted queries, rejects empty issue-driven prompt selections, fixes the release E2E GitHub shim, and preserves accepted ADR text with dated annotations.

Follow-up review remediation classifies continued rows by their saved Base before selection and dependency planning, preserves merged continuations for every selector and explicitly selected ready Specifications for discovery, prevents an empty post-expansion selection from launching prompt-only, and respects explicit closed-state searches.

Latest review remediation makes continuation worktree classification read-only, classifies promoted rows before selection, prevents cross-Base blocker re-selection, routes discovered merged continuations to lifecycle verification, and parses state qualifiers outside quoted search text.

Latest review fixes carry rejected selection and Base-scoped lookup evidence through Specification expansion, evaluate each Parent completion gate against its own Base, preserve all-satisfied explicit refusal beside unrelated ready Runs, and update both review-wait E2E GitHub shims.

## Related Issue

Closes #2983

Part of #2977; builds on #2982 (already merged).

## Verification

Earlier local verification on `ba2694b7` (observed 2026-12-13 17:36Z):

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

### Current-head review remediation verification

- `make fmt-check vet staticcheck` — passed.
- `go test ./internal/batch ./internal/cmd ./internal/github -count=1` — all three packages passed. An earlier concurrent run failed a ready-row ordering assertion and encountered transient Git worktree contention; the ordering was fixed and the serial rerun passed.
- `go test -tags e2e ./internal/cmd -run '^TestDependencyBlockEvidenceSurvivesOverrideE2E$' -count=1 -timeout 30m` — passed.
- `go vet -tags e2e ./internal/cmd` and `go run scripts/check_adr_index.go` — passed.
- Container E2E remains not run locally because podman is unavailable. CI for the remediation head has not yet been observed.

### Follow-up review remediation verification

- `make fmt-check vet staticcheck` — passed.
- `go test ./internal/batch ./internal/cmd ./internal/github -count=1` — all three packages passed.
- `go test ./internal/batch -run '^TestPreparer_UsesSavedBaseForDiscoveredContinuedChild$' -count=1` — passed after adding the mixed-Base expansion regression.
- `go test -tags e2e ./internal/cmd -run '^TestDependencyBlockEvidenceSurvivesOverrideE2E$' -count=1 -timeout 30m` and `go run scripts/check_adr_index.go` — passed.
- Container E2E remains not run locally because podman is unavailable. CI on the follow-up remediation head has not yet been observed.

### Latest review remediation verification

- `make fmt-check vet staticcheck` — passed.
- `go test ./internal/batch ./internal/cmd ./internal/github ./internal/sandbox -count=1` — batch, cmd and github passed; sandbox timed out after 10 minutes in `TestSyncBaseBranchWorktreeReadRetry/status_cleanup_race`. An isolated retry timed out after 30 seconds in the same unrelated Git-shim subprocess. That test and its production code were not changed by this remediation; the Git guard is retained.
- Targeted sandbox worktree-pointer tests and focused command/batch regression tests — passed.
- `go test -tags e2e ./internal/cmd -run '^TestDependencyBlockEvidenceSurvivesOverrideE2E$' -count=1 -timeout 30m` and `go run scripts/check_adr_index.go` — passed.
- Container E2E remains not run locally because podman is unavailable. CI on the latest remediation head has not yet been observed.

### Parent-gate review remediation verification

- `make fmt-check vet staticcheck` — passed.
- `go test ./internal/batch ./internal/cmd ./internal/github -count=1` — all three packages passed. A subsequent command-level mixed-Base parent regression also passed.
- `SANDMAN_E2E_GATES=review_wait go test -tags e2e ./internal/cmd -run '^TestReviewWaitStabilization_' -count=1 -timeout 30m` — all four review-wait scenarios passed.
- `go vet -tags e2e ./internal/cmd` and `go run scripts/check_adr_index.go` — passed.
- The prior local full sandbox timeout remains as documented below; container E2E was not run locally because podman is unavailable. CI on the new remediation head has not yet been observed.

### Effective-Base review remediation verification

- Head `7af87971`: `make fmt-check vet staticcheck` and `go test ./internal/batch ./internal/cmd ./internal/github -count=1` passed.
- Regressions cover detached promotions alone and beside fresh rows, changing default-branch answers, saved/default Base cache aliases, and continued rows with an unavailable default. Existing mixed-Base and live launch-recheck tests remain in the affected package suites.
- CI run [49224128855](https://github.com/rafaelromao/sandman/actions/runs/49224128855) was queued at 2026-12-14T06:04:06Z; current-head review has not yet been requested.
- The earlier local sandbox timeout and unavailable Podman container E2E remain as documented above.

## Merge Danger

**Door:** two-way. Nothing is persisted; reverting the PR restores closed-only filtering.

**Blast Radius:** run selection. Anything that selects work items through `sandman run` now makes one extra GitHub lookup per stage (bounded, batched) and exits non-zero if GitHub cannot answer it, where before it did not ask.

Behaviour worth a reviewer's eye:

- Under `--continue`, fresh or promoted rows are judged against the configured Base; continued rows retain their saved Base.
- Closed results from explicit-state queries remain selectable; open results are still filtered, including quoted search terms.
- `cachedGitHubClient` does not forward the lookup, so selection uses the live client.
- Any other test fixture with its own fake `gh` that rejects unknown `api` calls will now fail at selection until it answers `api graphql`; the three shims in `prflow_e2e_test.go` already do.

## Additional Notes

`CHANGELOG.md` is derived by Release Please from the merged `feat` commit, so it is not edited here.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

<a href="https://github.com/rafaelromao/sandman"><img src="https://raw.githubusercontent.com/rafaelromao/sandman/main/assets/badge-built-with-sandman.svg" alt="Built with Sandman" width="154" /></a>






