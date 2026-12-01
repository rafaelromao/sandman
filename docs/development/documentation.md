# Documentation

This page is for contributors modifying Sandman itself. For using Sandman, see [Get Started](../get-started/README.md) and [Using Sandman](../usage/README.md).

Sandman has three documentation surfaces with different audiences: public docs, internal agent context, and embedded skills.

## Public docs

Public docs live in these sections:

- `docs/get-started/`
- `docs/usage/`
- `docs/architecture/`
- `docs/help/`
- `docs/development/`

Public pages should explain current behavior directly. They should work both in the browser docs portal and on GitHub, where there is no sidebar.

When adding public docs:

- Add a clear title and short opening paragraph.
- Link from the nearest section `README.md`.
- Update the root `README.md` only for broadly useful pages.
- Keep examples copy-pastable.

## Docs portal sidebar

The browser docs portal discovers markdown files under `docs/`, then excludes internal-only directories before building the sidebar.

The public sidebar should not list:

- `docs/adr/`
- `docs/agents/`

When adding a public markdown file, update the fallback file list in `docs/documentation.js` so local previews still work if the GitHub tree API is unavailable.

## Internal agent context

`docs/agents/` is operating context for coding agents and maintainers. It is intentionally excluded from the public docs sidebar.

Move guidance into `docs/development/` when it is useful to human contributors and does not depend on agent-only workflow context.

[`AGENTS.md`](../../AGENTS.md) is an on-demand index capped at 8,192 bytes;
`make contracts` checks its size and links. Update the one document that owns
the topic. Add a pointer to `AGENTS.md` only for a new kind of task, and add
to `CONTEXT.md` only for new domain terms. Keep the index within its size limit.

When changing the domain vocabulary in `CONTEXT.md`, update the relevant public behavior docs and ADRs in the same change. Keep the glossary focused on durable concepts; put implementation-specific rationale in the ADR or contributor documentation.

## Skill content constraints

Embedded Sandman skills under `internal/skill/sandman/` sync during project setup.
Describe user-facing workflows and concepts such as `.sandman/` state files,
public CLI commands, review commands, worktrees, and ADRs in the user's
repository. Skills also run independently: use durable domain language without
citing Sandman's own ADRs (`docs/adr/`) or `CONTEXT.md`.

Skill prose must avoid Sandman's internals: Go package paths under `internal/`,
Go type and function names such as `processPR`, `MarkSeen` and `launchReview`,
and other implementation details that may shift. Explain the behavior from the
contributor's point of view without assuming knowledge of Sandman's package
layout or workflow automation.

Do not mention the GitHub issue tracker directly: avoid issue numbers, kanban
labels and triage vocabulary. Describe the work item or a project decision by
its behavior, for example “the implementor's open work item.”

`sandman-code-review` and `sandman-pr-review` check these constraints.
`internal/skill/sandman/skill_hygiene_test.go` guards skill prose against internal
package paths, Go identifiers and tracker jargon. Run the skill hygiene tests
when changing embedded skill prose.

```bash
go test ./internal/skill/...
```
