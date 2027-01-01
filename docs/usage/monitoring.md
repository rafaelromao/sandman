# Monitoring and Debugging

## Status

```bash
sandman status
```

Displays currently active (in-progress) agent runs with active elapsed time. Time spent in a current `run.await` phase is paused and excluded; an in-session `run.resumed` event continues the same clock. Reads `.sandman/events.jsonl` and filters for runs that have started but not yet finished.

## History

```bash
sandman history
```

Displays all completed agent runs with status, duration, and branch name. Useful for checking what happened in previous batches.

## Portal

```bash
sandman portal
```

`sandman portal` is the browser view for the same repo-local run data that powers `status` and `history`. It rescans the current repository on each poll, so live Sandman instances appear without restarting the portal.

Use it when you want one place to inspect active runs, completed runs, and recent logs across multiple instances in the same repo.

## Event log

Sandman writes structured events to `.sandman/events.jsonl` in newline-delimited JSON format. Each event has:

| Field | Description |
|-------|-------------|
| `type` | Event type (`run.started`, `run.continued`, `run.queued`, `run.capacity_queued`, `run.blocked`, `run.retry`, `run.idle_timeout`, `run.warning`, `run.await`, `run.resumed`, `run.finished`, `run.aborted`, and the `ci.recovery.*` and `ci.shortage_recovery.*` types [below](#cirecovery-and-cishortage_recovery)). Logs written by an early version can also hold `run.cancelled`, the former name of `run.aborted` |
| `timestamp` | ISO 8601 timestamp |
| `run_id` | Per-row RunID. For review runs the shape is `<ts>-<sid>-<linkedIssue?>-PR<pr>`. This is the row-level identifier; the batch-level identifier (public BatchId) is the `batch_id` field on the `run.started` / `run.finished` payloads, not this row. |
| `batch_id` | Public BatchId (batch-level identifier). Always present on `run.started` and `run.continued` payloads; mirrors the batch folder basename. |
| `issue` | GitHub issue number, or `null` for prompt-only runs |
| `payload` | Event-specific data (see below) |

The `run_id` (per-row RunID) and the `payload.batch_id` (public BatchId) identify different things. For multi-issue batches the two diverge — the public BatchId carries the `+N` additional count suffix and the per-row RunID does not. For every other kind (single-issue, prompt-only, review) the two are identical.

`--override` is append-only: it replaces the worktree and branch for the new attempt while retaining prior events, batch artifacts, and logs. Earlier blocked or failed events remain inspectable and Portal's historical projection prefers the retained event-backed row over synthetic fallback.

## Canonical identifiers

`batch_id` (public BatchId) and `run_id` (per-row RunID) are the canonical identifiers throughout the event log.

### Event payloads

#### `run.started` / `run.continued`
Emitted when an agent run begins. `run.continued` carries the same fields as `run.started` (branch, base_branch, parallel, start_delay, review_timeout, retries, sandbox, container_capacity, container_capacity_set, max_containers, max_containers_set, agent, model, review_command) plus `previous_run_id`. The full payload shape is identical to `run.started`; `previous_run_id` links the continuation to the original run.

| Field | Description |
|-------|-------------|
| `batch_id` | Public BatchId. Equals the batch folder basename and is the batch-level identifier (not the per-row `run_id` above). |
| `run_kind` | Optional taxonomy tag. `"review"` is signalled via the boolean `review` field. Issue-driven and prompt-only runs leave it absent. |
| `review_timeout` | Effective delegated review response budget in integer seconds for this AgentRun. |

#### `run.queued`
Emitted with `initial_admission: true` for unfinished initial admission due to unresolved prerequisites or capacity. An unstarted row stays queued until execution or a terminal outcome. Untagged historical records and explicit `terminal_placeholder` records remain terminal skipped placeholders; a started run never returns to queued.

| Field | Description |
|-------|-------------|
| `blocked_by` | List of issue numbers blocking this run |

#### `run.capacity_queued`
Compatibility/readiness evidence that runnable work is awaiting admission, including quota-paused initial rows. Started runs remain **waiting**, never queued; unstarted rows remain queued. Logical ownership, cancellation and dependencies remain held. Live head/request facts are revalidated before launch. Normal admission rehydrates valid ownerless intent within five-minute grace capped by its operation deadline; explicit abort ends every unfinished row and cannot be reclaimed. See the full [transition table and state rules](../architecture/run-state-machine.md).

| Field | Description |
|-------|-------------|
| `ready_continuation` | `true` for a durable continuation that may be rehydrated |
| `branch`, `base_branch` | Preserved worktree identity |
| `batch_id` | Batch currently scheduling the continuation |
| `previous_run_id`, `previous_run_batch_id` | Prior Run identity, used to restore runtime-owned continuation context |
| `reuse_session` | `true` when the continuation may reuse its supported agent session |
| `gate`, `reason`, `next_action` | Resolved lifecycle evidence that made the continuation runnable |
| `usage_limit_probe` | `true` when the ready continuation is a quota recovery probe |
| `usage_limit_waited_seconds` | Accumulated completed scheduled wait duration, restored into executor and scheduler; interruption/cancellation, capacity delay, and downtime do not count |
| `usage_limit_provider_reset_unix_seconds` | Optional provider reset instant validated from authoritative output by the selected agent strategy; separate from Sandman's exhaustion estimate |
| `usage_limit_deadline_unix_seconds` | Recomputed expected quota exhaustion timestamp, diagnostic only; not an admission, operation, or ownership cutoff |
| `review_request`, `ci_wait` | Optional request-scoped review or CI evidence |

Quota schedules use stable `quota:<RunID>` operation identity and no hard
operation deadline. `wait.json` persists the due instant in `next_poll_at`;
within the claiming batch, recovery honors a valid checkpoint or reconstructs it
from the current event if missing. A `sandman run` that takes over another
batch's quota wait instead probes once immediately (`usage_limit_probe_first`),
charging neither the skipped wait nor an ordinary retry. Implementation waits
target the validated provider reset or fall back to ten minutes, capped by
remaining allowance. Only a successful complete
scheduled wait adds its duration. Diagnostic estimates do not shorten the
five-minute ownerless grace; normalizing legacy schedules does not extend
existing grace. Missing/invalid polling accounting disables additional quota
waits while permitting configured bounded ordinary execution.

#### `run.blocked`
Emitted when one or more `BlockedBy` issues are not satisfied at the dependent start decision. An in-batch blocker is satisfied by terminal batch status `success`, which means it is Implemented into the Base branch; Sandman does not read its GitHub issue state, so a successful blocker whose issue is still `open` releases its dependent and emits no `run.blocked`. A blocker that finished `failure` or `blocked` produces terminal `run.blocked` with that blocker named, and no agent is launched or wait state added; an `aborted` blocker cascades as `run.aborted` with `aborted_by` instead, and a blocker that has not finished keeps the dependent queued. An external blocker is satisfied when it is Implemented into the dependent's Base branch, or when it is `closed` on GitHub and either no merged pull request closes it, or one of them targets the Base, or the change is Implemented into the Base. A closed Specification child is satisfied by the same check. An open blocker implemented only into another base, or a closed blocker satisfying neither, produces `run.blocked` with that blocker named. The same rule releases a retained Specification once its children succeed in the batch. See `CONTEXT.md` BlockedBy / In-batch blocker for the canonical gate definition and [ADR-0069](../adr/0069-release-dependents-when-blockers-are-implemented.md) for the decision.

| Field | Description |
|-------|-------------|
| `blocked_by` | List of issue numbers that caused the block (in-batch blockers that finished `failure` or `blocked`, or external blockers whose code the dependent's Base branch lacks: open ones not Implemented into it, and closed ones with a closure that Base does not trust) |
| `batch_id` | Public BatchId for the batch that evaluated the dependency gate, when available |

#### `run.retry`
Emitted at the top of each retry iteration in the orchestrator's `for attempt` loop, between two attempts that are both actually about to run. The first attempt and the final attempt do not emit `run.retry`; the terminal `run.finished` (or `run.aborted`) covers those cases. Symmetric across the issue-driven and prompt-only retry loops; prompt-only runs use `issue: null` to match the existing prompt-only convention.

| Field | Description |
|-------|-------------|
| `attempt` | 1-indexed; matches the heartbeat's attempt indexing |
| `max_attempts` | Total attempts the run was budgeted for (`retries + 1`) |
| `previous_status` | `result.Status` from the previous iteration, verbatim (`failure` or `aborted` in practice; the spec's `idle_timeout` value is unreachable today because `withHeartbeat` flips non-success to `aborted` before the next attempt's `run.retry` fires) |
| `branch` | Branch the run is operating on |
| `last_log_lines` | `["line 1", "line 2", "line 3"]` — Up to 3 trailing lines from the agent log at retry time |
| `reason` | Closed retry cause: `agent-stalled`, `agent-failed`, `sandbox-timeout`, `kill-timeout`, `manual`, `context-exhausted`, or `lifecycle-owned-work` |

#### `run.idle_timeout`
Emitted when the heartbeat watchdog detects that the agent has produced no log output for the configured `run_idle_timeout` duration. The watchdog then kills the agent process and the run terminates as `aborted`. This event is diagnostic; the terminal status is set by the subsequent `run.aborted` event.

| Field | Description |
|-------|-------------|
| `issue` | GitHub issue number |
| `idle_seconds` | How long the agent was idle before the watchdog fired |
| `idle_timeout_seconds` | The configured idle timeout threshold |
| `attempt` | Which retry attempt this was (1-indexed) |
| `reason` | `"run_idle_timeout"` — Constant string identifying the trigger |
| `last_log_lines` | `["line 1", "line 2", "line 3"]` — Up to 3 trailing lines from the agent log at timeout |

#### `run.warning`
Emitted for non-fatal issues during sandbox cleanup.

| Field | Description |
|-------|-------------|
| `branch` | Branch name |
| `message` | Warning message |

#### `run.finished`
Emitted when an agent run completes.

| Field | Description |
|-------|-------------|
| `status` | Terminal status (`success`, `failure`, or `blocked`; `blocked` is reserved for dependency outcomes) |
| `branch` | Branch name |
| `base_branch` | Base branch name |
| `worktree_state` | `cleaned` when successful cleanup removes the worktree checkout and registration, `preserved` otherwise (for `failure`/`aborted`/`blocked` inspection and `--continue`) |
| `retries_total` | Total retry attempts configured |
| `retries_done` | Actual retries performed |
| `context_exhausted` | Present as `true` when the final attempt exhausted the OpenCode context and no clean retry remained |
| `run_kind` | Mirrors the `run.started` payload so projection sees a consistent kind on both events. |
| `reason` | Short string built from the error returned by the selection phase. |
| `blocker` | Optional dependency blocker classification and upstream issue list. |
| `completion` | Completion verification diagnostic for a merged implementation pull request. A `reason` of `merged-pr-missing-closing-reference` means the PR does not close the issue; `merged-pr-base-mismatch` means the code is not present on the Run's `base_branch`, or that could not be checked. A merged pull request that targets another branch, or whose base cannot be read, succeeds when the issue is Implemented on the Run's `base_branch`. The `merged-pr-base-mismatch` diagnostic includes `pull_request` (`0` for a closed issue the Run opened no merged pull request for), `actual_base` (empty when unavailable), `expected_base`, and `evidence_error` when the lookup failed. Either outcome is terminal failure and does not relaunch the agent. |
| `external_gate` | Retained terminal gate diagnostic; terminal payloads strip active `await`, `await_reason`, and `gate` fields. |
| `review_request` | Present for retained delegated-review outcomes; retains the confirmed request identity, current head, deadline, budget, elapsed time, response counters, validated request-scoped classification, outcome, and next action. |

#### `run.await`
Emitted when an issue-driven run ends its agent session while an external operation is actively resolving: current-head CI is queued/running, a delegated-review request has been confirmed and remains within its deadline, or a built-in agent hit its provider usage limit. A confirmed review request counts as ongoing from successful delivery, even before the reviewer starts. A provider usage limit counts as ongoing because the quota window resets externally: implementation recovery schedules near a validated provider reset when available, otherwise at ten-minute fallback intervals. Only a successfully completed scheduled wait counts toward the five-hour allowance; cancellation/interruption, capacity delay, and downtime do not. The run resumes the same supported session, and the final boundary probe plus configured ordinary fresh-session retries remain available. The limit is recognised from the phrases in `.sandman/agent-quota.md`. Reviewer quota recovery keeps a separate daemon-wide pause, scheduled at the review agent's trusted reset or ten minutes. A PR's existence, generic `pending` label, `REVIEW_REQUIRED`, `BLOCKED`, absent checks, stale head, or failed lookup/state read cannot alone authorize an await. Agent-owned work is resumed or fails with a structured next action instead of being parked. A legitimate await is non-terminal and does not consume an agent retry. Pending managed current-head CI carries a durable 30-minute deadline and check-execution identity in `ci_wait`; observing or restarting that execution never renews its deadline, while verified rerun execution links create a new bounded generation. A review request carries its confirmed request identity and deadline. The row keeps dependency ownership while the scheduler releases execution capacity between observations. When external work finishes, the run resumes on an available slot (or remains capacity-queued until one frees); it does not require manual continuation. Standalone CI retains its separate 60-minute/three-fix per-current-head invocation-local bounds.

The run timer pauses for every suspension, including ready-but-capacity-delayed work. Resume/continuation adds another active segment to the same RunID's total, even across batches. Waiting and ownerless recovery are excluded. Only a new RunID starts a fresh clock. Verified terminal decisions require no execution slot.

| Field | Description |
|-------|-------------|
| `await` | Always `true` |
| `await_reason` | Lifecycle reason such as `"pending"`, `"failed"`, `"review-timeout"`, `"ready-to-merge"`, `"actionable-feedback"`, `"usage-limit"` (provider reset), `"ci-recovery"` (diagnosed transient CI repair stalled), `"ci-shortage-recovery"` (the runtime reruns jobs a GitHub-hosted runner never picked up), or `"github-unavailable"` (a GitHub read failed verification or was inconclusive; `lookup_error` names it: `lookup-failed`, `refresh-failed`, `managed-ci-read-failed`, `managed-ci-inconclusive` or `blind-review-lookup-failed`; see `github_recovery` for its ten-minute schedule and 24-hour bound) |
| `gate` | Lifecycle state at await time |
| `ci_recovery` | Present when `await_reason` is `"ci-recovery"`: a matching confirmed transient rerun qualified stalled CI repair for runtime recovery every ten minutes. Records the window start, deadline, next attempt, status checks and rerun evidence. Unresolved recovery ends with `CI_RECOVERY_EXHAUSTED` after 24 hours. |
| `ci_shortage_recovery` | Present when `await_reason` is `"ci-shortage-recovery"`: a verified GitHub-hosted runner shortage on the current head. Records the window start, deadline, next attempt, status checks, the source workflow attempt, its shortage checks, the rerun requests made and the last rerun outcome. A definitive refusal ends with `CI_RERUN_REFUSED`; unresolved recovery ends with `CI_RECOVERY_EXHAUSTED` after 24 hours. |
| `branch` | Branch name |
| `base_branch` | Base branch name |
| `retries_total` | Total retry attempts configured |
| `usage_limit_waited_seconds` | Accumulated completed scheduled wait duration, charged only after a wait returns successfully and capped at five hours |
| `usage_limit_provider_reset_unix_seconds` | Optional reset instant accepted by the selected agent strategy from authoritative provider output |
| `usage_limit_deadline_unix_seconds` | Diagnostic expected exhaustion estimate; distinct from provider reset and never an operation deadline |
| `usage_limit_probe_first` | `true` on the ownership `run.await` a `sandman run` writes when it takes over another batch's quota wait (with its `batch_id`): it probes once before the recorded schedule. The probe's own outcome supersedes it |
| `review_request` | Present for retained delegated-review outcomes; retains the confirmed request identity, current head, deadline, validated request-scoped classification, outcome, and next action |
| `ci_wait` | Present for current-head CI waits; records the PR/head identity, durable managed CI deadline, and diagnostic same-head remediation attempts |

#### `run.resumed`
Emitted when the runtime relaunches the agent session in-session. Review feedback uses `reason: "feedback"`; a current-head approval with green CI and clean mergeability uses `reason: "approval"`; bounded external remediation uses `reason: "CI_WAIT_TIMEOUT"`, `"CI_FAILURE"`, or `"MERGE_CONFLICT"`. Non-terminal: the run stays active, keeps its RunID, and does not consume a retry.

Entry re-evaluation (session start) relaunches with the same evidence but is recorded as `run.continued` by the existing continuation flow — `run.resumed` marks only in-session relaunches.

Implementation permits three in-session lifecycle relaunches in addition to
entry. A fresh executor gets a fresh allowance; legacy cumulative repair ledgers
and retained same-head remediation counts cannot veto its launch.

| Field | Description |
|-------|-------------|
| `reason` | Resume cause: `"feedback"`, `"approval"`, `"CI_WAIT_TIMEOUT"`, `"CI_FAILURE"`, or `"MERGE_CONFLICT"` |
| `gate` | Lifecycle gate that triggered the resume: `"actionable-feedback"`, `"ready-to-merge"`, `"ci-wait-timeout"`, `"ci-failure"`, or `"merge-conflict"` |
| `branch` | Branch name |
| `base_branch` | Base branch name |
| `retries_total` | Total retry attempts configured |
| `run_id` | RunID continuity marker (equals the event's own `run_id`; the resume keeps the RunID) |
| `review_request` | Present for retained delegated-review outcomes; request-scoped review evidence attached to the resumed session |
| `ci_wait` | Present for CI deadline, CI failure, and merge-conflict remediation; records the current PR/head identity, durable managed CI deadline, and diagnostic same-head remediation attempts |

#### Implementation pull-request lifecycle
At a clean agent exit, the runtime consults the pull request once and applies one
lifecycle decision. Verified merged completion wins over retained review
evidence: a closing reference produces `success`, while an unverifiable or
missing closing reference produces `failure` with completion diagnostics.

Only an actively resolving current-head CI operation, a confirmed, in-deadline
delegated-review request, or a recognised provider usage limit produces `run.await` without consuming an agent retry.
A review request is active from successful trigger confirmation, even before a
review run starts. A usage limit is active because the provider quota window resets externally: implementation recovery schedules at the trusted provider reset or falls back to ten minutes, counting each successfully completed scheduled wait up to five hours. Cancellation/interruption, downtime, and capacity delay are uncharged; the final boundary probe and configured ordinary fresh-session retries remain available. Reviewer recovery keeps its separate daemon-wide pause, at the trusted reset or ten minutes, and a restarted review daemon probes once first. Pending managed current-head CI is bounded by its durable per-head 30-minute
deadline, that is, for each identified check execution on the current head (a
CI generation). A new head or a verified rerun of the checks on the same head
starts a new generation; observing CI or restarting Sandman never extends the
deadline, and legacy head-only evidence binds to its execution identity once. The logical row keeps its
dependents queued while execution capacity is released between observations.
When the review produces request-scoped feedback or approval, the implementation
resumes on an available slot to repair or merge; if capacity is full,
`run.capacity_queued` durably records the ready continuation and rehydrates it
through normal run admission after a process restart. It revalidates the live
head/request before launch. Deadline expiry,
unsupported gates, missing PR publication, stale heads, lookup/state errors, and
the exhausted historical in-session relaunch allowance cannot prolong waiting: the runtime resumes
implementor-owned work where possible or terminalizes with a structured failure
and next action. A continuation or in-session relaunch re-evaluates the same
facts. Retained review records are evidence only and cannot override verified
merged completion. Explicit cancellation emits `run.aborted` and prevents the
held dependent from launching.

Closed pull requests without a merge are terminal `failure`. Terminal
`blocked` remains exclusively the dependency outcome emitted by `run.blocked`.

#### `run.aborted`
Emitted when a run is aborted via context cancellation (e.g. SIGINT/SIGTERM). Also emitted for runs that were still queued (waiting on the turn gate or the start gate) when the batch was cancelled, and cascaded to dependents whose in-batch blocker finished with status `aborted` (instead of `run.blocked`). For queued/cascaded runs, the `RunID` matches the prior `run.queued` event so projection collapses to a single `RunState`.

Payload shape depends on the abort path:

- **Active run cancelled** (same as `run.finished`): `status`, `branch`, `base_branch`, `worktree_state`, `retries_total`, `retries_done` with `status: aborted`.
- **Queued/blocked run cancelled or cascaded**: minimal payload — `status: aborted`, plus optional `aborted_by` listing the upstream blocker(s) for the cascade case.

#### `ci.recovery.*` and `ci.shortage_recovery.*`
Emitted while the runtime itself reruns failed CI. The runtime reads them back, also after a restart, so it never repeats a request that may already have been sent. A Run's status never comes from them. Each payload carries `branch`, `base_branch`, `batch_id` and the recovery record described under [`run.await`](#runawait): `ci_recovery` or `ci_shortage_recovery`.

| Type | Meaning |
|------|---------|
| `ci.recovery.status_check` | Recovery is due and read the GitHub status; `status_decision` is `attempt` or `skip` |
| `ci.recovery.rerun_intent` | Written before the failed job is rerun; `mutation_intent` identifies the request |
| `ci.recovery.rerun_outcome` | What the read-back showed for `intent_id`: `rerun_outcome`, `workflow_attempt` and `source_attempt` |
| `ci.shortage_recovery.window_opened` | A verified runner shortage opened its 24-hour window |
| `ci.shortage_recovery.status_check` | Recovery is due and read the GitHub status; `status_decision` is `attempt` or `skip` |
| `ci.shortage_recovery.rerun_intent` | Written before the failed jobs are rerun; the record's `mutation_intent` identifies the request |
| `ci.shortage_recovery.rerun_outcome` | What GitHub answered to `intent_id`: `rerun_outcome` |
| `ci.shortage_recovery.binding_retired` | The pull request's base or CI identity changed, so the window opened for the old one no longer counts |

## Run logs

Each agent run writes its output to the run's log file inside the batch directory. The file captures both stdout and stderr from the agent process, prefixed with run-specific timestamps.

The built-in `opencode` preset renders OpenCode's JSON events into readable text. The built-in `claude` preset renders Claude Code's stream-json the same way, ending with a `Result:` summary line; see [Agent Compatibility > Readable logs](agent-compatibility.md#readable-logs).

## Resuming an agent session from the host

Each Run records its agent session in its `session.json`, as soon as the agent
reports one. Open the Run in the Portal and select **Details**: `agentSessionId`
holds the Claude Code or OpenCode session ID. It is the same field for both
agents and is empty until a session is recorded. The ID stays with the Run,
including after `sandman archive`.

To open the conversation on the host:

- **Claude Code**: `claude --resume <agentSessionId>`. Run it from the Run's
  worktree (`.sandman/worktrees/<branch>`) so tools act on that checkout. Claude
  Code finds the session from any directory. While the Run is still live, add
  `--fork-session` so two processes do not write to the same transcript.
- **OpenCode**: `opencode --session <agentSessionId>`, from the Run's worktree.

In container mode, Claude Code's working directory is
`/workspace/.sandman/worktrees/<branch>`, not the host path. That is why the
default `claude --resume` picker on the host does not list Sandman sessions;
resume them by ID. Their transcripts are under host
`~/.claude/projects/-workspace--sandman-worktrees-*` directories, which you can
delete like any other Claude Code transcripts. Resume-by-ID across directories
was verified with Claude Code 2.1.302.

Resuming by hand does not change the Run's lifecycle. Sandman keeps its own
events and decides retries, waits, and merges as usual.

## Worktree hints

```bash
sandman run 42
```

Every completed run prints `worktree: <path>` on stdout. Succeeded runs are auto-cleaned (the worktree checkout and registration are removed); failed/aborted/blocked runs keep their worktrees for inspection and `sandman run --continue`, and are removed with `sandman clean`.

Prompt-only runs print the same summary shape, but their issue column appears as `prompt-only` instead of `#<number>`.

## Graceful shutdown

When Sandman receives SIGINT or SIGTERM (e.g., Ctrl+C):

1. Running agents are notified (SIGTERM forwarded to agent process)
2. Sandman waits up to 10 seconds for agents to finish gracefully
3. If agents are still running after the timeout, Sandman sends SIGKILL
4. The control socket is closed — any connected `sandman attach` clients see EOF and exit
5. Partial results and events are preserved in the event log
6. `sandman run` (or `sandman run --continue`) prints `batch aborted by operator` to stderr, prints the final summary (with the aborted bucket), and exits with code 130 (the standard Unix code for SIGINT). A real run failure still prints the existing `run batch: ...` message and exits non-zero.

## Idle timeout

The heartbeat watchdog monitors agent log output. If no new output appears for `run_idle_timeout` seconds (default: 3600, i.e., 60 minutes), the watchdog aborts the run.

**What triggers it:**
- Agent blocked on an interactive stdin prompt with no output
- Agent in an infinite loop with no logging
- Agent deadlocked with no progress
- Any situation where the agent process is alive but not producing output

**What the user sees:**
1. A `run.idle_timeout` event is written to `.sandman/events.jsonl` with diagnostic payload (`idle_seconds`, `idle_timeout_seconds`, `attempt`, `reason`, `last_log_lines`)
2. The agent process is killed
3. The run is emitted as `run.aborted` with status `aborted`
4. The batch summary shows the run in the `aborted` bucket
5. If retries are configured and retries remain, the run is retried

**Disabling:**
Set `run_idle_timeout: 0` in `.sandman/config.yaml` or pass `--run-idle-timeout 0` to disable the watchdog. Use this when running agents that are legitimately silent for long periods (e.g., waiting for external webhooks).

## Understanding run status

### Blocked runs

- A dependency-blocked run has one or more `BlockedBy` issues that are not satisfied at the start decision: an in-batch blocker is satisfied by terminal batch status `success` alone (a successful blocker whose issue is still `open` does not block its dependent), while an external blocker must be Implemented into the dependent's Base branch, or be `closed` on GitHub only when no merged pull request closes it, one of them targets the Base, or the change is Implemented into the Base. A blocker that finished with `failure` or `blocked` produces terminal `run.blocked` with no agent launch or wait state, including the upstream blockers.

Only dependency-blocked runs appear in the blocked bucket of the batch summary:

```
Summary: 3 succeeded, 0 failed, 1 blocked
  #42  success  42-fix-login
  #43  blocked
```

If a dependency blocker finished with status `aborted`, the dependent is itself emitted as `run.aborted` (with `aborted_by` listing the upstream blocker) and counted in the aborted total rather than the blocked total.

### Queued runs

When all container slots are full (container capacity reached and max containers limit hit), eligible `AgentRun`s wait in a queue. The event log records queue-related events. Runs are dispatched as capacity frees up within the same batch. An awaiting row does not reserve a slot while its external poll timer is active. Once that timer elapses, it is placed ahead of ordinary queued rows, in FIFO order among ready awaited rows. This ordering applies only to a free slot: it never preempts an executing run, exceeds effective parallelism or container capacity, or bypasses `start_delay`.

## Status labels

With `status_labels: true`, a Run's outcome is also visible on its GitHub work item as `sandman:implemented` (the implementation merged) or `sandman:needs-attention` (failure, blocked or stalled). Use them to scan the issue list; use `sandman status`, `sandman history` and the event log for the real state. The labels are a best-effort projection written after the event they reflect and never read back, so a label can briefly lag or be stale (for example after a daemon restart) without affecting the Run.

A rejected label write appears as a `warning: status label: ...` line on Sandman's error output and nowhere in the event log: it adds no event and never changes the Run's outcome. See [Configuration > Status labels](configuration.md#status-labels).

## Summary output

After a batch completes, Sandman prints a summary:

```
Summary: 2 succeeded, 1 failed
  #42  success  42-fix-login
  #43  failure  43-add-tests
  #44  success  44-update-docs
```

Buckets with a zero count are omitted. A batch interrupted by SIGINT/SIGTERM prints the aborted runs in their own bucket and exits with code 130:

```
Summary: 1 succeeded, 1 aborted
  #42  success  42-fix-login
  #43  aborted  43-add-tests
```

Prompt-only runs show the same summary with `prompt-only` in the issue column.

## Archive

`sandman archive` ships four subcommands and every one of them is per-row aware.

| Subcommand | Behaviour |
|------------|-----------|
| `sandman archive run <runId>` | Move `runs/<runId>/` from `.sandman/batches/<batchId>/` to `.sandman/archive/<batchId>/runs/<runId>/`. The AgentRun's event projection must be terminal; sibling rows and the batch daemon stay untouched. Persists a per-row `Runs[]` artifact record carrying `status: "archived"` and `archivePath` for crash recovery; the event-derived AgentRun status is unchanged. |
| `sandman archive batch <batchId>` | Move the whole batch dir from `.sandman/batches/<batchId>/` to `.sandman/archive/<batchId>/`. The batch daemon must be gone and every AgentRun in the batch must be event-terminal; otherwise the command refuses. Flips the batch-level `status` to `archived`. CLI-only — not exposed via HTTP. |
| `sandman archive older-than <days>` | Walk every `runs/<runID>/run.json` across batches whose daemon is gone and archive each terminal row created before the cutoff (manifest creation time, or manifest mtime). Already-archived rows are skipped via the per-row `Runs[]` record. |
| `sandman archive stale` | Run the same stale-recovery pass as `clean --stale` (emit `run.aborted` for unterminated runs in dead batches), then walk every `runs/<runID>/run.json` and archive each terminal row. |

Per-row archive does not edit `events.jsonl` and does not touch `.sandman/worktrees/`. The HTTP `POST /api/runs/archive` endpoint shares the `archive run` contract: per-row, empty `200` on success, structured `409` (with `archivePath`) on collision or non-terminal, `404` when the row id is unknown. Like every Portal mutation, it answers `403` when the request carries an `Origin` other than the portal's own and `415` when it is not sent with `Content-Type: application/json`; see [Request checks](portal.md#request-checks).

Bulk commands process each row individually; a batch with multiple terminal rows archives them one at a time and leaves any still-active row live. Whole-batch archive is the only path that moves the batch root.

## Upgrades

Sandman does not generally migrate on-disk state across version upgrades. Runs waiting on a pull-request review are carried forward when their saved review request, head, and state are complete and valid; incomplete or stale legacy review state is never promoted. Clearing `.sandman/` discards waiting runs and their history, so do it only when status or portal rows still look wrong after upgrading and no run needs to be preserved: clear `.sandman/` and re-run `sandman init`. See [Upgrades](../architecture/disk-layout.md#upgrades) for the exact contract and [Troubleshooting](../help/troubleshooting.md#portal-shows-unknown-rows-after-upgrading-sandman) for the symptom and fix.
