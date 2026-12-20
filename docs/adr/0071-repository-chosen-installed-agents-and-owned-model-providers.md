# ADR-0071: Repository-chosen installed agents and owned model providers

## Status

accepted

## Context

The scaffold installed one agent in the sandbox image, the default agent, and a
later change (#3077) rejected images that install several. The rejection did not
survive contact with OpenCode v2: its `claude-agent` provider starts the Claude
Code CLI as a subprocess, so an OpenCode launch of a `claude-agent/<model>` needs
that CLI installed and signed in inside the container. Only the `claude` preset
installed it and reconciled its credentials with the host, so the earlier rule
could only refuse the pairing outright (`ExclusiveModelProviders`), at config
load, even for repositories that run on the host and could run it.

A repository also wants to run a different agent for review than for
implementation, and to try an agent with `run --agent` without editing the
Dockerfile by hand. The image is the repository's decision, not the default
agent's.

## Decision

**The repository chooses the Installed agents.** `sandman init --install-agents
<list>` (repeatable or comma-separated) names the agents the image installs;
`--agent` still names only the default agent. Without the flag, the set is the
agents already in the Dockerfile's `# sandman installed-agents:` header, plus the
built-in agent CLIs found on the host `PATH`, plus the default agent and the
review agent. Re-running `init` never removes an agent from the header. An
explicit set must contain `agent` and `review_agent`, and `init` fails before it
writes any file otherwise. There is no interactive prompt, because Sandman runs
unattended.

The scaffold writes one install line per installed agent and the
`installed-agents` header. It no longer writes `# sandman default-agent:` and
ignores it when read: the header was the only place the image recorded which
agent was the default, and nothing needs it.

**The installed agents are enforced early, in container sandbox modes.** The
header is checked before any GitHub lookup, worktree or container work by
`run --agent/--model` (including `--continue`), `review --agent/--model` at
startup, `config set agent|review_agent|model|review_model`, each review daemon
batch, and the container preflight. The error names the missing agent and says
to re-run `sandman init --install-agents …`. Worktree sandbox mode runs the host's
own tools and credentials and skips every check, as does a Dockerfile without
Sandman header lines, which is an opaque custom file.

**A preset owns model providers.** `AgentPreset.OwnedModelProviders` replaces
`ExclusiveModelProviders`: `claude` owns `claude-agent`. An agent may use a model
whose provider another preset owns only when that owner is installed (always in
worktree mode). The refusal moves from config load, which cannot see the image,
to the entry points above, which read the Dockerfile.

**Such a launch borrows the owner's container auth.** The launch stays an
OpenCode launch, on the OpenCode strategy, but it receives what the owner's own
launch would: the credential env passed by name only, reconciliation of the
credential files with the host, the owner's config dirs and files, live mounts
and env, plus the container sign-in check Sandman applies to the owner's agent
(the OS-keychain gate). A launch that does not use an owned provider never gets
any of it. The owners are resolved once per launch into `config.Agent.Borrows`,
in container modes only, so `buildStartOptions` stays the one seam that turns an
agent into start options and no code outside the strategy compares agent names.

**Usage limits need no new classifier.** A `claude-agent` model under OpenCode is
recognised by the OpenCode strategy through the shared Agent quota phrases and
waits like any recognised limit, with ten-minute polling. Parsing the reset
instant out of such a limit is out of scope (#3095).

> **Later change (annotated 2026-12-20, #3095):** The OpenCode strategy now
> reads Claude's reset out of such a limit's `error` record, so recovery is
> scheduled at that instant instead of by ten-minute polling, for implementation
> Runs and the review daemon's quota pause alike.
> [ADR-0068](0068-user-editable-quota-phrases-and-probe-first-recovery.md)
> records the evidence it accepts.

**A local live scenario covers the combination.** `make test-local-e2e` runs every
`local-live` provider scenario in turn (`PROVIDER=` narrows it to one); the
`opencode-claude-agent` scenario initialises Podman with `--install-agents
opencode,claude`, runs a `claude-agent` model on the canonical real task and
checks that `session.json` records the `opencode` provider and that the Claude
token reached the container by name only. It never runs in CI.

## Consequences

### Positive

- An OpenCode launch of a Claude model works in a container that installs both
  agents, on one strategy, with one authentication story.
- A missing agent, or a model whose owner is missing, fails in the first
  milliseconds of `run`, `review` and `config set` with the command that fixes it.
- The image no longer records a default agent that nothing reads.

### Negative

- Images grow when a repository installs several agents.
- An existing image that installs only `opencode` refuses `claude-agent` models
  until the operator re-runs `sandman init --install-agents opencode,claude`.
- Reading the host `PATH` makes `init` without the flag depend on the machine
  that runs it; `--install-agents` makes the set explicit.

### Neutral

- Worktree mode and custom Dockerfiles keep their operator-owned behaviour.
- Reversal of an earlier decision (#3077): Sandman supports images that install
  several agents. ADR-0056's description of the scaffold installing the default
  agent and comparing its `default-agent` header is superseded by this record.
