# ADR-0070: Single OpenCode preset and no custom agent providers

## Status

proposed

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

Remove custom agent providers and custom commands in a separate follow-up.
Until that change lands, existing custom providers and commands remain supported.
The independent `review_command` setting is unaffected by that follow-up.

## Consequences

### Positive

- One OpenCode strategy and installation path cover supported OpenCode runs.
- Once the follow-up lands, every agent launch uses a supported strategy.

### Negative

- Operators with v1 images must regenerate their Dockerfiles and reapply local
  customizations. Their existing v1 conversations cannot be resumed.
- Removing custom providers requires a separate migration for affected configs.

### Neutral

- The deprecated alias provides a transition for existing v2 configurations.
- The custom-provider decision is recorded here but implemented separately.
