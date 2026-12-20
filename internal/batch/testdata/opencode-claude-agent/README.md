# Captured `claude-agent` usage-limit records

Each `.jsonl` file is the stdout of `opencode run --format json --model
claude-agent/claude-haiku-4-5-20251001` when the Claude account is out of
quota: a `step_start` record followed by the terminal `error` record. They show
what OpenCode's `claude-agent` provider writes when the Claude Code CLI it
starts as a subprocess reports a usage limit.

| File | OpenCode | Claude Code reported |
|---|---|---|
| `opencode-2.5.1-session-limit.jsonl` | 2.5.1 (the pin in `scripts/release_scenarios.json`) | rejected `rate_limit_event` and a session-limit result |
| `opencode-2.6.6-session-limit.jsonl` | 2.6.6 | the same; the record also carries `error.response.body` |
| `opencode-2.5.1-session-limit-clock-only.jsonl` | 2.5.1 | a session-limit result with no `rate_limit_event` |
| `opencode-2.5.1-legacy-pipe-epoch.jsonl` | 2.5.1 | the earlier `Claude AI usage limit reached\|<epoch>` wording |
| `opencode-2.5.1-weekly-limit-no-reset.jsonl` | 2.5.1 | a weekly-limit result that names no reset |

## Provenance

A usage limit cannot be forced on demand without exhausting a real account, so
the records were captured with the Claude Code CLI replaced by a stand-in. The
stand-in answered OpenCode's stream-json control protocol and ended the turn
with the records Claude Code emits at a limit (a rejected `rate_limit_event`
carrying `resetsAt`, a synthetic assistant message, and a `result` with
`is_error: true`). The `error` record is therefore OpenCode's real wrapping of
that payload; the Claude Code payload behind it is synthetic. The provider was
declared the way Sandman declares it, through `OPENCODE_CONFIG_CONTENT`.

What OpenCode writes depends on its version:

- 2.5.1 carries Claude's reset only as prose in `error.message`: Claude's own
  `resets 3pm (America/Sao_Paulo)` clock, then a sentence OpenCode appends in
  the runtime's locale (`Resets at 9/26/2026, 6:00:00 PM UTC.`).
- 2.6.6 adds `error.response.body`, a JSON string holding the rejected rate
  limit with its `resetsAt` epoch.

The stand-in's reset is 2026-09-26T18:00:00Z (`1790445600`), which is 3pm in
America/Sao_Paulo.

## Scrubbing

The records held no credentials. The capture run's session, part and message
identifiers and the workspace snapshot hash are replaced by fixed placeholders,
and the timestamps by fixed instants at 2026-09-26T14:00:00Z (four hours before
the reset, 25 ms apart) so the tests are deterministic. The `error` objects are otherwise
unchanged.
