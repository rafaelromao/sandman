Reviewed head `8e05b236` against merge base `b75f9e93`.

Structure of `sandman run` at this head: `NewRunCmd` in `internal/cmd/run.go` builds the candidate list per selector (explicit numbers, ranges, label/query search, interactive picker), routes preserved continuations (`splitMergedContinuations`, ready Runs collected into `readySet`), calls Batch preparation (`internal/batch/preparation.go`, which runs the SpecificationResolver and the dependency resolver), and finally resolves the request Base (`resolveRequestBase` in `internal/cmd/run_base_branch.go`) before launch.

Changes since the previous review (commit `8e05b236`, "fix(run): preserve continuations during satisfied selection"): each selector now removes members of `readySet` before calling the filter; rows without a saved Base use the configured Base for selection; open search results are judged individually; a guard rejects an issue selection emptied by filtering before preparation; the release fixture answers the new lookup; the ADR edits became dated annotations.

Observations at this head:

1. `internal/cmd/run.go:323–337,367–373,488–513,537–540,656–674` builds the filter with `selectionBase`, calls `splitMergedContinuations` only for bare positional selections, and supplies `BaseBranch: selectionBase` to preparation before the saved per-row Base is read. Reproduced at the command seam; each case passes with the merge-base selection and preparation code:
   - `--continue 42` skips a saved `main` Run when #42 was Implemented only into the configured `develop`.
   - `--continue --label bug` skips a preserved Run whose own PR merged while its issue remained open, instead of handing it to the lifecycle for verification.
   - `--continue --include-dependencies 42` adds a new Run for #50 when #50 already satisfies #42 on its saved `main` Base but is unsatisfied on `develop`.
2. `internal/cmd/run.go:527–539` does `issues = withoutReadyIssues(issues, readySet)` before passing `Issues: issues` to `Prepare`; `internal/batch/preparation.go:52–59` discovers children only from `input.Issues`. Reproduced with `sandman run 43`, where ready #43 is a Specification declaring fresh child #50: the runner receives `[43]` with no Parent gate. On the merge base #50 is expanded and gates #43.
3. `internal/cmd/run.go:523–525,812–817,852–869` checks `len(issues) == 0` before preparation and guards only `--compact` after it. Reproduced with `sandman run 10 --query is:closed --prompt 'Return only OK.'` when #10 is a closed Specification whose only child is open but Implemented: the runner receives zero issues and launches a prompt-only Run.
4. `docs/usage/commands.md:83` and `docs/usage/workflows.md:76` say closed query results remain selectable, but `internal/cmd/run.go:1016–1018` appends `is:open` to a standalone `--query is:closed`; against GitHub, `is:closed is:open` returned open issues.

Documented decisions: ADR-0069 defines satisfied as closed or Implemented relative to the applicable Base branch. ADR-0047 requires expansion for a selected Specification. `docs/architecture/run-state-machine.md` routes ready and merged continuations to the Run lifecycle. `docs/usage/commands.md:158–166` says a continuation keeps its saved Base; `docs/usage/commands.md:116–120` says issue selectors keep the command issue-driven.

Validation: required CI is green for `8e05b236`. The affected package suites, `make fmt-check vet staticcheck`, the ADR index and the previously failing dependency-override E2E passed locally. The full release suite was not run. `NewRunCmd` cognitive complexity is 493 (430 at the merge base); cyclomatic 222 (201).
