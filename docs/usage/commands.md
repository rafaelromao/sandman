# Commands Reference

## `sandman version`

Print the installed Sandman version. It uses the same version value as
`sandman --version` and prints it as `sandman <version>`.

```bash
sandman version
```

## `sandman init`

Scaffolds `.sandman/` configuration files in the current directory.

`sandman init` also syncs the shared `sandman` skill folder into `~/.agents/skills/sandman/`. The installed tree is repository-independent and holds no review command. Omitting `--review-command` records an empty command, which selects blind review.

```bash
sandman init [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--build-tools` | `""` | Build tools preset (`generic`, `dotnet`, `go`, `node`, `python`, `rust`, `elixir`, `ruby`, `java`) |
| `--tool-version` | `""` | Version selector (`latest`, `lts`, `repo`, or semver shorthand) |
| `--agent` | `""` | Default built-in agent preset for `init` (`opencode` or `claude`); new projects default to `opencode`, existing selections are preserved; also becomes `review_agent`, and the preset's default model becomes `model` and `review_model` |
| `--install-agents` | `""` | Agents the sandbox image installs, repeatable or comma-separated (for example `--install-agents opencode,claude`); must contain `agent` and `review_agent`, or `init` fails before writing any file. Omitted, `init` keeps the agents already in the Dockerfile header and adds the built-in agent CLIs found on the host `PATH`. See [Scaffolding > Agents in the image](scaffolding.md#agents-in-the-image) |
| `--model` | `""` | Default model for the agent |
| `--variant` | `""` | Default provider-specific implementation model variant |
| `--parallel` | `-1` | Default parallel container count (`-1` = use config default 1) |
| `--review-command` | `""` | Review command stored as `review_command` in project config. Empty selects blind review; a non-empty command selects delegated review, and `/sandman review` requires `sandman review` to be running |
| `--base-branch` | `""` | Base branch stored as `git.base_branch` in project config. Omitted, a new config records the repository's default branch (`origin/HEAD`), else `main`, and an existing config keeps its value |
| `--retries` | `-1` | Persist `retries` in scaffolded config. `-1` keeps the built-in default of `3`; `0` disables retries |
| `--parallel-reviews` | `-1` | Persist `parallel_reviews` in scaffolded config (default `1`) |
| `--run-idle-timeout` | `-1` | Persist `run_idle_timeout` (seconds) in scaffolded config. `-1` keeps the built-in default of `3600`; `0` disables the heartbeat watchdog |
| `--review-timeout` | omitted | Persist `review_timeout` (seconds) in scaffolded config. Default `1800`; values below `240` are invalid |
| `--ca-cert` | omitted | Trust a CA certificate in the sandbox image (repeatable): a PEM file path, `auto` to capture a TLS-inspection proxy's root from this host, or `none` to remove trusted certificates. Omitted keeps the certificates already in `.sandman/certs/`. See [Scaffolding > Trusted CA certificates](scaffolding.md#trusted-ca-certificates) |

After every other prompt, `init` asks whether to enable [`status_labels`](configuration.md#status-labels). Answering `y` writes `status_labels: true` and creates the `sandman:implemented` and `sandman:needs-attention` labels in the repository with `gh`; any other answer, or no input (for example when stdin is closed), leaves the setting off and makes no GitHub call. A re-run whose `.sandman/config.yaml` already sets `status_labels`, either way, does not ask again. If creating a label fails, `init` warns and still succeeds: Sandman creates a missing label on first use. There is no flag for this setting; change it later with `sandman config set status_labels true`.

When `--tool-version` is omitted, `init` uses a repository version hint when one exists, otherwise a host toolchain version that qualifies, otherwise the bundled default. Interactive runs let you choose among those. See [Scaffolding > Version selection](scaffolding.md#version-selection).

## `sandman run`

Run an AFK agent for selected GitHub issues.

This CLI command is the managed runtime entrypoint. It owns registration,
waiting, resume, evidence, and terminal decisions; it does not invoke the
standalone `sandman-run` skill. To run the capability-composed workflow
directly in OpenCode or Claude Code, load `sandman-run`. That standalone
entrypoint composes `sandman-implement`, `sandman-review-cycle`, and
`sandman-pr-merge`, with review-cycle state held in memory for the session.

Managed waiting is event-backed and restart-safe: after a restart, the next
`sandman run` (without `--override` or `--run-id`) picks up each recoverable
waiting row under its original RunID and validates the current pull-request
head before resuming. Manual `sandman run --continue` is different: it starts a
new Batch ID and RunID and records the prior RunID as lineage. A verified merge is terminal without another execution slot, and
dependent rows are admitted as soon as it is observed. Use
`sandman clean --stale` only for dead ownership; an explicit abort is final and
does not create a continuation.

```bash
sandman run [issue...] [flags]
```

### Issue selection modes

Issue-driven runs require at least one selection mode. `--prompt` and `--template` can enter prompt-only mode only when no issue selection is provided and the final prompt omits issue placeholders.

| Mode | Example | Description |
|------|---------|-------------|
| Explicit numbers | `sandman run 42 43` | One or more issue numbers |
| Issue range | `sandman run 42:45` | Range expression `start:end` (inclusive). `:45` starts from 1, `42:` is unbounded end |
| `--label` | `sandman run --label ready-for-agent` | All open issues with the given label |
| `--query` | `sandman run --query "label:bug is:open"` | GitHub search query |
| Interactive picker | `sandman run` (in a TTY) | Opens a numbered list of open issues to select from |

Positional arguments (numbers and ranges) can be combined with `--label` and `--query`; Sandman resolves finite issue selections locally and uses search only when it needs to expand open-ended ranges or evaluate a query that cannot be matched locally.

Every mode skips work items that are closed or already Implemented on the Base branch their Run would use. This also applies to children discovered during Specification expansion. The parent stops waiting for a child once it is Implemented on the parent's Base, or closed with a closure that Base trusts: no merged pull request closes it, one that closes it targeted the Base, or the change is Implemented into that Base; any other closure keeps the parent waiting.

Sandman checks the current remote Base for a merged pull request in the same repository with a native closing link or a closing reference in its body. The merge result counts anywhere in that branch's history, even after a revert. Otherwise Sandman checks for the complete equivalent change. If Git or GitHub cannot provide the evidence, the command reports the error.

Skips are reported as `Issue #N is closed, skipping` or `Issue #N is implemented (PR #P merged into B), skipping`. When a change reached another branch, the message names both branches: `Issue #17 is implemented (PR #40 merged into feature/x; change present on main), skipping`.

An explicit selection of only closed or Implemented work items fails with `all explicit issues are closed or implemented`; an unbounded range keeps tolerating it. The picker does not list Implemented issues, and closed results from a `--query` asking for `is:closed` or `state:closed` remain selectable unless the selection expands a Specification into new children, whose closure check then drops every closed work item; any open results are still filtered. Ready continuations are never filtered. Rework on an Implemented work item goes in a new work item. See [Skipping work items that are already done](workflows.md#skipping-work-items-that-are-already-done).

### Execution flags

| Flag | Default | Description |
|------|---------|-------------|
| `--parallel` | config default (1) | Maximum concurrent agent runs; unset → config default (1); `0` → unlimited / no cap |
| `--start-delay` | config `start_delay` (0) | Wait this many seconds after any `AgentRun` finishes before starting the next one; `0` disables pacing |
| `--sandbox` | config default (`podman`) | Sandbox mode: `podman`, `docker`, or `worktree` |
| `--base-branch` | config `git.base_branch`, else the repository's default branch | Base branch to fetch from origin before each `AgentRun` starts |
| `--container-capacity` | config default (4) | Max concurrent agent runs per container; `0` = unlimited, `1` = one agent per container |
| `--max-containers` | config default (0) | Max containers; `0` = no cap (unbounded pool growth) |
| `--retries` | config `retries` (3) | Number of times to retry a failed run; omit to use `retries` from `.sandman/config.yaml` (default 3) |
| `--override` | `false` | Replace worktree and branch for a new attempt while retaining prior AgentRun events (append-only), batch artifacts, and logs; force-checkout worktree to expected branch on mismatch or detached HEAD |
| `--continue` | `false` | Continue the latest AgentRun for selected issues by reusing the preserved worktree (branch, base branch, task file); the continued row gets a new Batch ID and RunID, with the prior RunID recorded as its predecessor; the agent starts a fresh conversation by default |
| `--reuse-session` | `false` | Only with `--continue`: explicitly reuse each continued row's prior conversation. OpenCode selects the exact prior session, falling back once to OpenCode `--continue` if it is unavailable; Claude Code resumes the exact recorded session with `--resume`, starting fresh if it is unavailable |
| `--compact` | `false` | Only with `--continue` for issues: the first launch of each continued issue you selected compacts its Task, even under `task_compact_bytes`, archiving the original under the worktree's `.sandman/task-history/`. It is also the only way to compact a Task created before Sandman marked Tasks. See [Task compaction](configuration.md#task-compaction) |
| `--dangerously-skip-permissions` | `true` for container runs, `false` for worktree runs | Skip permission checks for agent runs |
| `--include-dependencies` | `false` | Auto-expand batch with transitive blockers that are not yet satisfied (open and not Implemented into the Base branch) |
| `--label` | — | Select issues by label |
| `--query` | — | Select issues by GitHub search query |
| `--prompt` | — | Inline prompt template (overrides file-based templates) |
| `--template` | — | Path to prompt template file |
| `--prompt-arg` | — | Custom template substitution (`KEY=VALUE`, repeatable) |
| `--model` | `model` from config | Override the model passed to the agent for built-in presets |
| `--variant` | `variant` from config | Override the implementation model variant using the same flag for every built-in agent; Sandman translates it to the native syntax ([mapping](agent-compatibility.md#model-variants)); `--variant ""` disables the configured variant |
| `--agent` | `agent` from config (`opencode`) | Agent preset for this run (built-in `opencode` or `claude`); on `--continue` uses the current CLI/config value, not the prior run's stored agent |
| `--run-id` | — | Batch-level identifier for prompt-only runs; must start with a letter and contain only alphanumeric characters, hyphens, and underscores; cannot be combined with issue selection |
| `--run-idle-timeout` | config `run_idle_timeout` (`3600`) | Treat an AgentRun as stuck if it produces no output for N seconds; explicit `0` disables the timeout |
| `--review-timeout` | config `review_timeout` (`1800`) | Override the per-confirmed-request delegated review budget in seconds; minimum `240`. Blind review has no timeout |
| `--branch` | `""` | Branch name for prompt-only runs; overrides the default `<slug>-<timestamp>` shape (prompt-only mode only) |
| `--reconcile-stranded` | `true` | Auto-recover stranded worktrees when the main repo is checked out on a `<n>-<slug>` branch |
| `--no-reconcile-stranded` | `false` | Opt out of stranded-worktree auto-recovery (negative form of `--reconcile-stranded`) |

### Flag interactions

- Positional arguments (numbers and ranges) can be combined with `--label` or `--query` — finite selections are resolved locally; open-ended ranges and unsupported queries still use GitHub search
- If `--prompt` or `--template` is used with no issue arguments, `--label`, or `--query`, and the final selected prompt omits `{{ISSUE_NUMBER}}`, `{{ISSUE_TITLE}}`, and `{{ISSUE_BODY}}`, Sandman enters prompt-only mode and skips GitHub issue lookup
- If any issue selection is provided, Sandman stays in issue-driven mode even when `--prompt` or `--template` is set
- `run` preserves worktrees for `failure`/`aborted`/`blocked`/`await` (for inspection and `--continue`); succeeded runs are auto-cleaned (the worktree checkout and registration are removed) so `sandman clean` is only needed for remaining cases
- `--parallel` limits total concurrent `AgentRun`s across all sandboxes
- `--start-delay` is batch-local pacing; it waits after any `AgentRun` finishes before the next start, and `0` disables the delay
- `--base-branch` controls which branch Sandman fetches from origin before each `AgentRun` starts and which branch new worktrees are cut from
- `--container-capacity` limits concurrent `AgentRun`s per `ContainerSandbox`
- `--container-capacity` accepts `0` as unlimited mode (no per-container cap)
- `--max-containers` caps the number of `ContainerSandbox` instances; `0` means no cap (unbounded pool growth)
- `--model` only applies to built-in presets; if omitted, Sandman uses `model` from config when the agent shares the default `agent`'s preset, then the agent provider's configured model, then the preset's default model (`opencode/big-pickle`, `sonnet`)
- `--variant` is trimmed and treated as opaque provider-specific text; when omitted, Sandman uses `variant` from config. On `--continue`, current CLI/config values replace the prior event value. Non-empty values are safely passed as one argument to the built-in command (`#variant` on the model for OpenCode, `--effort` for Claude Code).
- `--agent` selects the agent preset for this run (built-in `opencode` or `claude`); if omitted, Sandman uses `agent` from config. In container mode the Dockerfile's `installed-agents` header must list the agent's preset, and the owner of a `--model` provider (`claude` for `claude-agent/<model>`); `sandman run` refuses a missing one before any GitHub lookup or worktree work and names `sandman init --install-agents`
- `--continue` cannot be combined with `--override`
- `--reuse-session` requires `--continue`; it applies independently to each continued row and never to promoted or fresh rows
- `--compact` requires `--continue` and is refused with `--run-id`. It applies only to continued issues you selected (by number, label, query or picker), never promoted, fresh, dependency-added or automatically resumed rows, and prints one line per selected row. The row's first launch compacts the Task after the batch has admitted it and records the result in the run log; a start refused earlier changes no Task, and retries and later re-entries follow `task_compact_bytes`
- Runtime-owned re-entry after an external pull-request wait reuses the prior conversation automatically (the exact OpenCode session, or Claude Code's `--continue`); ordinary retries and context-rollover retries remain fresh
- `--review-timeout` uses explicit override > repository `review_timeout` > built-in default `1800`. Each confirmed review trigger receives a full budget; retries and continuations of the same trigger keep its remaining time. Recorded reviewer quota pauses do not count for managed Sandman-daemon requests. Blind review has no delegated deadline.
- When `--max-containers` and `--container-capacity` together constrain concurrency below `--parallel`, the tighter limit wins
- `--reconcile-stranded` auto-recovers stranded worktrees when the main repo is checked out on a `<n>-<slug>` branch; `--no-reconcile-stranded` opts out of this auto-recovery

## `sandman status`

Show currently active (in-progress) agent runs.

```bash
sandman status
```

Reads `.sandman/events.jsonl` and displays runs that have started but not yet finished, with elapsed time.

## `sandman history`

Show all completed agent runs from the event log.

```bash
sandman history
```

Displays each completed run with status, duration, and branch name.

## `sandman run --continue`

Continue the last agent run for one or more issues. Reads the task file (`.sandman/task.md`) from each issue's worktree, preserves its contents, and places one canonical freshness guard after all persisted state so blockers and next actions must be revalidated against live state.

```bash
sandman run --continue <issue-number>...
```

Reuses the prior run's worktree identity: the existing branch, the stored base branch (the worktree was cut from it), the `.sandman/task.md` contents, and the issue mode. The continued run gets a new Batch ID and RunID and records the prior RunID as its predecessor, so its active duration starts fresh. Only the automatic re-entry of a recoverable waiting row keeps the original RunID. Tunables (agent, model, parallel, retries, sandbox, container tunables, review command, review timeout) come from current CLI flags / config defaults, not from the stored payload. CLI overrides on the `--continue` invocation still win over both config defaults and stored values. The agent starts a fresh conversation unless `--reuse-session` is also supplied. When no task file exists, an empty task template is used as the resume prompt (with a warning on stderr).

| Flag | Default | Description |
|------|---------|-------------|
| `--model` | `model` from config | Override the model for the continued run |
| `--variant` | `variant` from config | Override the implementation model variant for the continued run; current CLI/config values take precedence over the prior run |
| `--agent` | `agent` from config (`opencode`) | Override the agent preset for the continued run; current CLI/config value wins over the prior run's stored agent (built-in `opencode` or `claude`) |
| `--run-id` | — | Continue the most recent prompt-only run by its batch-level identifier; must start with a letter and contain only alphanumeric characters, hyphens, and underscores; cannot be combined with issue numbers. Reads the prior task file from the existing worktree and reuses the same branch for the continued run. When the most recent Issue-0 event is a review run (not a prompt-only run), `sandman run --continue` skips it and selects the prior prompt-only run instead — or errors if none exists. |
| `--dangerously-skip-permissions` | `true` for container runs, `false` for worktree runs | Skip permission checks for the continued run |
| `--run-idle-timeout` | config `run_idle_timeout` (`3600`) | Treat an AgentRun as stuck if it produces no output for N seconds; explicit `0` disables the timeout |
| `--review-timeout` | config `review_timeout` (`1800`) | Override the per-confirmed-request delegated review budget in seconds; minimum `240`. Blind review has no timeout |

## `sandman clean`

Clean up sandbox resources, stale worktrees, and Sandman-owned temp files.

```bash
sandman clean [flags]
```

`sandman clean` always requires an explicit mode flag. Running bare `sandman clean` (no mode) is a hard error: the command prints `clean requires an explicit mode flag: --all, --archived, --stale, or --orphaned` and exits non-zero.

In addition to cleaning batch entries and worktrees, every mode also runs the shared sweep, which removes:

- **Temp directories** under the system temp directory (e.g., `/tmp/`) that were created by Sandman and are no longer in use (e.g., `sandman-smoke-prewarm-*` directories left behind if smoke tests crash or are interrupted)
- **Container images** tagged with the `sandman-smoke-*` prefix when a container runtime (`podman` or `docker`) is available

The temp-dir and `sandman-smoke-*` image sweep runs in every mode — `--all`, `--archived`, `--stale`, and `--orphaned`. Only Sandman-owned paths are removed. The clean command never touches unrelated temp content.

| Flag | Description |
|------|-------------|
| `--all` | Run the full cleanup sequence: recover stale runs, remove unused config snapshots, remove orphaned test batches, remove archived batches, reclaim completed active batches (daemon gone, all runs terminal or all rows archived), remove terminal Runs' claim files, then sweep Sandman-owned temp dirs and `sandman-smoke-*` images. Live or in-flight active batches are preserved. |
| `--archived` | Remove archived batches |
| `--dry-run` | Print intended deletions without performing them. `--all` still recovers stale runs and removes unused config snapshots |
| `--stale` | Recover stale runs in dead batches by emitting `run.aborted` events, then remove unused config snapshots and the `.sandman/state/run-claims/<RunID>.lock` files of event-terminal Runs |
| `--orphaned` | Remove orphaned test batch directories (no matching run.started event and no live daemon socket) |

A container batch copies agent config, Git and GitHub credentials, and for SSH remotes `~/.ssh`, into a `config/` folder under `.sandman/batches/`, and removes it at the end. `--stale` and `--all` remove the copies that a crash left behind, and so do `sandman run` and the review daemon when they start. A copy that may still be in use, or that cannot be deleted, stays and is named in a warning on stderr. If no Sandman process uses it, delete that folder yourself. See [Config snapshot sweep](../architecture/disk-layout.md#config-snapshot-sweep).

Claim-file cleanup keeps the claims of unfinished Runs, of Runs with no events, and of any claim still held by a live process; `--dry-run` never removes them.

`--all` is mutually exclusive with `--archived`, `--stale`, and `--orphaned` (it is the umbrella flag, not a combiner). `--stale` is mutually exclusive with `--archived`, `--dry-run`, and `--orphaned`. `--orphaned` is mutually exclusive with `--archived`, `--stale`, and `--all`. `--archived` and `--dry-run` can be combined.

## `sandman archive`

Archive completed run directories. Every subcommand is per-row aware. `archive run` and `archive batch` are distinct subcommands with different contracts.

```bash
sandman archive run <runId>
sandman archive batch <batchId>
sandman archive older-than <days>
sandman archive stale
```

| Subcommand | Description |
|------------|-------------|
| `run <runId>` | Move `runs/<runId>/` from `.sandman/batches/<batchId>/` to `.sandman/archive/<batchId>/runs/<runId>/`. The AgentRun's event projection must be terminal; sibling rows and the batch daemon stay untouched. Persists an `archivePath` recovery record for crash recovery. The HTTP `POST /api/runs/archive` endpoint shares this per-row contract. |
| `batch <batchId>` | Move the whole batch directory from `.sandman/batches/<batchId>/` to `.sandman/archive/<batchId>/`. The batch daemon must be gone and every AgentRun in the batch must be event-terminal; otherwise the command refuses. Flips the batch-level `status` to `archived`. CLI-only — not exposed via HTTP. |
| `older-than <days>` | Walk every `run.json` across all batches and archive each terminal row older than the cutoff. Already-archived rows are skipped. Sibling rows and live batch daemons stay untouched. Selection is per row, by the manifest creation time (or manifest mtime); the batch root never moves. `<days>` must be a non-negative integer; `0` archives every terminal row in batches whose daemon is gone. |
| `stale` | Chain the same status-fix logic as `clean --stale` (emit `run.aborted` for unterminated runs in dead batches), then walk every `run.json` and archive each terminal row. Live batches are skipped entirely.

See the [Archive section in `monitoring.md`](monitoring.md#archive) for detailed semantics including the per-row `Runs[]` record and the whole-batch archive invariant.

## `sandman attach`

Attach to a running sandman daemon and stream its output.

```bash
sandman attach
```

If no daemon is running (no socket under `.sandman/batches/` exists), prints a clear error. Otherwise connects to the daemon's control socket and reads raw bytes to stdout until the socket closes (EOF).

Useful for monitoring a long-running batch from a separate terminal.

## `sandman portal`

Serve a local browser portal for the current repository's Sandman instances.

```bash
sandman portal [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `5000` | Port to bind on the chosen host |
| `--host` | `127.0.0.1` (or `SANDMAN_PORTAL_HOST` if set) | Host/interface to bind on. Use `0.0.0.0` to expose on all interfaces. |

The portal is repo-scoped: it scans the current repository's `.sandman/batches/` tree on each poll and shows every live Sandman instance it finds there, plus run status and logs from the event and log files.

By default the server binds to `127.0.0.1` so it is not reachable from other machines. Pass `--host` (or set `SANDMAN_PORTAL_HOST`) to bind on a different interface, for example `0.0.0.0` to expose the portal on all interfaces. The portal answers only requests whose `Host` header is a loopback name, the `--host` value or, under a wildcard bind, an IP address; see [Portal](portal.md#expose-the-portal-on-another-interface).

Use it when you want a browser view of multiple runs in the same repo.

## `sandman review`

Run the Sandman pull-request review daemon.

```bash
sandman review
```

The daemon polls open PRs every 30s for `/sandman` commands and launches review agents. It does not accept positional arguments. The default blind path posts no trigger. To have the daemon review implementation runs, configure delegated review with a `review_command` such as `/sandman review`. See [Review daemon](reviews.md) for setup and architectural escalation.

The daemon's review path is **daemon-as-poster**: the reviewer agent writes its body to the review worktree's `decision.md`, and the daemon reads the file, runs it through the `RedactBody` redactor (`(?i)/sandman` → `sandman`) to strip every leading-slash `sandman` substring, and posts the redacted body via `gh pr comment`. The redactor is the load-bearing safety net for the no-self-loop invariant — it runs out-of-band of the LLM, so the bot's body can never contain the trigger substring regardless of what the prompt rule says. The `LooksLikeBotReviewBody` structural sniff is defence-in-depth: a body that structurally looks like a previous bot review is dropped before `ParseTrigger` runs.

| Flag | Default | Description |
|------|---------|-------------|
| `--parallel` | `0` | Override parallel_reviews for this run; `0` uses the configured value |
| `--container-capacity` | `0` | Maximum concurrent agent runs per container; `0` means unlimited |
| `--max-containers` | `0` | Maximum number of containers to run at once; `0` means no cap (unbounded pool) |
| `--agent` | `""` | Override `review_agent` for this run; selecting a different preset requires `--model`. In container mode the agent must be installed in the image, or the daemon refuses to start and names `sandman init --install-agents` |
| `--model` | `""` | Override `review_model` for this run; a `claude-agent/<model>` needs the `claude` agent installed in the image (container mode) |
| `--variant` | `""` | Override `review_variant` for this run; trimmed and forwarded as one argument only when non-empty |
| `--sandbox` | `""` (config default: `podman`) | Sandbox mode for the review run |

## `sandman config`

Manage Sandman configuration via dot-notation keys.

```bash
sandman config get <key>
sandman config set <key> <value>
```

### Supported keys

| Key | Type | Example |
|-----|------|---------|
| `agent` | string | `opencode` |
| `model` | string | `opencode/big-pickle` |
| `variant` | string | `""` |
| `review_agent` | string | `opencode` |
| `review_model` | string | `opencode/big-pickle` |
| `review_variant` | string | `""` |
| `build_tools` | string | `node` |
| `parallel` | int | `1` |
| `parallel_reviews` | int | `1` |
| `start_delay` | int | `0` |
| `run_idle_timeout` | int | `3600` |
| `review_timeout` | int | `1800` |
| `retries` | int | `3` |
| `review_command` | string | `""` (blind review) or `/sandman review` (delegated) |
| `container_capacity` | int | `4` |
| `max_containers` | int | `0` |
| `worktree_dir` | string | `.sandman/worktrees` |
| `sandbox` | string | `podman` |
| `sandbox_host_ports` | comma-separated ints | `18080,11435` (unset by default; podman only) |
| `cleanup_worktrees` | bool | `true` |
| `status_labels` | bool | `false` (opt-in `sandman:implemented` and `sandman:needs-attention` labels on issue-driven work items; see [Configuration > Status labels](configuration.md#status-labels)) |
| `standalone_merge` | string | `manual` (a standalone skill run stops at "Approved, ready to merge"; `auto` lets it merge after approval; see [Configuration > Standalone merge mode](configuration.md#standalone-merge-mode)) |
| `standalone_pr_footer` | bool | `false` (a standalone skill run adds the "Built with Sandman" badge to its pull request only when `true`; see [Configuration > Standalone pull-request footer](configuration.md#standalone-pull-request-footer)) |
| `git.base_branch` | string | unset (`sandman init` records the repository's default branch; a Run with none uses the default branch GitHub reports) |

`review_command` may be an empty string. An absent, empty, or whitespace-only
value selects blind review; a non-empty value selects delegated review. Setting
it explicitly to `""` is a real selection, not a request to restore the default.

`standalone_merge` accepts only `manual` (the default when the key is absent)
and `auto`; `sandman config set standalone_merge <other>` is rejected and
leaves the file unchanged.

`sandman config set agent|review_agent|model|review_model` refuses, in container sandbox mode, an agent that the Dockerfile's `installed-agents` header does not list and a `claude-agent/<model>` whose owner (`claude`) is not listed, leaving the file unchanged and naming `sandman init --install-agents`; other keys, such as `sandbox`, are never blocked by it.

`sandman config set` only updates the project configuration. The shared `sandman` skill tree under `~/.agents/skills/sandman/` is the same for every repository and is not re-synced when `review_command`, `review_timeout`, or `git.base_branch` changes.

Agent commits use your host Git identity, not Sandman config keys. Sandman resolves `user.name` and `user.email` from `~/.gitconfig`, then host global/XDG config, then repo-local `.git/config`.

## `sandman stranded`

Detect sandman-managed worktrees whose HEAD points to a different branch than their directory name expects.

```bash
sandman stranded [--json]
```

A *stranded worktree* is a sandman-managed worktree whose HEAD points to a different branch than its directory name expects. This can happen when a previous run was interrupted after creating the worktree but before checking out the correct branch.

`sandman stranded` works from the main repo root or from inside any sandman worktree. It reads the configured `worktree_dir` from `.sandman/config.yaml` and resolves the path to match `git worktree list` output correctly, including absolute, tilde-prefixed, and relative `worktree_dir` values.

The command parses `git worktree list --porcelain`, reads the configured `worktree_dir` from `.sandman/config.yaml` (defaults to `.sandman/worktrees`), matches worktrees under that directory whose directory name follows the `<n>-<slug>` pattern (the runtime's issue-driven default; see ADR-0040), and compares the actual branch against the expected branch derived from the directory name. For each mismatch it prints a one-line remediation command:

```
Worktree /path/.sandman/worktrees/724-foo is on refs/heads/main, expected refs/heads/724-foo. Run: git -C /path/.sandman/worktrees/724-foo checkout -f 724-foo
```

`sandman stranded` is non-destructive: it never checks out branches or removes worktrees automatically. It exits 0 on success, including when no stranded worktrees are found.

For machine-readable output, pass `--json` to print the structured result list instead of the human-readable remediation lines:

```bash
sandman stranded --json
```

`--reconcile-stranded` (enabled by default) auto-recovers stranded worktrees when the main repo is checked out on a `<n>-<slug>` branch; `--no-reconcile-stranded` opts out.

For details on false positives with prompt-only branches and the `git checkout -f` warning, see [Troubleshooting > Stranded worktrees](#troubleshooting-stranded-worktrees).

## Troubleshooting

### Stranded worktrees

For the full `sandman stranded` command reference, see [`sandman stranded`](#sandman-stranded) above.

### E2E test side effects

Interrupted or failed e2e runs leave behind worktrees, orphaned batch directories, and temp directories that can accumulate and cause subsequent runs to fail (especially in quota-constrained CI and worktree-based sandboxes).

For a full description of what accumulates and how to clean it up, see [Testing > Side effects and cleanup](../development/testing.md#side-effects-and-cleanup).
