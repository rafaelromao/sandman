# Troubleshooting

Operator-facing recovery for the most common failure modes. Each entry names the symptom, the most likely cause, and the first thing to try.

> Read [Monitoring](../usage/monitoring.md) for the canonical `status` / `history` / `events.jsonl` walkthrough. This page is the shortlist.

## A run appears stuck and nothing is happening

If a run has produced no log output for `run_idle_timeout` seconds (default: 3600), the heartbeat watchdog aborts it and the run is emitted as `aborted` with a `run.idle_timeout` event written just before.

- Check `sandman status` for elapsed time.
- Read the row's log (`.sandman/batches/<batch-id>/runs/<run-id>/run.log` or via the portal's Log tab).
- If the agent is genuinely doing real work but is silent for long stretches (for example, waiting on an external webhook), disable the watchdog for that invocation: `sandman run --run-idle-timeout 0 <issue>`.

See [Monitoring > Idle timeout](../usage/monitoring.md#idle-timeout).

## `Error: missing blockers: #N`

A BlockedBy relationship refers to an issue that is not in the current batch. Two options:

- Add the blocker explicitly to the batch: `sandman run <this-issue> <blocker>`.
- Auto-expand with transitive blockers: `sandman run --include-dependencies <this-issue>`.

Cycles are reported with the cycle path. See [Workflows > BlockedBy-aware execution](../usage/workflows.md#blockedby-aware-execution).

## Stranded worktrees

A worktree whose HEAD points to a different branch than its directory name expects — typically caused by a previous run that was interrupted after `git worktree add` but before the agent checked out the right branch.

- Detect: `sandman stranded [--json]`. The text output prints a one-line `git checkout -f ...` remediation per worktree. `--json` returns the structured list.
- Auto-recover: `--reconcile-stranded` (enabled by default on `sandman run --override` and on a fresh issue under `--continue`) removes only the stale worktree registration being recovered, then re-registers that worktree. Opt out with `--no-reconcile-stranded`.
- Prunable worktrees (the gitlink in `git worktree list` is missing) are also auto-recovered on `--continue`.

See [`sandman stranded`](../usage/commands.md#sandman-stranded).

## Container mode refuses to start

`Sandman run` fails fast with a clear error when the `.sandman/Dockerfile` is missing in container mode. The preflight check is covered by `TestRunBatch_ContainerModeFailsBeforeAgentWhenDockerfileMissing` in the unit suite.

- Confirm `.sandman/Dockerfile` exists. If not, re-run `sandman init` to scaffold it.
- Confirm the chosen runtime (`podman` or `docker`) is on `PATH` and the sandbox user has permission to run containers.
- Confirm `keychain_auth: false` on the active agent preset. **Keychain auth is explicitly rejected in container mode** — see [Agent Compatibility > Container auth model](../usage/agent-compatibility.md#container-auth-model).
- `scaffold metadata drift: Dockerfile installed-agents [...] does not include agent "claude"` means the run's agent is not installed in the image. Re-run `sandman init --install-agents opencode,claude` (list every agent the image should install), or add the agent's install line and list it in the `# sandman installed-agents:` header (see [Scaffolding > Agents in the image](../usage/scaffolding.md#agents-in-the-image)).

## A run stops with `SANDMAN_AGENT_ENV_…: parameter not set`

The agent never started. The run log shows this line from the shell, with the name of one of the agent's variables after `SANDMAN_AGENT_ENV_`; some shells print `parameter null or not set`.

Sandman passes the variables of an agent, those in `agents.<preset>.env`, those `pass_env` lists and those the preset sets itself, through the process environment, and to a container by name only. Something between Sandman and the agent removed them, usually a `docker` or `podman` wrapper that clears its environment, such as a script that calls `sudo docker`.

Let the wrapper keep the variables whose names start with `SANDMAN_AGENT_ENV_`, or make the container runtime work without the wrapper. See [Container mode refuses to start](#container-mode-refuses-to-start) for the runtime checks.

## The config file must not store a credential

- `the config file must not store a credential: agents.claude.env.<NAME> looks like one`: remove that line, export the variable in the shell that starts Sandman, and list its name in `pass_env` when the message says so. Do not re-create the file: `sandman init` stops on this error to keep your other settings. If the value was real, replace it at its provider. See [Configuration > Credentials](../usage/configuration.md#credentials).
- `agents.claude.pass_env lists <NAME>, but the environment Sandman runs in does not set it`: export the variable in the shell that starts Sandman, or remove its name from `pass_env`. A running `sandman review` must be restarted to see it.

## Claude Code runs fail in containers

- `--dangerously-skip-permissions cannot be used with root/sudo privileges`: podman runs the agent as root. The `claude` preset exports `IS_SANDBOX=1` for this check; if your Claude Code version still refuses, switch to the pre-approved-tools command in [Agent Compatibility > Permissions](../usage/agent-compatibility.md#permissions).
- `Not logged in · Please run /login` on macOS: the run log shows a `system/init` record with `"apiKeySource":"none"`, then a `result` record with `"is_error":true` and that message, and every retry fails within seconds. The host login lives in the macOS Keychain, which never reaches a container. Fix it once per machine:

  1. Create a one-year subscription token (Pro, Max, Team, or Enterprise). It opens a browser to authorize and prints a value that starts with `sk-ant-oat01-`:

     ```bash
     claude setup-token
     ```

     If `claude` is not on your `PATH` but the Claude desktop app is installed, run the copy the app manages instead, adjusting the version folder to the one present: `"$HOME/Library/Application Support/Claude/claude-code/<version>/claude.app/Contents/MacOS/claude" setup-token`.

  2. Export the token in the shell that starts Sandman, for example from your shell profile:

     ```bash
     export CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-...
     ```

  No configuration is needed, and `.sandman/config.yaml` refuses to hold the token. The container receives it by name only, so it stays off command lines. Restart a running `sandman review` so it sees the variable. When the token expires the same `Not logged in` or `Login expired` message returns; create a new token. Worktree runs do not need the token: they use the host login.
- `Failed to authenticate: OAuth session expired and could not be refreshed`, and the run stops with reason `AGENT_AUTHENTICATION`: another copy of your subscription sign-in (the host's Claude Code, or a container of another batch) refreshed first and spent the refresh token this copy held. Export `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token` in the shell that runs Sandman so containers need no refresh, or sign in again with `claude` and `/login`; then resume with `sandman run --continue`. See [Agent Compatibility > Authentication](../usage/agent-compatibility.md#authentication).
- `⚠ Sandbox disabled: sandbox is enabled but dependencies are missing: bubblewrap (bwrap) not installed, socat not installed` at the top of every run: your `~/.claude/settings.json` enables Claude Code's own sandbox, and the image lacks its tools. The container already isolates the run, so this is harmless; add `bubblewrap socat` to the Dockerfile's `apt-get install` line to enable it anyway.
- `Permission denied: Bash` with `This Bash command contains multiple operations`: a Claude Code safety check that still applies in bypass mode to some compound commands. The agent normally retries with simpler commands; nothing to fix in Sandman.
- The run log shows `permissions plan` in the session header (`Claude Code <version> · model ... · permissions plan · session ...`) followed by `Stopped: permission mode plan: ...`: user or managed Claude Code settings set `permissions.defaultMode: plan` and disable bypass mode, so Claude Code ignored `--dangerously-skip-permissions`. Settings in `~/.claude`, managed ones included, apply inside containers. Set `agents.claude.permission_mode` to a mode your administrator allows, such as `acceptEdits`; see [Agent Compatibility > Permissions](../usage/agent-compatibility.md#permissions).
- Every edit or command is denied in a worktree run: print mode cannot answer permission prompts. Pass `--dangerously-skip-permissions` or allow the tools in `~/.claude/settings.json`.
- A run waits with `await_reason: usage-limit`: your subscription hit its session, weekly, or model limit. Implementation recovery schedules near a trustworthy provider reset when the selected agent supports it, otherwise it uses ten-minute fallback probes. Only successfully completed scheduled wait time counts toward the five-hour allowance; cancellation/interruption, downtime, and capacity delay do not. Sandman resumes the same supported conversation, then retains a final boundary probe and configured ordinary retries. If you restored quota (for example by buying more), stop the batch and run `sandman run --continue`: it probes once immediately instead of waiting for the recorded reset. Reviewer recovery has a separate daemon-wide pause, at the review agent's trusted reset or ten minutes; restarting `sandman review` probes once right away. See [Agent Compatibility](../usage/agent-compatibility.md#supported-and-limited-capabilities) and the [quota state-machine contract](../architecture/run-state-machine.md).
- A provider limit is not recognised and the run retries instead of waiting, or a phrase you removed still waits: edit `.sandman/agent-quota.md`, one `- phrase` per line, matched case-insensitively inside the agent's terminal error; the next launch uses it. See [Usage-limit phrases](../usage/agent-compatibility.md#usage-limit-phrases).
- A run stops with `AGENT_QUOTA_PHRASES`, or `sandman run` / `sandman review` refuses to start with `agent quota phrases: .sandman/agent-quota.md:<line>: ...`: the phrase file has an empty phrase, a duplicate, an unbulleted line, or no phrases. Fix the named line, or delete the file to restore the shipped phrases, then `sandman run --continue`.

## Container image build fails with `mise: not found`

Symptom: a container run stops with `build image from .sandman/Dockerfile: exit status 127`, and the build log ends with `RUN mise use -g --pin ...` and `/bin/sh: 1: mise: not found`. Scroll up to the `RUN curl https://mise.run | ... sh` step: it printed `curl: (60) SSL certificate problem: unable to get local issuer certificate`.

Dockerfiles scaffolded by current Sandman versions download mise to a file first, so the build stops at the mise install step itself with the `curl` error. Older Dockerfiles keep the piped line, because `sandman init` is the only thing that rewrites `.sandman/Dockerfile`. Replace the piped line and the `# sandman mise-version:` header with the ones from a new Dockerfile, which also checks the download. To get one without touching yours, run `sandman init` in an empty directory:

```bash
mkdir /tmp/sandman-new && cd /tmp/sandman-new && sandman init --build-tools generic
```

Changing the line also makes the next build rerun that step instead of reusing the cached layer that has no `mise`. To keep the old line, rebuild once with `podman build --no-cache -f .sandman/Dockerfile .sandman` instead; a later failed download can still pass silently and poison the cache again.

Cause: HTTPS traffic from the container build is re-signed by a certificate authority the Debian base image does not trust, usually a corporate TLS-inspection proxy. The host trusts that authority, so the same URLs work outside the container, and `apt-get` still works because Debian mirrors use plain HTTP. With the piped line, the mise step only looks successful: `curl` fails, `sh` reads empty input and exits 0, the build caches that layer, and the missing `mise` surfaces at the first step that uses it, on every later build too.

Fix: trust the proxy's root certificate inside the image with `sandman init`:

```bash
sandman init --ca-cert auto
```

`auto` captures the proxy's root from this host and regenerates `.sandman/Dockerfile` to trust it; the certificate stays in `.sandman/certs/` across later re-inits. If `auto` reports no interception, or this host does not trust the proxy either, export the root certificate yourself and pass its path with `sandman init --ca-cert <path>`. See [Scaffolding > Trusted CA certificates](../usage/scaffolding.md#trusted-ca-certificates). Image builds that fail TLS verification print this suggestion.

Manual fallback, for a hand-maintained Dockerfile:

1. Confirm the issuer from the host. A company name instead of a public certificate authority confirms the cause:

   ```bash
   openssl s_client -connect mise.run:443 -servername mise.run </dev/null 2>/dev/null | grep '^issuer='
   ```

2. On macOS, export that root certificate from the system keychain into the repo:

   ```bash
   security find-certificate -c "<issuer common name>" -p /Library/Keychains/System.keychain > .sandman/corp-ca.crt
   ```

   If the issuer is an intermediate certificate, export the root of its chain instead.

3. Add these lines to `.sandman/Dockerfile` directly after the `apt-get install` line:

   ```dockerfile
   COPY .sandman/corp-ca.crt /usr/local/share/ca-certificates/corp-ca.crt
   RUN update-ca-certificates
   ENV NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt
   ```

   `update-ca-certificates` fixes `curl` (mise, rtk), and `NODE_EXTRA_CA_CERTS` makes npm and the agent CLIs trust the same authority during the build and at run time.

- `sandman init` regenerates `.sandman/Dockerfile`, so re-apply these lines after every re-init, or switch to `--ca-cert`.
- A `.dockerignore` or `.containerignore` that excludes `.sandman/` breaks both the manual `COPY` and `--ca-cert`.
- To run without the image while you fix it, use a worktree run, which uses the agent CLI installed on the host: `sandman run <issue> --sandbox worktree`. The `claude` preset also needs `--dangerously-skip-permissions` there; see [Agent Compatibility > Permissions](../usage/agent-compatibility.md#permissions).

## Podman builds the sandbox image for the wrong architecture

Symptom: the build prints `WARNING: image platform (linux/amd64) does not match the expected platform (linux/arm64)` (or the reverse), and the image is very slow or its tools crash, for example with `fatal error: lfstack.push`.

Cause: `.sandman/Dockerfile` pins the base image by a digest that covers every architecture. When Podman has already stored that base image for another architecture, for example after a `podman build --platform linux/amd64` of any project based on it, it can pick the stored one although it does not match this machine.

First thing to try: name this machine's platform in the `FROM` line of `.sandman/Dockerfile`. The next run rebuilds the image:

```dockerfile
FROM --platform=linux/arm64 debian@sha256:<digest already in the file>
```

`sandman init` regenerates `.sandman/Dockerfile`, so re-apply this after a re-init. Removing the stored image of the other architecture with `podman rmi <image id>` also works; `podman images --digests` lists both with the same digest.

## `sandman init` pinned a different version than the one on this machine

Symptom: the generated `.sandman/Dockerfile` pins a bundled version, such as `# sandman rtk-version: v1.3.0` or an older `# sandman node-version:`, although another version is installed on this machine, and the interactive picker does not offer `host`.

Cause: `init` uses a host version only when the image generated for it can build and run, and keeps the bundled pin otherwise. The usual reasons are:

- A `--tool-version` or a repository version hint (such as `go.mod` or `.nvmrc`) takes precedence over the host.
- The host version is below the floor for its toolchain (for example Rust before 1.31, .NET before 6.0, Node before 18), or is a pre-release or an unrecognized format.
- The checksums of the host mise, RTK or PMD release, or the Elixir/OTP build records mise needs, cannot be read: the release is not published, this machine is offline, or GitHub's hourly limit for requests without a sign-in is used up. Running `init` again later can then pick the host version.
- The host mise is older than the one bundled with your Sandman release.
- The tool is Python, Ruby or Java, which never follow the host.

First thing to try: read the rule for your tool in [Scaffolding > Host versions](../usage/scaffolding.md#host-versions). To choose a version yourself, pass `--tool-version`, or edit both the `# sandman <tool>-version:` header and the install line in `.sandman/Dockerfile` and rebuild the image. For mise, RTK and PMD the install step also contains the SHA-256 of each release file, which must change with the version; see [Confirming a release](../usage/scaffolding.md#confirming-a-release).

## Portal shows unknown rows after upgrading Sandman

Sandman does not generally migrate on-disk state across version upgrades. Existing `.sandman/` state can contain identifiers the current portal does not understand. Runs waiting on a pull-request review are the exception: their complete, valid saved review state is carried forward (see [Upgrades](../architecture/disk-layout.md#upgrades)).

- First check whether any run is still waiting or needs its history. Clearing `.sandman/` discards both.
- If nothing needs preserving, clear `.sandman/` and rebuild: `rm -rf .sandman && sandman init`.
- Re-run current Sandman jobs after re-initializing.

## `/sandman review` keeps triggering itself

The review daemon's primary defence is the **daemon-side redactor**. The agent's `decision.md` body cannot contain a `/sandman` substring after the daemon transforms it. The redactor runs out-of-band of the LLM, so the trigger substring is stripped regardless of what the model writes.

- Confirm `sandman review` is running. The command starts the review daemon and does not accept positional arguments.
- If a bot review body does land with `## Previous review progress` *and* the literal `/sandman review` substring, the structural sniff `LooksLikeBotReviewBody` drops it before `ParseTrigger` runs — defence-in-depth.
- The daemon-side redactor is the primary defence; the structural sniff is defence-in-depth.

## `gh` auth / API failures

Sandman shells out to `gh` for every issue fetch, PR check, and review comment.

- Run `gh auth status`. Confirms scopes (`repo` is required for issue reads and PR writes on private repos).
- For e2e tests, the `gh` shim contract is documented in [Testing > GH shim contract](../development/testing.md#gh-shim-contract); a shim must include the `blocked_by` field on the issue JSON, not just body text, for dependency detection.

## E2E test side effects

Interrupted or failed e2e runs leave worktrees, orphaned batch directories, and temp directories under `/tmp/`. The accumulation is most painful in CI with disk quotas and in worktree-based sandboxes.

- Preview: `sandman clean --dry-run --orphaned`.
- Full cleanup: `sandman clean --all` — runs stale recovery, orphaned removal, archived removal, and the shared temp-dir / `sandman-smoke-*` image sweep in one pass.
- Remove orphaned test batch dirs: `sandman clean --orphaned`.
- Recover stale runs in dead batches: `sandman clean --stale` — emits `run.aborted` events so the event log matches the on-disk state.
- Bare `sandman clean` is a hard error: every invocation needs an explicit mode flag (`--all`, `--archived`, `--stale`, or `--orphaned`).
- Combinations and mutual exclusion rules are documented in [Commands > `sandman clean`](../usage/commands.md#sandman-clean) and [Testing > Side effects and cleanup](../development/testing.md#side-effects-and-cleanup).

## The portal binds but nothing loads

`127.0.0.1` is the default bind host. If you started the portal expecting to reach it from another machine:

- Use `sandman portal --host 0.0.0.0` (or set `SANDMAN_PORTAL_HOST=0.0.0.0`).
- Confirm any firewall allows the chosen port (default 5000).
- See [Portal > Expose the portal on another interface](../usage/portal.md#expose-the-portal-on-another-interface).

## `socket directory /tmp/sandman-<uid> ...` when a run or review daemon starts

When the path of a socket is too long for the operating system, Sandman binds it in `/tmp/sandman-<uid>/`, where `<uid>` is your user id. Anyone can create a directory in `/tmp`, so Sandman uses an existing one only if it is a real directory that belongs to you and that nobody else can enter.

What happens otherwise depends on the socket:

- `create control socket: socket directory ...`: the batch or the review daemon does not start.
- `start command server ...: create command socket: socket directory ...`: the run continues, but you cannot abort it from the Portal. The path of this socket is the longest one, so it can be the only one affected.

The rest of the message says what to fix:

- `is open to other users`: look at what is in the directory. If it holds only sockets, run `chmod 700 /tmp/sandman-<uid>`.
- `is not a directory`: remove the file or symbolic link.
- `belongs to another user`: only its owner or an administrator can remove it. Until then, move the repository to a shorter path, so that its sockets fit inside `.sandman/`.

## Sandbox container image changes don't take effect

Smoke tests skip the expensive real-agent cases unless `SANDMAN_RUN_SMOKE_E2E=1` is set. When enabled, they build a per-provider / per-buildTools image on demand. Set `SANDMAN_SMOKE_PREFETCH=1` to enable the optional upfront prewarm fan-out; subsequent test invocations reuse the cached image unless the cache is cleared.

- Enable the real-agent smoke path with prewarm: `SANDMAN_RUN_SMOKE_E2E=1 SANDMAN_SMOKE_PREFETCH=1 SANDMAN_TEST_PROVIDERS=opencode go test -tags smoke ./internal/cmd -run Smoke` (use `SANDMAN_TEST_PROVIDERS=claude` or `all` to prewarm the Claude Code image too).
- See [Testing > Smoke image prewarm](../development/testing.md#smoke-image-prewarm).

## Git identity missing

Sandman resolves `user.name` and `user.email` from `~/.gitconfig`, then the host global/XDG Git config, then repo-local `.git/config`. `sandman run` fails early if either value is missing.

- Set the identity before the first run: `git config --global user.name "..."` and `git config --global user.email "..."`.
- Sandman never stores its own commit identity; the agent commits under your identity.
