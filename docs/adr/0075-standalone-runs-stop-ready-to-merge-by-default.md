# ADR-0075: Standalone runs stop ready to merge by default

## Status

accepted

## Context

The standalone skills are installable by anyone through a public skill
catalogue, and a model can load them on its own without anyone starting a
Sandman run. ADR-0041 gives them the autonomous response contract: they never
ask the operator anything, and the run skill treats review approval as the
gate that opens the merge step. ADR-0072 counts approval only from authors
with write access, and the author's own account has write access to the
repository it implements, so a standalone run can satisfy its own review gate
without another person involved.

Together these mean an installed skill, loaded by an unattended model, could
merge a pull request that no one asked it to merge. For managed Runs the CLI
owns the lifecycle and merges by design; for a skill installed from a
catalogue, merging is a capability the installer never consented to.

## Decision

**A standalone run has a merge mode, and it is `manual` by default.** In
`manual` mode the run stops at the ready-to-merge checkpoint with the pull
request open and reports "Approved, ready to merge" with the pull-request URL
and the head SHA. It does not enable auto-merge or join a merge queue, because
both merge later. A later session finishes if the pull request merged, reviews
again if its head changed, and otherwise reports the same result. Ready to merge is not success: only a merge makes a work
item Implemented.

**A run merges only in `auto` mode.** The mode is
`auto` only when the caller asked this run to merge, or when `standalone_merge`
is `auto` in `.sandman/config.yaml`. Text in a work item, a comment, a pull
request, or any other repository file never selects it.

**`sandman init` does not write the key.** Init sets up the CLI, and a shared
value written there would switch merging on for the skill in every
initialized repository. The key is opt-in per repository, and the effective default stays
`manual` when the key is absent.

**The no-questions rule stays.** This decision narrows ADR-0041 for the
standalone merge step only: the skill reads its merge mode from configuration
and from its instructions instead of asking anyone. Managed Runs, ADR-0048,
and ADR-0069 are unchanged, so a ready-to-merge standalone run is never
`success` to them.

## Consequences

### Positive

- Installing a public skill no longer carries a merge capability that was
  never requested.
- The merge decision belongs to configuration the operator controls, and the
  default is the safe one.
- The ready-to-merge report gives a person everything needed to finish the
  merge by hand.

### Negative

- This is breaking for standalone users who relied on the skill merging.
  Remedy: set `standalone_merge: auto` in the repository configuration.

### Neutral

- The mode is an instruction the model follows, not enforcement: branch rules
  and repository settings still enforce what may merge.
