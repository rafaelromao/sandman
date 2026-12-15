# ADR-0070: Single OpenCode preset and no custom agent providers

## Status

accepted

## Context

Sandman supports two generations of OpenCode as separate presets, although they
install the same executable and differ in permissions, session protocols, and
configuration. Custom providers and commands bypass parts of the agent strategy,
including structured output and session handling, so their behavior cannot
match the supported agents reliably.

## Decision

Use two built-in presets: `opencode`, backed by OpenCode v2 (`@opencode/cli`),
and `claude`. Existing `opencode-v2` configuration is a deprecated alias for
`opencode`. OpenCode v1 images must be regenerated with `sandman init`; v1
session identities cannot be resumed by v2. Historical events remain unchanged.

Remove custom agent providers and custom commands. The follow-up (issue #3093)
has landed: the `agents` map accepts only the built-in preset names and their
tuning fields (`model`, `env`, `config_dirs`, `config_files`, `keychain_auth`,
`permission_mode`), and `agent` and `review_agent` must name a built-in preset.
A config that still uses `agents.<non-preset>`, `agents.<preset>.command`,
`agents.<preset>.preset` or a non-preset `agent` or `review_agent` fails to load
with the config-contract error, which names the key and the fix. The
independent `review_command` setting is unaffected.

## Consequences

### Positive

- One OpenCode strategy and installation path cover supported OpenCode runs.
- Every agent launch uses a supported strategy; there is no passthrough.

### Negative

- Operators with v1 images must regenerate their Dockerfiles and reapply local
  customizations. Their existing v1 conversations cannot be resumed.
- Operators with custom providers or commands must migrate their configs: remove the key, or pick `opencode` or `claude`.

### Neutral

- The deprecated alias provides a transition for existing v2 configurations.
- The custom-provider removal was recorded here first and implemented in a separate change.
