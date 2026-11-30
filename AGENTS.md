# Sandman

## Purpose

Sandman is a CLI for orchestrating AFK coding agents in isolated sandboxes.
This file is an index: before editing, load the docs whose triggers match the task.

## Guardrails

- Never run repository-wide `git worktree prune` or bypass the sandbox Git guard. Remove only the worktree your operation owns.
- Derive Run status from `.sandman/events.jsonl`, never from a mutable status field.
- Write `.sandman/` state atomically with a temp file and `os.Rename`.
- Inject dependencies at the documented seams and fake them there in tests. Keep agent-specific behavior in the agent strategy.

## Load on demand

- Changing Run lifecycle, continuity, waits, budgets, recovery or terminal reasons → [Run state machine](docs/architecture/run-state-machine.md).
- Changing blind or delegated review → [Run state machine](docs/architecture/run-state-machine.md) and [review acceptance](docs/development/testing.md#blind-and-delegated-review-acceptance).
- Changing status, Portal or archive projections → [Architecture overview](docs/architecture/overview.md#run-status-is-a-projection-not-a-record).
- Changing `.sandman/` files → [Disk layout](docs/architecture/disk-layout.md).
- Changing command wiring, batch or row orchestration, sandboxes, agent strategy or sockets, or checking blast radius → [Architecture guidelines](docs/development/architecture-guidelines.md) and [code entry points](docs/development/project-structure.md#where-to-start).
- Writing or running tests → [Testing](docs/development/testing.md) and [Test infrastructure](docs/development/test-infrastructure.md).
- Running the full regression suite (“run full regression suite”, “run all tests”, “run the full suite”, “run regression tests”) → [Full regression](docs/development/testing.md#full-regression-sandman_full_regression), not `make check`.
- Changing CI, security, coverage or toolchain → [Testing](docs/development/testing.md).
- Working with feature branches, versioning or releases → [Contributing](CONTRIBUTING.md) and [Releasing](docs/development/releasing.md).
- Editing embedded skill prose → [Skill content constraints](docs/development/documentation.md#skill-content-constraints).
- Editing agent docs, `AGENTS.md`, `CONTEXT.md` or ADRs → [Documentation](docs/development/documentation.md).
- Looking up domain vocabulary or past decisions → [CONTEXT.md](CONTEXT.md) and the [ADR index](docs/adr/README.md).
- Working with the issue tracker or triage labels → [Issue tracker](docs/agents/issue-tracker.md) and [Triage labels](docs/agents/triage-labels.md).
- Reviewing a change → load the doc for every area the diff touches.

## Branching and versioning rules

- Work is trunk-based on `main`; every change lands by pull request.
- PR titles match `^(feat|fix|perf|chore|docs|refactor|test|build|ci|revert|feat!|fix!|perf!)(\([a-z0-9-]+\))?!?: .+`.
- Allowed types: `feat`, `fix`, `perf`, `chore`, `docs`, `refactor`, `test`, `build`, `ci`, `revert`. Use `!` only for breaking changes.
- Write one short imperative sentence without a trailing period or issue number. Link issues in the body (`Closes #<n>`, `Fixes #<n>`, or `Resolves #<n>`).
- Release Please derives SemVer from merged commits: `feat` → minor, `fix` / `perf` → patch, `feat!` / `fix!` / `perf!` → major, everything else → changelog only.
- See [Contributing](CONTRIBUTING.md) for feature branches, required checks and CI scope.

## Before committing

- Run `make fmt-check vet staticcheck`.
- Run the most relevant targeted tests for material behavior changes.
- Run `go run scripts/check_adr_index.go` when changing `docs/adr/`.
