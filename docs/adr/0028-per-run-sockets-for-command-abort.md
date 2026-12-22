# ADR-0028: Per-run command sockets for command and abort

## Status

accepted

## Context

In the original layout, the daemon created one command server (`cmd.sock`) at the batch root, multiplexed across all AgentRuns in the batch. External abort tools had no per-run address — they could only signal the batch as a whole, not a specific run within it.

The layout redesign (ADR-0032) introduced per-run folders inside each batch. With that structural change, it became possible and desirable to give each AgentRun its own named command socket, addressable by path.

Parent: [#1218](https://github.com/rafaelromao/sandman/issues/1218) — Sandman `.sandman/` folder layout redesign, "ADRs to write" section, Phase 6.

Relevant user stories from #1218: 27–30.

## Decision

### Socket topology

Each batch has two socket types:

| Socket | Logical location | Purpose |
|--------|------------------|---------|
| `batch.sock` | Batch root `.sandman/batches/<batch-id>/batch.sock` | Batch-level attach/streaming; `IsRunActive` liveness probe |
| `run.sock` | Run folder `.sandman/batches/<batch-id>/runs/<run-id>/run.sock` | Per-run command/abort; addressed by path from external tools |

The daemon creates one command server (`run.sock`) **per AgentRun** inside each run folder. The command server dispatches to the orchestrator's per-issue cancel API, which maps an external abort request to a specific `AgentRun`.

`RunSocketPath()` (`internal/daemon/runfs.go:240`) returns the effective per-run socket path — the logical path verbatim for short paths, and a deterministic short `/tmp` filesystem path (`/tmp/sandman-<hash>.sock`) when the logical path exceeds the host `sun_path` limit. External tools must use `RunSocketPath()` rather than computing the path themselves; the resolver is the single source of truth on every host (issue #2441).

> **Later change (annotated 2026-12-22, #3159):** The short address for a long logical path is now
> `/tmp/sandman-<uid>/<hash>.sock`, in a directory that only that user can enter. While a daemon that
> an older release started still answers at `/tmp/sandman-<hash>.sock`, `RunSocketPath()` returns that
> address.

### Why per-run sockets

**External abort tools address runs by path.** An external tool (e.g., a human operator or automation script) that wants to abort a specific AgentRun without affecting siblings needs a stable, path-based handle. With `run.sock` inside each run folder, the tool connects to the path returned by `RunSocketPath()` — for short repos the path is `<batch>/runs/<runID>/run.sock`; for long repos it is the deterministic short `/tmp` filesystem path. The address encodes the run identity and is the same on every host.

> **Later change (annotated 2026-12-22, #3159):** For long repos the address also encodes the user who
> runs Sandman. The rule that derives it is still the same on every host.

**One command server per AgentRun.** The command server is created per-AgentRun inside its run folder and dispatches to the orchestrator's per-issue cancel API (the `IssueCommander` seam), which maps an external cancel to a single `AgentRun`.

**`batch.sock` remains for batch-level operations.** The control socket at the batch root is used for attach/streaming of the entire batch output and for batch-level liveness checks (`IsRunActive` probes `batch.sock` only).

### `IsRunActive` semantics

`IsRunActive` probes `batch.sock` at the batch root — it checks whether the daemon is alive, not the individual run. Run-level liveness (whether a specific AgentRun is still running) is determined by the event log: a run is active if it has a `run.started` event without a terminal `run.finished`, `run.aborted`, or `run.cancelled` event.

This separation means:
- `IsRunActive` returning `true` means the daemon is alive (batch could have live runs)
- Run-level status is read from the event log, not from socket probes

### Command server interface

The `run.sock` accepts JSON command requests. The first supported command is:

```json
{"action": "abort", "issue": <issue-number>}
```

Each `CommandServer` (one per AgentRun, bound at the path returned by `CommandSocketPath()`) dispatches this to the `IssueCommander` interface on the orchestrator, which cancels the context for that specific `AgentRun` without affecting siblings. For typical repos `CommandSocketPath()` returns `<batch>/runs/<runID>/run.sock`; when the logical path exceeds the host `sun_path` limit, the resolver returns a deterministic short `/tmp` filesystem path derived from the full logical path. Every consumer (bind, dial, `os.Stat`, liveness probes, attach, portal discovery) sees the same effective path on every host — there is no platform-specific fallback (issue #2441).

> **Later change (annotated 2026-12-22, #3159):** The short path is now derived from the user id and
> the full logical path. Clients get their address from `RunSocketPath()`. It differs from the bind
> address of `CommandSocketPath()` only for a daemon that an older release started, or when the client
> is root and the daemon is not.

### Schema changes

`run.json` (ADR-0032) adds no socket-specific fields — socket paths are derived deterministically from the folder layout through the `socketpath.Path()` resolver:

- `batch.sock` is at the path returned by `daemon.BatchSocketPath(<batch>)` (the logical path for short repos; a short `/tmp` path on long paths)
- `run.sock` is at the path returned by `daemon.RunSocketPath(<batch>, <runID>)` (the logical path for short repos; a short `/tmp` path on long paths)

The `Command Server` entry in `CONTEXT.md` is updated to reflect the per-run socket decision.

## Consequences

### Positive

- External abort tools address each run by path — stable, discoverable, no encoding of identity into payload.
- One command server per AgentRun dispatches aborts to the `IssueCommander` seam, cancelling a specific `AgentRun` without affecting siblings.
- Path-based addressing aligns with the filesystem layout: the socket lives inside the run folder alongside `run.json` and `run.log`.
- The `IssueCommander` seam is clean: one interface, one implementation per orchestrator, dispatch by issue number.

### Negative

- The daemon manages one socket listener per active run. File descriptor usage is O(active runs), not O(batches) — acceptable given Sandman's single-repo, single-operator workload.
- External tools must know both the batch path and run ID to connect. The run ID is derivable from the batch index and batch identifier; the full socket path is computed by `RunSocketPath()`.

### Neutral

- The batch-level `batch.sock` remains for attach/streaming. No change to the attach workflow.
- `IsRunActive` semantics are unchanged — it still probes `batch.sock` only.
- The per-run socket decision is orthogonal to the batch/run folder layout (ADR-0032) but enabled by it.
