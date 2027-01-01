# Sandman

Domain vocabulary for Sandman, a CLI tool that orchestrates AFK coding agents in isolated sandboxes.

## Language

### **BlockedBy**:

The set of issue numbers that must be satisfied before a dependent AgentRun can start. Derived from the union of body references and GitHub native dependency fields. Satisfaction is decided per population: an in-batch blocker is satisfied by terminal batch status `success`, which means the blocker is Implemented into its Base branch, whether or not its GitHub issue is still open; an external blocker is satisfied at the instant just before start once it is Implemented into the dependent's Base branch, or once it is closed and the closure is backed by that Base: no merged pull request closes it, one that closes it targeted the dependent's Base, or the change is Implemented into that Base. Sandman never closes work items and never edits dependency relationships (ADR-0069).
_Avoid_: dependencies, prerequisites.

### **In-batch blocker**:

A blocker that is itself a member of the current Batch. The dependent may start as soon as the blocker reaches terminal batch status `success`, which means the blocker is Implemented into its Base branch, whether or not its GitHub issue is still open. Terminal `failure` or `blocked` on the blocker finishes the dependent as `blocked` with the blocker named in `blocked_by`, terminal `aborted` cascades `aborted` with `aborted_by`, and a blocker that has not finished keeps the dependent queued; no agent is launched and no wait state is added for a blocked dependent. References ADR-0069, which supersedes ADR-0054 and restores ADR-0016's single-source rule.
_Avoid_: local blocker, sibling blocker.

### **External blocker**:

A blocker named in an AgentRun's BlockedBy that is not a member of the current Batch. Sandman has no batch signal for it, so it consults GitHub at the instant just before start time, and the dependent may start once the blocker is either Implemented into the dependent's Base branch, whatever its open or closed state, or `closed` with a closure the dependent's Base trusts: no merged pull request closes it, one that closes it targeted that Base, or the change is Implemented into that Base; any other closure keeps the dependent blocked. A merged same-repo pull request that holds a native closing link to the blocker or closes it with a body closing reference implements it when its merge result is in the current remote history of the Base branch, even if later reverted, and a complete nonempty equivalent change verifiably present on that branch also implements it; a bare branch name, a label, or a plain mention such as `Refs #N` never counts. A blocker implemented only into another base, or not implemented and still open, keeps the dependent blocked with the blocker named in `blocked_by`. Dependency resolution and the pre-launch recheck share this one rule (ADR-0069).
_Avoid_: outside blocker, third-party blocker.

### **Agent**:

An external AI coding tool (OpenCode or Claude Code) invoked by Sandman via `os/exec`. Sandman does not contain the agent; it renders a command template and executes it.
_Avoid_: AI model, LLM, copilot.

### **AgentPreset**:

A built-in command, config source, auth profile, and default model for a known AI coding tool keyed by name (`opencode`, `claude`). `opencode` is OpenCode v2; OpenCode v1 is unsupported, and the deprecated `opencode-v2` name loads as `opencode` with a warning and is rewritten on save (ADR-0070). Declared in `config.BuiltInAgentPresets` and resolved by `config.ResolveAgentProvider`. Presets hold data only; the agent-specific run-loop behaviour for a preset is its AgentStrategy. A preset may own model providers that run its own CLI (`OwnedModelProviders`: `claude` owns OpenCode's `claude-agent`); another agent may use their models only when the owner is among the Installed agents, and such a launch borrows the owner's container auth (ADR-0071).
_Avoid_: Provider template, agent type.

### **AgentStrategy**:

The per-preset behaviour bundle the run loop selects once per launch with `strategyFor(preset)` in `internal/batch/agent_strategy.go`: command flags (model, variant), session selection, output parsing, context-rollover detection, and usage-limit classification/reset evidence. The strategy owns the structural gate of the usage-limit response; the phrases come from the launch's Agent quota phrases. Recognised implementation usage limits enter `run.await`; a trustworthy strategy-owned provider reset (Claude and OpenCode) schedules recovery near that instant, with ten-minute fallback polling and up to five hours of accumulated completed scheduled waits, plus same-session resume. The review daemon keeps its separate provider-wide quota recovery, scheduled at the review agent's trusted reset or ten-minute probes. Implementations are OpenCode and Claude; there is no passthrough, so a preset without a registered strategy fails its launch and every launch runs the preset's own built-in command, which reads the prompt on stdin (ADR-0070). No agent-name comparison may appear outside the selector and the preset and installer registries.
_Avoid_: agent type switch, preset check.

### **Agent quota phrases**:

The repository's user-editable `.sandman/agent-quota.md`: one shared list of literal, case-insensitive phrases (bullet lines; `#` comments) that recognize a built-in agent's provider usage limit inside its AgentStrategy's terminal error record. Written from the shipped default only when missing, read again before every launch and review classification, and validated (no empty, duplicate, or missing phrases); an invalid file starts no agent and stops an implementation Run with `AGENT_QUOTA_PHRASES`. Context-limit phrases stay in `context_error_phrases`.
_Avoid_: hardcoded quota literals, per-agent phrase lists.

### **Agent Provider**:

A built-in agent preset (`opencode`, `claude`) together with the tuning the `agents` config map applies to it. Custom agent providers and custom commands are not supported (ADR-0070); `agent` and `review_agent` must name a built-in preset.
_Avoid_: Agent type, runner.

### **AgentModel**:

A built-in agent model identifier overridden via `sandman run --model`. Each AgentPreset declares a default model (`opencode/big-pickle`, `sonnet`); the global `model` key applies only to agents that share the default agent's preset. An AgentModel whose provider another preset owns (a `claude-agent/<model>` on any agent but `claude`) needs the owner among the Installed agents: `config.ValidateInstalled` refuses it, naming the missing agent and the `sandman init --install-agents` fix, at `run`, `review`, `config set`, `init`, every review daemon batch and the container preflight, in container sandbox modes only.
_Avoid_: agent model, default model.

### **Installed agents**:

The built-in agent presets the repository's sandbox image installs, chosen with `sandman init --install-agents` and recorded only in the Dockerfile's `# sandman installed-agents:` header (ADR-0071). Container sandbox modes refuse an agent, or a model whose provider owner is missing, before any GitHub, worktree or container work; worktree mode and a Dockerfile without Sandman header lines enforce nothing.
_Avoid_: agent image, default agent (that is the `agent` config key).

### **AgentRun**:

One logical execution against one work item, identified by RunID. Its lifecycle and terminality come exclusively from append-only events. Initial queued admission is unfinished; started work never returns to queued. A continuation preserves the same AgentRun identity and accumulated active duration while its execution mode, session-reuse choice, and prior-run reference advance. A new RunID starts fresh. Artifact availability and ownership cannot revise outcomes. See `docs/architecture/run-state-machine.md` for the full transition contract.
_Avoid_: Run, job, task.

### **Prompt-only run**:

A Batch execution that runs without fetching a GitHub Issue. Also called a no-issue run. Prompt-only runs use a `<slug>-<timestamp>` branch name and carry a null issue in events and result output; human-facing summaries label them `prompt-only`.
_Avoid_: synthetic issue run.

### **Lifecycle relaunch allowance**:

The bound on implementation recovery: three relaunches in addition to entry.
For review feedback (formal requested changes, a daemon `changes_requested`
verdict, informal feedback and an approval override), only a previously unseen
pull-request head starts a fresh repair round. An earlier head keeps its allowance across waits and requests
in the active Run. Other gates retain their request-and-head rounds within one
executor session. Restart recovery and manual continuation start with fresh allowances.
A used-up allowance on work the implementor owns (merge work, CI repair, a
blind-review round, informal feedback bounded per head) ends the Run with
`REMEDIATION_BUDGET_EXHAUSTED` naming the gate; merge-conflict repair and the
expired CI wait keep waiting. A qualified CI repair enters the **CI recovery window**.
Ordinary agent retries and the ten-pass review loop retain their separate bounds.
_Avoid_: durable repair budget, cumulative remediation exhaustion.

### **Quality gate**:

The stable `quality-gate` status combines the CI jobs that every pull request must pass, including the Linux build, Portal browser continuity, four-platform snapshot packaging, and semantic PR title validation. Missing, cancelled, failed, or unexpectedly skipped checks reject the gate. Only main-push title validation may skip. Checked-in protection policy is distinct from verified active GitHub enforcement.

### **CI wait generation**:

A bounded managed CI observation operation identified by pull request, current
head, and the stable set of provider check-execution links. The same execution
keeps its thirty-minute deadline across status changes, polling, and restart.
A verified same-head rerun has new execution links and starts a new bounded
generation; an old expired wait cannot force repeated remediation while that
rerun resolves. Legacy head-only records bind once to a known execution.
Unavailable execution identity cannot renew an identified generation.

### **Portal continuity browser check**:

A required Linux CI status that exercises saved Portal logs through a real browser page across navigation, subject switches, reconnects, and reload. It runs separately from the default build matrix so the branch rules can require it explicitly.

### **Quota polling allowance**:

Five hours of accumulated completed scheduled waits for a recognized implementation provider limit. Schedule at a trustworthy strategy-owned provider reset when available, otherwise use ten-minute fallback polling. Add the scheduled duration only after the wait returns successfully, capped by the remaining allowance; cancellation/interruption, capacity delay, and process downtime consume none. Re-entry and restart preserve completed polling and due time; a continuation that takes over another batch's wait probes first (see Probe-first continuation), and within the claiming batch a valid durable checkpoint is preferred and current event evidence reconstructs a missing one. Expected wall-clock exhaustion is a diagnostic estimate distinct from provider reset evidence, not an operation deadline or ownership cutoff. The final boundary probe and configured fresh-session ordinary retries remain available; missing or invalid accounting disables additional waits while permitting bounded execution. Implementation pauses are batch-local; reviewer recovery remains daemon-wide, at the review agent's trusted reset or ten-minute probes, and probes once after a daemon restart.
_Avoid_: absolute quota deadline, fresh allowance on re-entry.

### **Probe-first continuation**:

A `sandman run` that takes over another batch's implementation quota wait launches the Run once immediately instead of honoring the recorded schedule, even a future provider reset, because quota may have been restored. The batch that claims the probe never probes twice, and a later continuation probes again. The probe spends no ordinary retry, keeps session reuse, and charges no skipped wait; a repeated limit re-arms from the probe's own reset or ten minutes. The review daemon's analogue is one probe after a restart. See ADR-0068 for the durable claim.
_Avoid_: blind quota wait on re-entry.

### **DependencyResolver**:

The component that extracts BlockedBy relationships from the issues batch preparation fetched, validates the dependency graph (detecting cycles and missing blockers), and produces a topologically sorted ResolvedBatch.
_Avoid_: scheduler, planner.

### **Batch preparation**:

The pre-execution step (`batch.Preparer`) that owns the whole issue graph before any AgentRun starts: one shared issue fetch, Specification discovery through the SpecificationResolver, satisfied-child filtering (a child that is Implemented, or closed with a closure the parent's Base trusts, leaves the graph, and the Implemented lookup is made only for the children discovery introduced, never for numbers the user typed), merging rehydrated ready rows, and dependency resolution through the DependencyResolver, including declared BlockedBy edges and Parent completion gates. It returns the ResolvedBatch; the cmd layer calls it once and does not call the resolvers directly. Issue selection drops satisfied work items the same way before preparation starts, in every selection mode, and reports each one; ready continuations are never filtered. A lookup failure fails the command rather than guessing (ADR-0069; per-mode behaviour in `docs/usage/commands.md`). The command tells preparation how each work item discovery or dependency expansion introduces would run (a continuation, and the Base branch it executes on) through the `batch.CandidateClassifier` seam, and hands over the satisfaction evidence selection gathered (`batch.SatisfactionEvidence`: confirmed closures and per-Base Implemented answers), so preparation judges every row the way selection and launch do.
_Avoid_: planner, pre-flight.

### **Specification**:


A GitHub issue whose body declares children — in any of the supported forms (body heading, body prose, issue comments, native GitHub sub-issues, mention-search fallback) — OR whose body carries the canonical Specification shape (`## Problem Statement` + `## Solution` + optional `## User Stories`). A Specification is a container for a set of vertical slices; Sandman recognizes it structurally and resolves it into its child issues before execution. Detection is body-based, not label-based. The no-other-gate contract drops the body-shape as the identification gate: child existence alone is sufficient. Body candidate harvesting walks the body's H2 sections in order and skips any section whose heading text matches a blocker-style name (`Blocked by`, `Depends on`, `Blocked-by`, mirroring `parseBlockedByHeading`); the residual non-blocker sections supply the prose and bullet references. Inline phrases like `Children: #10`, `Child Issues: #10`, `Blocked by #10`, and `Depends on #10` outside a heading are deprecated — prose mentions were sensitive noise.
_Avoid_: PRD, Product Requirements Document, spec (lowercase, ambiguous with spec files), epic, umbrella issue.
### **Explicit child declaration**:

A parent-side child relationship declared by a parseable entry under a recognized `Children`, `Child Issues`, or `Subissues` section, or by a native GitHub sub-issue relationship. It authorizes the child directly; a child-side `Parent` backlink is optional corroboration. Ordinary body prose, issue comments, and search results still require a matching parent-style backlink.
### **SpecificationResolver**:


Explicit child declarations bypass parent-section verification; ordinary body prose, issue comments, search results, and open-issue-scan candidates still require a matching parent-style backlink. The parent-side declaration is authoritative when it conflicts with child metadata.

The component that detects Specification issues, discovers their child issues (from `#N` shorthand or full issue URLs in the body's non-blocker sections, issue comments, native GitHub sub-issues, and a fallback mention search), and rewrites the input batch so each Specification is preceded by its accepted children and then itself retained as a regular AgentRun row. Child verification looks for any H2 section whose heading text declares a parent relationship (`## Parent`-style or `## Part of`-style — see Parent section below) and accepts the candidate when the originating spec's number is among that section's issue references (multi-ref parent sections are accepted when the spec is in the set). Runs inside Batch preparation after issue selection and before dependency resolution. A Specification with no accepted children, or whose children are all satisfied (Implemented, or closed with a closure the parent's Base trusts), runs as a single-row batch (no synthetic blockers, no retained parent, no per-flatten log line); a child that is itself a Specification is expanded recursively (per-flatten log line) rather than rejected, with depth bounded by the unique-set seen+addUnique pair, and the nested Specification is also retained at the end of its own expansion slice. Candidates that are also in the user-typed input list bypass the parent-section verification (the user owns the choice); the recursive-flatten path pulls the ancestor user input back into the output via the per-flatten expansion. It returns both the expanded issue list and an in-memory `ParentChildren` map (parent issue number → accepted children); Batch preparation passes that map to dependency resolution so each retained parent is held back from starting until its accepted children succeed in the batch (Parent completion gate). Satisfied children (Implemented, or closed with a closure the parent's Base trusts) are filtered out of the batch by Batch preparation after expansion, and so from the gate by the dep resolver (via the `known` set); the resolver itself records the full accepted set and does not drop them. The map never lands on GitHub — it is purely an in-batch edge. References ADR-0021 for the high-level flow, ADR-0042 for the harvest-time blocker carve-out and the generalised parent-section matcher, ADR-0045 for the broadened children-heading detection, ADR-0046 for the `## Part of` parent-section widening, and ADR-0047 for the parent-retained contract and the in-memory parent-gate edge.
_Avoid_: Specification expander, Specification flattener, PRDResolver, spec resolver.

### **Parent section**:

Any H2 section in an issue body whose heading text declares a parent relationship. The matcher accepts two shapes (case-insensitive substring on the heading text):
- any H2 containing the word "parent" — `## Parent`, `## Parent area`, `## Parent spec`, `## Parents`, or any other heading that contains the word;
- any H2 starting the literal `part of` — `## Part of #N`, `## Part of the larger plan`, or any other heading that begins with the literal `part of` sequence.

A candidate child of Specification `#N` is accepted when its body carries at least one Parent section whose extracted issue references include `#N` (via `#N` shorthand or a full GitHub issue URL). Multi-reference Parent sections are accepted when `#N` is among the references — a child that cites both its intermediate parent area and the umbrella spec in the same Parent section passes. H3-or-deeper sections do not match. The legacy heading `## Parent` remains valid and continues to match. References ADR-0042 and ADR-0046.
_Avoid_: parent reference, parent link, parent header.

### **Parent completion gate**:

The in-memory blocker edge that holds a retained Specification (the parent) back from starting until every one of its accepted open children has reached terminal `success` in the same batch (ADR-0069); a successful child releases the parent even while its issue is still open, and a child that finished `failure`, `blocked` or `aborted` blocks or aborts the parent like any other in-batch blocker. The gate is synthesised by the Specification resolver and consumed by the Dependency resolver; it is recorded in `ResolvedBatch.Deps` only and never persisted to GitHub. Children that are Implemented into the parent's Base branch are dropped from the gate set because they are already satisfied, and a closed child is dropped only when no merged pull request closes it, one of them targeted the parent's Base, or the change is Implemented into that Base; an existing declared `BlockedBy` on the parent is unioned with the synthetic edges, deduplicated and sorted, so the topological sort places the parent immediately after its open children. The gate only gates the parent itself — sibling issues, the children, and external BlockedBy relationships are unaffected. The default AgentRun prompt and verification flow apply to the retained parent; the parent can write `## Status: already resolved` like any other issue. References ADR-0047 and ADR-0069.
_Avoid_: parent retention edge, in-batch parent lock, parent-children dependency, spec gate.

### **Open-issue scan**:

The last-resort Specification child harvest source. When every cheaper harvest path (body refs in non-blocker sections, issue comments, native sub-issue edges, mention-search fallback) returns zero candidates, the Specification resolver lists every open issue in the repo and keeps the ones whose body carries a Parent section (heading text declares a parent relationship per the Parent section definition below) that cites the spec. Reuses the broadened Parent-section matcher so the scan surfaces only candidates the existing verifier would accept. Fires only on the cold path; gated by `len(order) == 0` after the existing sources. The two new GitHub operations are exposed as optional interfaces (`OpenIssueLister`, `IssueCommentPoster`) so existing test fakes that pre-date the new strategy continue to skip it without modification. References ADR-0044.
_Avoid_: full-repo scan, discovery scan.

### **Discovered children**:

The subset of Specification children identified by the Open-issue scan and persisted on the spec as a `<!-- sandman-discovered-children -->` marker comment containing a `## Discovered children` H2 section with `- #N` bullets. Future runs harvest the marker's bullets as ordinary comment candidates. The scan is gated on the cheaper candidate set, not on the marker: any nonempty set of cheaper candidates (marker bullets included, before verification) suppresses the scan, while the marker's presence only suppresses reposting. Operators may edit the marker comment to remove false positives or add missing candidates. A marker edited down to no bullets lets the scan rediscover children on each run without reposting; deleting the marker allows a repost, but a re-scan happens only when no other source yields candidates. References ADR-0044.
_Avoid_: auto-discovered children, scan results.

### **Batch**:

The folder `.sandman/batches/<batch-id>/` plus all child run folders. Contains the daemon sockets (`batch.sock`, `run.sock`), the `batch.json` manifest, and the `config/` host snapshot at the batch root. Each run folder (`.sandman/batches/<batch-id>/runs/<run-id>/`) holds its own `run.json`, `run.log`, and per-run command socket. One daemon process, one `batch.json`. References ADR-0032.
_Avoid_: Batch run, invocation.

### **Batches index**:

The master list at `.sandman/batches.json` recording every batch ever created with its on-disk path frozen at write time. Entries carry `status` (`active` / `archived` / `unavailable`), `kind`, `issues`, and lifecycle timestamps. Atomic write: write to `.sandman/batches.json.tmp`, then `os.Rename`. The portal reads the index first and only probes the filesystem for live-socket state. Renaming `.sandman/` or `batches/` requires only a batched index rewrite — no code changes. References ADR-0032.
_Avoid_: index, master index.

### **Run**:

One folder under `.sandman/batches/<batch-id>/runs/<run-id>/` containing `run.json`, `run.log`, `session.json` (agent session identity) for supported OpenCode and Claude Code runs, `run.sock`, and (for review runs) `review-state.json`, the durable `decision.md` copy, and, until its post is acknowledged, `pending-publication.json`. Identified by the per-row RunID produced by `runid.NewRunID`. Each Run represents a single AgentRun within a Batch. The Run may be archived or unavailable independently of AgentRun lifecycle. `run.json` is an atomic artifact manifest whose legacy `status` is a best-effort execution snapshot for inspection/compatibility; it never overrides or substitutes for events. References ADR-0032.
_Avoid_: run folder, run directory.

### **Agent session identity**:

The validated runtime metadata in `<Run>/session.json` that records `{protocol, provider, session_id}`: `opencode-session/v2`/`opencode` for OpenCode, or `claude-session/v1`/`claude` for Claude Code (from its `system/init` record). A record written under the former provider name `opencode-v2` is read as `opencode`; an `opencode-session/v1` record belongs to the unsupported OpenCode v1 and is never resumed (the run starts fresh with a warning). `events.jsonl` is never rewritten for either (ADR-0070). It is atomically replaced as soon as a supported invocation observes a session, and again after the attempt. Runtime-owned await re-entry and explicit `--continue --reuse-session` may select it, each strategy accepting only its own protocol. Plain `--continue` and retries do not. Missing OpenCode sessions use one OpenCode `--continue` fallback on the selected reuse path. Claude reuse renders `--resume <uuid>`, never Claude Code's working-directory-scoped `--continue`. A missing, invalid, or vanished Claude session starts fresh. The Portal shows either identity as the Run detail `agentSessionId` (ADR-0055, ADR-0057).
_Avoid_: transcript, mutable Run status.

### **Run retry**:

The orchestrator writes a `run.retry` event to `.sandman/events.jsonl` at the top of every retry iteration — between two attempts that are both actually about to run — to mark the cause of the restart and the state the previous iteration left behind. The event payload carries six fields: `attempt` (1-indexed, the about-to-start attempt), `max_attempts` (total attempts the run was budgeted for, equal to `retries + 1`), `previous_status` (the `result.Status` of the prior iteration, verbatim — `failure` or `aborted` in practice), `last_log_lines` (up to 3 trailing lines from the per-run agent log at retry time), `branch` (the run's branch), and `reason` (a closed-vocabulary string identifying why the retry fired). The `reason` vocabulary is fixed to `agent-stalled`, `agent-failed`, `sandbox-timeout`, `kill-timeout`, `manual`, and `context-exhausted`; new values are added only by amending [ADR-0030](docs/adr/0030-run-retry-payload-schema-and-reason-vocabulary.md). Projection rule for `attempts`: when the run has finished, source it from `Finished.Payload["retries_done"]` (the orchestrator pre-computes the value at finish time as `result.RetriesTotal - 1`, and `events.RunState.RetriesDone()` reads it back verbatim); when the run is still active (no `run.finished` yet), source it from the count of retries that have actually occurred (initial run excluded) — which equals `max(attempt - 1)` across the run's `run.retry` events, with each candidate clamped at 0 so a malformed payload cannot produce a negative count, and `0` if no retries have been recorded. RunState.LiveAttempt() is the canonical implementation, and the Retries projection feeds it. The closed vocabulary, the schema, and the consumers are recorded in [ADR-0030](docs/adr/0030-run-retry-payload-schema-and-reason-vocabulary.md). RunState.LiveAttempt() / LastRetryReason() and the portal `attempts N retries` chip consume this schema; the `docs/usage/monitoring.md` `run.retry` payload block documents the `reason` row.
_Avoid_: retry event (the schema lives here), retry marker (the on-disk log marker is a different concept — see `internal/batch/completion.go::LogRetryMarker`).
_See_: Event, Run, Branch.

### **Implementation pull-request lifecycle**:

The runtime-owned decision over a prepared pull request. Verified merged
completion wins over retained review evidence; recoverable open-pull-request
states await or resume without consuming an agent retry, while closed without
merge and unverifiable completion are terminal failures. Terminal `blocked` is
reserved for dependency outcomes. References ADR-0048.
_Avoid_: external blocker, terminal review wait, CI retry.

### **Managed review lifecycle**:

The runtime-owned sequence for an implementation pull request: confirm one
current-head review request, await without consuming a generic retry, resume
the same RunID for actionable feedback, renew the request after the changes
are pushed, resume for current-head approval and green checks, verify the
merge, then admit dependents. Restart rehydrates the event and wait records;
explicit abort terminalizes owned work and revokes continuation. Request/head
validation makes canonical evidence authoritative and keeps stale legacy
evidence diagnostic-only. The confirmed request deadline is its own bound:
after expiry the Run waits only while current-head CI, a matching active review
Run with a live daemon, or a live-daemon quota pause is resolving. When those
guards clear, no usable response ends the Run as `REVIEW_REQUEST_EXPIRED`;
eligible late current-head approval or actionable feedback observed before
that terminal decision remains usable.
_Avoid_: review retry loop, approval shortcut, restart reset.

### **AFK continuity**:

The rule that a started Run whose pull request is open at its current head never
becomes terminal-failed when the only missing evidence is review, CI, or a review
request the runtime did not observe: it waits for external recovery or proceeds
to merge, wherever v1.0.0-rc.2 would have merged or kept waiting. Terminal
failure is reserved for classified permanent reasons (closed pull request,
explicit abort, unverifiable completion, requested changes left unrepaired
(formal, a daemon `changes_requested` verdict or an approval override),
informal review feedback a relaunch left unchanged (`REVIEW_FEEDBACK_STALLED`),
owned work the implementor cannot resolve (`REMEDIATION_BUDGET_EXHAUSTED`),
an expired delegated-review request with no active resolver
(`REVIEW_REQUEST_EXPIRED`), no review request delivered when a review command is configured,
GitHub unavailable for a whole
**GitHub recovery window**, or exhausted **CI recovery window**). Owned work is
merge work (ready to merge), unqualified CI repair, review-request delivery, a blind-review round and informal feedback
bounded per head: when its relaunch stalls on an unchanged resume signature or
its relaunch allowance is used up, the Run ends instead of parking. The
evidence names the gate (`external_gate`), its last reason (`stalled_reason`),
the used-up signature (`stalled_resume`) and the retained pull request, head,
request and blind publication, and the next action is `sandman run --continue`;
a Run an earlier binary parked in such a hold ends the same way on its next
observation. A stalled relaunch records a
**resume signature** (gate, reason, live head, request trigger and response
identities, or blind publication identity) so observation does not relaunch on
unchanged evidence: where the work is merge-conflict repair or another wait that
remains, it waits in the wait's `stalled_resumes`; where the work is owned work
above, the stall ends the Run (informal review feedback ends as
`REVIEW_FEEDBACK_STALLED`; the other owned work as `REMEDIATION_BUDGET_EXHAUSTED`);
a recoverable failure becomes a **continuity hold**.
One gate/reason/cause table and the AFK-continuity contract enumerate every
current outcome. ADR-0063 records which sibling changes replaced selected holds
with terminal outcomes; other waits, including in-deadline CI/review, GitHub
recovery, quota, capacity, `CI_WAIT_TIMEOUT`, merge-conflict repair, and the idle
gate without a review command, remain unchanged. An expired review request waits
only for current-head CI, its matching nonterminal review Run while the daemon
is live, or a live-daemon quota pause; a request alone cannot keep the Run
waiting. Eligible late approval and actionable feedback count if observed before
expiry terminalizes the Run. Unknown verdicts, stale-head evidence, unrelated or
terminal review Runs, orphan Runs after daemon shutdown, and stale quota pauses
are not resolvers or usable responses.
_Avoid_: failing a Run on evidence an external operation can still supply, idle failure.
_See_: Managed review lifecycle, Publication verdict, ADR-0063.

### **Recovery window**:

The reusable mechanics of a bounded external-recovery wait. A window starts at
its first failure, attempts recovery on a fixed interval, judges githubstatus.com
health by the components that matter to that recovery before each attempt, and
expires only after its bound, which is also the wait's scheduler operation
deadline. It is kept per RunID in the `run.await` evidence, so restart
rehydrates it from the event fold and a new RunID starts a fresh one. An
unreadable event log reports the window as unknown, so the recovery fails closed
into a wait without opening a new window. Each recovery supplies its own wait
and failure verdicts, including that fail-closed wait. The GitHub recovery
window is its first user.
_Avoid_: GitHub-only window.
_See_: GitHub recovery window, CI recovery window.

### **GitHub recovery window**:

The bounded wait (`await_reason: github-unavailable`) a Run enters when a
pull-request lookup or refresh fails and immediate verification cannot recover
it, or when a managed CI read fails or is inconclusive or a blind-review read
fails. A failed pull-request read is retried once immediately; every wait then
attempts recovery every ten minutes on the **Recovery
window**, skipping attempts while githubstatus.com reports a GitHub
outage in a pull-request lookup component (API Requests, Git Operations, Pull
Requests or Actions); an unreachable status page attempts anyway. The window
starts at its first failure, survives restart in the `run.await` evidence
(`github_recovery`), and ends the Run with `GATE_LOOKUP_FAILED` only after 24
hours. `sandman run --continue` starts a new RunID and therefore a fresh window;
explicit abort ends it.
An ordinary failed agent attempt with no established CI/review wait also enters
this wait and spends no retry while GitHub is unavailable. Once observation
recovers, normal lifecycle and bounded retry handling resume; recognized
provider usage limits remain on quota recovery.
_Avoid_: lookup failure as a permanent outcome.
_See_: AFK continuity.

### **CI recovery window**:

A runtime-owned wait (`await_reason: ci-recovery`) for stalled CI repair with a
confirmed transient rerun receipt matching the current PR head, workflow and
job. Its ten-minute attempts skip Actions outages and revalidate the target before
recording intent and requesting a rerun. Restart retains the 24-hour bound and
next attempt in `ci_recovery`; manual continuation needs matching lineage
evidence. A green result, new head or different failure returns to ordinary
lifecycle selection; unresolved expiry finishes `CI_RECOVERY_EXHAUSTED`.
_See_: Recovery window, CI wait generation, ADR-0064.

### **Runner-shortage recovery**:

A runtime-owned wait (`await_reason: ci-shortage-recovery`) for a verified
GitHub-hosted runner shortage on the current head, entered without an
implementor rerun receipt. Within a 24-hour window the runtime sends one
"rerun failed jobs" request per workflow attempt: immediately at first, then
at least ten minutes apart, and only for a newer execution. It records the intent first and never
replays a possibly committed request. A verified replacement is followed under
its ordinary CI wait. A definitive refusal finishes `CI_RERUN_REFUSED`;
unresolved expiry finishes `CI_RECOVERY_EXHAUSTED`.
_See_: CI recovery window, Recovery window, ADR-0064.

### **Publication verdict**:

The closed-set decision (`approved` or `changes_requested`) a review publication
stamps as a trailer directly before the publication identity of its posted
report. The review daemon and a blind review round use the same trailer shape;
a blind publication uses the fixed `blind-review` key and the reviewed head. The
identity binds the report to one trigger revision and one reviewed
head; a report bound to another request or head is stale. The runtime trusts
the verdict additively: reports without it keep the prose approval rules, and an
unknown verdict is never repair evidence. Only the Findings, Suggested next steps
and Decision sections may contradict a published approval; descriptive sections
(Summary, Standards, Spec, Quality check) never veto it. A contradicted daemon
approval ("Merge only after X") is an **approval override**: never an approval,
it is treated as requested changes. The Run resumes with the report as
`informal_feedback` and `approval_override` on the retained `review_request`
(recorded in `run.resumed`, in waits carrying that request and in the terminal
failure evidence), bounded per head, and ends with `REMEDIATION_BUDGET_EXHAUSTED`
when the implementor cannot resolve it. Eligible approval is still evaluated
first.
_See_: Informal approval, AFK continuity.

### **Informal approval**:

An unambiguous approving response to the confirmed review request for the current
pull-request head, expressed in a conversation comment or an eligible COMMENTED
review. It satisfies the review gate without a formal GitHub approval. A
COMMENTED review without commit identity remains eligible within that request
window; an explicitly stale review does not. Accepted approval waits for pending
CI and advances merge work once checks are green. Scope paths, metrics, and
resolved history in a no-findings approval do not turn it into requested repairs;
eligible approval is evaluated before informal feedback from that request.
Formal requested changes, current-head CI failures and merge conflicts remain
blocking. Only a response from an author with **review author access** counts.
_See_: Managed review lifecycle, Informal feedback, Review decision, Review author access.

### **Informal feedback**:

A retained top-level or inline review response with concrete code feedback that is classified mechanically (code anchor: backtick span, file path, file+line, line reference, or diff hunk line, after boilerplate-only phrasing is excluded) as request-scoped lifecycle evidence. Informal feedback is request-scoped: only current-head responses inside the active request window, without the trigger prefix, from an author with review author access, produce it; stale, unknown, superseded, trigger, and formal-precedence-bearing responses, and responses from other authors, do not. A daemon approval contradicted by its own verdict sections is also retained as informal feedback, with `approval_override`, instead of being classified by code anchor. It is handed to a resumed run as `informal_feedback` inside the retained `review_request` and can only turn a recoverable pending lifecycle into the shared `actionable-feedback` await (bounded by the per-session resume cap; an approval override is bounded per head instead, see Publication verdict) — it never authorizes a merge, approves a request, overrides formal review decisions, or consumes retry budget. A feedback relaunch that leaves the head, the review request and its responses unchanged found nothing the implementor could do: the Run ends with `REVIEW_FEEDBACK_STALLED` instead of waiting. Its evidence names the feedback (source, locator, body) and the stalled resume signature (`stalled_resume`), and its next action tells the operator to inspect the feedback, address or answer it, and continue with `sandman run --continue`. A Run an earlier binary parked on a stalled-feedback hold ends the same way on its next observation, because its recorded stalled signatures prove the stall. Informal feedback that uses up its per-head relaunch allowance ends the Run with `REMEDIATION_BUDGET_EXHAUSTED` naming the `actionable-feedback` gate and carrying the retained feedback. Genuine requested changes (formal, a daemon `changes_requested` verdict, an approval override) are not stalled feedback and keep their per-head allowance. References ADR-0052, ADR-0063.
_Avoid_: informal approval, comment classification.
_See_: Implementation pull-request lifecycle, Review decision.

### **Review command**:

The optional repository value that selects the pull-request review path. A
non-empty command is posted as a delegated-review trigger and read by the review
daemon. An absent, empty, or whitespace-only value is a real selection, not a
missing default: it selects blind review.
_Avoid_: default reviewer, daemon flag.
_See_: Delegated review, Blind review.

### **Standalone merge mode**:

Whether a standalone skill run merges its approved pull request (`auto`) or stops ready to merge and leaves the merge to a person (`manual`, the default). Ready to merge is not success: only a merge makes a work item Implemented. A managed Run has no merge mode; it always merges. References ADR-0075.
_Avoid_: auto-merge setting, approval mode.
_See_: Implemented, Implementation pull-request lifecycle.

### **Delegated review**:

A pull-request review requested from an external reviewer by posting a comment
that begins with the configured review command; the reviewer (normally the
review daemon) answers on the pull request. Used only when a review command is
configured.
_Avoid_: daemon review (the reviewer need not be the daemon).
_See_: Blind review, Review run.

### **Managed review response budget**:

The time a confirmed delegated review request can spend awaiting a response.
Recorded quota pauses of the daemon responsible for the request do not consume
its remaining budget, even across restarts. Recovery resumes the same budget;
only a new request gets a fresh one. Implementation quota and CI use separate
clocks.
_See_: Delegated review, Review run.

### **Blind review**:

The default pull-request review when no review command is configured: the
implementor spawns a fresh subagent with no conversation context and gives it
exactly the prompt the review daemon would give its reviewer for the same pull
request and head. The native harness delivers that input directly or through a
minimal file-pointer handoff; parity concerns the review input, not its wrapper.
Delegation does not require another agent CLI/server or parent-session discovery.
The subagent runs read-only in the same worktree on the
harness's default model, not the configured review agent or model. Each round is
published on the pull request in the same form as a daemon review. An implementor
that cannot spawn a subagent fails closed; it never reviews its own change in its
own context.
_Avoid_: subagent review, self-review (self-review is the implementor's own pre-publication check).
_See_: Delegated review, Publication verdict, Blind review evidence.

### **Blind review evidence**:

The newest current-head publication from a blind review round, bound by its
publication identity and verdict trailer. An `approved` verdict is current-head
approval that authorizes merge only with green CI and a mergeable head;
`changes_requested` is actionable feedback that resumes the same RunID. Blind
publications are ignored when a review command is configured. Only a publication
whose author has review author access is evidence: a newer publication from
another author neither approves nor overrides the newest qualifying one. The
implementor publishes with the operator's account, which has write access. A green current-head pull
request with no blind approval resumes the same RunID with
`BLIND_REVIEW_REQUIRED`, which is recoverable implementor-owned work; an
unchanged round or an exhausted allowance ends the Run with
`REMEDIATION_BUDGET_EXHAUSTED` naming the gate. A managed sandbox host may
append one recognised host footer block (a separator line and a known footer
line) to a published comment; the publication is judged without it, and any
other difference (added text, a second block, an altered identity or verdict,
another head) leaves it unconfirmed. When GraphQL-backed GitHub calls are
unavailable, the blind round's prompt, publication and confirmation use REST
equivalents, selected by probing the capability, never by host or product name.
_Avoid_: blind approval as a standing approval, self-approval.
_See_: Blind review, Publication verdict, Current-head approval.

### **Review author access**:

Write access to the repository (permission `admin`, `maintain` or `write`), which
a review response's author needs for the response to be review evidence. It
applies to every response surface: top-level comments, formal reviews, inline
comments, review daemon publications and blind publications. The runtime reads
each author's permission from GitHub once per Run. App and bot accounts have no
collaborator permission and never qualify. A response from another author is an
ignored response: listed in the classification without its body, it never
approves, requests changes, relays feedback or settles a request. A failed
permission lookup waits under GitHub recovery and never approves. The same access
decides whose earlier comments and reviews the reviewer's prompt contains: other
authors' entries are counted there, never quoted, and a failed lookup renders no
prompt. References ADR-0072, ADR-0074.
_Avoid_: trusted reviewer, reviewer allowlist.
_See_: Informal approval, Informal feedback, Blind review evidence.

### **Review run**:

A review run is an ordinary AgentRun that the review daemon launches in response to a `/sandman` comment on an open PR. It is **not** a special kind of run: it carries an ordinary per-row **RunID** minted per [ADR-0030](docs/adr/0030-standardize-run-id-and-run-dir.md) §Per-row RunID templates and lives at `.sandman/batches/<batch-id>/runs/<runID>/` like every other run kind. The two canonical review per-row RunID templates are:

- **Review without a linked issue:** `<ts>-<sid>-PR<pr>` (subject is `PR<pr>`).
- **Review with a linked issue:** `<ts>-<sid>-<linkedIssue>-PR<pr>` (subject is `<linkedIssue>-PR<pr>`).

The `<ts>-<sid>` prefix is owned by `runid.NewBatch()`; the per-row subject is composed by `internal/review.ReviewRunIDFor`. The `<ts>-<sid>-<linkedIssue?>-PR<pr>` shape is the canonical per-row RunID. Every review run lands under a folder whose name is exactly its per-row RunID. References ADR-0030 and ADR-0034.
_Avoid_: review-only RunID, special review alias, `runs/review`.
_See_: Run, RunID, Review daemon state.

### **Review daemon state**:

Flat files under `.sandman/reviews/` for daemon-level state only: `review.sock` (daemon command socket), `review-prompt.md` (shared prompt template), `quality-rules.md` (materialised alongside the prompt), and `quota-pause.json` (atomic provider-wide quota recovery gate for review agents whose AgentStrategy awaits usage limits). `quota-pause.json` records whether review launches are paused, the next probe time (`paused_until`: the trusted provider reset, else ten minutes out), the trusted reset itself (`provider_reset`), and probe timing; a restarted daemon probes once before a future `paused_until`, and the pause is cleared only after a successful prompt-only recovery probe. The folder holds **no** per-PR subdirectories, **no** per-row RunID folders, and **no** body-hash tracker. The daemon-level health-repair evidence also lives there: `health-repair.json` (repair episode, attempts, outcome, and budget; its lock and launch claim are listed in `docs/architecture/disk-layout.md`). Each health repair itself is a separate modifying prompt-only Run on the host with its own Batch under `.sandman/batches/<repair-run-id>/`, unlike read-only reviewers. Per-run review state lives inside the batch run folder `.sandman/batches/<batch-id>/runs/<runID>/`, where `<runID>` is the canonical per-row RunID for the review run (see `Review run`): `review-state.json` (seen comments and claim locks), the durable `decision.md` copy, and, until the post is acknowledged, the publication outbox `pending-publication.json` (see `Review decision`). Dedup key is `(prNumber, commentID)`.

Post-redaction the bot's review body cannot re-trigger the daemon because the daemon-side redaction layer strips every `/sandman` substring from the review worktree's `decision.md` (see `Review decision`) before posting via `gh pr comment`, and the structural sniff `LooksLikeBotReviewBody` drops bodies that structurally look like a previous bot review (carrying both the `## Previous review progress` heading AND the literal `/sandman review` substring) before `ParseTrigger` runs. The redactor is the primary defence; the structural sniff is the belt-and-braces backstop.
_Avoid_: review state, PR state.

### **Review daemon slot**:

A per-PR in-memory slot of size 1: one slot per PR, all PRs sharing a global pool of capacity `parallel_reviews`. Acquired at the start of the review daemon's `processPR` launch path; released after `MarkSeen` persists the trigger's terminal status. A held slot on a busy PR causes `processPR` to return silently without dropping the trigger (the trigger stays in `ListPRComments` and is processed on the next tick). Survives across ticks but is not persisted to disk — a daemon restart abandons the slot, and the trigger is re-discovered via `ListPRComments` on the next tick. References ADR-0034.

### **Review daemon tick**:

One scan cycle of the review daemon's polling loop. A tick acquires the `busy` semaphore (buffer size 1, unconditional) before scanning open PRs; if already held, the tick returns immediately ("previous tick still running, skipping"). This `busy=1` invariant means at most one tick runs at a time regardless of `parallel_reviews`. The inner `sem` channel (sized to `EffectiveReviewParallel()`) still allows a single tick to launch review runs for multiple PRs concurrently. Within a tick, `processPR` uses `ReviewStateStore.TryClaim` to acquire an in-memory claim lock before adding reactions or calling `launchReview`; the claim is in-memory only and is released if `launchReview` fails before the state is written, allowing retry on the next tick. The tick then processes pending rehydrate entries via the `pendingPost` map before falling through to the launch path for any remaining triggers. References ADR-0034 §Cross-tick claim lock.
_Avoid_: scan cycle, polling loop.

### **Review decision**:

The review pipeline is **daemon-as-poster**: the reviewer agent writes its body to the review worktree's `decision.md` (atomic temp-file + `os.Rename`) as a handoff, and a run-owned exact outbox drives publication. Four load-bearing properties:

- **Handoff file**: the agent writes `decision.md` in the per-row review worktree (the agent's CWD), not a shared daemon path. The agent's only daemon-visible side effect is the file; the daemon never sees the agent's stdout and never asks the LLM to call `gh pr comment` itself. The daemon copies it atomically to `<runDir>/decision.md`; if that copy fails, the worktree is kept as the recovery source.
- **Publication outbox**: before any post, the daemon writes the exact redacted body, carrying a publication identity marker, to the run-owned `<runDir>/pending-publication.json`, and does not post if that write fails. The outbox is removed only after the post is acknowledged. Deleting the worktree `decision.md` does not clear a committed outbox.
- **Redactor**: the daemon applies `RedactBody` (S1, `internal/review/redactor.go:21`) — the regex `(?i)/sandman` → `sandman` — to the body before posting. The redactor is the load-bearing safety net for the no-self-loop invariant: it runs **out-of-band of the LLM**, so the bot can write whatever it likes into `decision.md` and the daemon transform still strips the trigger substring before the post lands. The invariant becomes a property of the daemon code, not the model.
- **`pendingPost` rehydrate-on-startup**: the in-memory `pendingPost` map is rehydrated on `Daemon.New` from each review-kind run folder's outbox first; an outbox body is re-posted exactly, after a remote check for an existing daemon-authored comment carrying the same publication identity marker (trailing whitespace and line endings ignored), so an ambiguous earlier post is not duplicated. The live tick and restart recovery share one publication implementation (stage, match, post, acknowledge, retire); an outbox whose trigger is already terminal, or whose review provenance was invalidated, is retired rather than posted. Without an outbox the durable run-folder `decision.md` (or, for legacy runs, the worktree copy) is the source. A daemon crash between agent exit and post is therefore recovered on the next start without losing the body. The rehydrate is best-effort for malformed rows: a missing `run.json`, a non-review kind, an unreadable decision, or a partial write is logged and skipped, never fatal.

The trust boundary is the daemon transform, not the LLM prompt. The structural sniff `LooksLikeBotReviewBody` (see `Review daemon state`) is the surviving belt-and-braces self-defence gate. References ADR-0013 §Daemon-side redaction and §Rehydrate-on-startup (as annotated for the outbox).
_Avoid_: bot log (the run log is the canonical per-run artefact, not a self-post source), `gh pr comment` invocation by the agent.
_See_: Review daemon state, Review run log.

### **Branch**:

A git branch named `<issue-number>-<slugified-title>` for issue-driven AgentRuns (the legacy `sandman/<issue-number>-<slugified-title>` shape is gone after ADR-0040), or `<slug>-<timestamp>` for prompt-only runs.
_Avoid_: Feature branch, PR branch.

### **SidecarBranch**:

A git branch initiated by Sandman's own post-batch side effects rather than by a user-supplied issue or prompt. The badge branch `built-with-sandman` is the first such SidecarBranch. Unlike issue-driven branches (which carry a GitHub issue) or prompt-only branches (which carry a timestamp suffix for uniqueness), a SidecarBranch carries no issue and no timestamp — its shape is determined by the sidecar that created it. The sidecar's idempotency contract (what triggers it, what gates it, what it persists) lives in `docs/usage/badge.md` and the ADR alongside it.
_Avoid_: Bot branch, auto branch.

### **BuildToolsPreset**:

A scaffold-time recipe chosen during `sandman init` that seeds a pinned container image definition with shared baseline tools and built-in agent installation defaults.
_Avoid_: language, stack, base image.

### **Trusted CA certificate**:

A certificate authority `sandman init --ca-cert` stores in `.sandman/certs/` and bakes into the scaffolded image so builds and agents behind a TLS-inspection proxy can verify HTTPS.
_Avoid_: corp cert, custom bundle.

### **ConfigDirs**:

Directories resolved into a container sandbox via a temporary copy for agent configuration. Before mounting, Sandman creates a batch-scoped copy of each directory with symlinks resolved (following ADR-0008). Paths starting with `~` are expanded to the user's home directory. Missing directories are silently skipped.
_Avoid_: mounted config directories.

### **ConfigFiles**:

Individual files resolved into a container sandbox via a temporary copy for agent configuration. Before mounting, Sandman creates a batch-scoped copy of each file with symlinks resolved (following ADR-0008). Paths starting with `~` are expanded to the user's home directory. Missing files are silently skipped.
_Avoid_: config paths, settings files.

### **Passed host variable**:

A host environment variable that an Agent's configuration lists by name, whose value Sandman hands to the agent when it launches. The configuration holds the name and never the value, and a Batch does not start while a listed variable is missing.
_Avoid_: secret setting, env secret.

### **SnapshotExcludes**:

Paths (typically subtrees of a `ConfigDir`) skipped during the copy-resolve snapshot step (ADR-0008/ADR-0015). Used to keep large mutable runtime state out of the run-owned snapshot (ADR-0016). Paths starting with `~` are expanded.
_Avoid_: snapshot blocklist, copy excludes.

### **LiveMount**:

A path bind-mounted directly from the host into a ContainerSandbox at its corresponding HOME=/ container path, instead of being copied into the snapshot. Used when host-side state must remain inspectable after the container run completes — e.g. OpenCode's `opencode.db` session database (ADR-0016) or Claude Code's `~/.claude/projects` transcripts (ADR-0057). A preset's `LiveMountDirs` are LiveMounts that Sandman creates on the host first when missing. A LiveMount is implicitly a `SnapshotExclude` of the same path.
_Avoid_: bind mount (too generic), shared mount.

### **ContainerSandbox**:

A Docker or Podman container providing filesystem and process isolation for one or more AgentRuns. A Batch may scale a pool of ContainerSandboxes up or down within configured limits.
_Avoid_: Docker container, sandbox container.

### **ContainerCapacity**:

The maximum number of AgentRuns that may execute concurrently inside one ContainerSandbox. `0` means unlimited: any number of AgentRuns may execute inside one ContainerSandbox. When capacity is reached (or when containers are full), additional AgentRuns wait for another container or for capacity to free up.
_Avoid_: shared mode, isolated mode.

### **StartDelay**:

A batch pacing delay in seconds. After any AgentRun finishes, the Batch waits this long before starting the next AgentRun. `0` disables pacing.
_Avoid_: cooldown, throttle.

### **MaxContainers**:

The maximum number of ContainerSandboxes Sandman may create for one Batch. `max_containers=0` means auto mode: create up to the minimum number of containers needed for the currently active AgentRuns, based on ContainerCapacity.
_Avoid_: isolated container toggle, fixed pool size.

### **Event**:

A single structured log entry in the append-only JSONL event log (`.sandman/events.jsonl`). Examples: `run.started`, `run.continued`, `run.queued`, `run.capacity_queued`, `run.blocked`, `run.warning`, `run.finished`, `run.aborted`. A `run.queued` event tagged `initial_admission: true` records unfinished initial admission while an AgentRun waits on prerequisites or batch capacity. Untagged historical records and explicit `terminal_placeholder` records retain terminal skipped-placeholder meaning. A `run.capacity_queued` event records non-terminal readiness: a started continuation remains Waiting until admitted and may be rehydrated within the fixed recovery grace. See `docs/architecture/run-state-machine.md` for the transition and ownership contract.
_Avoid_: Log line, record.

### **Aborted**:

A first-class terminal AgentRun status indicating the run was interrupted by context cancellation (e.g. SIGINT/SIGTERM) before it could finish on its own merits. Emitted as a `run.aborted` event with `status: aborted`. `RunState.Status()` returns `"aborted"` for any `run.aborted` event.
_Avoid_: cancelled, killed, terminated.

### **Issue**:

A GitHub issue fetched via `gh` CLI. The unit of work delegated to an agent.
_Avoid_: Ticket, story.

### **Implemented**:

A work item whose implementation is verifiably present on the AgentRun's Base branch, whatever its open or closed state: a merged same-repo pull request that holds a native closing link to the work item or closes it with a body closing reference counts when its merge result is in the current remote history of the Base branch, even if later reverted, and a complete nonempty equivalent change verifiably present on that branch also counts. A bare branch name, a label, or a plain mention never counts. Selection and Specification expansion skip an Implemented work item the way they skip a closed one, so rework on an Implemented work item goes in a new work item (ADR-0069).
_Avoid_: completed, done, resolved, closed.

### **Status label**:

An opt-in, informational GitHub label (`sandman:implemented` or `sandman:needs-attention`) that the runtime projects from Run outcomes onto an issue-driven work item when `status_labels` is true. It is distinct from the Portal's row status, written best-effort after the event it reflects, and never evidence. Transitions are in the [Run state machine](docs/architecture/run-state-machine.md#status-labels).
_Avoid_: status tag, state label, progress label, done label.

### **Base branch**:

The branch an AgentRun's pull request targets; unset means the repository's default branch.

### **Prompt**:

The instruction content passed to an Agent after template rendering. See `Task` for the on-disk file used for one AgentRun.
_Avoid_: Instructions, query.

### **Task**:

The generated instruction file (`.sandman/task.md`) passed to an Agent for one AgentRun. Its plan, checklist, and next action are agent-owned durable progress: runtime-owned re-entry rereads the latest worktree Task, never the batch-start snapshot. Missing or unreadable Tasks fail continuation before launch instead of falling back to stale or default instructions. Continuation refreshes the runtime-owned Review command, selected review mode, and effective timeout in Runtime Context from current settings while preserving the rest of the Task, except what Task compaction moves into the Task history archive (ADR-0066). It replaces `rendered-prompt.md` and subsumes the handoff document's role.
_Avoid_: Prompt file, handoff doc.

### **Task compaction**:

Sandman's lossless shrinking of an oversized continuation Task (ADR-0066). Above `task_compact_bytes` (default 48 KiB), an implementation launch keeps the Task's recorded structure, plans, status lines and Sandman's sections, keeps the first 4 KiB of `## Next Step`, keeps the newest agent-written history that fits three quarters of the threshold, and moves the rest, finding sections as a CommonMark parser reads the Task. `sandman run --continue --compact` applies it on request.
_Avoid_: Summarising the Task, trimming the Task.

### **Task history archive**:

The complete Task as it was before a compaction, written as a new file, never replacing one, to `.sandman/task-history/<RunID>-<UTC timestamp>.md` in the worktree (`-2`, `-3`, ... for later compactions in the same second) before the compacted Task, and named in the Task's `## Sandman Task History` section.

### **Task anchors**:

The comment markers a fresh implementation render writes into its Task, around the template's `## Next Step` and at the end of the template and issue content, carrying a nonce recorded in `.sandman/task-anchors`. Compaction keeps what precedes the end marker, caps only the marked Next Step, and treats what follows as history. A Task without markers is compacted only on request (`--continue --compact`), from the verified built-in layout.

### **Default Task Prompt**:

The canonical bootstrap prompt template embedded in Sandman at `internal/prompt/default-task-prompt.md`.
_Avoid_: Base prompt, stock prompt.

### **Sandman Skill**:

The shared skill folder installed by `sandman init` into `~/.agents/skills/sandman/` and used by Sandman agents for the full plan/implement/review/merge/continue flow. Claude Code discovers skills only under `~/.claude/skills/<name>/`, so skill sync also links `~/.claude/skills/sandman` and `~/.claude/skills/sandman-<mode>` into the shared folder.
_Avoid_: Prompt workflow, local prompt copy.

### **Project Prompt Template**:

The repo-local `.sandman/prompt.md` template created from the Default Task Prompt by `sandman init` and materialized on run when missing.
_Avoid_: User prompt, custom prompt.

### **Prompt keys**:

The built-in substitution keys available in prompt templates: `{{ISSUE_NUMBER}}`, `{{ISSUE_TITLE}}`, `{{ISSUE_BODY}}`, `{{SOURCE_BRANCH}}`, `{{BASE_BRANCH}}`, `{{BRANCH}}`, `{{REVIEW_COMMAND}}`, `{{REVIEW_TIMEOUT}}`. `REVIEW_TIMEOUT` is the effective delegated review response budget in integer seconds for the current AgentRun. Custom keys are supported via the `--prompt-arg KEY=VALUE` CLI flag.

### **Command template key**:

The substitution keys available in agent command templates: `{{.PromptFile}}` (relative path of `.sandman/task.md`), `{{.SessionName}}` (pre-formatted session display title), `{{.SessionFlag}}` (validated exact OpenCode session selector), `{{.ContinueFlag}}` (boolean: the narrow OpenCode continuation fallback; it renders nothing for Claude Code, which reuses an exact session with `--resume <uuid>`), `{{.ModelFlag}}` and `{{.VariantFlag}}` (the AgentStrategy's rendered model and variant selectors, for example `-m <model>`/`--variant '<v>'` for OpenCode and `--model '<model>'`/`--effort '<v>'` for Claude Code), and `{{.DangerouslySkipPermissions}}` (boolean; true by default for container runs). Session, model, and variant keys are populated only when the command is the preset's own template. `SessionName` must not contain single quotes — templates shell it as `--title '{{.SessionName}}'` (OpenCode) or `--name '{{.SessionName}}'` (Claude Code), and the renderer rejects any value containing `'` with an error. Templates that reference `{{.SessionName}}` should guard the substitution with `{{if .SessionName}}` to avoid emitting a bare empty flag when the field is empty.

### **ResolvedBatch**:

A batch where all issues have been fetched, their BlockedBy relationships resolved, and the execution order topologically sorted. Ready for the Orchestrator.
_Avoid_: planned batch, execution plan.

### **RunID**:

A string that uniquely identifies one AgentRun within a batch. Persisted in the `RunID` field of every event in `events.jsonl` and used as the row key in the portal. Generated by `internal/runid.NewRunID` using the per-batch `<ts>-<sid>` prefix and a per-row subject suffix. References ADR-0030.
_Avoid_: run identifier.

### **Sandbox**:

The abstract isolation mechanism within which an AgentRun executes. Hides whether isolation is provided by a worktree or by a container-backed sandbox strategy.
_Avoid_: Environment, boundary, boundary context.

### **Sandbox.Exec contract (Setpgid invariant)**:

The `Sandbox.Exec` method requires the spawned OS command to be its own process-group leader. Any new `Sandbox` implementation must set `Setpgid: true` on the spawned command, so that the shared `waitCmd` helper's `syscall.Kill(-cmd.Process.Pid, …)` lands on the right group on context cancel. Without this, the cancel silently no-ops and `cmd.Wait()` blocks forever, surfacing as a "no-op" abort in the portal. This invariant prevents a bug where an in-flight AgentRun in container mode stays `active` after the user clicks Abort, because the `kill(-PID, SIGKILL)` in `waitCmd` targets a non-existent PGID and returns `ESRCH`. Killing the host-side `docker exec` / `podman exec` wrapper does not propagate to the in-container AgentRun; that is a separate concern tracked elsewhere.

### **Worktree**:

A git worktree under `.sandman/worktrees/`, created per AgentRun, providing a dedicated checkout for the agent to modify. Not a sandbox on its own; a sandbox may contain one or more worktrees.
_Avoid_: Working directory, checkout, clone.

### **WorktreeSandbox**:

A sandbox adapter that uses only a git worktree for isolation, with no container. One worktree per AgentRun.
_Avoid_: Local sandbox.

### **Stranded worktree**:

A sandman-managed git worktree whose HEAD points to a different branch than its directory name expects. Stranded worktrees can result from interrupted runs. `sandman run --override` and `sandman run --continue` (on a fresh issue with no prior run) auto-recover from stranded worktrees by default (ADR-0023), including the case where the main repo itself is checked out on a `<n>-<slug>` branch; pass `--no-reconcile-stranded` to opt out. A *prunable* worktree is a related but distinct state: the worktree registration exists in `git worktree list` but the `.git` gitlink points to a non-existent directory, making git consider it prunable. Prunable worktrees are also auto-recovered on `--continue` (ADR-0027 strategy 0): only the stale registration is removed and the existing directory is re-registered without deleting its contents. `sandman stranded` is the canonical detection tool that prints remediation commands for the operator to run; pass `--json` for a structured result list instead of human-readable lines.
_Avoid_: Orphaned worktree, lost worktree.
_See_: Branch, Worktree.

Sandman-managed processes and agents must not run repository-wide `git worktree prune`. Container sandboxes share Git administration data with host worktrees but cannot always resolve host paths, so a global prune can erase live sibling registrations. Recovery and cleanup remove only the registration or worktree path they own. `git gc`, including the automatic gc that commits and fetches start, runs the same prune internally; the agent Git guard therefore runs every agent Git command with `gc.worktreePruneExpire=never`.

### **Archive**:

The on-disk resting place at `.sandman/archive/<batch-id>/`. `sandman archive run <run-id>` relocates one event-terminal Run to `archive/<batch-id>/runs/<run-id>/` while siblings stay live. `archive older-than <days>` selects event-terminal Runs using manifest creation metadata (or manifest mtime); `archive stale` first appends recovery events for eligible non-terminal work. `archive batch <batch-id>` moves the whole Batch only after its daemon is gone and all known AgentRuns are event-terminal. Index archive/unavailable states describe artifacts, never AgentRun outcomes. The daemon is forbidden from writing to an archived Batch. References ADR-0032.
_Avoid_: trash, graveyard, old runs, retired runs.

### **Daemon Process**:

A long-lived sandman process executing a Batch in the background. Listens on the control socket.
_Avoid_: Background job, server.

### **Control Socket**:

A Unix domain socket at `<batch>/batch.sock` that accepts attach client connections. Created when a daemon starts, removed when it stops.
_Avoid_: IPC socket, management socket.

### **Saved Run Log**:

The persisted twin of the live attach stream, written to `.sandman/batches/<batch-id>/runs/<run-id>/run.log` for each AgentRun. Each line carries the same `[<runID>] HH:MM:SS ` prefix as the live stream, where `<runID>` is the per-run identifier produced by `runid.NewRunID`. The file is opened with `O_APPEND` during `AgentRun.Execute` and is read by `readPortalTextFile` in the portal; it is never truncated mid-run. References ADR-0032.
_Avoid_: Log file.

### **Review run log**:

The same on-disk file as the **Saved Run Log** (`.sandman/batches/<batch-id>/runs/<run-id>/run.log`). The daemon does not parse the review run log for self-post attribution — the agent's body handoff is the worktree `decision.md`, and publication is driven by the run-owned outbox `pending-publication.json` (see `Review decision`), not the run log. The run log is the canonical per-run artefact referenced by the run manifest and the review-state, and is read by the portal for audit / debugging.
_Avoid_: bot log, agent log, comment log.
_See_: Saved Run Log.

### **Command Server**:

 A Unix domain socket at `<batch>/runs/<runID>/run.sock` that accepts one-shot JSON command requests from outside the daemon process. First supported command is `{"action":"abort","issue":<n>}`, dispatched to the orchestrator's per-issue cancel API. Created per-AgentRun when the orchestrator's per-row execution path starts, removed when the run completes. When the filesystem socket path exceeds the Unix `sun_path` limit, it uses the deterministic short filesystem socket `/tmp/sandman-<uid>/<sha256-prefix>.sock`, in a directory only that user can enter (never an abstract socket) so long paths still work; see `docs/architecture/disk-layout.md` §Out-of-layout. Distinct from the **Control Socket**, which streams daemon output to **Attach** clients.
_Avoid_: management socket, IPC socket.

### **Issue Commander**:

The seam the command server uses to cancel a single in-flight AgentRun without affecting siblings. Each batch's coordinator implements this interface so an external caller can address one issue at a time even when the batch is still running; `Orchestrator.AbortIssue` remains as a compatibility lookup across active batches.
_Avoid_: per-issue abort handle (that's the operation, not the seam).

### **Attach**:

Connect a terminal to a running daemon via the control socket to stream its output. Invoked via `sandman attach`.
_Avoid_: Tail, follow.

### **Portal**:

A repo-scoped local HTTP dashboard started by `sandman portal` that rescans the current repository's `.sandman/batches/` tree on each poll and shows active and recent Sandman instances. It does not manage daemon lifecycle.
_Avoid_: dashboard, monitor, control panel.

### **Reviewing**:

The in-flight portal status for an active review run (a run whose `run.started` event carried `payload.review = true`). Displayed in the status badge as `● reviewing`. The `Status` field is set to `"reviewing"` by `statusOrDefault` when `active && isReview` is true. Terminal review runs use `success`, `failure`, or `aborted` like any other run.
_Avoid_: reviewing status, review-in-progress. No secondary-row review chip.

### **Waiting**:

Non-terminal suspension after execution admission: an authorized current-head CI/review/quota operation is resolving, or the next action is ready but capacity/pacing delays execution. Readiness changes do not return a started AgentRun to queued. Waiting retains work/dependency/cancellation ownership while releasing execution capacity and freezing accumulated active duration. Same-RunID continuation resumes that total even in another batch. Transient CI/review observation may recheck only previously validated identity-bound evidence inside its original hard deadline; quota uses its completed polling allowance. Explicit abort ends intent; an unclean exit gets five-minute ownerless recovery grace capped by an existing hard operation deadline, never by a quota exhaustion estimate. A linked active review may display Reviewing without changing this underlying lifecycle. See the canonical state-machine contract for every transition and retained bound.
_Avoid_: blocked, queued, or terminal managed-wait status.

### **Capacity-ready continuation**:

A started implementation whose next action is ready but whose execution admission is delayed. It remains in the public Waiting lifecycle. `run.capacity_queued` is compatibility/readiness evidence, not a transition back to queued. Normal admission rehydrates valid ownerless intent within five-minute recovery grace and revalidates the live head/request before launch.
_Avoid_: initial queue, terminal placeholder, manual `--continue` requirement.

### **Issue group**:

The Portal's per-issue grouping of implementation and linked review rows. It is projected once server-side: the projection picks the visible row (the canonical parent, or for a review-only group its newest review), stamps the retained review metadata, and lists the group's `subjects` in order. The page and renderer only look rows up from those stamps; they never pick a parent or regroup by issue number. Status and kind stay as `events.RunState` projects them.
_Avoid_: client-side parent pick, page grouping by issue number.

### **Review-only (orphan)**:

A portal issue group that contains only review child rows and no canonical implementation row. The portal renders the visible row with the explicit label `PR <prNumber> (#<issueNumber>)` (e.g. `PR 1508 (#1472)`) — the PR the review targeted is surfaced first, the linked issue is shown as a parenthesised reference. The row uses the review run's own `run_id` as the row identity (`data-run-key`) and does not fabricate implementation-run metadata such as `batchKey` or `issueTitle`. The row is expandable; the subject selector lists the real review runs so the user can inspect each one's log/events/details tabs.
_Avoid_: fake parent row, synthesized issue row, fake implementation-like row, "Review of" prefix on orphan rows.

### **Review-only (orphan, no issue)**:

A portal review row whose PR cannot be resolved to an issue — a live review whose PR-to-issue resolution failed. The Go-side projection renders the same shape without the parenthesised issue reference: `PR <prNumber>` (e.g. `PR 1508`). The cell label never contains the raw RunID; if even the PR number is missing, the label degrades to the RunID.
_Avoid_: PR42, raw runID in cell, a0c19-...-PR<n>, "Review of" prefix on orphan rows.

### **Continue**:

The `--continue` flag on `sandman run` re-runs the latest AgentRun for one or more issues under a fresh Batch ID and RunID while reusing each issue's prior branch, base branch, and `.sandman/task.md` contents; the prior RunID is recorded only as lineage (`PreviousRunIDs`), so active duration starts fresh. Runtime-owned re-entry of a Waiting AgentRun is different: a later `sandman run` rehydrates it under the same RunID. Tunables (agent, model, parallel, retries, sandbox, container tunables, review command) come from current CLI flags / config defaults, not from the prior run's event payload; CLI overrides on the `--continue` invocation still win. Continuation preserves the latest agent-owned Task content, refreshes current runtime-owned review settings in Runtime Context, and moves one canonical `Continuation Freshness Guard` to the end so persisted blockers and next actions are revalidated against live state before use. Missing or unreadable Task files fail continuation before agent launch rather than restoring a batch-start or default Task. Multi-issue `sandman run --continue <issue>...` submits a single Batch with per-issue `Branches`, `BaseBranch`, and `PreviousRunIDs` maps so the orchestrator parallelizes across issues. `--continue` keeps branch checkout unchanged; when `--base-branch` is omitted the stored base branch is used because the worktree was cut from it.
_Avoid_: Retry.

### **Continuation**:

An AgentRun or Batch request mode behind the `sandman run --continue` flag that skips fresh issue-prompt rendering, preserves the latest agent-owned prompt/checkpoint text from `.sandman/task.md`, refreshes runtime-owned review settings, and places the continuation freshness guard after all persisted state. Missing or unreadable Task files fail before a continuation launch.
_Avoid_: Replay mode.

### **Override**:

The `--override` flag on `sandman run`. Replaces the worktree and branch for a new attempt while retaining prior AgentRun events, batch artifacts (`.sandman/batches/<batch-id>/batch.json`, `.sandman/batches.json` index entry), and run logs (`runs/<runID>/run.log`). Events are append-only; the earlier blocked or failed event remains inspectable and Portal's historical projection prefers the retained event-backed row over synthetic fallback fabrication. Stranded-worktree reconciliation is still performed before the worktree is recreated.
_Avoid_: Clean reset, manual checkout.

### **Handoff**:

Deprecated: use `Task` (`.sandman/task.md`) instead. The task checklist carries the workflow state that lives in the task file.
_Avoid_: Continuation context, continuation file.

## Relationships

- A **Daemon Process** is created by `sandman run`, which starts a **Control Socket**
- A **Control Socket** at `<batch>/batch.sock` accepts **Attach** connections for the duration of the **Batch**
- A **Daemon Process** also starts a **Command Server** at `<batch>/runs/<runID>/run.sock` for surgical per-issue control requests; the **Command Server** is created per-AgentRun in the orchestrator's per-row execution path
- An **Issue Commander** is the orchestrator seam the **Command Server** dispatches to; it maps an external cancel to a single **AgentRun**
- A **Daemon Process** stops the **Control Socket** when its **Batch** completes; per-row **Command Server** instances are stopped when each **AgentRun** completes
- An **Attach** client connects to the **Control Socket** and reads the daemon's output until EOF
- A **Portal** is repo-scoped and can show multiple **Daemon Process** instances from the same repository at once
- A **Portal** rescans the current repository's `.sandman/batches/` tree on each poll so newly started **Daemon Process** instances appear without restarting the portal
- An **Archive** entry under `.sandman/archive/<batch-id>/` is the relocated home of a batch directory whose **Daemon Process** is no longer live; `sandman archive batch <batch-id>` performs the move once the liveness check fails and every AgentRun in the batch is event-terminal
- The batch directory (`.sandman/batches/<batch-id>/`) is the **Daemon Process**'s home; once it has been moved to `.sandman/archive/<batch-id>/` the directory is no longer owned by any **Daemon Process**
- A **RunID** is generated by `NewRunID` for each **AgentRun** within a **Batch** and is persisted as the row key in the portal and in `events.jsonl`
- A **Batches index** at `.sandman/batches.json` is the master list; the **Portal** reads it first and only probes the filesystem for live-socket state

- A **Batch** contains zero or more **AgentRuns**
- An **AgentRun** targets exactly one **Issue** and produces exactly one **Branch**
- An **Issue** may have **BlockedBy** relationships to other **Issues**
- **Batch preparation** produces a **ResolvedBatch** from a set of **Issues**, running the **SpecificationResolver** and then the **DependencyResolver**
- An **Orchestrator** executes a **ResolvedBatch**, respecting **BlockedBy** ordering
- A **SpecificationResolver** runs before a **DependencyResolver**, rewriting each **Specification** in the input into its child **Issues** followed by the retained **Specification** itself as an ordinary row; the retained parent participates in the batch under a **Parent completion gate** so it cannot start until its accepted open children succeed in the same batch.
- An **AgentRun** may be **blocked** if any of its in-batch **BlockedBy** issues finished with a status other than `success` (and not `aborted`, which cascades `aborted`), or if any of its external **BlockedBy** issues is neither Implemented into its Base branch nor closed on GitHub with a closure the Base trusts — no merged pull request closes it, one that closes it targeted the Base, or the change is Implemented into that Base — when the run is about to start; a blocked run produces terminal `run.blocked` with `blocked_by` naming the unsatisfied blockers and no agent launch or wait state, while an in-batch blocker that finished `success` releases the run even when its issue is still open
- A **Sandbox** provides isolation for one or more **AgentRuns**
- In `sandbox: worktree`, each **AgentRun** gets its own **Sandbox** (a **WorktreeSandbox**)
- In a container-backed sandbox strategy, each **ContainerSandbox** may host up to **ContainerCapacity** **AgentRuns** at once
- A **Batch** may create multiple **ContainerSandboxes**, up to **MaxContainers**, to satisfy concurrent **AgentRuns**
- If all containers are full and the **Batch** is already at **MaxContainers**, additional **AgentRuns** wait in a queue until capacity becomes available
- If `max_containers=0`, Sandman auto-scales the container pool up to the minimum number of containers needed for active **AgentRuns**
- Container pooling is batch-scoped: idle **ContainerSandboxes** may be reused by later **AgentRuns** in the same **Batch**, and are stopped when that **Batch** completes
- A **Batch** may apply **StartDelay** pacing between **AgentRun** starts; the delay is batch-local and does not change container capacity. Ordinary managed observation uses a 30-second poll interval from the first poll for default and new waits. An AgentRun awaiting external progress releases its execution slot during the poll interval, then enters a FIFO priority queue when the interval elapses and its opportunity is eligible; a row that received a chance less than 10 minutes ago yields to ordinary queued rows unless no ordinary row is queued or an ordinary row has started since that chance, while an exactly 10-minute-old chance is eligible; eligible awaited rows receive the next permitted free slot before ordinary queued rows without preempting active runs or releasing their dependency ownership
- An **AgentRun** generates many **Events**
- A **Prompt** is rendered per **AgentRun** from the selected built-in **AgentPreset**
- A **Prompt** is rendered per **AgentRun** from the selected built-in **AgentPreset**, and the shared **Sandman Skill** provides the rest of the workflow guidance

## Example dialogue

> **Dev:** "When a **Batch** contains three **AgentRuns**, do they all share one **Sandbox**?"
> **Domain expert:** "Not necessarily. With `sandbox: worktree`, each **AgentRun** gets its own **WorktreeSandbox**. With container-backed sandboxing, Sandman packs runs into **ContainerSandboxes** up to **ContainerCapacity**, then creates more containers up to **MaxContainers**. If `max_containers=0`, the pool auto-scales to the minimum number of containers needed for the active **AgentRuns**."

> **Dev:** "What happens if the batch has more runnable work than the container pool can hold right now?"
> **Domain expert:** "Extra **AgentRuns** wait in a queue. Idle containers can be reused later in the same **Batch**, but Sandman stops them when the **Batch** finishes. Cross-batch warm-container reuse is out of scope for this model."

> **Dev:** "Does the **Sandbox** interface expose the worktree path?"
> **Domain expert:** "Yes — the **Sandbox** contract returns a working directory path, but callers must not assume it is a git worktree. That detail belongs to the adapter."

## Flagged ambiguities

- "run" was used to mean both the CLI command (`sandman run`) and a single agent execution. Resolved: the CLI command triggers a **Batch**; each execution is an **AgentRun**.
- "sandbox" was used interchangeably with "worktree" and "container." Resolved: **Sandbox** is the abstract isolation contract; **WorktreeSandbox** and **ContainerSandbox** are the concrete adapters. A **Worktree** is a git concept — a dedicated checkout that lives inside a sandbox.
- "language" was used interchangeably with both repo detection and scaffold recipe choice. Resolved: **BuildToolsPreset** is the scaffold-time recipe term; avoid "language" for that choice.
- "running process" was used to mean both a **Daemon Process** (background sandman) and an **AgentRun** (agent execution). Resolved: **Daemon Process** is the long-lived sandman process; an **AgentRun** is a single agent execution within a batch.

## Test infrastructure

Tests that bind a Unix domain socket should use `testenv.MkdirShort(t, dirHint)` instead of `t.TempDir()` — the latter resolves through macOS's long `$TMPDIR` and exceeds the 104-char `sun_path` limit on darwin. See `docs/agents/testenv.md` for the rationale and the per-platform capability gates that replace ad-hoc `runtime.GOOS != "linux"` guards.

## Troubleshooting

### Opencode host/sandbox version drift

Symptom: agent runs exit 1 with stderr like
```
Error: {
  "name": "UnknownError",
  "data": { "message": "Unexpected server error. Check server logs for details.", "ref": "err_xxx" }
}
```
The sandbox-image opencode (pinned in `.sandman/Dockerfile`) is too old; the in-process server throws during session boot.

Cause: the catalog head (`builtInAgentVersionCatalog["opencode"]` in `internal/scaffold/scaffolder.go:193`) shipped with a stale opencode version. Operators with newer opencode installed on the host see the warning every `sandman run` / `sandman review`.

Resolution: run `sandman init` against the repo. The scaffolder probes the host's installed opencode (via the shared `opencode.VersionProbe` seam in `internal/opencode/probe.go`) and pins that version in the new Dockerfile when present; otherwise it falls back to the catalog head (a host `opencode --version` that does not answer within five seconds counts as absent) so CI agents and fresh containers still produce a valid install command. Once the sandbox pin matches the host, the warning goes silent. The catalog head bump is a separate concern for operators without `opencode` installed; see [ADR-0033](docs/adr/0033-opencode-host-sandbox-version-mismatch.md) for the warning + init contract.


### Release scenario coverage

A required release scenario is a package/test identity in
`scripts/release_scenarios.json`, evaluated against observed Go JSON events.
Missing prerequisites, absent scenarios, duplicate results and unexpected skips
mean incomplete release validation. Only named negative-control or retired-test
skips with matching reasons are permitted. Release evidence binds counts,
reasons, tool/model versions and timeout classification to the tested SHA.
Independent unit/browser, smoke, credential-free integration and scripted OpenCode host/container
jobs retain evidence despite sibling failures; native boundary reports cover
Linux/macOS amd64/arm64. Ordinary PR checks retain their existing budget.

#### **Publication gate**:

authorization from same-invocation reusable CI, complete
release-regression manifest and four-platform native validation for the exact
merged main SHA. Release-branch evidence cannot transfer to another SHA. Immutable
tag creation follows authorization; draft assets become public only after complete
checksum verification. Release PR maintenance runs independently. See
`docs/development/releasing.md` for safe reruns and `docs/development/testing.md`
for strict main-protection setup and live verification limits.
