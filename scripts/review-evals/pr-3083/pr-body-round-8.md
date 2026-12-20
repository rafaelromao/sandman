## What surface is this PR modifying?

- [x] Go code
- [ ] Agent docs / prompts
- [x] Domain docs / ADRs
- [ ] Build / CI infrastructure
- [ ] Other

## Description

`sandman run` and Batch preparation use ADR-0069's satisfied predicate (closed **or** Implemented) wherever they used "closed". A work item whose closing pull request already merged into the Base branch its Run would execute on is skipped instead of getting a new Run.

Each candidate is classified once and judged against the Base it executes on. Selection, Batch preparation, dependency expansion and launch all use that one answer:

```text
sandman run <selection>
  runAdmission (cmd)                              classify each candidate once, read-only
    fresh | ready | continued | merged continuation | promoted (--continue -> --override)
    effective Base: ready -> its Run's Base; continued -> --base-branch || saved; others -> request Base
  select (explicit, range, label, query, picker)
    closure filter          records confirmed closures in SatisfactionEvidence
    pin request Base        --base-branch; else (fresh work) git.base_branch; else the one saved Base
                            every selected row shares; else git.base_branch; else default branch (read once)
    Implemented filter      one grouped lookup per effective Base; skipped rows are remembered
  Batch preparation (batch)
    Specification discovery + dependency expansion ask runAdmission through CandidateClassifier
    child / blocker needs its own Run?   judged on its own Base
    releases its dependent / Parent?     judged on the dependent's Base (confirmed closure wins over snapshot)
  launch
    request Base used unchanged; promoted rows record it
    --continue: normalize worktree pointers for owned rows only; fail if a continued worktree changed
    live pre-launch recheck of external blockers (unchanged)
```

```diff
 internal/batch/
-├── implemented_filter.go       # per-Base filter, no closure evidence
+├── satisfaction_evidence.go    # confirmed closures + per-Base Implemented answers, request Base read once
 ├── preparation.go              # CandidateClassifier seam; FilterSatisfiedIssues* removed
 └── dependencies.go             # admission (own Base) separate from satisfaction (dependent's Base)
 internal/cmd/
-├── run_selection_filter.go     # second classifier
-├── run_continue_merged.go      # third classifier
-├── run_base_branch.go          # Base re-derived from the final rows at execution
+├── run_admission.go            # one classification, effective Base, pinned request Base, launch routing
 └── run.go                      # selection, Prepare and --continue routing use runAdmission
```

- Skip messages: `Issue #N is closed, skipping` and `Issue #N is implemented (PR #P merged into B), skipping`.
- A selection left empty by closed or Implemented items fails with `all explicit issues are closed or implemented`. An unbounded range, a merged continuation or a selected ready continuation tolerates this. An unrelated ready Run does not. An issue-driven selection never becomes prompt-only.
- Ready continuations and merged continuations are never filtered. Closed results of an `is:closed` / `state:closed` query stay selectable.
- A lookup error, or an unreadable default branch, fails the command. The pre-launch recheck still reads GitHub again.

## Related Issue

Closes #2983

Part of #2977; builds on #2982 (already merged).

## Verification

Regressions, red on the previous head and green now:

| Scenario | Before | After |
| --- | --- | --- |
| `run --continue --include-dependencies 43`; blocker #42 promoted, saved on `main`, Implemented only into `main`; request Base `develop` | #42 left out, #43 blocked (judged on `main`) | #42 added and promoted on `develop`; lookups never use `main` |
| Spec #10, child #50 open in the discovery snapshot, search down, live read closed, lookup of #50 fails | `check blockers of #10: … lookup` error | #10 runnable, no lookup of #50 |
| `run --continue --base-branch develop 42` (continued, saved on `main`) | judged on `main`, executed on `develop` | judged and executed on `develop` |
| `run 5 6`, #6 blocked by #5, stale `is:open` search omits open #5 | #6 released with no recheck (`c30c74b7`) | #6 keeps #5 for the launch recheck, as on main |
| `--continue 42 43` with two different saved Bases | result depended on argument order | `git.base_branch`; with no config, the default is read only if some row runs on the request Base |

- `TestRun_A{Fresh,Continued}ImplementedWorkItemIsAdmittedAlikeFromEveryOrigin` cover two dispositions (fresh and continued Implemented work) across every origin: explicit, unbounded range, label, query, picker, Specification discovery and `--include-dependencies`. They assert the outcome, skip messages, lookup Bases and how many times the default branch is read.
- `make vet staticcheck`: clean. `gofmt -l .` with the pinned toolchain (go1.26.12): clean. A local go1.27 gofmt flags two files this PR does not touch.
- `go test -race ./...` on `c30c74b7`: every package `ok`. `go test -race ./internal/batch ./internal/cmd ./internal/github ./internal/sandbox` on `0d6a2b70`: 5803 passed. `go test -race ./internal/batch ./internal/cmd` on `858375ba`: 5055 passed.
- Release scenarios on `0d6a2b70`:
  - `TestDependencyBlockEvidenceSurvivesOverrideE2E` passed.
  - `SANDMAN_E2E_GATES=review_wait … '^TestReviewWaitStabilization_'` passed 4/4.
  - `TestPermissionFakeAgentHomeIsolatedFromHostState` passed on `c30c74b7`.
- Contracts slice: the `Contract|Lifecycle|…` packages, `./scripts`, `./internal/skill/...` and `check_adr_index`. All passed.
- Sandbox timeout reported earlier (`TestSyncBaseBranchWorktreeReadRetry/status_cleanup_race`): not reproduced.
  - It passed 5 out of 5 times while the full race run was loading the machine, and `internal/sandbox` passed in 50s under `-race`.
  - Its code is untouched by this PR, and main has since serialized worktree operations (#3097, now merged in). It was pre-existing, not a regression.
- External CI: run [49811114049](https://github.com/rafaelromao/sandman/actions/runs/49811114049) on head `858375ba`, observed 2026-12-16: build, contracts, static-analysis, security, opencode-canary, portal-continuity-browser, goreleaser, workflow-validation, semantic-pull-request and quality-gate all passed; regression and code-review-evals were skipped by their workflow conditions.

## Merge Danger

**Door:** two-way. Nothing is persisted; reverting restores closed-only filtering.

**Blast Radius:** run selection. Every selection mode makes batched Implemented lookups and fails if GitHub cannot answer.

Behaviour worth a reviewer's eye:

- **Request Base is pinned from the selection.** Rows that Specification discovery or `--include-dependencies` add later do not change it, and launch no longer re-derives it from the final rows. Example: `run --continue 42`, where #42 is a Specification saved on `main`, `git.base_branch` is `develop`, and new child #50 has no earlier Run. #50 now runs on `main` and gates #42 in the batch. Before, it was judged on `develop` and skipped there while #42 stayed blocked on `main`. Under the final-rows rule this case has no consistent answer: #50 being present moves the Base to `develop`, and #50 being skipped moves it back to `main`.
- A single promoted row keeps its saved Base, which is main's accepted precedence (#3068). It is now also judged there; earlier rounds judged it on `git.base_branch`. If the selected rows saved different Bases, the request Base falls back to `git.base_branch` or the default instead of the first row's, so argument order no longer matters. Under `--continue`, the picker offers promoted rows unjudged and judges them once picked.
- A work item missing from the `is:open` search is still skipped, but only a live read counts as confirmed closure. A stale index therefore leaves its dependent to the launch recheck instead of releasing it.
- `--continue --base-branch X` judges continued rows on X, where they execute.
- A blocker `--include-dependencies` would add joins only when it still needs a Run on its own Base. One that is Implemented there but not on its dependent's Base leaves the dependent blocked.
- Declared in-batch blockers on different Bases keep their active edges, as before.

## Additional Notes

`CHANGELOG.md` is derived by Release Please from the merged `feat` commit.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

<a href="https://github.com/rafaelromao/sandman"><img src="https://raw.githubusercontent.com/rafaelromao/sandman/main/assets/badge-built-with-sandman.svg" alt="Built with Sandman" width="154" /></a>
