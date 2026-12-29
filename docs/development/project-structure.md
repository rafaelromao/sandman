# Project Structure

This page is for contributors modifying Sandman itself. For using Sandman, see [Get Started](../get-started/README.md) and [Using Sandman](../usage/README.md).

Sandman is a Go CLI with most application code under `internal/`, public documentation under `docs/`, and the binary entry point under `cmd/`.

## Top-level paths

| Path | Purpose |
|------|---------|
| `cmd/sandman/` | Entry point and composition root of the `sandman` binary |
| `internal/` | Sandman's application packages |
| `docs/` | Public docs, contributor docs, internal agent docs, and ADR files |
| `assets/` | Static assets used by docs and badges |
| `Makefile` | Common local build and test targets |

## Internal packages

This is the only package table; other documents link to it. When you add, move or
remove a package, change it here. `go list ./internal/...` prints the current
packages.

| Path | Purpose |
|------|---------|
| `internal/adr/` | Tests only: checks that public docs keep the identity terms the ADRs decided |
| `internal/agentquota/` | The quota phrases of `.sandman/agent-quota.md`, which recognize an agent's usage-limit response |
| `internal/atomicfs/` | Atomic file writes, and directory access that stays inside a root |
| `internal/batch/` | Batch execution, dependency ordering, the AgentRun lifecycle, and the agent strategies |
| `internal/batchindex/` | The Batch index (`batches.json`), and the types and files of the Run manifest and review state |
| `internal/cmd/` | Cobra command construction and command-level orchestration |
| `internal/config/` | Config model, config file store, and built-in agent presets |
| `internal/daemon/` | Batch and Run control sockets, Run claims and waits, recovery of stale Runs, and the config snapshot sweep |
| `internal/events/` | Append-only event log and projected Run state |
| `internal/github/` | GitHub access through the `gh` CLI boundary, and the githubstatus.com check |
| `internal/github/githubtest/` | The programmable GitHub client for tests |
| `internal/hostgit/` | The hardened constructor for every Git command Sandman runs on the host |
| `internal/hostprobe/` | Short, bounded version probes of host tools |
| `internal/opencode/` | The `opencode --version` probe that commands and scaffolding share |
| `internal/paths/` | Every on-disk location: those of a repository, resolved from one `Layout`, and the Task of a worktree |
| `internal/portal/` | The Portal server: request handling, row projection, saved-log streaming, and the embedded page |
| `internal/prompt/` | Prompt template loading and rendering, and Task composition and compaction |
| `internal/review/` | The review daemon: trigger selection, reviewer launches, redaction, publication, and health recovery |
| `internal/reviewlaunch/` | The claim that lets only one process launch and publish a given review |
| `internal/reviewpub/` | The machine-readable contract of a published review decision: identity, verdict, and required sections |
| `internal/reviewquota/` | The reviewer quota state that the review daemon writes and waiting Runs read |
| `internal/reviewtrigger/` | Which pull-request comments the review daemon must answer |
| `internal/runid/` | Batch and Run ID generation |
| `internal/sandbox/` | Worktree and container sandbox implementations |
| `internal/sandbox/sandboxtest/` | Config snapshot states for the tests of other packages |
| `internal/scaffold/` | Files written by `sandman init` |
| `internal/shellenv/` | Environment values and arguments for `sh -c` commands, with the values kept off command lines |
| `internal/skill/` | Embedded Sandman skill assets and their sync during project setup |
| `internal/skill/sandman/` | The embedded skill files; the Go files are tests |
| `internal/skill/sandman/blind-review/` | The blind review skill and its helper scripts; the Go files are tests |
| `internal/socketpath/` | Addresses, binding, and dialing of the Unix sockets Sandman processes talk over |
| `internal/testenv/` | Shared helpers for portable tests |

## Documentation paths

| Path | Audience |
|------|----------|
| `docs/get-started/` | New users |
| `docs/usage/` | Users running Sandman in their own repositories |
| `docs/architecture/` | Developers who need the system model without changing internals |
| `docs/help/` | Troubleshooting and product-level explanations |
| `docs/development/` | Contributors changing Sandman itself |
| `docs/agents/` | Internal agent operating context; excluded from the public docs sidebar |
| `docs/adr/` | Decision records; excluded from the public docs sidebar |

## Where to start

For command wiring or test substitution, start at `cmd.Dependencies` in
`internal/cmd/root.go`, then follow the relevant command constructor.

For batch execution or sandbox lifecycle, start at the row driver and
`RunExecutor` in `internal/batch/row_driver.go` and `internal/batch/row_spec.go`.
Trace `runDeps` and `OrchestratorOpt` for injection.

For agent flags, launch environment, session reuse, output, quota or context
handling, start at `strategyFor` in `internal/batch/agent_strategy.go` and the
selected strategy; Claude Code's is in `internal/batch/claude_strategy.go`.

For the Portal, start at `portalServer` in `internal/portal/portal_server.go`.
`internal/cmd/portal.go` only reads the flags, finds the repository and calls
`portal.Serve`. The endpoints are in `portal_handler.go`, the row projection is
in `portal_runs_view.go`, log streaming is in `portal_stream.go`, and the page is
`portal.html`. A test builds its own server and replaces that server's hook
fields to substitute aborts, archives, liveness or stale recovery.

For status or history behavior, start with the event log and run-state projection rather than looking for a mutable status record.

For filesystem layout questions, use [Disk Layout](../architecture/disk-layout.md) first, then inspect the package that owns the specific file.

For process coordination, start with the Unix domain socket paths and trace
ownership through creation and cleanup.
