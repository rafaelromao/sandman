Reviewed head `cf96af99` against `origin/main`. The previous review approved head `858375ba`.

The only change since that approval is commit `cf96af99`, a merge of `origin/main` that brings in two unrelated changes from the base branch. Its tree (`670694bb`) is identical to the output of `git merge-tree 858375ba 293dad6b`, so no conflict was resolved by hand. The base branch's changes overlap this pull request in four files, all unrelated to selection:

- `internal/cmd/run.go`: `validateRunAgentModel` now takes the installed agents.
- `internal/cmd/prflow_e2e_test.go`: a `HostAgentOnPath` default.
- `CONTEXT.md` and `docs/usage/commands.md`: agent-install entries.

Validation at this head: the PR is `MERGEABLE` and every required CI check passes. `make fmt-check vet staticcheck` exits 0; `go test ./internal/batch ./internal/cmd ./internal/github` passes; `go run scripts/check_adr_index.go` passes. Full regression, Podman E2E and the full `internal/sandbox` suite were not run. Complexity metrics are unchanged from the previous review.
