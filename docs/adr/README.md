# Architectural Decision Records (ADRs)

This directory contains Architectural Decision Records (ADRs) for Sandman.

## What is an ADR?

An ADR is a document that captures an important architectural decision made along with its context and consequences. ADRs are immutable: once accepted or rejected, they are not modified (though they may be superseded by a new ADR). When a later change alters part of an accepted decision without a new ADR, a dated `> **Later change (annotated <date>, #<issue>):**` blockquote may be appended after the affected passage. It names the change that superseded the passage and leaves the original text and Status untouched.

## When to Write an ADR

Write an ADR when:

- A decision affects more than one module or package
- A decision is difficult or expensive to reverse
- A decision introduces a new dependency or technology
- A decision changes the project's domain vocabulary or agent behavior

## Format

All ADRs follow the MADR-style template established in `0000-use-adr-template.md`:

- Title and number
- Status (`proposed`, `accepted`, `rejected`, `superseded`)
- Context (what forces are at play)
- Decision (what we decided)
- Consequences (what becomes easier or harder)

## Numbering

ADRs are numbered sequentially starting from `0001`. The template ADR (`0000`) is reserved and should not be reused.

## Workflow

1. Create a new ADR file with the next sequential number and status `proposed`.
2. Open a discussion for feedback.
3. After review, update the status to `accepted` or `rejected`.
4. Merge the change.

## Index

| Number | Title | Status |
|--------|-------|--------|
| 0000 | Use MADR-style ADR template | accepted |
| 0001 | Remove PR creation from agent workflow | accepted |
| 0002 | Make shared container execution the default sandbox mode | accepted |
| 0003 | Dependency-aware batch execution | accepted |
| 0004 | Use GitHub REST API via `gh api` for native dependency queries | accepted |
| 0005 | Replace isolated container toggle with container capacity | accepted |
| 0006 | Built-in agent presets and Claude Code naming | accepted |
| 0007 | BuildToolsPreset and pinned init scaffolding | accepted |
| 0008 | Config mount resolution via temporary copy | accepted |
| 0009 | Stabilize container-backed smoke and e2e tests | accepted |
| 0010 | Local portal command and repo-scoped run scan | superseded |
| 0011 | Remove interactive agent mode | accepted |
| 0012 | Rename delegate-review to pr-review | accepted |
| 0013 | Sandman Review - Daemon-Monitored PR Reviews | accepted |
| 0014 | Store container config snapshots under the run dir | accepted |
| 0015 | Split OpenCode config snapshot from mutable state | accepted |
| 0016 | Unblock dependents from same-batch success | superseded by ADR-0054 |
| 0017 | Canonical test env vars for provider allowlists and e2e scenario gates | accepted |
| 0018 | Per-agent env vars to parameterize the model used by smoke and e2e tests | accepted |
| 0019 | Portal auto-runs `clean --stale` on startup | accepted |
| 0020 | Remove Pi agent support | accepted |
| 0021 | Specification expansion to child issues | accepted |
| 0022 | Rename Ralph Loop to Auto Mode | superseded by ADR-0039 |
| 0023 | Auto-recover from stranded worktrees in `--override` and `--continue` flows | accepted |
| 0024 | PR review prompt — omit `## Previous review progress` when there are no prior reviews | accepted |
| 0025 | Portal secondary-row chips for run context | accepted |
| 0026 | Standardize per-row RunID and run directory naming | accepted |
| 0027 | Portal read-only — commands panel removed | accepted |
| 0028 | Per-run command sockets for command and abort | accepted |
| 0029 | Review daemon — stateless on age, stateful on comment | accepted |
| 0030 | `run.retry` payload schema and closed `reason` vocabulary | accepted |
| 0031 | [placeholder] | accepted |
| 0032 | `.sandman/` layout redesign — batches, runs, and the master index | accepted |
| 0033 | Opencode host/sandbox version drift — warning + in-ARB retry | accepted |
| 0034 | Empty-child Specification runs as a regular issue | accepted |
| 0037 | Hermetic `gh` in pr-flow e2e tests | accepted |
| 0038 | Badge marker — paginated idempotency check | accepted |
| 0039 | Roll back Auto Mode (`--auto`, `--count`, `auto_max_count`) | accepted |
| 0040 | Runtime branch naming drops the `sandman/` prefix | accepted |
| 0041 | AFK skills use an autonomous response contract | accepted |
| 0042 | Robust Specification detection and generalized parent-section matching | accepted |
| 0043 | Query the dedicated `/dependencies/blocked_by` endpoint for native blockers | accepted |
| 0044 | Open-issue scan as last-resort Specification child harvest | accepted |
| 0045 | Widened children-heading matcher for Specification detection | accepted |
| 0046 | Widened parent-section matcher accepts "Part of" headings | accepted |
| 0047 | Retain Specification as an in-memory-blocked parent row | accepted |
| 0048 | External-gate state for clean exits with open pull requests | rejected |
| 0049 | Merged pull-request closing-reference enrichment | accepted |
| 0050 | Configurable delegated review response timeout | accepted |
| 0051 | Explicit child declarations authorize Specification edges | accepted |
| 0052 | Request-scoped delegated review response classification | accepted |
| 0053 | Bound external waits and release execution capacity | accepted |
| 0054 | Retain GitHub closure gate for in-batch blockers | superseded by ADR-0069 |
| 0055 | Opt into OpenCode session reuse | accepted |
| 0056 | Re-add Claude Code as a second built-in agent preset behind an agent strategy seam | accepted |
| 0057 | Exact Claude Code session identity and host-shared transcripts | accepted |
| 0058 | Repository-independent shared skills | accepted |
| 0059 | Blind review is the default pull-request review | accepted |
| 0060 | Managed handoff boundary and 30-second observation | accepted |
| 0061 | Close the work item after a merge into its configured base | rejected |
| 0062 | Schedule implementation quota recovery from provider reset evidence | accepted |
| 0063 | Centralize AFK continuity outcomes | accepted |
| 0064 | Bound runtime CI recovery | accepted |
| 0065 | Deliver prompts on stdin and bound review relaunch loops | accepted |
| 0066 | Compact the continuation Task above a size budget | accepted |
| 0067 | Follow host tool versions only where the image can install them | accepted |
| 0068 | User-editable quota phrases, exact reset for every agent, and probe-first recovery | accepted |
| 0069 | Release dependents when their blockers are implemented, not closed | accepted |
| 0070 | Single OpenCode preset and no custom agent providers | accepted |
| 0071 | Repository-chosen installed agents and owned model providers | accepted |
| 0072 | Review evidence only from authors with write access | accepted |
| 0073 | Verify host-selected downloads with checksums read at init | accepted |
| 0074 | Only authors with write access reach the review prompt | accepted |
| 0075 | Standalone runs stop ready to merge by default | accepted |
| 0076 | Configuration never holds credentials | accepted |
