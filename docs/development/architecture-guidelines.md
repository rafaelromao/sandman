# Architecture Guidelines for Contributors

This page is for contributors modifying Sandman itself. For using Sandman, see [Get Started](../get-started/README.md) and [Using Sandman](../usage/README.md).

Use these rules when changing Sandman's implementation. They describe the current architecture; they are not a decision-history index.

## Preserve event-sourced state

Run status is derived from the append-only event log. Do not add mutable status fields as shortcuts when status should be projected from events.

The [AgentRun state machine](../architecture/run-state-machine.md) defines
lifecycle and admission rules, including
[budgets and reset boundaries](https://github.com/rafaelromao/sandman/blob/main/docs/architecture/run-state-machine.md#budgets-and-reset-boundaries).
Consult the [AFK exit baseline](afk-exit-regression-baseline.md) before adding
exit conditions and [ADR-0064](../adr/0064-bound-runtime-ci-recovery.md) when
changing how Sandman authorizes CI reruns.

Keep lease and schedule data separate from Run status. Follow the
[cancellation and restart rules](https://github.com/rafaelromao/sandman/blob/main/docs/architecture/run-state-machine.md#cancellation-and-restart)
for RunID claims. Revalidate the locked inode against the path and unlink a
claim file only while holding the claim for an event-terminal Run.

Load quota phrases from `.sandman/agent-quota.md` at each launch and pass them
to the agent strategy. Never add phrase literals or package-level phrase state.

Tests must cover composed quota → recovery → CI/review and wait → restart/abort
paths, including reset/fallback schedules, completed and interrupted waits,
missing/stale checkpoints, reviewer cadence/scope, and concurrent launch-boundary
admission revalidation.

Name an event type through its `events.Type*` constant.
`TestEventTypes_NoLiteralsOutsideThisPackage` fails on an event type literal in
non-test Go code outside `internal/events`. Tests keep literals, because they pin
the exact strings. In new code, read a payload value through the accessors in
`internal/events/payload.go`; each one documents which values it accepts.
`internal/events/testdata/event_types.golden.jsonl` holds one serialized line per
type and must stay byte-identical unless the event schema is meant to change; a
new type adds a line.

Declare a gate or reason in `internal/batch/vocabulary.go` and name it through its
constant. Both are typed inside the package and plain strings in a payload or
evidence map: write `string(...)` where a value enters one. Read it back with
`evidenceGate` or `evidenceReason`, or convert the string from another key, such
as `external_gate`, with `gate(...)` or `reason(...)`. A typed value in a
`map[string]any` encodes to the same JSON, but `.(string)` and a comparison with a
string no longer see it.

The `TestCentralizedVocabulary` tests fail on such a value, in tests too, and on a
literal in non-test `internal/batch` code. They do not follow a string variable: a
word with a second meaning, such as `pending`, or a name that the vocabulary does
not declare can still reach a payload through one. Never change the text of an
existing name, because recorded Runs hold it. The name of a reason ends in
`Reason`, so that the continuity contract finds it and asks for its
classification.

When changing lifecycle behavior:

1. Identify the event types involved.
2. Trace the fold/projection path that produces current state.
3. Add tests against the projected behavior.
4. Keep reads out of the attempt decision. `gatherLifecycleForAttempt`
   (`internal/batch/orchestrator_lifecycle.go`) performs all of one attempt
   observation's I/O (every GitHub, Git, event-log and clock read, and every
   write) and returns a `lifecycleAttemptSnapshot`. `decideLifecycleForAttempt` is a pure
   function of that snapshot: it takes no context or client and must not
   modify the maps it was given. Add a new read to gathering, record its
   result in the snapshot, and test the decision with hand-built snapshots.

## Preserve dependency-injection seams

Command code should stay testable through explicit dependencies. `RunBatch` owns batch-wide scheduling; the per-row `rowDriver` owns lifecycle waits, observation acceptance, quota admission, execution re-entry, and the abort fence. Its `RunExecutor` seam receives an immutable `RunSpec` and an advancing `ContinuationCursor`, so a Run's identity and branch do not change during re-entry. Shared batch state remains behind the narrow `runCoordination` interface implemented by the per-batch coordinator. Prefer changing existing seams over introducing hidden globals or constructing deep concrete dependencies inline.

When writing tests, fake the documented boundary rather than mocking deep implementation details.

Use `cmd.Dependencies` (`internal/cmd/root.go`) for top-level command injection.
The per-run executor holds `runDeps` (`internal/batch/row_spec.go`): `github`
(the `githubRoles`), `renderer`, `eventLog`, `runnableFactory`, `sandboxFactory`,
`layout`, `heartbeatTickInterval`, `closingGuardTickInterval`, `errorLog`,
`runSessionOpts`, `verifyPath`, `quotaProgress`, `quotaLimit`, `githubStatus`,
and `reviewAuthors`. Four of them are not injected: `layout` is computed,
`RunBatch` connects `quotaProgress` and `quotaLimit` to its quota gate, and the
executor creates `reviewAuthors`. Test the orchestrator through
`OrchestratorOpt` options on `NewOrchestrator`, or on `newTestOrchestrator`
inside the package: `WithRunnableFactory`, `WithSandboxFactory`,
`WithContainerRuntimeFactory`, `WithErrorLog`, `WithRunSessionOpts`,
`WithContextRolloverLiteralAdditions`, `WithHeartbeatTickInterval`,
`WithClosingGuardTickInterval`, and `WithVerifyPath`. Production also uses `WithBadgeHooker` and `WithGitHubStatus`;
the latter injects the githubstatus.com checker into `runDeps.githubStatus`
(nil = attempt). `WithRunSessionOpts` replaces all session options, with the
defaults that `NewOrchestrator` sets. An in-package test that needs those
defaults sets the one field in `runSessionOpts` instead.
`batch.Request` carries the public batch inputs, not factories. Fake the
row-driver, executor, and gate interfaces or the documented factory interfaces.
`RunnableFactory` supplies the per-Run `Runnable`; `SandboxFactory` supplies
the per-Run `Sandbox`. New implementations plug in by satisfying those
interfaces without changing the orchestrator.

Do not add a package variable that tests replace. Add a field to the value that
uses it (`runDeps`, `runSessionOptions`, `Orchestrator`, or `ContainerSandbox`
in `internal/sandbox`) and let the zero value mean the production default,
resolved where the field is used, because tests and production also build these
values without a constructor. `hook_guard_test.go` enforces this for
`internal/batch` and `internal/sandbox`: it reports a package variable that has
a function type or that is written after its declaration. A registration in an
`init` function is allowed. In-package tests build an `Orchestrator` with
`newTestOrchestrator`, which leaves out the check for leftover branches; tests
of that check use `NewOrchestrator`.

`githubRoles` (`internal/batch/github_roles.go`) holds the core `github.Client`
and one role per optional GitHub capability. Constructors resolve the roles
once; `RepositoryDefaultBranch` takes a client, so it resolves them for its
argument. No other non-test code in `internal/batch` may type-assert a
GitHub client, and `github_role_guard_test.go` enforces that. To use a new
capability, add a role with its no-op, and pin what each caller does without it
in `github_capability_test.go`. Fake GitHub with `githubtest.Client`
(`internal/github/githubtest`). For each optional capability the test needs,
embed its adapter, or write the method on a type that embeds the client when the
answer depends on that type's state.

The Portal's seams are fields of `portalServer` (`internal/portal/portal_server.go`):
abort, archive, liveness, peer process, stale recovery and the log stream
keepalive interval. `newPortalServer` sets the real ones; a test changes the
fields of the server it built, before it starts it.

## Keep agent-specific behaviour behind the agent strategy

Sandman supports more than one agent CLI. Everything that differs between agents at run time (command flags, launch environment, session reuse, output parsing, context-limit and usage-limit handling) is a method on the agent strategy that `strategyFor(preset)` selects once per launch in `internal/batch/agent_strategy.go`. Per-agent data that other packages need lives in registries keyed by preset: `config.BuiltInAgentPresets` (command template, env, mounts, default model, and the model providers that preset owns) and the scaffold's installer table (Dockerfile install). A provider whose models run a preset's own CLI, such as OpenCode's `claude-agent` (it starts Claude Code), is listed in that preset's `OwnedModelProviders`. Another agent may use it only when the owner is an installed agent (`config.ValidateInstalled`, fed by `scaffold.InstalledAgentsFor`), and such a launch borrows the owner's container auth through `config.Agent.Borrows`, which `buildStartOptions` and `credentialFiles` turn into start options; see ADR-0071.

- Never branch on an agent or preset name at a call site; add or change a strategy method, or a registry field, instead. `TestAgentSelection_NoAgentNameComparisonsOutsideStrategy` enforces this.
- Adding an agent means a preset entry, an installer entry, and one strategy type.
- A strategy owns the structural gate of its usage-limit response (which record or line may carry it) and its reset evidence; the phrases are the launch's `agentquota.Vocabulary`, loaded from `.sandman/agent-quota.md`. Every shipped phrase must trigger every built-in preset.
- `opencode` is the only OpenCode preset and targets OpenCode v2; OpenCode v1 is unsupported and no non-test code branches on it. The only v1 knowledge kept is migration data: the retired `opencode-session/v1` protocol (never resumed) and the container-preflight rejection of `opencode-ai` installs. The deprecated `opencode-v2` name is resolved once at the config boundary by `config.CanonicalAgentName`, never in strategies ([ADR-0070](../adr/0070-single-opencode-preset-and-no-custom-agent-providers.md)). Never choose the protocol from a host probe during launch.
- Behaviour an agent does not support is documented as a limitation in `docs/usage/agent-compatibility.md`, not emulated with a special case.
- Built-in commands read prompts on stdin, never as an argument ([ADR-0065](../adr/0065-deliver-prompts-on-stdin-and-bound-review-relaunch-loops.md)). A config cannot set an agent command, so changing a preset command needs no migration entry; `strategyFor(preset)` takes only a preset, and a preset without a strategy fails its launch with no fallback (custom providers and commands were removed, [ADR-0070](../adr/0070-single-opencode-preset-and-no-custom-agent-providers.md)). Tests that launch a fake agent command register an inert test-only strategy at the registry seam (`fakeAgentStrategy` in `internal/batch`), never a production fallback. OpenCode folds the variant into the model selector and records its own session kind.
- The OpenCode strategy detects repeated context-limit failure and stops only the active attempt, preserving the worktree and Task. Record `context-exhausted` on the ordinary retry path and start a clean session from the preserved Task. Do not add a nested retry loop or mutable run-state shortcut. The `claude` preset relies on Claude Code's automatic compaction; failed compaction follows the ordinary retry path.

## Sandbox and shared worktrees

`Sandbox` (`internal/sandbox/sandbox.go`) is the nine-method isolation interface
implemented by `WorktreeSandbox` and `ContainerSandbox`. `Start(opts SandboxStart) error`
is the only configuration entry point. `SandboxStart` carries `Override`,
`Continue`, `StrandedReconcile`, and `Identity` (`SandboxIdentity{Name, Email}`);
production builds it per row through `runSession.startOptsFor(branch)`.
`RestoreHostPaths()` is a separate post-start protocol.

Containers share the parent `.git` metadata but may not resolve sibling
worktree paths. A repository-wide `git worktree prune` can erase live
registrations, including from review and test sandboxes. Remove only your
operation's exact temporary worktree or use Sandman's path-scoped recovery.
The sandbox puts the Git guard first on `PATH`; never bypass it with an
absolute Git executable. It sets `gc.worktreePruneExpire=never` on every command
because `git gc`, including automatic GC, can prune outside `PATH`. Each guard
removes its own directory from `PATH` before invoking Git, so guards nest.

`ContainerRuntime.Start` mounts the repository read-write at `/workspace`, then
mounts `.git/hooks` and `.sandman` read-only over it and the worktree directory
(`StartOptions.WorktreeDir`) writable over `.sandman`. Container agents can
still write `.git/config` and each worktree's `config.worktree`, so every Git
command Sandman runs on the host is built by `internal/hostgit`. It disables
hook files, fsmonitor and each hook defined in configuration (by name, listed by
Git just before the command), and sets `gc.worktreePruneExpire=never`. Those
names come from the repository and worktree the command runs in, as they are
when it starts. So the command must start no Git process in a submodule or
another worktree, or after it has switched branches or written files. The
`forms` table in `hostgit` lists every command Sandman runs, with the options
that ensure this (such as `--no-checkout` for `worktree add` and `--no-stat` for
`merge`), and any other command fails to start. So does `merge` in a worktree
with a leftover merge autostash (`ErrMergeAutostash`), which no option keeps it
from applying. To run a new one, show what it starts, then add it to the table
and to `TestFormsStartNoGitProcessInASubmodule`. A guard test fails on any other
`exec.Command("git", ...)` in production code, and on an argument that would
override one of those options, such as `--recurse-submodules`. Git has no option
for some of these processes. `SECURITY.md` states the accepted limitation: any
hook that becomes visible while the command is already running.

Two of these commands behave differently from plain Git. `git worktree add`
leaves the new worktree empty; use `addGitWorktree` in `internal/sandbox`, which
also checks the branch out. A clean `git status` says nothing about uncommitted
work inside a submodule. Git deletes that work when a checkout moves to a commit
that puts other files in the submodule's place, which is an accepted loss.

The already-resolved Decision oracle (`internal/batch/oracles.go`) runs a work
item's `go test -run` acceptance-criteria bullets only through
`sandbox.ArgvExecutor`, the optional capability a sandbox offers when it can
run an argument vector where its agent runs. `WorktreeSandbox` starts the
program directly in the worktree, behind the Git guard. `ContainerSandbox`
sends it through `Exec` with every argument quoted, so it runs inside the
container, and then restores host paths. A sandbox without the capability, or
no sandbox, runs nothing: there is no host fallback. A bullet never reaches a
shell on the host. `ParseGoTestLine` (`internal/batch/ac_parser.go`) turns it
into an argument vector or refuses it, and its comment is the accepted line
grammar, including the flag allowlist. Keep both rules when adding a sandbox
kind or widening the grammar.

Configured agent `env` values may be secrets, so `AgentRun` never writes them
into a command: it hands them to `sandbox.EnvExecutor`, which every sandbox kind
offers. `shellenv.Forward` puts each value into the process environment under a
`SANDMAN_AGENT_ENV_*` helper name, a container runtime gets those names with
`exec --env NAME`, and the innermost shell exports the configured names from the
helpers and removes them before the agent starts. That export has to stay last:
a value set under its own name is overwritten by a login profile or the shell's
startup, and a configured `HOME` or `PATH` would change the runtime CLI on the
host. A sandbox without the capability refuses a launch that has values.

## Preserve atomic filesystem writes

Sandman stores state in flat files under `.sandman/`. Writers should use atomic replacement patterns: write a temp file, flush it as appropriate, then rename it into place.

Avoid in-place mutation for files that other commands may read concurrently.

## Preserve socket ownership

Process coordination uses Unix domain sockets. Socket changes should keep ownership and cleanup clear:

- The process that creates a socket should own its lifecycle.
- Cleanup should tolerate already-removed sockets.
- Production code opens Unix sockets only through `internal/socketpath`, and a test enforces it. A daemon binds with `Listen`. A client finds the address with `ClientPath` (or a `SocketPath` method in `internal/paths`) and connects with `Dial`, which refuses a daemon of another user on Linux and macOS.
- `Dial` fails with `ErrUntrustedPeer` when it refuses a peer. Never read that as a dead daemon where the answer leads to recovery, cleanup or archiving.
- Long socket paths map to a deterministic short filesystem socket in a private directory per user under `/tmp`, never to an abstract socket; see [Disk layout](../architecture/disk-layout.md).
- Tests that bind sockets should use short temp paths; see [Test Infrastructure](test-infrastructure.md#short-unix-socket-paths).

## Check blast radius before central changes

Before editing shared or central code, check what depends on it and prefer the smallest safe change.

Pay special attention to:

- Event definitions and run-state projection
- Command dependency wiring
- Batch and sandbox interfaces, especially `rowDriver`, `RunExecutor`,
  `RunSpec`/`ContinuationCursor`, `RowSpec`/`BatchConfig`, `runDeps` (including
  `RunnableFactory`, `SandboxFactory`, and their implementations), and
  `OrchestratorOpt`
- Batch preparation (`internal/batch/preparation.go`), which owns Specification discovery and the dependency graph before execution
- The per-batch coordination seam (`runCoordination`, implemented by `batchCoordinator`)
- The agent strategy interface, `strategyFor`, and the strategy registry;
  `internal/batch/agent_strategy_test/opencode_launches.golden` must stay
  byte-identical unless OpenCode behavior is meant to change
- Persistence under `.sandman/`
- IPC and socket lifecycle code

## Keep public behavior and internal mechanics separate

User-facing docs should explain current behavior and commands. Contributor docs can name packages and seams when that helps people change Sandman safely.

Embedded skills are different: they should describe user-facing workflows and avoid unstable implementation details. See [Documentation](documentation.md).
