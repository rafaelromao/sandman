# Disk layout

## Intro

Every persisted Sandman artifact lives under `<repo>/.sandman/` (with two documented exceptions: out-of-repo tempdirs used as fallback parents for config snapshots, and the shared `~/.agents/skills/sandman/**` skill tree installed into the user's home).

## Canonical tree

```
.sandman/
├── Dockerfile                          # scaffold (init only)
├── config.yaml                         # scaffold (init only)
├── prompt.md                           # scaffold (init only)
├── agent-quota.md                      # scaffold (init or first use): user-editable quota phrases
├── certs/<fingerprint>.crt             # scaffold (init --ca-cert): trusted CA certificates baked into the image
├── events.jsonl                        # runtime, multi-writer (O_APPEND)
├── events.jsonl.malformed              # runtime sidecar (quarantined torn lines)
├── events.jsonl.lock                   # runtime coordination lock (persistent)
├── batches.json                        # runtime, atomic-rename
├── batches.json.bak                    # runtime sidecar (previous-good backup)
├── archive/                            # archived batches (after `sandman archive`)
├── batches/                            # per-batch + per-row tree
│   └── <batchID>/
│       ├── batch.json                  # batch manifest
│       ├── batch.sock                  # batch control socket
│       ├── config/                     # container config snapshot (batch-owned, only while in use)
│       └── runs/<runID>/
│           ├── run.json                # row manifest (atomic-rename)
│           ├── run.log                 # O_APPEND prefixed stdout/stderr
│           ├── session.json             # agent session identity, OpenCode or Claude Code (atomic-rename)
│           ├── run.sock                # per-row control socket
│           ├── review-state.json       # review dedup state (atomic-rename)
│           ├── decision.md             # durable review decision copy (atomic-rename)
│           ├── pending-publication.json # exact redacted review publication outbox
│           ├── review-snapshot.json    # review provenance: request, head, prior-review flag, reviewer, prompt template (atomic-rename)
│           ├── review-contract.json    # review report contract diagnostic (atomic-rename)
│           └── config/                 # per-row container config snapshot (review Runs, only while in use)
├── reviews/
│   ├── review-prompt.md                # scaffold (init only)
│   ├── quality-rules.md                # scaffold (init only)
│   ├── quota-pause.json                # review quota gate, provider reset, and recorded pause intervals (atomic-rename)
│   ├── health-repair.json              # health-repair episode evidence and budget (atomic-rename)
│   ├── health-repair.json.lock         # serializes health-repair evidence updates
│   ├── claims/                         # health-repair launch claim
│   └── review.sock                     # review-daemon control socket
├── worktrees/<branch>/                 # per-run worktree (git)
│   ├── .sandman/task.md                # per-worktree rendered prompt
│   ├── .sandman/task-anchors           # nonce of the Task's structure markers (ADR-0066)
│   └── .sandman/task-history/          # complete Tasks archived before compaction
└── state/                              # runtime sidecars
    ├── run-claims/<RunID>.lock          # advisory RunID ownership claim; `clean --stale`/`--all` remove it once the Run is event-terminal
    ├── waiting/<RunID>.json             # initial-admission schedule/lease (no Task required)
    ├── .prompt-version                 # SHA-256 of materialized prompt template
    ├── .built_with_sandman             # empty control file (badge sidecar)
    ├── <N>.head_sha                    # legacy implementor review compatibility sidecar
    ├── <N>.review_registration.json    # atomic runtime-owned review registration
    ├── <N>.review_registration.json.lock # registration writer coordination lock
    ├── <N>.addressed_comments          # per-PR addressed-comment list
    ├── <N>.review_request.json         # legacy confirmed delegated-review request
    ├── <N>.review_request.json.state   # legacy request-wait result sidecar
    └── <N>.review_request.json.state.snapshot.json # raw snapshot plus request classification
```

## File modes

The event log, run logs and archives hold agent output and repository content,
so Sandman creates them for their owner only:

| Created by Sandman | Mode |
|--------------------|------|
| `events.jsonl`, `events.jsonl.malformed`, `events.jsonl.lock` | `0600` |
| `batches/<batchID>/runs/<runID>/run.log` | `0600` |
| Run folders, `batches/<batchID>/runs/<runID>/` | `0700` |
| `archive/` and the directories that Sandman creates under it | `0700` |

A mode applies when Sandman creates the file or directory. An event log, run
log or archive directory that already exists keeps its mode: Sandman runs no
`chmod` on them and never changes modes recursively. The batch and per-row
socket servers still set the folder that holds their socket to `0700`, and
follow a symlink if that folder is one.

A repository that already has an event log therefore keeps the old mode of that
file, usually `0644`. To close such a repository to the other users of the host,
run this once:

```bash
chmod 700 .sandman
```

This one change stops them reaching anything below `.sandman/`, including the
configuration, prompts and worktrees. It does not protect a file outside
`.sandman/` that a symlink inside it points to.

Other users of the host, members of your group included, can't read the event
log files, run logs, run folders and archive directories that Sandman now
creates. Worktrees, the configuration and prompts keep their usual modes, so run
the same `chmod` in a new repository to close them too. The limit also applies
between your own accounts: logs created by a run started with `sudo` belong to
root, and your user can no longer read them. A run's container is mapped to the
user that runs Sandman, so it still reads them.

## Per-artifact table

### Lifecycle contract

AgentRun lifecycle is folded exclusively from `events.jsonl` through
`events.RunState`. Status, history, Portal, archive eligibility, completed-Run
cleanup, and recovery share its terminality predicate. Initial `run.queued`
admissions tagged `initial_admission: true` are unfinished; untagged historical
records and explicit `terminal_placeholder` records remain terminal placeholders.
A started `run.capacity_queued` continuation remains waiting. The event outcome,
not artifact availability or a scheduling label, authorizes terminal operations.

Started suspension schedules live in `<batch>/runs/<RunID>/wait.json`; initial
admissions use `state/waiting/<RunID>.json` without creating execution folders.
`<batch>` is the Batch's frozen indexed directory, and every record carries the
Batch's public ID, never the directory basename.
Atomic leases preserve ownerless intent for five minutes capped by a hard
operation deadline, while stable advisory claims fence ownership. Worktree-local
`<PR>.ci_wait.json` retains managed CI head and check-execution identity with a
fixed 30-minute deadline per execution. Re-observation and restart preserve it;
new rerun execution links create a new bounded generation. Legacy head-only
records bind once when that identity is available. Remediation counts are
diagnostic, not cumulative repair reservations.
Legacy `<PR>.lifecycle-budget.json`, `<PR>.review-launch-<digest>.json`, and
`<PR>-standalone-ci-<head>.json` budget ledgers are obsolete and ignored for
execution admission. Standalone CI keeps its 60-minute window and three-fix
allowance per current head within one invocation. Reviewer request/head advisory
artifact claims and durable decision-publication evidence remain authoritative
for exclusivity and publication recovery.

Quota await and ready events persist `usage_limit_waited_seconds`,
`usage_limit_provider_reset_unix_seconds` when the selected agent strategy has
validated one, and `usage_limit_deadline_unix_seconds`. The provider reset is
authoritative scheduling evidence; the last field is a recomputed expected
exhaustion estimate, not a hard deadline. A quota `wait.json` stores the next
scheduled due instant in `NextPollAt`, uses stable `quota:<RunID>` operation
identity, and has zero `OperationDeadline`. Its `usage_limit_probe_first` flag
marks a continuation that took over another batch's quota wait and probes once
before `NextPollAt`; checkpoints drop it once that probe launches, and the
recovered ownership `run.await` carries the same claim with its `batch_id`.
Within the claiming batch a valid checkpoint is preferred on restart; when it is
missing, recovery reconstructs the due time from the current await event. Waited seconds increase only after a full scheduled wait succeeds,
capped at the remaining five-hour allowance. Legacy quota estimates normalize
during reads and live-owner writes without extending existing ownerless grace.
Missing/invalid accounting disables additional quota waits but allows configured
bounded ordinary execution.
These files record ownership/readiness/timing only, never mutable lifecycle status.

`batches.json` Batch/Run statuses (`active`, `archived`, `unavailable`) describe
artifact location/availability, never execution outcome. Archiving relocates
artifacts without rewriting events. Missing artifacts do not revise a terminal
AgentRun. Socket liveness is process-ownership evidence, never completion;
recovery appends `run.aborted` only for eligible non-terminal work and preserves
terminal queued/blocked placeholders and capacity-queued continuations.

`runs/<runID>/run.json` is an atomic artifact manifest and execution snapshot.
Identity, branch, worktree, kind and timestamps support artifact lookup, age
selection and ownership validation. Its existing `status` field is best-effort
compatibility/inspection metadata written at start, finish and stale recovery;
it may lag or disagree with events and is **never** a lifecycle fallback.
An absent/unreadable manifest can prevent metadata-dependent artifact operations,
but cannot change the event outcome. Absent events mean unknown lifecycle;
event-read failures cannot authorize terminal-only operations. Portal rows with
only artifact evidence show `unknown` without a fabricated finish time.

Per-row archives live at `archive/<batchID>/runs/<runID>/` while sibling Runs
remain in `batches/<batchID>/runs/`. Whole-batch archive moves the Batch only when
its daemon is gone and all members known from directories, index records and
event batch identity have terminal projections. See [Architecture Overview](overview.md#run-status-is-a-projection-not-a-record).

| Path | Layout method | Writer | Reader | Cleanup owner | Lifecycle |
|------|---------------|--------|--------|---------------|-----------|
| `Dockerfile` | scaffold | `sandman init` | container runtime | repo (manual) | init only |
| `config.yaml` | scaffold | `sandman init` | Sandman (config load) | repo (manual) | init only |
| `prompt.md` | scaffold | `sandman init` | prompt renderer | repo (manual) | init only |
| `agent-quota.md` | scaffold, written only when missing (atomic-rename) | `sandman init`, or the first launch, review classification, `sandman run` or `sandman review` that finds it missing; never replaced | every agent launch and review quota classification (read again each time) | repo (manual; delete to restore the shipped phrases) | init or first use |
| `certs/<fingerprint>.crt` | scaffold, atomic-rename | `sandman init --ca-cert` | container image build (`COPY`), Dockerfile drift check | `sandman init --ca-cert none` | init only |
| `events.jsonl` | runtime, O_APPEND | orchestrator / run loop | `events.RunState` projection, portal, CLI status | never (append-only log) | continuous |
| `events.jsonl.malformed` | runtime sidecar | event writer (on torn line) | human / log triage | `sandman clean` (optional) | per torn line |
| `events.jsonl.lock` | runtime coordination | event logger | event logger | never (stable advisory-lock inode) | continuous |
| `batches.json` | runtime, atomic-rename | orchestrator (on batch start, status change, archive) | portal, `sandman archive`, orchestrator | never (master index) | continuous |
| `batches.json.bak` | runtime sidecar | atomic-rename writer (previous-good backup) | human / disaster recovery | never (rotated on next atomic-rename) | per rewrite |
| `batches.json.lock` | runtime coordination sidecar | batch-index transaction writer | batch-index transaction writer | never (advisory lock; OS releases held lock on writer exit) | continuous |
| `archive/` | runtime | `sandman archive` | portal, orchestrator (read-only) | `sandman archive` (move source), `sandman clean` (delete archived) | per archived batch |
| `archive/<batchID>/...` | runtime | `sandman archive run` / `sandman archive older-than` | portal, orchestrator (read-only after archive) | `sandman clean` | retired batch |
| `batches/<batchID>/` | runtime | orchestrator (batch start) | orchestrator, portal, attach client | `sandman archive` / `sandman clean` (retained while any row is needed) | per batch |
| `batches/<batchID>/batch.json` | runtime, atomic-rename | orchestrator (batch start, status change) | orchestrator, portal | `sandman archive` / `sandman clean` | per batch |
| `batches/<batchID>/batch.sock` | runtime | daemon on start | attach client, orchestrator | daemon on stop | per batch |
| `batches/<batchID>/config/` | runtime, container snapshot (directories `0700`, files `0600` plus the owner's execute bit) | `PrepareContainerConfigMounts` | container runtime (bind-mount) | the owning process when the batch ends, else the [snapshot sweep](#config-snapshot-sweep) | per batch |
| `batches/<batchID>/runs/<runID>/` | runtime | orchestrator (per-row execution path) | orchestrator, portal | `sandman archive run` / `sandman clean` (retained after success) | per AgentRun |
| `batches/<batchID>/runs/<runID>/run.json` | runtime, atomic-rename | orchestrator (run start, status change, finish) | orchestrator, portal, attach client | `sandman archive` / `sandman clean` | per AgentRun |
| `batches/<batchID>/runs/<runID>/run.log` | runtime, O_APPEND | `AgentRun.Execute` (prefixed stdout/stderr) | `readPortalTextFile`, attach client | never (run log is canonical per-run artefact) | per AgentRun |
| `batches/<batchID>/runs/<runID>/session.json` | runtime, atomic-rename | agent execution boundary, as soon as the session is observed and again after the attempt | runtime-owned re-entry and explicit session reuse (own protocol only), Portal Run details (`agentSessionId`) | never (retained with Run) | per OpenCode or `claude` AgentRun (`opencode-session/v1` or `claude-session/v1`) |
| `batches/runs/<runID>/session.json` | legacy compatibility evidence | prior runtime versions | explicit reuse lookup when the canonical batch path is absent | never | legacy Run only |
| `batches/<batchID>/runs/<runID>/run.sock` | runtime | command server on per-row start | external caller (`{"action":"abort","issue":N}`) | command server on per-row completion | per AgentRun |
| `batches/<batchID>/runs/<runID>/review-state.json` | runtime, atomic-rename | review state store (dedup, claim lock, retry budget; `quotaRetry` marks a retry stamp that gates only while the daemon-wide quota pause is active) | review state store | `sandman archive` / `sandman clean` | per review AgentRun |
| `batches/<batchID>/runs/<runID>/decision.md` | runtime, atomic-rename | review daemon (copied from the review worktree's handoff `decision.md`) | review daemon (rehydrate fallback when no outbox exists), verdict reader | `sandman archive` / `sandman clean` (retained with Run) | per review AgentRun |
| `batches/<batchID>/runs/<runID>/pending-publication.json` | runtime, atomic-rename | review daemon, before posting (exact redacted body plus publication identity) | review daemon (post, restart rehydrate with remote duplicate check) | review daemon, only after the post is acknowledged; deleting the worktree `decision.md` does not clear it | per unacknowledged review publication |
| `batches/<batchID>/runs/<runID>/review-snapshot.json` | runtime, atomic-rename | review daemon, at launch (request, reviewed head, prior-review flag, reviewer agent and model, review prompt template path, digest and origin) | review daemon (publication provenance and staleness; contract diagnostic) | `sandman archive` / `sandman clean` (retained with Run) | per delegated review AgentRun |
| `batches/<batchID>/runs/<runID>/review-contract.json` | runtime, atomic-rename | review daemon, when it copies `decision.md` (verdict, escalation level, contract gaps, reviewer and template identity) | operators diagnosing review quality; never lifecycle or approval state | `sandman archive` / `sandman clean` (retained with Run) | per delegated review decision |
| `batches/<batchID>/runs/<runID>/config/` | runtime, container snapshot (same modes) | `PrepareContainerConfigMounts`, for review Runs | container runtime (bind-mount) | the owning process when the Run ends, else the [snapshot sweep](#config-snapshot-sweep) | per AgentRun |
| `.../config/.sandman-owner` | runtime, digest of the host name; marks a snapshot whose folder its owner keeps locked | `ResolveConfigMounts`, before the snapshot gets its name | snapshot sweep | removed last, with its snapshot | per config snapshot |
| `reviews/review-prompt.md` | scaffold | `sandman init` | review daemon (materialization + live template render) | repo (manual) | init only |
| `reviews/quality-rules.md` | scaffold | `sandman init` | review daemon (prompt materialization) | repo (manual) | init only |
| `reviews/quota-pause.json` | runtime, atomic-rename | review daemon (usage-limit review failure / probe, for OpenCode and Claude Code review agents): `paused_until` is the next probe (trusted provider reset or ten minutes), `provider_reset` the trusted reset itself | review daemon (startup / tick; a restarted daemon probes once before a future `paused_until`), managed review observer | active pause closes on a successful probe; completed intervals are retained | provider-wide quota recovery |
| `reviews/health-repair.json` (+ `.lock`) | runtime, atomic-rename under a permanent lock file | review daemon health recovery | review daemon (repair admission, budget, paused outcome) | review daemon (record resets once every failed operation succeeds) | per failure episode; each repair itself is a modifying prompt-only Run on the host under `batches/<repair-run-id>/`, unlike read-only reviewers |
| `reviews/claims/` | runtime, launch claim | review daemon health recovery | review daemon (one health repair at a time) | released when repair supervision ends | per health repair |
| `reviews/review.sock` | runtime | review daemon on start | review daemon CLI | review daemon on stop | continuous |
| `worktrees/<branch>/` | runtime, git worktree | `git worktree add` (orchestrator) | agent, orchestrator | orchestrator (auto-cleaned on `success`; preserved on `failure`/`aborted`/`blocked` for `--continue` / inspection) + `sandman clean` (remaining cases) | per AgentRun |
| `worktrees/<branch>/.sandman/task.md` | runtime, atomic-rename | prompt renderer (or `--continue` skips render and reads existing); an implementation launch's compaction rewrites it above `task_compact_bytes`, or at a `run --continue --compact` row's first launch | agent | orchestrator (removed with worktree on `success`) + `sandman clean` (preserved with worktree otherwise) | per AgentRun |
| `worktrees/<branch>/.sandman/task-anchors` | runtime, atomic-rename; the nonce of the Task's structure markers | implementation launch at a fresh render | Task compaction | removed with the worktree | per fresh implementation render |
| `worktrees/<branch>/.sandman/task-history/<RunID>-<UTC timestamp>[-N].md` | runtime, atomic create (temp file hard-linked into place, never replacing a file), written before the compacted Task | implementation launch (RunID), including the first launch of a `run --continue --compact` row | agent, on demand | removed with the worktree | per compaction |
| `state/.prompt-version` | runtime, atomic-rename | prompt materializer | prompt materializer (cache check) | `sandman clean` (optional) | per prompt template change |
| `state/.built_with_sandman` | runtime, empty control file | badge sidecar (post-batch) | portal / status badge | `sandman clean` (optional) | per post-batch badge |
| `state/<N>.head_sha` | legacy compatibility evidence | existing implementor review path (legacy only) | runtime diagnostics / stale-approval compatibility | implementor review lifecycle | per confirmed request |
| `state/<N>.review_registration.json` | runtime, atomic-rename | orchestrator (after confirmed implementation review trigger) | implementation pull-request lifecycle evidence | implementor review lifecycle | per confirmed request |
| `state/<N>.review_registration.json.lock` | runtime coordination | registration writer | registration writer | never (permanent advisory-lock inode) | continuous per PR |
| `state/<N>.addressed_comments` | runtime, atomic-rename | review daemon (per-PR addressed-comment list) | review daemon (dedup gate) | review daemon (rotates on PR close) | per PR |
| `state/<N>.review_request.json` | legacy compatibility evidence | existing implementor review path (legacy only) | runtime diagnostics / versioned wait compatibility | implementor review lifecycle | per confirmed request |
| `state/<N>.review_request.json.state` | legacy compatibility evidence | existing versioned wait path (legacy only) | runtime diagnostics / versioned wait compatibility | implementor review lifecycle | per confirmed request |
| `state/<N>.review_request.json.state.snapshot.json` | runtime, atomic-rename | versioned review wait | existing review classifier | implementor review lifecycle | per observation |

## Config snapshot sweep

A config snapshot holds credentials copied from the host, so it lives only as
long as something uses it. The process that creates one keeps an advisory lock
on the `config/` folder, marks it with `.sandman-owner`, and removes the
snapshot when the batch or review Run ends. If the process dies first, the
kernel frees the lock.

`sandman run` and the review daemon sweep at startup, and `sandman clean --stale`
and `--all` sweep after recovering crashed Runs. The sweep decides for each
snapshot:

| Folder lock | `.sandman-owner` | Batch socket | Removed |
|-------------|------------------|--------------|---------|
| held | any | any | no |
| free | from this host | not live | yes, whatever the Run status is: the owner is gone |
| free | from this host | live | when every Run it served is terminal |
| free | missing, unreadable, or from another host | not live | when every Run it served is terminal |
| free | missing, unreadable, or from another host | live | no |

Terminal means `events.RunState.IsTerminal`. An unknown Run, an issue of the
batch without a Run, and an unreadable manifest, index or event log all count as
not terminal. The status alone would not do: a crashed Run has no terminal
event, and a batch still uses its snapshot after the last one. A snapshot from a
release before the owner file has none, and a lock is visible within one kernel
only, so a snapshot from another host or a virtual machine needs the Run status
too. So does one from this host if its name has changed since. An empty `config/`
counts as marked by this host: it is the rest of a removal that failed. A container that can write to `.sandman/` can change the file, but not the
lock on the folder, so it cannot make a locked snapshot look unused.

The sweep keeps a snapshot of a live batch silently. Any other that it cannot
prove unused, cannot delete, or finds behind a symbolic link is named in a
warning, and the sweep goes on with the next one.

The sweep covers `config/` in the batch folders and in their Run folders:

- under `batches/` and `archive/`;
- in folders that `batches.json` places elsewhere under `.sandman/`. One outside
  `.sandman/` is named in a warning and left alone.

It does not cover `.sandman/runs/<runID>/config/` from before the per-batch
layout, `batches/runs/<runID>/`, or the temporary parent described below.

## Out-of-layout

The following artefacts do **not** live under `<repo>/.sandman/` and are documented here for completeness. They are out-of-layout by design — they are either shared across repos (skills) or out-of-repo tempdirs (config-snapshot fallback).

- **`os.MkdirTemp("", "sandman-config-*")`** — the **config-snapshot parent tempdir**, used by `PrepareContainerConfigMounts` when the caller passes an empty `runDir`. This is an out-of-repo tempdir because the agent's `ConfigDirs` / `ConfigFiles` mount resolution needs a parent to host the resolved snapshot tree when no run-owned parent is available. The directory is removed by the cleanup function returned from `prepareSnapshotParent`. Review quota probes use it. The snapshot sweep does not cover it, so a crash during a probe leaves the copied credentials there, readable by the host user only; delete the directory by hand.
- **`os.MkdirTemp(parentDir, ".config-*")`** — the **config-snapshot subdir**, atomically renamed to `<parentDir>/config/` once it is locked and marked with `.sandman-owner`, before anything is copied into it. When `parentDir` is a run-owned path, this lands back under `.sandman/batches/<batchID>/runs/<runID>/config/` and is on-layout; when `parentDir` is the tempdir parent above, this is the out-of-layout half of the same pair.
- **`~/.agents/skills/sandman/**`** — the **shared Sandman skill tree**, installed by `sandman init` into the user's home directory. This is repo-scoped *content* but not repo-scoped *location*: it is a single installed tree shared across every repo on the host, so it is intentionally out of the per-repo `.sandman/` layout. See `CONTEXT.md` §Sandman Skill.
- **`~/.claude/skills/sandman` and `~/.claude/skills/sandman-<mode>`** — **symlinks into the shared skill tree** created by skill sync so Claude Code, which discovers skills only under `~/.claude/skills/<name>/`, finds the Sandman skills. Links are replaced atomically (temporary link + rename); a real file or directory at a link path is left untouched.
- **`/tmp/sandman-<uid>/<sha256 prefix>.sock`** — the **deterministic short Unix socket address** (issue #2441), used when the logical `.sandman/batches/<batchID>/batch.sock`, `.sandman/batches/<batchID>/runs/<runID>/run.sock`, or `.sandman/reviews/review.sock` path exceeds the host `sun_path` limit. The hash is a 12-byte SHA-256 prefix of the full logical path, so for one user the same logical path always maps to the same short address, on every host. Daemons bind that address. Clients (attach, the Portal, liveness probes, the review guard) use it too, unless a daemon answers only at the address of an older release (next entry) or, for a root client, in the directory of the user who owns the run folder. Mode 0o600. Removed by the daemon on Stop. The directory `/tmp/sandman-<uid>/` belongs to the user who runs Sandman, with mode 0o700. The first daemon that needs it creates it, and it stays. Sandman refuses to bind there when the directory already exists and is a symlink, belongs to another user, or is open to group or others.
- **`/tmp/sandman-<sha256 prefix>.sock`** — where releases without per-user directories bound the same sockets. Sandman never binds it any more. Clients still look there when nothing answers at the current address, so a daemon that an older release started stays reachable after an upgrade. The socket must belong to the current user, or for a root client to root or the owner of the run folder.

## Base branch synchronization

Base branch refs are not Sandman artifacts. Before a run, Sandman fetches
`origin/<base>` and creates new run worktrees from that remote-tracking ref. A
checked-out base branch is fast-forwarded only through `git merge --ff-only`
when its sole worktree is clean. Dirty or multiply checked-out branches, a
branch whose worktree has a leftover merge autostash, and branches ahead of or
diverged from origin are left unchanged and reported with a warning. Sandman
never rewrites a checked-out base branch or resets a diverged local base branch
to origin.

## Upgrades

Sandman does not generally migrate on-disk state across version upgrades. The implementation-review registration path is the explicit exception: it validates complete legacy request/head/state evidence and atomically promotes it into the runtime-owned registration. Invalid or incomplete legacy evidence is never migrated. After upgrading, clear `.sandman/` and re-run `sandman init` when state is not covered by that compatibility path. See [Troubleshooting](../help/troubleshooting.md#portal-shows-unknown-rows-after-upgrading-sandman) for the symptom and fix.
