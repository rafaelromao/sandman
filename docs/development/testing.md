# Testing

This page is for contributors modifying Sandman itself. For using Sandman, see [Get Started](../get-started/README.md) and [Using Sandman](../usage/README.md).

Sandman's default test command is the normal contributor gate. Smoke and end-to-end tests are opt-in because they create real sandbox resources and may need a configured agent runtime.

## Default check

Run the standard local gate before submitting a change:

```bash
make check
```

That runs the following Make targets without editing source:

```bash
make fmt-check build-check vet staticcheck contracts test
```

Real OpenCode smoke and preset-matrix fixtures copy credentials into a test-owned
HOME, rather than importing the operator's live plugins, dependency installations,
or session database. Preset tests retain the real Podman data-store location and
allow Sandman's normal cancellation cleanup before deleting temporary artifacts.
This keeps a concurrent host agent or plugin update from changing their inputs.

When a fixture needs a run or batch ID, build it with `fixtureRunID`,
`fixtureBatchID` or `fixtureLabel` (`fixtureIds` in embedded scripts) rather than
writing one literal next to a `key`-named field, which the secret scan reports as
a credential. See [Secret scan fixtures and diagnostics](#secret-scan-fixtures-and-diagnostics).

The Staticcheck gate inherits the default checks and explicitly defers `U1000`
(unused code) to the v1.1 cleanup work. The analyzer is pinned to `v0.7.0`
and runs with Go `1.26.0` so newer local toolchains do not provide incompatible
export data.

`make fmt`, `make fmt-check` and the govulncheck step of `make security-check` use
the toolchain in `.go-version`, the one CI installs, whichever newer Go is on
`PATH`. `gofmt` output and the standard library that govulncheck judges change
between Go releases, so a newer Go could flag or rewrite files that CI accepts, or
report vulnerabilities that the pinned toolchain does not have. `build-check`,
`vet`, `contracts` and `test` use the Go on `PATH`, or the `go.mod` toolchain when
that Go is older.

Go downloads the pinned toolchain the first time one of these commands needs it.
If the toolchain is unavailable, for example offline, they fail instead of using
another Go. The security check hides Go's own error; to see it, run:

```bash
GO111MODULE=on GOTOOLCHAIN="go$(cat .go-version)" go version
```

For a faster targeted loop while editing one package, run the smallest relevant `go test` command first, then finish with `make check` when the change is ready.

To verify the RTK OpenCode hook in a freshly generated generic sandbox image,
install Podman and allow image-build downloads, then run:

```bash
SANDMAN_TEST_RTK_IMAGE=1 go test ./internal/scaffold -run '^TestScaffoldRTKImage$' -count=1 -timeout 20m -v
```

This opt-in test builds the complete image from the bundled RTK pin, whatever
RTK the machine has, and checks the RTK version, hook help, a permitted rewrite,
and an unsupported-command control.

When the optional local-AI OpenCode plugin is installed, check the actual RTK
rewrite and the plugin's shell-output policy together:

```bash
SANDMAN_LOCAL_AI_POLICY="$HOME/.config/opencode/lean-tools/lib/native-policy.mjs" \
  go test ./internal/scaffold -run '^TestRTKLocalAIIntegration$' -count=1
```

This host-specific check requires Node, RTK and that plugin; it is not part of
the default test suite or the sandbox-image test.

To check that the lookup `sandman init` uses to confirm Elixir/OTP build records
still matches the real server (it contacts `builds.hex.pm`; the default tests
never reach the network):

```bash
SANDMAN_TEST_RELEASE_ASSETS=1 go test ./internal/scaffold -run '^TestReleaseAssetLookupsAgainstTheRealServers$' -count=1 -v
```

`TestImagePinsMatchTheRealServers`, behind the same variable, does this for the
lookup that reads mise, RTK and PMD checksums from GitHub: it compares the answers
with the checksums recorded for the bundled versions. It also checks that Docker Hub
serves the pinned base image digest as `bookworm-slim` for both architectures. See
[Refreshing the scaffolded image pins](releasing.md#refreshing-the-scaffolded-image-pins).

For AgentRun lifecycle/artifact separation, the hermetic production-path coverage is:

```bash
go test ./internal/events ./internal/daemon ./internal/cmd ./internal/portal -run 'AgentRunLifecycle|EventLifecycle|LifecycleIsNotInferred|EventAuthority|EventTerminality|RequiresEveryAgentRunTerminal|RecoverStaleRuns'
```

The CLI/Portal/archive/restart tracer bullet uses a real JSONL log and persisted
index with a deliberately stale `run.json.status`. Divergence tests preserve
event-terminal outcomes after artifact relocation/removal, abort dead active
work despite successful snapshots, preserve capacity-queued continuations, and
reject unknown lifecycle/read failures at archive and cleanup boundaries.
Events own lifecycle; index records and filesystem probes own artifact
location/availability. Snapshot identity/path validation still governs safe
artifact reclamation.

For request-scoped informal approval, the focused regression slice is:

```bash
go test -race ./internal/batch ./internal/prompt -run 'InformalApproval|TaskWithReviewEvidence'
```

It covers no-findings reviews with scope paths and metrics, ordinary and
COMMENTED approvals, request/head/window and real-feedback controls, pending-CI
observations without premature relaunches, and same-RunID approval continuation
through verified merge. Accepted informal approval is sufficient without a
formal GitHub approval; its continuation prompt must preserve that contract.
The captured reports in `internal/batch/testdata/approved-daemon-28-*.md` and
`approved-sandman-{2818,2886}.md` cover quality tags, no-author-change wording,
publication limitations and informational next steps. Classifier and lifecycle
tests assert approval precedes informal feedback; executor tests cover ordinary
`--continue` and capacity-ready re-entry through verified merge and issue closure.

For GitHub outage recovery after a failed agent attempt, run:

```bash
go test ./internal/batch -run 'AFKContinuityContract|GitHubRecovery|UsageLimit' -count=1
```

This covers waiting without spending ordinary retries, merge after recovery,
bounded retries when recovery resolves nothing (including foreground waits),
and preserves ten-minute status gating, the 24-hour recovery window, `--continue`,
abort, retained operation evidence, and quota ownership.

For the AFK continuity outcome table and its per-row behavior contract, run:

```bash
go test ./internal/batch -run 'AFKContinuityContract|ContinuityDecision' -count=1
```

The contract pins every gate/reason/cause outcome and exercises each decision
site; operation-owned waits are additionally pinned to their existing lifecycle
and event-fold scenarios. See [ADR-0063](../adr/0063-centralize-afk-continuity-outcomes.md)
for the staged policy and sibling-owned rows.

For diagnosed CI recovery, run:

```bash
go test ./internal/batch ./internal/github -run 'CIRerun|RowDriverCIRecovery|AFKContinuityContract|ShortageRecovery|RerunFailedManagedCIJobs' -count=1
```

The slice covers the stalled-rerun incident, receipt lineage, quiet until due,
Actions outage gating, durable mutation intent, read-back reconciliation,
restart, abort and expiry. It also covers runner-shortage recovery and the
workflow-level failed-jobs request without live Actions mutations.

For OpenCode context rollover changes, the hermetic production-path coverage is:

```bash
go test -run 'ContextRollover|ContextRecoveryTask' ./internal/batch ./internal/prompt ./internal/events ./internal/cmd ./internal/portal
```

For continuation checkpoint and current review-setting changes, run:

```bash
go test -race ./internal/batch ./internal/prompt ./internal/cmd -run 'QuotaReentry|CIEntryResume|InformalFeedbackResumes|TaskIsUnavailable|OrdinaryRetriesUseLatestWorktreeTask|ReviewSettingsRefreshesBothReviewModes|HonorsConfiguredEmptyBit|ContextRecoveryTask|ContinueFlag_UsesCurrentFlagsOverStoredValues' -count=1
```

This exercises repeated quota probes, CI and review re-entry against the Task
actually delivered to the runnable, missing/unreadable Task failure before
launch, ordinary retries, manual continuation, and both empty↔configured
Review command transitions (including an explicitly configured empty command).
Runtime re-entry must preserve agent-owned checkpoints while refreshing only
runtime-owned review settings.

For OpenCode session reuse, the focused production-path coverage is:

```bash
go test -run 'OpenCode|ContinueFlag' ./internal/batch ./internal/cmd ./internal/portal
```

These tests cover structured output capture, atomic per-Run identity metadata,
fresh versus explicit continuation, exact-session selection, and the narrow
one-time fallback boundary.

For agent strategy or `claude` preset changes, the focused coverage is:

```bash
go test -run 'Strategy|AgentSelection|Claude|UsageLimit|RenderCommand' ./internal/batch
go test -run 'Claude|DefaultModel|BuiltInPresets|ReviewModel' ./internal/config ./internal/scaffold ./internal/review ./internal/skill ./internal/cmd ./internal/portal
```

For quota phrase, provider reset, or probe-first changes:

```bash
go test ./internal/agentquota ./internal/reviewquota
go test -run 'Quota|ProbeFirst|ProviderReset|UsageLimit|OpenCode' ./internal/batch
go test -run 'Quota|PhraseFile|AgentQuota' ./internal/review ./internal/cmd ./internal/scaffold
```

`TestAgentStrategyGolden_OpenCodeLaunches` pins the rendered OpenCode commands,
environment values, `session.json` writes, logs, and detector results captured
before the agent strategy seam existed; regenerate its golden with
`SANDMAN_AGENT_STRATEGY_UPDATE=1` only for an intended OpenCode behaviour change.
`TestAgentSelection_NoAgentNameComparisonsOutsideStrategy` fails when a new
`== "opencode"`-style agent-name comparison appears outside the strategy seam.
Session identity is agent-neutral in storage: each strategy validates its own
`session.json` protocol and provider, and the Portal reads any valid record, so
neither needs an agent-name comparison. The Claude launch tests in
`claude_strategy_test.go` pin fresh, exact-resume, invalid-identity, and
missing-session commands, in place of a Claude golden.
The hermetic `claude` preset path (a fake `claude` binary behind the real
worktree sandbox, usage-limit await, and exact `--resume` re-entry) runs with the
`batch` E2E gate:

```bash
SANDMAN_E2E_GATES=batch go test -tags e2e -run ClaudePresetWorktreeEndToEnd ./internal/batch
```

## CI coverage

Sandman publishes four GoReleaser targets that match the four Unix platforms OpenCode supports (sans Windows): Linux amd64, Linux arm64, macOS amd64 (Intel), and macOS arm64 (Apple Silicon). The CI and release-validation tiers exercise those platforms as follows:

| Platform | Build + unit (race) | Podman-backed regression | Native Compatibility boundary |
|----------|---------------------|--------------------------|-------------------------------|
| Linux amd64 | `build (ubuntu-latest)` + `portal-continuity-browser` in the `CI` workflow (PR + push to `main`) | `Full Regression - Linux` (release-please branch + dispatch) | `Native Compatibility (linux/amd64)` on `ubuntu-latest` |
| Linux arm64 | (no PR-time matrix entry today; covered by the released archive) | n/a | `Native Compatibility / (linux/arm64)` on `ubuntu-24.04-arm` (release-please branch + dispatch) |
| macOS amd64 (Intel) | n/a (native release validation only) | n/a — release-please does not run Podman on macOS after #2459 | `Native Compatibility / (darwin/amd64)` on `macos-15-intel` (release-please branch + dispatch) |
| macOS arm64 (Apple Silicon) | `Native Compatibility / build (macos-latest)` (release validation only) | n/a | `Native Compatibility / (darwin/arm64)` on `macos-15` (release-please branch + dispatch) |

The ordinary `CI` workflow runs the default untagged suite on `ubuntu-latest`. The release-only Native Compatibility workflow runs the same build and race suite on `macos-latest`. It explicitly leaves `SANDMAN_TEST_PROVIDERS`, `SANDMAN_E2E_GATES`, `SANDMAN_RUN_SMOKE_E2E`, and `SANDMAN_RUN_AGENT_E2E` disabled, so pull requests do not run opt-in smoke or E2E scenarios.

The required `portal-continuity-browser` job provisions Node and Chromium on Linux and runs the actual-page Portal log continuity browser scenarios. The [main ruleset](#verify-the-main-ruleset) requires its status separately, so a failed browser gate is visible by name and blocks the merge.

Release Please branch updates add two release-validation workflows:

- `Full Regression - Linux` is the exhaustive authority for Linux. It runs independent unit/browser, smoke container, integration, and scripted OpenCode host and container jobs with the canonical 60- and 90-minute budgets, then the code-review smoke once all of them pass. Only the review smoke uses provider credentials on trusted release refs.
- `Native Compatibility` is a focused suite with four parallel arch-specific jobs — `Native Compatibility (linux/amd64)` on `ubuntu-latest`, `Native Compatibility (darwin/amd64)` on `macos-15-intel`, `Native Compatibility (darwin/arm64)` on `macos-15`, and `Native Compatibility (linux/arm64)` on `ubuntu-24.04-arm`. Each job builds Sandman natively for its arch, then exercises Darwin/Linux socket paths plus portal and attach streaming, and verifies the native portal and attach streaming boundary through two hermetic portal E2E cases. Linux-container preset portability remains covered by the Linux workflow rather than being rebuilt inside the macOS Podman VM.

The contract test `TestPlatformCoverageMapMatchesWorkflowsAndGoReleaser` checks that required substrings are present in the workflow files (for the native platforms, in the expanded matrix jobs taken together), `scripts/release_tier.sh`, and `.goreleaser.yml`: the platform build jobs' runner labels and `runs-on`, the three native runner labels with their GOOS/GOARCH/`uname` assertions and two portal E2E test names, the exhaustive-regression environment (`SANDMAN_RUN_AGENT_E2E=1`, `SANDMAN_E2E_GATES: all`), and the four GoReleaser build IDs. It does not parse the matrix above, so edits to this table are not enforced; keep the table aligned with those files by review.

### Full regression (`SANDMAN_FULL_REGRESSION`)

When asked to “run full regression suite”, “run all tests”, “run the full
suite”, or “run regression tests”, run every tier rather than `make check`:

```bash
# Unit + race (matches make test)
SANDMAN_FULL_REGRESSION=1 go test -race -v ./...

# Smoke — every provider and buildTools preset
SANDMAN_FULL_REGRESSION=1 SANDMAN_TEST_PROVIDERS=all SANDMAN_RUN_SMOKE_E2E=1 \
  go test -tags smoke -timeout 60m ./internal/cmd -run Smoke

# E2E — every scenario gate, including scripted OpenCode coverage
SANDMAN_FULL_REGRESSION=1 SANDMAN_RUN_AGENT_E2E=1 SANDMAN_TEST_PROVIDERS=all SANDMAN_E2E_GATES=all \
  go test -tags e2e -timeout 90m ./...
```

Report PASS/FAIL/SKIP counts per tier and a final summary; never hide a failure.
Do not lower the timeouts: under-budgeted subprocesses can falsely report
`batch aborted by operator`. Live providers remain local opt-in even with
`all` selected. The release manifest and `scripts/release_report.py` define
required coverage; unexpected skips make release validation incomplete.

Tests that are tagged for a container runtime or a real provider typically skip
themselves when the generic `CI` env var is set (`os.Getenv("CI") != ""`), so
the ordinary PR-time `CI` workflow stays fast and never spends API quota on
real-agent runs. The `Full Regression - Linux` workflow is different: it runs
every required scenario. It sets `SANDMAN_FULL_REGRESSION=1`, and CI-only skip
guards are written as
`if os.Getenv("CI") != "" && !testenv.FullRegression() { t.Skip(...) }` so the
exhaustive job actually executes the real-agent, portal, preset-matrix, visual,
and heartbeat-timeout tests that ordinary CI only compiles. Portal browser
guards also accept `SANDMAN_REQUIRE_PORTAL_BROWSER=1`, which overrides the CI
skip and turns a missing browser into a failure. Tests can still skip for
missing prerequisites (no container runtime, host CLI, or file-backed auth);
only the manifest-permitted skips below are acceptable for required scenarios.

The checked-in `scripts/release_scenarios.json` manifest defines required tests,
provider CLIs/models, native platform boundaries and narrowly permitted skips.
The only permitted required-scenario skips are the no-runtime negative control
when a runtime exists and two retired PR-flow scenarios whose replacement is
required. Skip reasons must match the manifest. Unrelated optional default tests
are reported but do not substitute for required scenario coverage. New tagged
E2E tests must enter the manifest; contracts reject missing entries.

The five independent jobs call `release-regression-tier.yml` and have no
dependency on each other. The final gate checks each job explicitly, preserving
sibling failures when only one tier is rerun.
Unit includes `visual` tests and Node production-module coverage. Smoke builds
the v2 OpenCode and Claude containers for every build-tools preset and includes
a real OpenCode smoke run with a scripted loopback model. V1 keeps separate
compatibility coverage without a release smoke image build.
Integration excludes separately selected scenarios and uses
fake agents, local Git remotes and real containers.
The subagent permission fixture isolates HOME/config snapshots from runner state
while retaining the runner's XDG data directory for Podman's container store.
The scripted container tier runs the preset matrix and continuation scenarios
using real OpenCode in rootless Podman with `--network none`. The scripted host
tier runs remediation and managed review using real OpenCode in a loopback-only
network namespace. The provider fixture must see every expected exchange; it
never executes tools or creates the artifacts asserted by tests. Ordinary PR
CI's OpenCode canary uses the same local scripted endpoint. These runs select
the `opencode` AgentPreset and `@opencode/cli@2.5.1`; the manifest uses the
same provider key. The fixture supplies v2 provider and permission
configuration and verifies the real CLI's tool calls and results.

Every Linux tier provisions the same Chrome version and Node major version as pull
request CI ([Chrome and Node versions](#chrome-and-node-versions)), and validated
rootless Podman with runc. Smoke and the scripted tiers use the OpenCode CLI pin from the release
manifest. Missing tools, required tests, unexpected skips and duplicate
executions fail validation. The only GitHub Actions job that calls a live
provider is the release review smoke, described under Code-review evaluations.

`release-regression-<tier>-<sha>` artifacts contain the raw Go JSON stream,
process exit code, source SHA, observed tool versions and `report.json`.
Reports and Actions summaries count executions, passes, skips, failures,
missing scenarios and interrupted tests; they retain skip/failure reasons and
classify process failures versus timeouts. The evaluator runs with `always()`
even after setup failure, and the final release regression gate requires every
tier. GNU timeout kills the tier process group after a bounded grace period;
runner containers are removed during final cleanup. Native jobs similarly
publish `native-<platform>-<sha>` reports for all four published platforms.

`Native Compatibility gate` requires a successful native matrix and those four
reports, each passing for the tested SHA. The release reads one result for the
whole workflow, and after a partial rerun GitHub may compute a matrix result from
the rerun platforms alone. One case stays open: a platform passes, fails before its
upload in a rerun of all jobs, and is then left out of a partial rerun, so that its
first report still counts. Rerun all failed jobs together instead of a single platform.

To reproduce one tier after provisioning prerequisites, use:

```bash
mkdir -p regression-artifacts
export RELEASE_TIER=integration SANDMAN_FULL_REGRESSION=1
export SANDMAN_TEST_PROVIDERS=all SANDMAN_E2E_GATES=all
bash scripts/release_tier.sh
GITHUB_SHA=$(git rev-parse HEAD) python3 scripts/release_report.py \
  "$RELEASE_TIER" regression-artifacts/events.jsonl \
  "$(cat regression-artifacts/exit-code)" regression-artifacts/report.json
```

Run `python3 scripts/release_report_test.py` for hermetic accounting tests.
Hosted regression jobs and native runners remain necessary to establish actual
release evidence; local contract tests alone cannot certify a release. The main ruleset
keeps ordinary PR contexts because release-only contexts do not exist on other
PRs; maintainers must inspect both release workflows at the exact release head
before merging. Do not alter runtime check-rollup selection for these jobs.

`go.yml` must never set `SANDMAN_FULL_REGRESSION`; the contract test
`TestCIWorkflowKeepsOptInSuitesDisabled` enforces that so the CI-only skips
remain active on pull requests.

## Smoke tests

Smoke tests run a single agent session end-to-end and verify the core run loop. They are fast compared with full e2e tests. They need the `smoke` (or `e2e`) build tag, `SANDMAN_RUN_SMOKE_E2E=1`, and a non-empty provider allowlist; without the opt-in or the allowlist they skip themselves.

```bash
SANDMAN_RUN_SMOKE_E2E=1 SANDMAN_TEST_PROVIDERS=opencode \
  go test -tags smoke -timeout 30m ./internal/cmd -run Smoke
```

`SANDMAN_TEST_PROVIDERS` accepts a comma-separated list of provider names, `all`, or `*`. Even when enabled, individual cases skip when no container runtime, host CLI, or file-backed agent auth is available, or when image build, config mount, container start, or worktree setup is unavailable on the host.

The `-timeout 30m` budget is required because each smoke sub-test pays a real
`podman build` of the per-provider / per-buildTools image plus a real
`opencode run` agent invocation; the cumulative wall time of the smoke suite
exceeds Go's 10-minute default timeout. For the full preset matrix (one
sub-test per buildTools variant — `generic`, `go`, `python`, `elixir`,
`node`, `dotnet`, `rust`, `java`, `ruby`), `-timeout 60m` is a safer
budget.

### Container build failure smoke test

`TestSmoke_ContainerBuildFailure` verifies that when the scaffolded container image cannot be built (e.g., an invalid Dockerfile instruction), the run fails with a clear build-error message and no stranded containers or worktrees are left behind. It is gated on `SANDMAN_RUN_SMOKE_E2E=1` because it needs a real container runtime.

```bash
SANDMAN_RUN_SMOKE_E2E=1 SANDMAN_TEST_PROVIDERS=opencode \
  go test -tags smoke -timeout 5m ./internal/cmd -run TestSmoke_ContainerBuildFailure
```

### Smoke image prewarm

Smoke tests skip the expensive real-agent cases unless `SANDMAN_RUN_SMOKE_E2E=1` is set. When enabled, they build the container images they need on first use, then reuse those images during the same test process. To enable the upfront prewarm fan-out instead of on-demand builds, set:

```bash
SANDMAN_RUN_SMOKE_E2E=1 SANDMAN_SMOKE_PREFETCH=1 SANDMAN_TEST_PROVIDERS=opencode \
  go test -tags smoke -timeout 30m ./internal/cmd -run Smoke
```

## E2E tests

Lifecycle regression coverage follows the canonical
[transition contract](../architecture/run-state-machine.md). Exercise composed
CI → review → approval → occupied slot → merge; quota → recovery → CI/review;
deferred admission → explicit abort; and ownerless wait → different-batch
rehydration inside fixed grace. Assert emitted events and their CLI/Portal folds,
managed CI deadlines and review budgets, session-local relaunch and invocation-local
standalone CI bounds, reset-aware and fallback quota schedules, variable
completed-wait accounting, restart reconstruction, cancellation, cumulative
RunID duration, exclusive claims, held dependencies, terminal preservation, and
launch-boundary quota revalidation. Strategy tests cover authoritative reset
sources, timezone/date interpretation, malformed and conflicting evidence, and
the seven-day bound, for Claude and OpenCode. Every phrase in the shipped
`internal/agentquota/default.md` must trigger every built-in preset, loaded from
that file rather than a second copy, and a source scan keeps quota phrase
literals out of Go code. Cover probe-first continuation: a new batch probes once
before a future reset without charging the skipped wait or a retry, the claiming
batch never probes twice, and a later batch probes again over a stale claim.
Verify that reviewer quota recovery stays daemon-wide, schedules at the trusted
reset or the ten-minute fallback, probes once after a daemon restart, and that a
managed parent observing between a successful probe and the next reviewer launch
keeps the same request and its remaining budget. Check both restart during the
pause and expiry after recovery.

E2E tests exercise multi-session behavior such as continuing a previous run, batch orchestration, and subagent permission boundaries. They require the `e2e` build tag and are slower than smoke tests.

Implementation pull-request lifecycle changes must keep the production-path
regression slice green with
`go test ./internal/batch ./internal/cmd ./internal/portal`. This slice covers
merged completion precedence, recoverable awaits, continuation re-evaluation,
retained review evidence, and portal projection. Wait admission is restricted to
current-head CI queued/running, a confirmed in-deadline delegated-review request
(which counts as active from delivery, before the reviewer starts), or a
recognised provider usage limit with quota-reset polling. The suite also pins
failure for absent PRs, idle/generic gates, stale heads, lookup/state errors, and
the historical exhausted in-session relaunch allowance. The AFK continuity contract replays same-head review
re-requests through scheduler waits: three feedback relaunches exhaust the
allowance, but a current-head approval still resumes merge work. It also replays
the approval override: a contradicted daemon approval is relaunched and ended
like requested changes, a pushed fix is reviewed on its new head, and the #2985
report still merges. It replays owned work the implementor cannot resolve (merge
work, CI repair, a blind round, same-head informal feedback): each ends
`REMEDIATION_BUDGET_EXHAUSTED` naming its gate, while a repaired CI head still
merges and merge-conflict repair still waits. Runs an earlier binary parked in
those holds are seeded through the row driver's awaiting observation and must end
without a relaunch.
Scheduler coverage must show that legitimate awaits release execution
capacity, keep dependents queued, and resume automatically when external work
resolves and a slot is available. Portal aggregation remains `Reviewing` while
an associated review run is active, whether the implementation's runtime phase
is waiting or running.

`TestManagedReviewLifecycle_ProductionPathRecoversAndReleasesDependency` in
`internal/batch` is the focused vertical slice for request delivery, waiting,
restart recovery, same-RunID continuation, verified merge observation, and
dependent release. Its cancellation companion verifies that explicit abort
terminalizes the run and revokes recovery. Durable review publication and
canonical evidence migration remain covered at their daemon and registration
seams; run those focused package suites without cache when changing either
boundary.

The [AFK exit baseline](afk-exit-regression-baseline.md) distinguishes retained
historical exits from removed cumulative restrictions. Regression coverage must
show that stale/exhausted/corrupt repair ledgers cannot veto fresh execution;
reviewer failures remain retryable beyond three launches with backoff and single
publication; standalone CI permits pending checks after 30 but before 60 minutes,
preserves same-head counters, and resets on a new head or fresh invocation.
Quota coverage must include completed-poll accounting across executor/scheduler
reconstruction, downtime/capacity clock jumps, the final boundary probe, zero and
positive configured ordinary retries, invalid-accounting fallback, independent
sibling outcomes, and cancellation. Quota estimate normalization must preserve
existing recovery grace; CI deadlines and the remaining review budget remain
enforced. Terminal
failure payloads carry no active `await`, `await_reason`, or `gate` markers.

```bash
SANDMAN_TEST_PROVIDERS=opencode \
  go test -tags e2e -timeout 30m ./internal/cmd -run PRFlow
```

For the full `-run TestPresetMatrixHarness` suite (every scaffold preset —
`go`, `node`, `dotnet`, `elixir`, `rust`, `java`, `ruby`, `python`,
`generic`), use `-timeout 90m`: each preset pays a fresh `podman build`
of the scaffolded image. The script `scripts/run-preset-matrix.sh` applies
that budget automatically.

Each real-agent preset-matrix CLI invocation allows up to 15 minutes for live
provider latency. Its deadline is capped by the remaining suite deadline minus
30 seconds for cancellation and cleanup. This avoids cutting off an actively
progressing agent after five minutes while retaining a bounded per-run budget;
the exhaustive E2E tier still uses its canonical 90-minute timeout.

## Gated scenarios

Expensive scenarios are selected with `SANDMAN_E2E_GATES`. The value can be a single scenario, a comma-separated list, `all`, or `*`. Only the `batch` gate's `TestRunBatch_EndToEnd` and the `base_branch_feature` test run without a build tag; every other gated test, including the `batch`-gated claude preset and context-rollover tests, lives in `//go:build e2e` files and also needs `-tags e2e`.

### Scenario reference

| Scenario | Package | Test selector |
|----------|---------|---------------|
| `batch` | `internal/batch` | `TestRunBatch_EndToEnd` |
| `continue_multi` | `internal/cmd` | none: no gated test currently references this scenario |
| `badge` | `internal/cmd` | badge scenario tests |
| `pathlen` | `internal/cmd` | path-length scenario tests |
| `batch_id_rules` | `internal/cmd`, `internal/portal` | `TestBatchIDRules_*` |
| `preset_matrix` | `internal/cmd` | none gated by this constant; the e2e-tagged preset-matrix harness (`preset_matrix_harness_e2e_test.go`) runs through `scripts/run-preset-matrix.sh` |
| `base_branch_feature` | `internal/batch` | `TestRunBatch_BaseBranchFeature_CutsWorktreeFromFeatureBranch` |
| `review_daemon` | `internal/cmd` | `TestReviewDaemonE2E_CannedReviewerTriggerToPost` |
| `lifecycle_commands` | `internal/cmd` | `TestLifecycle_*` |
| `review_wait` | `internal/cmd` | `TestReviewWaitStabilization_*` |

All scenarios except the untagged `batch` and `base_branch_feature` tests
require `go test -tags e2e`.

```bash
# Single scenario
SANDMAN_E2E_GATES=batch go test -timeout 30m -run TestRunBatch_EndToEnd ./internal/batch

# Multiple scenarios (tagged tier)
SANDMAN_E2E_GATES=batch,badge,review_wait \
  go test -tags e2e -timeout 30m ./...

# All scenarios
SANDMAN_E2E_GATES=all go test -tags e2e -timeout 90m ./...
```

## Scripted OpenCode E2Es (`SANDMAN_RUN_AGENT_E2E`)

The preset matrix, remediation and managed review scenarios run the real pinned
OpenCode CLI against the scripted provider, without a subscription or login:

```bash
SANDMAN_RUN_AGENT_E2E=1 SANDMAN_TEST_PROVIDERS=all SANDMAN_E2E_GATES=all \
  go test -tags e2e -timeout 90m ./...
```

Install `@opencode/cli@2.5.1` (the pin in `scripts/release_scenarios.json`) and
use rootless Podman for the matrix. The host-agent scenarios verify the CLI version and run
on Linux in a loopback-only network namespace. Direct runs use `unshare` and
`ip` to isolate these tests when they are not already running on loopback only.

### Local live-provider diagnostics

Only run these explicitly, outside CI, with local credentials and Podman:

```bash
make test-local-e2e                              # every local-live scenario, in turn
make test-local-e2e PROVIDER=opencode-claude-agent  # one scenario
bash scripts/local_live_provider.sh opencode     # the same, without make
```

`make test-local-e2e` delegates to `scripts/local_live_provider.sh`, which runs
every provider of `scripts/release_scenarios.json` that has a `local_live_model`
in manifest order, and `PROVIDER=` (`opencode`, `claude` or
`opencode-claude-agent`) narrows it to one. The script refuses to run when `CI`
or `GITHUB_ACTIONS` is set (exit 2), checks every CLI the provider `requires`
against its own pin before the first scenario spends quota, runs the remaining
scenarios when one fails, and then exits 1 naming the failed providers.

| Provider | Scenario | Needs |
|----------|----------|-------|
| `opencode` | `TestPresetMatrixHarness_GenericRunExecutesRealTask` | OpenCode at the pin |
| `claude` | `TestPresetMatrixHarness_RealClaudeAgentReuseSession` | Claude Code at the pin and Claude authentication |
| `opencode-claude-agent` | `TestPresetMatrixHarness_RealOpenCodeClaudeAgent` | both CLIs at their pins and Claude authentication |

OpenCode exports credentials from its standard data directory with the pinned
CLI and imports them into a test-owned HOME, without copying session history.
The default `opencode/big-pickle` can run without credentials or `auth.json`;
authenticated model overrides need credentials in the v2 store. Claude uses
`~/.claude/.credentials.json` or `CLAUDE_CODE_OAUTH_TOKEN`. Live diagnostics
can consume quota and can use `SANDMAN_TEST_MODEL_OPENCODE`,
`SANDMAN_TEST_MODEL_CLAUDE` or `SANDMAN_TEST_MODEL_OPENCODE_CLAUDE_AGENT`
(default `claude-agent/claude-haiku-4-5-20251001`). None of these commands
contributes release evidence. Provider selection `all` and the local full
regression do not opt into live traffic. The exception in the
`Full Regression - Linux` workflow is the release review smoke.

The `opencode-claude-agent` scenario initialises a Podman repository with
`init --agent opencode --install-agents opencode,claude`, asserts both install
lines and the `installed-agents` header (and no `default-agent` header), runs
`run --model claude-agent/<haiku>` on the canonical real task, and asserts that
`session.json` records the `opencode` provider. Export `CLAUDE_CODE_OAUTH_TOKEN`
(from `claude setup-token`) to also assert that the container received it as a
bare `--env CLAUDE_CODE_OAUTH_TOKEN` and that its value is in no `podman`
command line (recorded by a wrapper on `PATH`) and no file under `.sandman/`.

The CI-safe contracts run in ordinary CI without any live traffic.
`scripts/local_live_provider_test.go` covers the make target, the CI refusal,
the in-turn and `PROVIDER=` selection, the per-CLI pin preflight and failure
reporting against fake host tools. In `internal/batch`, the seam tests for the
borrowed Claude auth (`TestBuildStartOptions_OpenCodeClaudeAgentModelBorrowsClaudeAuth`
and its negatives) and the image refusals
(`TestRunBatch_RefusesAnOwnedProviderModelWhoseOwnerIsNotInstalled` and the
preflight test) use fakes.

### Blind and delegated review acceptance

`TestBlindReviewManagedRun_DefaultUsesRealChildSession` and
`TestBlindReviewManagedRun_ConfiguredCommandPostsTriggerWithoutChild` run the real
OpenCode implementor through a managed command and worktree sandbox, against a
recording local GitHub fixture and scripted model. They use an isolated
credential-free HOME and session database. The blind case checks an actual child
session and compares its authoritative review input byte-for-byte with the daemon
prompt. Native delegation may deliver that input directly or through a minimal
file-pointer handoff; the latter must read the rendered prompt before reviewing.
The configured-command case checks a single trigger and no child review.
Credential-free skill contracts cover both delivery forms, native delegation
without an agent CLI/service, and refusal when fresh isolated delegation is
unavailable.

The `internal/reviewpub` host tests run the shipped prompt and publication helpers
against a credential-free fake `gh` that models a managed sandbox: one that blocks
every GraphQL-backed call (REST only) and one that appends a separator and a known
footer line to each published comment, alone and combined. They pin the REST
fallback (selected by a lazy probe, never by host name), the single-post rule, the
one tolerated host footer block against a table of rejected mutations (a Go and
helper parity check keeps the two footer lists identical), and that the delegated
review gates keep reading daemon publications strictly. The approving-report
corpus is re-asserted with and without the footer. Run helper changes through
`shellcheck --severity=warning`, as `make workflow-check` does for every `.sh`.


### Code-review evaluations

`scripts/review_skill_eval.py` evaluates reviewer behavior in two layers and
writes one `results.json` with the model, CLI version, every attempt and a
per-case summary:

- **isolated** runs the `sandman-code-review` skill text against
  self-contained fixtures: the ten cases under
  `internal/skill/sandman/code-review/evals/` and the #3083 regression
  snapshots under `scripts/review-evals/isolated/` (rounds 1, 2, 4, 6, 8 and
  9, and an incomplete-history control);
- **production** reviews pinned historical checkouts of #3083
  (`scripts/review-evals/production/`). Sandman's own code installs the skills
  into an isolated HOME, renders the reviewer prompt from the template,
  acceptance criteria and authoritative history, and the reviewer must load
  the skill and write `decision.md`. The reviewer gets read tools, the
  precomputed diff and permission to write only `decision.md`; it cannot run
  shell commands, so executed checks are out of scope.

Every attempt passes the mechanical report-contract check (the same check the
daemon records in `review-contract.json`) and, for production, the read-only
and skill-load checks. An independent grader call judges the reasoning
against the case rubric. `TIMEOUT`, `PROVIDER_LIMIT`, `NO_DECISION` and
`ERROR` are reported separately and never count as passes. Every attempt has to
pass, except in the release smoke suite, which votes (see below). Attempt
directories keep the prompt, the decision, the grade and a sanitized event
trace without tool output.

Results cost provider quota, so the harness keeps them: without `--output` each
run gets a new directory under `$XDG_DATA_HOME/sandman-review-evals` (normally
`~/.local/share`), it prints that path first, and it refuses a temporary
directory such as `/tmp` or `/run/user`, which a reboot or logout empties, and an
`--output` that already holds files. Every attempt is written as it finishes, so
an interrupted run keeps what it paid for. Do not delete a run directory to
restart: start a new run and select the missing cases with `--case`.

`SIGINT`, `SIGTERM` or `SIGHUP` stops the model calls, records the unfinished
attempts as errors and removes the temporary HOMEs with their login copies. After
`SIGKILL` nothing can clean up: delete the leftover `reviewer-*` and `grader-*`
directories under `$TMPDIR` yourself.

```bash
python3 scripts/review_skill_eval.py --layer all \
  --source-repo . --repeat 3
# Local only, with your OpenCode credentials and another model:
python3 scripts/review_skill_eval.py \
  --model 'openai/gpt-6.2-sol#high' --import-host-credentials --case pr-3083-round-2
# Local only, through the Claude Code login (reviewer and grader):
python3 scripts/review_skill_eval.py --layer all \
  --source-repo . --model claude-agent/haiku --import-host-credentials
# Check that the stale customized template from #3083 is now refused:
python3 scripts/review_skill_eval.py --layer production \
  --source-repo . --template scripts/review-evals/templates/stale-customized-2026-07-22.md
```

`claude-agent/*` models run through the Claude Code CLI, which reads its login
from `HOME`. With `--import-host-credentials` the harness declares the model in
the isolated OpenCode configuration and places a private (mode 0600) copy of
only `~/.claude/.credentials.json` in each temporary HOME; the copy is deleted
with the run and never reaches the output directory. A login that expires
within two hours is refused, so the copy never has to refresh it and cannot
invalidate the host login: start `claude` to renew it first. Append the
repository's `review_variant` to the model, such as `claude-agent/opus#high`,
so the evaluation exercises the reviewer that actually reviews.

Release CI runs only a smoke suite: the `review-smoke` job of the release
regression workflow runs `--suite smoke`, the isolated cases listed in
`scripts/review-evals/smoke.txt`, on the pinned OpenCode model (`opencode/deepseek-v4.1-flash-free`), and the
release gate requires it. Trusted release runs pass the repository's
`OPENCODE_API_KEY` to the reviewer and grader only. A missing key fails those
runs with an explicit error. PR release validation remains anonymous, and
scripted E2Es do not receive the key. CI still refuses other models and host
credential imports. Authentication and provider limits fail the job; after
resolving the cause, rerun the failed job. The job starts only after every
regression tier passes, because OpenCode has refused these runs after about five
in a day. When a tier fails, the review smoke is skipped and the release gate
fails; rerunning the failed jobs runs both.
Keep a case in the list only while it passes consistently with that model.

Model answers vary between runs of the same commit, so in this suite two equal
votes decide each scenario:

- A scenario passes after two `PASS` attempts and fails after two `FAIL`
  attempts. A third attempt runs only to break a tie. Each attempt uses fresh
  reviewer and grader sessions, and votes `PASS` only when its own grade and
  its own contract check both pass. A decision that lacks a required section is
  a `FAIL` vote.
- `TIMEOUT`, `PROVIDER_LIMIT`, `NO_DECISION` and `ERROR`, which includes
  authentication failures and a stopped run, are not votes. Such an attempt
  ends its scenario as `INCOMPLETE` without another attempt.
- The suite passes only when every scenario passes. Scenarios share the
  `--workers` pool; the attempts of one scenario run one after the other.
- `results.json` adds `scenarios`, with the `outcome`, ordered `votes` and
  `reason` of each one, and `totals`, which counts scenarios apart from
  attempts. Outvoted attempts stay in `results` and keep their directories, so
  read them even when the suite passes.
- `--repeat` is refused and reported as `null`. To study one case, use it with
  `--case` instead of `--suite smoke`.

A passing suite takes two or three attempts per scenario, so it costs two to
three times the provider quota of a single pass.

The complete suite, including the #3083 snapshots and the production path, is
a local run with a frontier reviewer, because pull requests are reviewed with
frontier models. Run it before changing the code-review skill or the review
prompt, and fix the instructions, not the rubric, when a case fails:

```bash
python3 scripts/review_skill_eval.py --layer all \
  --source-repo . --model 'claude-agent/opus#high' --import-host-credentials \
  --timeout 900 --production-timeout 2700 --workers 2
```

`python3 scripts/review_skill_eval_test.py` covers the harness hermetically
with a fake CLI.

The free tier refuses a request whose `read` tool is denied, and reports it as
`provider.free-limit` ("Free usage limit reached"), the same as a real quota
([anomalyco/opencode#51241](https://github.com/anomalyco/opencode/issues/51241)).
The grader and isolated reviewers therefore allow `read` for one path that never
exists. If every text-only call is refused within seconds while production
reviewers still run, check this rule before waiting for a quota reset.

## Cleanup after interrupted tests

Smoke and e2e tests can create worktrees, containers, batch directories, temp directories, and shim state. If a run is interrupted before cleanup executes, remove residue with `sandman clean --all` (or pick a specific mode flag from the recipes below — bare `sandman clean` is a hard error).

Keep Git cleanup scoped to the temporary worktree being removed. Never run repository-wide `git worktree prune` from a test or agent sandbox: its `.git` directory may be shared with host worktrees whose recorded paths are not visible in the sandbox.

```bash
# Preview what would be removed
sandman clean --dry-run --orphaned

# Remove orphaned test batch directories
sandman clean --orphaned

# Recover stale run state and clean active batch resources
sandman clean --stale

# Full cleanup
sandman clean --all
```

For stranded worktrees, see [`sandman stranded`](../usage/commands.md#sandman-stranded) or use [`sandman clean --all`](../usage/commands.md#sandman-clean) (or a specific mode flag).

## Deeper test infrastructure

For hermetic `gh` shims, fast-mode blocking shims, short Unix-socket paths, canonical test env vars, parallel test rules, and portal live-run invariants, see [Test Infrastructure](test-infrastructure.md).

## Quality gate and main ruleset

`quality-gate` runs with `always()` after `opencode-canary`, `security`,
`workflow-validation`, `static-analysis`, `contracts`, `build-linux`,
`portal-continuity-browser`, `goreleaser`, and `semantic-pull-request`.
Only success is accepted, except the intentional skipped title check on a main
push. The Linux build is a direct dependency. macOS runs only in Native
Compatibility release validation and is not a required PR or main-push check. The snapshot uses
Go from `go.mod` and GoReleaser v2.10.1 to package all four configured platforms
on PRs and main pushes. It never publishes a release.

Jobs are bounded at 25 minutes (build), 20 (packaging), 15 (browser), 5 (title),
and 2 (aggregate), keeping the parallel required path within the managed
30-minute observation budget under normal runner availability. Queue delays
remain outside job timeout control. PR events include opened, synchronize,
reopened, and edited, with no target-branch filter. Concurrency cancels only
superseded runs of the same PR; each main push has an independent group.

Run `go test ./scripts` for workflow contracts and the hermetic evaluator tests.
Those tests execute the same `scripts/quality_gate.sh` used by Actions with
failed, cancelled, skipped, absent, and unknown dependency results. Ordinary PR
CI retains the opt-in provider/smoke/E2E exclusions and existing runtime guards.

### Verify the main ruleset

GitHub protects the default branch with the ruleset "Branch Protection" (id
27134860). [`.github/rulesets/main.json`](../../.github/rulesets/main.json) is an
export of it: the file records the live settings, and editing it changes nothing
on GitHub.

Last verified on 2026-12-22, with an administrator credential:

- The ruleset is active and has no bypass actors, so it also applies to
  administrators.
- `main` cannot be deleted or force-pushed, and changes reach it only through a
  pull request. The required approval count is 0, so no approving review is
  required. `require_extra_approval_for_unattributed_changes` adds one only when
  that count is above 0.
- A pull request must be up to date with `main` and pass every check that the file
  lists under `required_status_checks`, each reported by GitHub Actions.
- It is the only branch ruleset in the repository, and `main` has no legacy branch
  protection.

To compare the file with the live ruleset, run this read-only command from the
repository root. It needs `gh` and `jq`:

```bash
gh api repos/rafaelromao/sandman/rulesets/27134860 |
  jq -S 'del(.id, .node_id, .source, .source_type, .created_at, .updated_at, .current_user_can_bypass, ._links)' |
  diff .github/rulesets/main.json -
```

No output means that they match. The filter removes what the server adds:
identifiers, source, timestamps, links and the reader's own bypass state. The
fields that remain are the ones GitHub accepts to create or update a ruleset.
GitHub returns `bypass_actors` only to a credential with write access to the
ruleset, so a difference in that field alone can mean missing access.

The command reads one ruleset. To find protection from another source, run:

```bash
gh api repos/rafaelromao/sandman/rulesets --jq '.[] | select(.target == "branch") | [.id, .name, .enforcement]'
gh api repos/rafaelromao/sandman/rules/branches/main --jq 'map(.ruleset_id) | unique'
gh api repos/rafaelromao/sandman/branches/main/protection
```

The first two must name only this ruleset. The last one must fail with
`Branch not protected`. If it prints settings, `main` also has legacy protection;
any other error means that the credential does not have enough access to check.

To change the ruleset:

1. For a new required check, first let a pull request report it. Its context is
   the job's `name`, or the job's key when it has none. The pull request page
   shows `CI / quality-gate`, but the context is `quality-gate`; a ruleset that
   requires the longer name waits for a check that never reports. Matrix jobs and
   jobs that call a reusable workflow report composed names, such as
   `security / security`; the tests accept neither as a required check.
2. A repository administrator edits the live ruleset in GitHub Settings (Rules /
   Rulesets) and keeps every other rule. Afterwards, confirm that a pull request
   with a failed required check cannot merge.
3. Export the ruleset again and commit the file with a new verification date in
   this section:

   ```bash
   gh api repos/rafaelromao/sandman/rulesets/27134860 |
     jq -S 'del(.id, .node_id, .source, .source_type, .created_at, .updated_at, .current_user_can_bypass, ._links)' \
     > .github/rulesets/main.json
   ```

A pull request that renames or removes a required job needs steps 2 and 3 before it
can merge: until the ruleset changes, GitHub waits for the old check, and until the
file changes, `go test ./scripts` fails because the `CI` workflow no longer has a
job for that check. This test works offline, so it cannot detect a change made on
GitHub.

If the ruleset is ever deleted, an administrator can import the file under Rules /
Rulesets to create it again. The new ruleset gets another id; update it in this
section. Do not import the file to change a ruleset that exists.

### Separate CI validation and reports

`make check` validates without editing files; use `make fmt` explicitly to fix
formatting. CI uses the same `fmt-check`, `build-check`, `vet`, `staticcheck`,
`contracts`, `test-ci`, and `test-browser` commands. Local `make test` retains
all default race tests, including browser tests when Chromium is available.

The aggregate additionally requires `static-analysis` and `contracts`. Existing
platform status names and required protection contexts remain unchanged. Static
analysis, contracts (including the ADR index and skill hygiene), Linux/macOS
build/race tests, Portal browser scenarios, and snapshot packaging run in parallel.
Only the browser job installs Chromium. `scripts/portal_browser_tests.txt` lists
all required Chromium-backed tests (continuity, subject switching, page rendering,
and visual layout). `test-browser` enables the `visual` build tag and requires a
browser; `test-ci` excludes that same exact inventory. A Go AST contract checks
the inventory against browser helper callers, preventing silently skipped scenarios.
The built-binary Portal tests keep their separate
`SANDMAN_RUN_PORTAL_BINARY_E2E=1` opt-in and stay out of default PR coverage;
release regression sets it, so the unit tier runs them as required scenarios. Node remains installed in both platform
jobs so production-module tests and JavaScript assertions remain in the race suite.

Linux retains Podman with runc and its runtime probe. Default container tests are
mixed with hermetic tests in the command, batch, and sandbox packages; tests using
real containers and cancellation must remain in the Linux race tier until an
explicit inventory and tier migration preserves them. Provider, smoke and real-agent
opt-ins remain disabled on PRs. No additional API-quota tests are introduced.

`scripts/ci_report.sh` captures raw logs, Go JSON events, a structured JSON report,
and Markdown under `reports/`, preserving command failure status. Job summaries
identify category, failing package/test, artifact name, and elapsed seconds;
compiler/setup failures refer to the raw log. Artifacts upload with `always()`.
The `publish-reports` action uploads them and adds a note when the validation ended before it reported.
Packaging retains `dist/` and points to GoReleaser diagnostics. Snapshot and release
both use Go from `go.mod` and GoReleaser `v2.10.1` for four-platform archives.

Steps that several jobs share are composite actions in `.github/actions/`. Actionlint
checks how a workflow calls such an action, but not the steps inside it. The shell
steps of an action therefore only run `scripts/*.sh` files, which `make workflow-check`
passes to ShellCheck, and `go test ./scripts` rejects any other shell command. A
contract test that reads workflows must also see the steps inside the actions they
call: use `automationFiles` or `withLocalActions` in `scripts/composite_actions_test.go`.

Race jobs have a 25-minute limit (tests 20 minutes); static/contracts/browser have
15-minute limits, packaging 20, and aggregate 2. Measure the first PR's elapsed
critical path including setup and artifact upload against the managed 30-minute
CI-wait budget; local timing alone cannot verify hosted Linux/macOS duration.

Security and workflow validation are mandatory dependencies of `quality-gate`.
Run `make security-check workflow-check` with the pinned tools on PATH
([Pinned scanners and validators](#pinned-scanners-and-validators)). The reusable security
workflow also runs every Monday and manually; inspect Scheduled Security in
Actions for failures. Scanner errors fail closed. Public output lists only each
finding's commit, path, rule and line, validated against a strict whitelist, and
never the matched text, secret, author or commit message; reproduce locally with
`make security-secrets` to investigate
([Secret scan fixtures and diagnostics](#secret-scan-fixtures-and-diagnostics)).
No scanner artifacts are uploaded. The reviewed baseline contains 28 exact historical false positives in Portal
run/batch identifier fixtures (`.github/security-exceptions.json`), owned by
rafaelromao and expiring 2027-03-21. No actual secrets are accepted. Never regenerate a baseline
to accept new findings. Secret exceptions require an exact Gitleaks fingerprint,
owner, rationale and ISO expiry date; the gate warns 30 days before an exception
expires and fails on an expired or invalid one, naming it
([Secret scan exceptions](#secret-scan-exceptions)). Reachable
vulnerabilities must be fixed, with no blanket vulnerability suppression.
Dependabot opens weekly Go module and Actions updates, also for the actions that
`.github/actions/` pins; review those updates and
retain full action commit pins with readable version comments. The retired
upstream OpenCode GitHub comment action is not used by Sandman; `/oc` and
`/opencode` no longer trigger a workflow in this repository. OpenCode v2
regression and Review Smoke validation remain independent of that integration.
Release automation
retains write permissions; validation defaults to contents read and semantic title
validation gets pull-request read. Existing protection contexts remain in place.

The Go language minimum is 1.26; `toolchain go1.26.12` selects a patched
standard library for normal builds; `.go-version` selects the same patched
toolchain explicitly in setup-go, `make fmt`, `make fmt-check` and security scans
([Default check](#default-check)). Keep automatic
toolchain selection enabled. Staticcheck retains its isolated Go 1.26.0 runner
for export-data compatibility; it does not build release binaries. The
[main ruleset](#verify-the-main-ruleset) also requires `workflow-validation`
explicitly.

### Pinned scanners and validators

`scripts/pinned_tools.txt` is the only file that holds the govulncheck, Gitleaks,
Actionlint and ShellCheck versions. The workflows install from it, and
`make contracts` rejects a second copy of a version in a workflow or a
development page. To install the Go tools locally, run:

```bash
bash scripts/pinned_tools.sh install govulncheck gitleaks actionlint
```

The script installs ShellCheck only on a Linux x86_64 GitHub runner. Elsewhere,
install the pinned version from the
[ShellCheck releases](https://github.com/koalaman/shellcheck/releases).

Dependabot does not read the file. Instead, the Tool Drift workflow compares each
pin with the latest version every Monday: the Go tools with the module proxy,
ShellCheck with its GitHub releases. It only reports. No pull request runs it, no
required check depends on it, and it opens no issue or pull request. Run it by hand
in Actions, or locally with `bash scripts/pinned_tools.sh drift`, which needs an
authenticated `gh`. A failed run has one of two results:

- **Newer version** (status 1) names each tool that has a newer version. The run
  fails every week until the pin is bumped.
- **Check incomplete** (status 2) means that at least one tool could not be
  compared, for example because the network failed. This is not drift: run the
  workflow again, or correct the file if the log says that a pin has no valid
  version. The run still lists the newer versions that it found.

GitHub notifies the person who last changed the schedule in the workflow file or
last enabled the workflow, if that person's notification settings include failed
workflows. Otherwise, inspect Tool Drift in Actions. GitHub disables schedules in a
public repository after 60 days without repository activity; enable the workflow
again in Actions.

The check does not see a new major version of a Go tool, because that version has
another module path.

To bump a tool, change its line in the file and run `make workflow-check`,
`make contracts` and `make security-check` with the new version on PATH. The
ShellCheck line also holds the SHA-256 of the `linux.x86_64.tar.xz` archive: take
it from the release page, and compare it with the file you download. The CI
install fails unless both match. Bump Gitleaks or govulncheck in its own pull
request, because a new scanner can change the findings.

### Chrome and Node versions

`.github/actions/setup-chrome/action.yml` is the only file that holds the Chrome
version. The browser job and the release tiers use that action, which installs the
version from [Chrome for Testing](https://googlechromelabs.github.io/chrome-for-testing/).
A new Chrome release therefore cannot break an unrelated pull request. To change
the version:

1. Take all four parts of the Stable version from the Chrome for Testing page.
2. Optionally test it on your machine: download it for your platform and run
   `SANDMAN_PORTAL_CHROMIUM="/path/to/chrome" make test-browser`.
3. Change `chrome-version` in the action and open a pull request. Its
   `portal-continuity-browser` job runs the browser tests with the new version.

No check reports a newer Chrome. Dependabot updates the action, not the browser,
and Tool Drift leaves Chrome out: Chrome gets stable updates so often that the
check would almost always fail. Update the version from time to time, for example
before a release, or when a Portal change needs a newer browser.

Every job that installs Node uses the same major version, and `go test ./scripts`
rejects a mix. The minor and patch versions are not pinned. The repository has no
`.node-version`, `.nvmrc` or `package.json` at its root, because `sandman init`
would read any of them as a sign of a Node project. To change the version, or to go
back to an earlier one:

1. Change `node-version` in every `setup-node` step of `go.yml`,
   `native-compatibility.yml` and `release-regression-tier.yml`.
2. Open a pull request. Its Linux jobs run the Portal tests, install the OpenCode
   CLI and run the canary with the new version.
3. Run Native Compatibility by hand on the branch, because its macOS build job
   also runs the Portal tests. The release tiers use the new version for the first
   time on the release branch.

The OpenCode CLI package runs an npm install script, and the CLI does not work
without it. npm 12 blocks install scripts by default. Before CI uses a Node release
with npm 12, change `scripts/install_opencode.sh` to allow that script.

### Secret scan fixtures and diagnostics

Gitleaks runs with its upstream rules unchanged (`.gitleaks.toml` only extends
the default ruleset) over the full history. A run or batch identifier such as
`<12-digit timestamp>-<4 hex>-<subject>` written as one literal next to a
key-like name (`Key:`, `runKey :=`, `batchKey:`) has the shape and entropy of a
credential, so the `generic-api-key` rule reports it. The fix is in the
fixtures, never in the scanner. Do not exclude test files, ignore `key` fields,
add `gitleaks:allow` (the gate runs with `--ignore-gitleaks-allow`), regenerate
a baseline, or widen `.github/security-exceptions.json`. Handle a real credential
through the security response process, not an exception.

**Fixture identity convention.** Build a fixture identity at run time; do not
write it as one literal.

- When the run ID grammar matters, compose it from its semantic parts:
  `fixtureRunID("42")` and `fixtureBatchID("42")` in `internal/portal` delegate to
  `runid.NewRunID` and `runid.NewBatchID` with a pinned instant and short ID, so
  the value is deterministic and realistic.
- When only distinctness matters, use a plainly synthetic label such as
  `fixtureLabel("historical", "42")`, and give it a name that says so.
- In an embedded script (Go raw strings run under Node), use
  `fixtureIds.run('42')` or `fixtureIds.batch('42')`. `sharedMockHelpers()`, the
  `portal.html` script runner and the Portal state runner provide `fixtureIds`,
  generated by `fixtureIDsJS()` from the same Go constants.
- Never reshape a real credential to get past the scanner, and do not rename
  production fields or identifiers for it.

`TestFixtureIDs_JSPreludeMatchesGoHelpers` keeps the script helper and the Go
helpers identical, and `TestFixtureIDs_ReproduceTheIdentitiesTheMigratedFixturesUsed`
pins that migrating a fixture changed no value. Some migrated files run only
under special conditions: `portal_subject_switch_repro_test.go` needs Chromium,
and the batch ID rules (`batch_id_rules_e2e_test.go` in `internal/cmd` and
`portal_batch_id_rules_e2e_test.go` in `internal/portal`) need `-tags e2e`. For
those, these two tests, `go vet -tags e2e ./internal/cmd ./internal/portal` and
the CI browser and e2e jobs are the evidence.

**Diagnose a finding.** Install the pinned scanner with
`bash scripts/pinned_tools.sh install gitleaks`, then run:

```bash
make security-secrets                                   # full history, exceptions applied (same scan as the gate)
make security-secrets SECRET_SCOPE=origin/main..HEAD    # only the commits you are about to publish
make security-secrets SECRET_NO_EXCEPTIONS=1            # raw: also report the reviewed exceptions
```

`security-secrets` shares the gate's scanner, configuration, exception policy,
`--redact=100` and `--ignore-gitleaks-allow`, and prints only the sanitized
`commit:path:rule:line` fingerprints. The scope and `--no-exceptions` options
exist only on this diagnostic target: `make security-check` and the workflow take
neither, ignore `SECRET_SCOPE` and `SECRET_NO_EXCEPTIONS` in the environment,
and always scan `--all`. A scope is validated as a single revision expression.
Both the gate and the unscoped diagnostic refuse a shallow clone, because a
shallow boundary attributes the whole tree to one commit and cannot match the
history fingerprints; fetch full history (`git fetch --unshallow`) or use a scope.

**Tests.** `make contracts` runs `scripts/security_policy_test.py` (exception
validation, the 30-day warning and the named errors, also through the gate with
stub scanners), `scripts/security_report_test.py` (the sanitizer),
`scripts/security_check_test.py` (the gate and diagnostic with stub scanners:
exit-code verdicts, fail-closed behavior, scope and environment handling, output
sanitization, and the pinned Go toolchain for the gate and the format targets with
a stub newer Go on `PATH`) and `scripts/security_scan_live_test.py`. The live suite drives
the production `secrets` path with the real pinned Gitleaks in disposable
repositories: convention fixtures pass, while canaries for `key`, `api_key`, a
provider token and the legacy run ID literal are still detected in the same
paths and contexts; a credential committed and later removed is still caught by
the full-history scan; `gitleaks:allow` and `GITLEAKS_*` variables do not
weaken the gate. `WorkingTreeRatchetTest` scans the checked-out tree (tracked and
unignored files) with the canonical configuration and no exceptions and requires
zero findings, so a credential-shaped fixture is caught before it is committed.
Set `SANDMAN_REQUIRE_GITLEAKS=1` to fail instead of skip when the scanner is
missing or is not the pinned version; the security workflow sets it, and a
contract test keeps it set.

**Reconcile after touching fixtures or exceptions.** In a full-history clone
(not a shallow one), run the diagnostic over the revisions you care about, each
with and without the exceptions:

```bash
make security-secrets SECRET_SCOPE=origin/main SECRET_NO_EXCEPTIONS=1   # raw findings on main
make security-secrets SECRET_NO_EXCEPTIONS=1                            # raw findings on every ref
make security-secrets SECRET_SCOPE=origin/main                          # main with the exceptions
make security-secrets                                                   # every ref with the exceptions
```

The invariant is that the raw `--all` scan reports exactly the fingerprints in
`.github/security-exceptions.json`, and the same scans with the exceptions exit
0. A raw finding that is not an exception is a new credential-shaped value:
rebuild that fixture from components. Never add an exception for it; exceptions
exist only for reviewed historical commits that cannot be rewritten, keep their
owner, rationale and expiry, and are not extended silently: renew them with the
procedure in [Secret scan exceptions](#secret-scan-exceptions).

The fixture convention removes the literal because matching a value's shape
predicts detection poorly. `generic-api-key` only reaches a value within five
characters of the keyword, and gofmt alignment padding moves the same literal in
or out of that window, so two identical-looking fixtures can scan differently.
`WorkingTreeRatchetTest` guards the checked-out tree; the other literals of that
shape that happen to escape detection are deliberately left alone, since the
ratchet fails the moment one starts matching.

### Secret scan exceptions

`.github/security-exceptions.json` lists the reviewed historical false positives
that the gate ignores. Each entry has exactly four nonempty string fields:
`fingerprint`, the exact Gitleaks `commit:path:rule:line`; `owner`; `rationale`;
and `expires`, an ISO date (`YYYY-MM-DD`). The gate rejects an entry from its `expires`
date (UTC) onwards.

The policy runs before the vulnerability scan and the secret scan. Its messages
name an entry by its 1-based position in the file and add its fingerprint only
when that passes the same whitelist as reported findings; they never print the
owner, the rationale or any other raw field text.

- When an exception expires within 30 days, the gate prints one `::warning::`
  line followed by one indented line per exception (position, fingerprint,
  expiry date and days left), and still passes.
- An expired or invalid exception fails the gate with
  `::error::Invalid or expired security policy: …` before either scan runs.
  From that date every pull request, main push, weekly scan and release
  publication fails until the exception is renewed or removed.

**Renew an exception.** The owner of the exceptions (rafaelromao, the
maintainer) decides every renewal: anyone may prepare the pull request, but the
owner reviews and merges it. Renew during the 30-day warning, not after the gate
has failed.

1. In a fresh full-history clone with the pinned Gitleaks on PATH, run the four
   scans under **Reconcile after touching fixtures or exceptions** in
   [Secret scan fixtures and diagnostics](#secret-scan-fixtures-and-diagnostics).
   The raw `--all` and `origin/main` scans must report exactly the listed
   fingerprints, and the scans with the exceptions must exit 0. Use a fresh
   clone: `--all` also scans a working clone's local branches and stash.
   Once an exception has expired, the scans with the exceptions stop at the
   policy and exit 1 before scanning. In that case run the two raw scans and
   steps 2 and 3, change `expires` (step 4), then run the two scans with the
   exceptions.
2. Inspect each fingerprint's line locally, and confirm that it is still a
   synthetic run or batch identifier or label in a test file, not a credential.
   Never paste the line into a pull request, issue or log; it is the text the
   gate redacts. This loop prints each fingerprint followed by its line:

   ```bash
   python3 -c 'import json; [print(e["fingerprint"]) for e in json.load(open(".github/security-exceptions.json"))]' |
     while IFS=: read -r commit file rule line; do
       echo "== $commit:$file:$rule:$line"
       git show "$commit:$file" | sed -n "${line}p"
       git merge-base --is-ancestor "$commit" origin/main || echo "   NOT REACHABLE FROM origin/main"
     done
   ```

3. Confirm that history keeps every commit: the loop must print no
   `NOT REACHABLE FROM origin/main` line.
4. Change only `expires`, to at most 90 days after the date of this
   re-verification, and update the expiry stated in
   [Separate CI validation and reports](#separate-ci-validation-and-reports).
   Keep every fingerprint, owner and rationale, the order and the number of
   entries.
5. In the pull request, record the re-verification date, the scanner version,
   the finding counts and that the raw scans match the list exactly, never the
   matched text.

Otherwise, stop the renewal when a step fails. Remove a fingerprint that the raw
scan no longer reports, and rebuild the fixture behind a new finding instead of
adding an exception, each in its own reviewed change. The 90-day horizon matches
the original review window. The exceptions cover history that cannot change, so
their expiry exists only to repeat this review, and the warning covers the last
third of each cycle. A longer horizon is the owner's decision.

### Go coverage rollout

The existing Linux and macOS `test-ci` race runs each collect an atomic Go
profile. There is no second complete test run. `coverage-linux` and
`coverage-macos` artifacts contain the raw profile, package statement totals,
changed-line result, head/base SHA, and policy decision in JSON and Markdown.
Profiles are never summed across platforms; duplicate blocks within a profile
are counted once. These measurements do not measure Portal JavaScript or
browser coverage. The dedicated browser gate and Node tests retain ownership.
Preserve behavioral tests.

`python3 scripts/coverage_report.py --platform linux` reproduces the report after
`make test-ci`. Locally it compares HEAD with its parent; in PR CI it compares
the merge base of the actual PR base SHA and tested merge SHA, including stacked PRs.
CI retains GitHub's synthetic merge checkout so validation covers integration with
the target branch. Reports identify the exact tested SHA.
Main pushes compare with their before SHA. Deleted lines are excluded. Renames
are conservatively treated as deletion/addition, including unchanged executable
lines at the destination. Changed executable lines mean changed lines intersecting
Go coverage block spans, not AST statement counts; comments or braces inside a
block span can therefore be included. Overlapping spans require every block to
be covered. No intersecting executable changes gives n/a, never 0% or 100%.

The baseline is a same-platform artifact from a successful CI main push at the
exact comparison SHA. Stacked bases without such artifacts explicitly report
baseline unavailable; there is no fallback to an unrelated main baseline.
Expired artifacts and API failures also report unavailable. The first rollout
runs establish the measured baselines; no repository-wide floor is imposed.

`.github/coverage-policy.json` starts in `report` mode. The 80% changed-line
proposal and 1 percentage point protected-package regression tolerance are
calibration candidates, not approved requirements. Advisory findings exit zero
so Sandman's overall check rollup continues to work. To enable enforcement,
review the platform baseline reports and CI timings, agree thresholds in a PR,
set `approval_url` to that review and change `mode` to `enforce`. Then violations
(including missing baselines) fail the platform job and existing aggregate gate.
No new ruleset context is needed. Legacy low coverage alone never fails policy.

Protected packages are events, batch, review, daemon and sandbox. Exemptions
require `package`, exact package `source_tree`, `expires_on` (ISO date), a concrete
`reason`, and HTTPS `review_url` in the policy file. Compute the package tree with
`git rev-parse HEAD:internal/events` (substitute the package). Unlike a containing
commit SHA, this can be recorded before committing the policy. Source changes
invalidate it; unchanged code remains exempt only through its expiration date.
They waive only that package regression, not changed-line policy or missing
baseline evidence. Require maintainer review for policy
and exemption changes. Prioritize behavioral ownership, recovery, event
projection and cancellation tests over tests written only to increase coverage.

Coverage reporting runs after failed tests when a profile exists. Reports mark
`collection_status`; only `success` profiles with matching schema, platform and
tested SHA qualify as baselines. Failed/unverified collections are diagnostic
only. CI explicitly grants read access to Actions artifacts; signed download
redirects discard the GitHub authorization header.

### Publication authorization

Release publication uses same-invocation reusable workflows from the exact main
commit: CI (including security, coverage policy and four-platform snapshot), Full
Regression (all manifest tiers), and Native Compatibility (all four platforms).
`Release / publication-gate` rejects any missing, skipped, failed or cancelled
result. No check name, external status, earlier workflow run or release-branch SHA
can authorize publication. GitHub's reusable-workflow dependency graph establishes
provenance; the gate also checks the caller repository, event, main ref, workflow
source SHA and candidate SHA. Do not replace these dependencies with status-name
lookups. A merged release commit always receives fresh validation, even if its
release branch passed. Workflow dispatch is permitted on main for recovery.

The [main ruleset](#verify-the-main-ruleset) sets
`strict_required_status_checks_policy: true`: concurrent merges require the PR to
be current with main before merging.
A merge queue would also require `merge_group` CI and title-gate support first.

Regular CI runs one tool-free `opencode run` invocation for `opencode-canary`
on Linux (60-second CLI deadline, three-minute job, no in-job retry). It uses the
release manifest's pinned CLI, a fresh home and a loopback-only network namespace
with the same scripted model for primary and auxiliary calls. The fixture must see the expected request, and
the real CLI must produce the expected JSON text without an error. The canary
remains mandatory but does not require a provider secret or test hosted-provider
availability or version acceptance. Diagnose a canary failure as a fixture,
installation, or CLI compatibility failure; it is not evidence of a hosted
provider outage.

The regular Linux build also runs three credential-free Podman fixtures:
`TestPermissionFakeAgentHomeIsolatedFromHostState` (the real container startup
path must not snapshot host agent state), `TestPythonBuildSecretIsTransient`
(the build secret never persists in the image) and
`TestContainerReadsOwnerOnlyRunFiles` (a run's container still reads the
owner-only event log, run log and archived run log). None makes a provider
request. Diagnostics are included as `container-permissions` in the existing
Linux build reports; the broader provider suites remain release-only.

The same required Linux build runs `TestBlindReviewDefaultContainerCompatibility`
as a separate, credential-free Podman scenario. It builds the generated default
Debian bookworm image's shared-tools layer and verifies its supported `gh 2.23.0`
and `jq 1.6` against blind-review prompt rendering and the publication transform.
The packaged GitHub CLI follows a two-page GraphQL cursor chain against a loopback
HTTPS mock using a disposable fixture token and CA; all other GitHub calls are
faked. No provider, live GitHub, or user credential is used. The focused image
stops after the generated shared package layer, omitting unrelated language,
agent, and mise downloads. Reports are written under `blind-review-container`
without adding a protection context. The existing `build (ubuntu-latest)` ruleset
entry remains the required context and is bound to the GitHub Actions integration;
no new context is introduced.

Python toolchain image builds mount an optional `github_token` build secret for
mise downloads and artifact-attestation verification. Image builders share the
same argument helper, which offers the token only to a Dockerfile that mounts
the `github_token` secret, as `--mount=type=secret,id=github_token` does; builds
of every other recipe never receive it. Token values never become build
arguments or image ENV.
The release runner supplies `MISE_GITHUB_TOKEN` independently of fake GitHub CLI
credentials. Local builds without a token still work subject to GitHub API limits.
Regular Linux CI tests the generated install instruction with a fake installer,
both with and without authentication, and checks that the secret is absent from
subsequent layers, runtime environment, and image history.

Maintainers can add the `release-validation` label to a same-repository PR to
run the full Linux release regression tiers before merging a release repair.
New commits rerun that opt-in validation. No test tier needs or receives
provider credentials.
