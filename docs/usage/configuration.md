# Configuration

Sandman reads configuration from `.sandman/config.yaml` in the project root. You can also read and write individual fields via `sandman config get/set`.

## Full schema

```yaml
# Default built-in agent preset used by `sandman run` when `--agent` is omitted
# (opencode or claude).
agent: opencode

# Default model passed to the agent when `--model` is omitted. It applies only
# to agents that use the same preset as `agent`; another preset uses its own
# configured model or its preset default (opencode/big-pickle, sonnet).
# Falls back to the agent provider's configured model if empty; with nothing
# configured, claude runs on sonnet and opencode on its own CLI default.
model: opencode/big-pickle

# Optional implementation model variant. The Sandman CLI always uses --variant;
# Sandman translates it to each built-in agent's native model/variant syntax.
# Empty disables the configured variant. OpenCode uses its preset model when
# a variant is set without a resolved model.
variant: ""

# Default agent preset used for delegated review runs when `--agent` is omitted
# in `sandman review`. Blind review uses the harness's default model instead.
review_agent: opencode

# Default model passed to the delegated review agent when `--model` is omitted
# in `sandman review`. Defaults to the review agent's preset default model when
# unset. Blind review does not use it.
review_model: opencode/big-pickle

# Optional provider-specific delegated review model variant. Empty disables
# forwarding it to the built-in review command. Blind review does not use it.
review_variant: ""

# Build tools preset for the container image (generic, dotnet, go, node, python, elixir, ruby, rust, java).
build_tools: generic

# Review command rendered into each Run's Task, and read by the shared skills
# when you use them directly. Empty (or absent/whitespace-only) selects blind
# review: the implementor spawns a fresh, context-free subagent and publishes
# its decision. Set a command, such as /sandman review, to delegate to an
# external reviewer. A command containing /sandman requires `sandman review` to
# be running before `sandman run`/`continue` will start. The daemon answers
# any comment that starts with /sandman, so /sandman <anything> works too.
review_command: ""

# Maximum number of concurrent agent runs.
parallel: 1

# Maximum concurrent review-daemon runs.
parallel_reviews: 1

# Idle timeout in seconds for agent runs. When the agent produces no new log
# output for this duration, the heartbeat watchdog aborts the run.
# 0 disables the watchdog.
# Default: 3600 (60 minutes).
run_idle_timeout: 3600

# Cumulative delegated review response budget in seconds for the implementor
# side of the PR-review loop. The minimum is 240 seconds; default: 1800.
review_timeout: 1800

# Number of times to retry a failed AgentRun before recording it as failed.
# 0 disables retries.
# Default: 3.
retries: 3

# Additional literal OpenCode context-limit error phrases. Phrases are trimmed,
# lowercased, and matched case-insensitively alongside Sandman's built-in list.
# Empty or duplicate normalized phrases are rejected.
context_error_phrases:
  - provider context exhausted

# Maximum concurrent agent runs per ContainerSandbox.
# 0 means unlimited (no per-container cap; any number of runs may execute concurrently inside one container).
container_capacity: 4

# Batch pacing delay in seconds after any AgentRun finishes.
# 0 disables pacing.
start_delay: 0

# Maximum number of ContainerSandbox instances.
# 0 = no cap (unbounded pool growth — Sandman creates as many containers as needed for active runs).
max_containers: 0

# Directory for git worktrees.
worktree_dir: .sandman/worktrees

# Sandbox mode: podman (default), docker, or worktree.
sandbox: podman

# Host loopback TCP ports forwarded into podman containers, for example
# local model servers. Unset by default: nothing is forwarded.
# sandbox_host_ports: [18080, 11435]

# Remove successful implementation worktrees after terminal cleanup.
# Review worktrees and unsuccessful runs are always preserved.
# Default: true.
cleanup_worktrees: true

# Compact a continuation Task larger than this many bytes.
# 0 disables automatic compaction; otherwise at least 32768.
# Default: 49152 (suits agents with a context window of about 250k tokens).
task_compact_bytes: 49152

# Opt-in informational GitHub labels on issue-driven work items:
# sandman:implemented once a Run succeeds, sandman:needs-attention while one
# has failed, is blocked or has stalled. Default: false (no label is written).
status_labels: false

# Merge behavior for standalone skill runs: `manual` stops at
# "Approved, ready to merge" and leaves the merge to a person; `auto` lets the
# run merge its approved pull request. Default: manual. `sandman init` never
# writes this key.
standalone_merge: manual

# Attribution footer for the pull request a standalone skill run publishes:
# when true, the run adds the "Built with Sandman" badge as the final content
# of the pull-request body. Default: false (no footer). `sandman init` never
# writes this key.
standalone_pr_footer: false

# Git configuration for branch management.
git:
  # Branch new runs start from and pull requests target. `sandman init`
  # records the repository's default branch (origin/HEAD), else main;
  # `sandman init --base-branch <branch>` records another one.
  base_branch: main

# Sandman installs the default built-in agent in scaffolded Dockerfiles and mounts the shared skills directory.
```

## Built-in presets

Sandman has two built-in presets: `opencode` (OpenCode v2) and `claude`. New `sandman init` projects default to `opencode`; reinitialization preserves an existing agent selection, and a config without an agent runs `opencode`. The former `opencode-v2` name is deprecated: a config, `--agent` flag or Dockerfile header that uses it loads as `opencode` with a deprecation warning, and saving the config rewrites it. It is not a separate preset and is not listed in help. See [Agent Compatibility > Migrating from OpenCode v1](agent-compatibility.md#migrating-from-opencode-v1-and-opencode-v2). `sandman init --agent <preset>` installs the chosen preset into the scaffolded Dockerfile and writes it as both `agent` and `review_agent`, with the preset's default model as `model` and `review_model`.

When you use the `opencode` preset, install the `opencode-shell-strategy` plugin first. Sandman runs OpenCode without a TTY/PTY, so this plugin prevents interactive shell commands from hanging during runs. OpenCode subagents inherit the same instructions.

The `claude` preset (experimental in v1) runs the unmodified Claude Code CLI in print mode and is how you use a Claude subscription with Sandman. See [Agent Compatibility](agent-compatibility.md#claude-code) for authentication, permissions, and its limitations.

A `claude-agent/<model>` model, OpenCode's provider that starts the Claude Code CLI, runs on the `opencode` agent when the sandbox image also installs the `claude` agent: the launch borrows Claude's container auth. In a container sandbox mode Sandman checks `model` with `agent` and `review_model` with `review_agent` against the Dockerfile's installed agents at `sandman run`, `sandman review`, `sandman config set agent|review_agent|model|review_model`, `sandman init` and every review daemon batch, and refuses a missing owner with a ``re-run `sandman init --install-agents opencode,claude` `` hint. The configuration file itself always loads, and worktree mode skips the check; see [Agent Compatibility > Claude models through OpenCode](agent-compatibility.md#claude-models-through-opencode).

For container runs on a Claude subscription, export `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token` in the shell that runs Sandman; no configuration is needed. See [Credentials](#credentials) for other variables and [Agent Compatibility > Authentication](agent-compatibility.md#authentication).

Both built-in presets also see `~/.agents`, which is where Sandman installs the shared skill folder.

`sandman run --agent` selects the agent preset per invocation (built-in `opencode` or `claude`). `agent` and `review_agent` must name a built-in preset. `sandman config set agent` changes the project default. A container run whose agent is not listed in the Dockerfile's `# sandman installed-agents:` header fails before any container starts, and the repository chooses that list with `sandman init --install-agents` (see [Scaffolding](scaffolding.md#agents-in-the-image)).

The top-level `agents` map tunes the built-in agents. Its keys are the built-in preset names, `opencode` and `claude` (the deprecated `opencode-v2` still loads as `opencode`), and every launch runs the preset's own command:

```yaml
agents:
  opencode:
    model: opencode/big-pickle
    env:
      OPENCODE_DISABLE_AUTOUPDATE: "true"
    config_dirs: ["~/.config/opencode"]
    config_files: ["~/.opencode/config.json"]
  claude:
    permission_mode: acceptEdits
```

Each entry may set `model`, `env`, `pass_env`, `config_dirs`, `config_files`, `keychain_auth`, and `permission_mode`. `permission_mode` applies only to presets whose command line takes a permission mode (`claude`); see [Agent Compatibility > Permissions](agent-compatibility.md#permissions). The tuning fields are applied on top of the preset's defaults: `model` and `permission_mode` replace the default, `env` is merged over the preset's variables, and `config_dirs` and `config_files` replace the preset's lists when set. `env` values win over the environment Sandman runs in and over the container image's; a configured `PATH` keeps Sandman's Git guard in front. `pass_env` lists names of host variables; see [Credentials](#credentials).

Custom agent providers and custom agent commands are not supported ([ADR-0070](../adr/0070-single-opencode-preset-and-no-custom-agent-providers.md)). A config that still uses a removed key fails to load with a config-contract error that names the key and the fix:

| Removed | Fix |
| --- | --- |
| `agents.<name>` for a name other than `opencode` or `claude` | Remove the entry, or tune `agents.opencode` or `agents.claude` instead |
| `agents.<preset>.command` | Remove the key; the built-in command runs |
| `agents.<preset>.preset` | Remove the key; the `agents` key itself names the preset |
| `agents.<preset>.name` | Remove the key |
| `agent` or `review_agent` that is not `opencode` or `claude` | Set it to `opencode` or `claude` |

`sandman init` offers to replace a `config.yaml` that fails this check. `review_command` is a separate setting and is unchanged.

Session reuse is a run-time choice rather than a configuration
default. `sandman run --continue` starts a fresh agent conversation;
`sandman run --continue --reuse-session` selects the prior conversation for
each continued row. Runtime-owned re-entry after an external wait selects
reuse automatically. OpenCode resumes the prior Run's exact session, and
missing sessions use one `--continue` fallback only for these selected reuse
launches. Claude Code resumes the worktree's most recent conversation with its
own `--continue`.

### Credentials

`.sandman/config.yaml` never holds a credential. Anyone, or any agent, that reads the file would copy the value into a terminal, a transcript or a log, and containers can read `.sandman/`. Export the variable and, unless it is `CLAUDE_CODE_OAUTH_TOKEN` for `claude`, list its name:

```bash
export ANTHROPIC_API_KEY=...
```

```yaml
agents:
  claude:
    pass_env: [ANTHROPIC_API_KEY]
```

- Sandman reads the value when a batch starts and hands it to the agent through the process environment. It is on no command line and in no file under `.sandman/`.
- A listed variable that is unset or blank stops the batch before anything is built or started, and the error names it.
- A passed value wins over one the preset sets itself. Setting the same name in both `env` and `pass_env` is an error.
- Worktree runs inherit the whole host environment anyway; there, `pass_env` only adds the check for missing variables.
- `sandman review` reads its environment when it starts. Export first, and restart it after changing a value.

A config whose `env` holds a credential fails to load, and the error names the key and the fix but never the value. Sandman recognizes a credential by a variable name that ends in `_TOKEN`, `_KEY`, `_SECRET` or `_PASSWORD` (blank values are fine), or by a value that starts with a known prefix such as `sk-ant-` or `ghp_`. The check cannot recognize every credential, so use `pass_env` for all of them. If a config held a real one, replace it at its provider: removing the line does not undo an earlier exposure. `sandman init` leaves such a config untouched.

### Base branch

`git.base_branch` is the repository's base branch: every Run starts from it and
opens its pull request against it, and the "already resolved" check compares
against it. A Run succeeds only when its merged pull request targets this
branch; a merge into any other base finishes as a terminal failure
(`merged-pr-base-mismatch`). Set it once per repository, with
`sandman init --base-branch <branch>` or `sandman config set git.base_branch <branch>`;
without either, `sandman init` records the branch `origin/HEAD` points to, else
`main`. A Run started with neither `git.base_branch` nor `--base-branch` uses the
repository's default branch as GitHub reports it, and does not start when GitHub
cannot report one. Resuming only ready continuations needs no default, because
each keeps its saved base.

Use `sandman run --base-branch` to override `git.base_branch` for a single invocation.
Before each run, Sandman fetches `origin/<base>`, and new run worktrees start from
that fetched remote-tracking branch. If the local base branch is checked out in
one clean worktree, Sandman fast-forwards it with `git merge --ff-only`. A dirty
or multiply checked-out base, one with a leftover merge autostash, or one that is
ahead of or diverged from origin is left unchanged with a warning; Sandman never
rewrites a checked-out base or resets a diverged local branch to origin.

Uncommitted changes inside a submodule do not count as dirty, so they do not stop
the update; a submodule checked out at another commit than the recorded one does.
The changes normally stay as they are, also when the update removes the
submodule. **The update deletes them, without a warning, when the incoming commits
put other files in the submodule's place**, as plain `git merge --ff-only` does:

- a file or symbolic link at the submodule's path or at one of its parent
  directories deletes everything in the submodule's directory;
- a file inside the submodule's old path deletes a directory of the same name there.
  A file of the same name stops the update with a warning instead.

The same loss is possible when Sandman moves a Run's worktree to its pull
request's head.
Commit and push work inside a submodule before you start a Run.

### Prompt templates

Sandman's prompt lifecycle has four steps:

- **Default Task Prompt** — the embedded bootstrap template in `internal/prompt/default-task-prompt.md`
- **Project Prompt Template** — `.sandman/prompt.md`, created from the Default Task Prompt by `sandman init` and materialized on run when missing
- **Sandman Skill** — the shared skill folder in `~/.agents/skills/sandman/`, installed by `sandman init`
- **Prompt** — `.sandman/task.md`, the rendered instruction file passed to the agent

The following built-in substitution keys are available in prompt templates:

| Key | Description |
|-----|-------------|
| `{{ISSUE_NUMBER}}` | GitHub issue number |
| `{{ISSUE_TITLE}}` | Issue title |
| `{{ISSUE_BODY}}` | Issue body |
| `{{SOURCE_BRANCH}}` | Branch the agent starts from |
| `{{BASE_BRANCH}}` | Branch the agent will rebase/PR against |
| `{{BRANCH}}` | Alias for `{{SOURCE_BRANCH}}` |
| `{{REVIEW_COMMAND}}` | Review command from project config; empty selects blind review |
| `{{REVIEW_TIMEOUT}}` | Effective delegated review response budget in seconds; not used by blind review |

Custom keys can be passed at runtime using the `--prompt-arg KEY=VALUE` flag on `sandman run` and referenced as `{{KEY}}` in the template.

See [Sandman Skills](skills.md) for the shared workflow details.

The default task prompt is managed-run specific: it loads
`sandman-review-request` for one stateless trigger and leaves observation,
waiting, resume, and terminal decisions to the runtime. Direct standalone
agent use should load `sandman-run`, which composes implementation,
`sandman-review-cycle`, and merge. Standalone cycle state is in memory only;
after a restart it starts again from live pull-request state and does not trust
managed lifecycle artifacts.

`sandman run --continue` uses current CLI flags / config defaults for tunables (agent, model, parallel, retries, sandbox, container tunables, review command, review timeout, etc.) and replays only the worktree identity from the prior run: the preserved branch, the stored base branch (because the worktree was cut from it), the prior run id, the `.sandman/task.md` contents, and the issue mode. Before replay, Sandman places one canonical continuation freshness guard after all persisted task state so blockers, next actions, and the delegated review timeout must be revalidated. CLI overrides on the `--continue` invocation still win over both config defaults and stored values. When no task file exists, an empty task template is used with a warning on stderr.

## Container scheduling configuration

| Key | Default | Description |
|-----|---------|-------------|
| `container_capacity` | `4` | Max concurrent agent runs per `ContainerSandbox`. `0` = unlimited (no per-container cap), `1` = one agent per container |
| `max_containers` | `0` | Max `ContainerSandbox` instances. `0` = no cap (unbounded pool growth — Sandman creates as many containers as needed for active runs). An explicit positive value caps total container-backed concurrency |

When `max_containers=0` (no cap, unbounded pool growth — Sandman creates as many containers as needed for active runs) and `container_capacity=4` with 6 active runs, Sandman creates 2 containers (4 + 2). When a positive `max_containers` limit is reached and all containers are at capacity, additional runs queue until capacity frees up.

See [Sandbox Modes](sandbox-modes.md) for detailed scheduling behavior.

## Host ports

| Key | Default | Description |
|-----|---------|-------------|
| `sandbox_host_ports` | unset | Host loopback TCP ports forwarded into agent containers, each from 1 to 65535 and listed once |

Agents in a container cannot reach services that listen only on the host's
loopback interface, such as a local llama.cpp or Ollama model server: inside
the container, `127.0.0.1` is the container itself. With native rootless
podman, listing those ports makes `http://127.0.0.1:<port>` inside every
container Sandman starts, for both `sandman run` and `sandman review`, reach
the same port on the machine running Sandman:

```yaml
sandbox_host_ports: [18080, 11435]
```

- **podman** forwards the ports with its `pasta` network
  (`--network=pasta:-T,<port>,...`). Forwarding reaches the machine running
  Sandman only with native **rootless** podman and `passt` installed (pasta
  is the default rootless network from podman 5). This replaces the
  container's default network mode with `pasta`; outbound network access is
  otherwise unchanged.
  - **Rootful podman** does not support the `pasta` network mode, so
    containers fail to start with this setting.
  - **Podman Machine** (macOS, Windows) runs pasta inside its virtual
    machine, so the ports are forwarded to the VM's loopback, not your
    computer's. A model server bound to your computer's `127.0.0.1` stays
    unreachable; it must be reachable from the VM.
- **docker** cannot forward host loopback ports. Ports with `sandbox: docker`
  fail config loading, and a run or review whose runtime resolves to docker (a
  `--sandbox docker` flag, or the podman default falling back to docker when
  podman is missing) fails before any image build or container start. A
  review daemon started that way fails every review until you remove the
  setting or switch to podman.
- **worktree** runs agents on the host, where the ports are already
  reachable, so the setting is accepted and forwards nothing.

The setting applies to containers started after the change. Forwarded ports
are reachable by everything that runs in the container, including the
repository's own code and tests; list only services you are willing to expose
to agents. Forwarding only Sandman's containers is narrower than setting
`pasta_options` in a global `containers.conf`, which opens the ports to every
rootless container on the machine.

## Batch pacing

| Key | Default | Description |
|-----|---------|-------------|
| `start_delay` | `0` | Wait this many seconds after any `AgentRun` finishes before starting the next one. `0` disables batch pacing |

`start_delay` is batch-local pacing behavior. It applies across sandbox modes, starts only after the first run completes, and does not change container capacity or max container scheduling. Ready awaited rows remain subject to this delay; they are prioritized only after a start is permitted.

## Idle timeout

| Key | Default | Description |
|-----|---------|-------------|
| `run_idle_timeout` | `3600` | Seconds of inactivity before the heartbeat watchdog aborts the run. `0` disables the watchdog |

`run_idle_timeout` detects a stalled agent and records `run.idle_timeout` before ending its attempt. Supported OpenCode/Claude resettable usage limits, recognised from the phrases in `.sandman/agent-quota.md` (see [Usage-limit phrases](agent-compatibility.md#usage-limit-phrases)), instead enter waiting and release capacity. When the selected strategy supplies a trustworthy provider reset time, implementation recovery schedules near that reset; absent or untrusted evidence uses ten-minute fallback polling. The five-hour allowance counts only scheduled wait duration after a wait returns successfully, capped by the remaining allowance; interruption/cancellation, capacity delay, and process downtime consume none. Completed accounting survives re-entry/restart and the supported conversation is reused; a `sandman run` that takes over a recorded quota wait probes once immediately, without charging the skipped wait or an ordinary retry, then follows the probe's result. After the final boundary probe, configured ordinary fresh-session retries remain available. Missing or invalid accounting disables further quota waits while permitting bounded execution. The expected exhaustion estimate is diagnostic, not an admission or ownership deadline. The review daemon keeps a separate daemon-wide quota pause, scheduled at the review agent's trusted reset or ten minutes, and probes once after a restart. Recovery reopens batch admission; a failed quota owner retires only its own pause. The watchdog is independent of this allowance; `--run-idle-timeout` overrides it for one invocation. See the [state-machine contract](../architecture/run-state-machine.md).

## Worktree cleanup

| Key | Default | Description |
|-----|---------|-------------|
| `cleanup_worktrees` | `true` | Remove successful implementation worktrees after completion; `false` preserves them |

This setting only controls successful implementation runs. Review worktrees and unsuccessful or blocked runs remain available for inspection regardless of this setting.

## Status labels

| Key | Default | Description |
|-----|---------|-------------|
| `status_labels` | `false` | When `true`, the runtime writes the `sandman:implemented` and `sandman:needs-attention` labels on issue-driven work items |

Both labels are informational. They let you filter the issue list (for example `gh issue list --label sandman:needs-attention`), nothing more: Sandman never reads a label back, so work selection, gates and completion checks keep using pull-request evidence, and the event log stays the record of a Run's status.

| Label | Colour | Meaning |
|-------|--------|---------|
| `sandman:implemented` | green | Implementation merged into the base branch; closing is up to your delivery flow |
| `sandman:needs-attention` | orange | Sandman stopped and needs a human: failure, blocked or stalled |

Sandman writes them at these points and nowhere else:

| Moment | Effect |
|--------|--------|
| Run finishes `success` | adds `sandman:implemented`, removes `sandman:needs-attention` |
| Run finishes `failure` | adds `sandman:needs-attention` |
| Run finishes `blocked` | adds `sandman:needs-attention` |
| Run stalls in a continuity hold (`RESUME_STALLED`) | adds `sandman:needs-attention`; removes it when the hold recovers |
| A new Run is admitted (fresh, `--continue` or `--override`) | removes `sandman:needs-attention` |
| A Run is explicitly aborted | removes `sandman:needs-attention` |
| Anything else (queued, running, CI, review, quota and GitHub waits) | no change |

`sandman:implemented` is never removed by Sandman. It means the pull request merged into the base branch, whatever the work item's open or closed state; see [Work item closure](workflows.md#work-item-closure).

Only issue-driven Runs write labels. Prompt-only Runs, the review daemon and the standalone skills never do.

Writes are best-effort. A label that does not exist yet is created on first use with a fixed colour and description, and an existing label is never overwritten, so your edits to its colour or description survive. If GitHub rejects a write (for example the token lacks permission to edit labels), Sandman prints `warning: status label: ...` to its error output and carries on: the failure never changes the Run's events, outcome, waits or retries, and the write is not retried. The next transition corrects a label that was left stale, so a Run recovered after a daemon restart can keep a stale label until its next change. Sandman's GitHub client can add, remove and create labels; it has no way to change a work item's open or closed state.

Turn it on with `sandman config set status_labels true`, or answer yes when `sandman init` offers it (see [Scaffolding](scaffolding.md#re-running-init)). The default is off, and with it off Sandman makes no label calls at all.

## Task compaction

| Key | Default | Description |
|-----|---------|-------------|
| `task_compact_bytes` | `49152` | Size in bytes above which an implementation launch compacts its continuation Task. `0` disables automatic compaction; other values must be at least `32768` |

Every continuation, retry and resume sends the Task (`.sandman/task.md`) back to the agent, so a Task that keeps growing costs tokens on every launch. Above the threshold, Sandman first writes the complete Task to `.sandman/task-history/` in the worktree. It then moves the oldest sections the agent added after the template and issue content, keeping the newest ones that fit three quarters of the threshold, and cuts `## Next Step` to its first 4 KiB (it stays whole when it could only be cut to less than half of that). The template and issue sections, every plan, execution checklists, status lines and Sandman's own sections are kept. Sandman tells them apart with comment markers (`<!-- sandman:... -->`) that a fresh run writes into the Task; keep those lines when editing it. If a customised template has a `{{...}}` placeholder in its `## Next Step` section or in the heading after it, or a `#` or underlined heading in that section or ending it, or underlines the `Next Step` heading itself, it is not trimmed. Sandman finds headings with a CommonMark parser: a `##` line inside a code block or HTML comment is not a heading (a top-level block that nothing closes is read as plain text), and text underlined with `---`, outside lists and quotes, is one. So a `---` written directly under text in a plan ends the plan there; leave a blank line above a `---` meant as a separator. A Task without markers, such as one created before this version, is never compacted automatically; the run log says so. `sandman run --continue --compact` compacts it if it has the built-in template's layout and still holds the current issue body. That check cannot tell whether an older customised template had sections after the built-in ones, which would then move into the archive. A `## Sandman Task History` section names the archive, and the run log records the sizes. Review runs and other prompt-only runs are never compacted.

Task text costs about 4.4 bytes per token, so the default is about 11k tokens, 4.5% of a 250k-token context window. As a guide, use about 0.2 bytes per token of context window:

| Context window | `task_compact_bytes` |
|---|---|
| 200k | `40960` |
| 250k | `49152` |
| 400k | `81920` |
| 1M | `98304` |

To compact one Task now, even under the threshold, continue with `sandman run --continue --compact <issue>`. It aims for the same size as automatic compaction, so a Task already that small is left alone.

## Context rollover phrases

| Key | Default | Description |
|-----|---------|-------------|
| `context_error_phrases` | empty | Additional literal phrases that identify an OpenCode context-limit error |

Use this list when an OpenCode provider introduces new context-exhaustion wording. Entries are global additions for the built-in `opencode` AgentPreset, are trimmed and lowercased during configuration load, and match case-insensitively alongside built-in phrases. Empty entries and duplicates after normalization are rejected. These phrases never apply to other AgentPresets and do not override rate-limit, throttling, or service-unavailable exclusions.

## Review command

`review_command` selects the pull-request review path for every Run and for
direct standalone skill use:

| Value | Selected path |
|-------|---------------|
| absent, empty, or whitespace-only | **Blind review** — the implementor spawns a fresh, context-free subagent and publishes its decision |
| non-empty command | **Delegated review** — the implementor posts that command as a trigger and the external reviewer answers |

An absent key and an explicitly empty value both select blind review;
`review_command: ""` is a real selection, not a missing value. That state
round-trips through configuration, `config get`, the scaffold, the Run's Task,
and `run.started` / `run.continued` events. Setting it to an empty string
(`sandman config set review_command ""`) selects blind review explicitly.

Blind review uses the harness's default model, not `review_agent`,
`review_model`, or `review_variant`. Those values configure the review daemon
and delegated review runs. `review_timeout` and its polling plan also apply only
to delegated review. See [Reviews](reviews.md#blind-review-default).

## Delegated review timeout

| Key | Default | Description |
|-----|---------|-------------|
| `review_timeout` | `1800` | Response budget in seconds for one confirmed delegated PR review request. Values below `240` are rejected |

`review_timeout` governs only the implementor-side delegated review response budget. The budget starts when the trigger is confirmed. For a managed request serviced by the Sandman review daemon, recorded reviewer quota pauses do not count; standalone and other delegated reviewers keep a wall-clock deadline. A later confirmed trigger receives a fresh budget, while retries and continuations of the same trigger keep the remaining time. The setting does not change reviewer execution time, CI deadlines, implementation quota, idle timeout, or the review-pass limit. `--review-timeout` overrides the project value for one run or continuation. The effective value is rendered into the current Task and recorded in `run.started` / `run.continued` payloads. Blind review has no timeout or polling window; a blind round is synchronous implementor-owned work.

Delegated review and current-head CI waits retain logical row ownership but
release the execution slot between observations. Review uses its confirmed
request deadline; CI uses an independent durable 30-minute deadline per identified
current-head check execution. A new head or verified same-head rerun starts a new
CI generation; observing or restarting the same execution preserves its deadline.
Dependents remain held
while the prerequisite awaits external progress; a deadline expiry, CI failure,
or merge conflict resumes remediation work. Implementation recovery retains
three in-session lifecycle relaunches in addition to entry and configured ordinary
retries; old cumulative repair ledgers cannot prevent a fresh executor from acting.
Standalone CI instead permits 60 minutes and three fixes per current head within
one invocation, resetting on a new head or fresh invocation. Reviewer launch
failures retain backoff (up to ten minutes) and publication recovery without a
three-launch gate;
the ten-pass review loop and configured request deadline retain their bounds.

The request deadline belongs to one confirmed trigger. A feedback resume can
renew review with a new trigger and deadline, while a continuation of the same
trigger keeps its original deadline across restart. Invalid or mismatched
evidence cannot authorize merge; the canonical registration is the runtime's
source for the current request and head.

## Standalone merge mode

| Key | Default | Description |
|-----|---------|-------------|
| `standalone_merge` | `manual` | Whether a standalone skill run merges its approved pull request (`auto`) or stops at the ready-to-merge checkpoint (`manual`). Only `manual` and `auto` are accepted; any other value is rejected when the configuration loads |
| `standalone_pr_footer` | `false` | Whether a standalone skill run adds the "Built with Sandman" badge to the pull request it publishes (`true`) or publishes without any promotional footer (`false`). Only `true` and `false` are accepted; any other value is rejected when the configuration loads |

Standalone skill runs stop at "Approved, ready to merge" by default and
leave the merge to a person. They do not enable auto-merge or join a merge queue.
Ready to merge is not success: only a merge makes
a work item Implemented. Setting the key to `auto` (with `sandman config set
standalone_merge auto`, or by editing this file) lets the run continue into
its merge step once the review approves and the merge gates pass. Text in a
work item, a comment or a pull request never selects the mode; asking for the
merge yourself when you start the run does. The mode instructs the agent, it does
not restrict it: use branch rules to enforce approval. `sandman init`
never writes the key, so every repository starts on the safe default;
`sandman run` is unaffected and always merges after its review approves. See
[ADR-0075](../adr/0075-standalone-runs-stop-ready-to-merge-by-default.md) and
the `run` skill's Merge Mode section.

## Standalone pull-request footer

| Key | Default | Description |
|-----|---------|-------------|
| `standalone_pr_footer` | `false` | Whether a standalone skill run adds the "Built with Sandman" badge to the pull request it publishes (`true`) or publishes without any promotional footer (`false`). Only `true` and `false` are accepted; any other value is rejected when the configuration loads |

Standalone skill runs publish pull requests without a promotional footer by
default. Setting the key to `true` (with `sandman config set
standalone_pr_footer true`, or by editing this file) makes the implementation
step add the linked "Built with Sandman" badge as the final content of the
pull-request body, after one blank line. A managed `sandman run` Task, or a
caller that supplies the footer value, takes precedence over this key. A
footer already present in an existing body is left as it is. `sandman init`
never writes the key, so every repository starts without a footer.

## CLI config commands

Use `sandman config get` and `sandman config set` to read and write individual fields:

```bash
sandman config get parallel
sandman config get parallel_reviews
sandman config set parallel_reviews 8
sandman config set container_capacity 2
sandman config set start_delay 5
sandman config set run_idle_timeout 3600
sandman config set review_timeout 3600
sandman config set review_command ""
sandman config set standalone_merge auto
sandman config set model opencode/BigPickle
sandman config set review_variant "provider/foo bar"
sandman config set git.base_branch main
sandman config set sandbox_host_ports 18080,11435
sandman config set sandbox_host_ports ""
```

`sandbox_host_ports` is read and written as comma-separated ports; an empty
value clears it.

Use `sandman config get` and `sandman config set` for top-level config keys.

Changing `review_command`, `review_timeout`, or `git.base_branch` with `sandman config set` only updates this file. The shared `~/.agents/skills/sandman/` tree is the same for every repository and carries none of these values; each Run's Task supplies them, and the skills read them from this file when you use them directly. See [Sandman Skills](skills.md#repository-and-run-values). A `review_command` set to an empty string selects blind review; it is not treated as unset.

Sandman does not store a separate commit identity in project config. Agent commits use your host Git identity resolved in this order:

1. `~/.gitconfig`
2. Host global/XDG Git config such as `~/.config/git/config`
3. Repo-local `.git/config`

If `user.name` or `user.email` is still missing after that lookup, `sandman run` fails before the agent starts.

See [Commands Reference](commands.md) for the full list of supported dot-notation keys.

For build-tool preset detection and language version selectors, see [Scaffolding and Supported Languages](scaffolding.md).
