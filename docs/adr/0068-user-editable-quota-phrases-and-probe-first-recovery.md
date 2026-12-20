# ADR-0068: User-editable quota phrases, exact reset for every agent, and probe-first recovery

## Status

accepted

## Context

Sandman recognized provider usage limits from phrases compiled into the binary:
one list for Claude Code and a single phrase for OpenCode, which `opencode-v2`
inherited. New provider wording needed a rebuild. Only Claude Code supplied
reset evidence ([ADR-0062](0062-provider-reset-aware-quota-recovery.md));
OpenCode always fell back to ten-minute probes even when its provider reported
a reset time. The review daemon kept a fixed ten-minute schedule whatever the
provider reported.

A recorded quota wait was also honored blindly on re-entry. After an operator
bought or banked more quota, `sandman run --continue` and a restarted review
daemon still waited for the recorded time, up to the provider's next reset.

## Decision

> **Later decision (accepted in [ADR-0070](0070-single-opencode-preset-and-no-custom-agent-providers.md)):**
> Custom agent commands and preset-less providers were removed, so every launch
> uses a built-in strategy's structural gate and the custom-command `error`
> record rule no longer exists. Read the custom-command and preset-less remarks
> below as history.

- Quota-limit phrases live in `.sandman/agent-quota.md`, one per repository.
  The binary embeds the shipped default and writes it only when the file is
  missing, at `sandman init` or on first use; an existing file is never
  replaced. Bullet lines (`-`, `*`, `+` and a space) are phrases, `#` lines are comments,
  and blank lines are ignored. Phrases are trimmed, lowercased, and matched as
  literal case-insensitive substrings. Empty phrases, duplicates, unbulleted
  text, and a file without phrases are rejected with the file, line, and
  remedy. No quota phrase literal remains in Go code.
- One list serves every built-in preset (`opencode`, `opencode-v2`, `claude`).
  Each agent strategy keeps its structural gate: Claude Code matches only the
  top-level `result` record with `is_error: true`; OpenCode matches only the
  rendered `Error:` line or, for a custom command, the `error` record. Custom
  commands and preset-less providers still do not await usage limits.
- The file is read before every agent launch and every review classification;
  nothing caches it, so edits apply without a restart. `sandman run` and
  `sandman review` validate it at startup. A launch whose file does not load
  starts no agent: an implementation Run ends with the operator stop
  `AGENT_QUOTA_PHRASES` and spends no ordinary retry, and a review launch is
  an ordinary launch failure that never enters the quota pause.
- OpenCode v1/v2 extract a trusted reset from the launch's last `error` record
  when it carries a quota phrase: absolute `resets_at` / `reset` (ISO-8601 or
  epoch seconds/milliseconds), an HTTP-date `retry-after`, or a pipe epoch
  (`<message>|<unix seconds>`) in the error text; otherwise relative
  `retry_after_ms` or numeric `retry-after`, counted from the record's
  timestamp. Nested objects and JSON-encoded response bodies are searched.
  Absolute evidence wins; disagreeing candidates, malformed values, past
  resets, and resets beyond seven days yield no reset. Claude Code also
  accepts the pipe epoch in its terminal quota result. ADR-0062's five-hour
  allowance, ten-minute fallback, and seven-day horizon are unchanged.
- **Probe-first continuation.** A `sandman run` that takes over another
  batch's quota wait launches the Run once immediately, before honoring the
  recorded schedule, even a future provider reset. Its recovered ownership
  `run.await` carries `usage_limit_probe_first: true` with its `batch_id` as
  the durable claim, and its `wait.json` records `usage_limit_probe_first`
  until the probe launches. Only a Run whose latest lifecycle state belongs to
  a different batch is probed first, so a re-entry within the claiming batch
  never probes twice. The probe spends no ordinary retry, keeps session reuse,
  and charges no skipped wait to `usage_limit_waited_seconds`. A successful
  probe clears the wait; a repeated limit re-arms from the new trusted reset
  or ten minutes. A later continuation claims and probes again.
- **Reviewer exact reset.** The review daemon schedules `PausedUntil` at the
  trusted reset from the failed review or probe result, else ten minutes out,
  and persists the reset as `provider_reset` in `quota-pause.json`, apart from
  `PausedUntil` and `LastProbeAt`. A probe is due at `PausedUntil`. A daemon
  that starts with a paused record probes once on its first scan before
  honoring a future `PausedUntil`. A request's own retry stamp stays at most
  ten minutes out. The `reviewquota.Clock` suspension and the daemon-wide
  pause are unchanged.

> **Later change (annotated 2026-12-20, #3095):** An OpenCode launch of a
> `claude-agent/<model>` model also reads Claude's reset from the last `error`
> record. OpenCode 2.6.6 attaches Claude's rate-limit info to the record's
> response body (the 2.5.1 pin does not; versions between were not checked), and its `resetsAt` is an absolute candidate only on an object
> whose `status` is exactly `rejected`, because Claude's other statuses carry
> non-binding windows. OpenCode 2.5.1, the pin, carries the reset only in the
> message, as Claude's `resets <clock> (<zone>)` text
> ([ADR-0062](0062-provider-reset-aware-quota-recovery.md)). That clock is
> last-resort evidence, used only when the record holds no absolute or relative
> evidence: it is minute-granular and resolves to the provider-local current
> date, so a reset after provider-local midnight is not read from it.
> OpenCode's own appended `Resets at <date>` sentence is locale text and is
> never parsed. Unlike the `claude` preset, structured evidence is not
> cross-checked against the clock, so a reset after local midnight does not
> discard a valid `resetsAt`; a `rejected` object without `resetsAt` is not
> malformed; and untrustworthy structured evidence yields no reset instead of
> falling back to the clock.

## Consequences

### Positive

- Operators add or remove provider wording by editing one markdown file, with
  the same matching for every built-in agent and no rebuild or restart.
- OpenCode runs and reviews resume near the provider's real reset instead of
  re-probing every ten minutes.
- Restored quota is used at once: a continuation or a restarted review daemon
  probes before honoring a recorded wait.

### Negative

- A broken phrase file stops launches until the operator fixes or deletes it.
- A probe-first continuation can spend one launch on a provider that is still
  limited; the probe then re-arms from its own result.
- A trusted reset can pause the review daemon for up to seven days before the
  next scheduled probe; restarting the daemon probes at once.

### Neutral

- Context-limit phrases (`context_error_phrases`) remain YAML configuration
  and OpenCode-only.
- No event type or mutable status is introduced; events stay authoritative and
  `wait.json` remains an atomic schedule checkpoint.
