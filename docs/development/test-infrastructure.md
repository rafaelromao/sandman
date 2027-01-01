# Test Infrastructure

This page is for contributors modifying Sandman itself. For using Sandman, see [Get Started](../get-started/README.md) and [Using Sandman](../usage/README.md).

This is the advanced reference for Sandman's test harness. For the common commands and scenario gates, start with [Testing](testing.md).

## Canonical test env vars

| Var | Purpose |
|-----|---------|
| `SANDMAN_TEST_PROVIDERS` | Provider allowlist for smoke and e2e tests |
| `SANDMAN_RUN_SMOKE_E2E` | `1` opts in to smoke tests (with `-tags smoke` and a provider allowlist) |
| `SANDMAN_SMOKE_PREFETCH` | `1` prebuilds smoke images up front instead of on first use |
| `SANDMAN_E2E_GATES` | Stable e2e scenario identifiers; all but `batch`'s `TestRunBatch_EndToEnd` and `base_branch_feature` also need `-tags e2e` |
| `SANDMAN_TEST_MODEL_<AGENT>` | Per-agent model override for smoke and e2e tests |
| `SANDMAN_TEST_FAST` | Enables fast-mode behavior for blocking shims |
| `SANDMAN_RUN_AGENT_E2E` | Opt-in for real-agent E2E sub-tests |
| `SANDMAN_TEST_TIMEOUT` | Override `-timeout` for the preset-matrix runner script |
| `SANDMAN_FULL_REGRESSION` | `1` disables CI-only skip guards for the exhaustive regression |
| `SANDMAN_REQUIRE_PORTAL_BROWSER` | `1` makes portal browser tests fail instead of skip when no browser is found, and overrides their CI skip (`make test-browser`) |
| `SANDMAN_REQUIRE_GITLEAKS` | `1` makes the live Gitleaks scanner tests (`scripts/security_scan_live_test.py`) fail instead of skip when the pinned scanner is missing or a different version; set by the security workflow |
| `SANDMAN_PORTAL_CHROMIUM` | Path to the Chromium binary used by portal browser tests |
| `SANDMAN_RUN_PORTAL_BINARY_E2E` | `1` opts in to the portal log tests that build and run a real `sandman` binary (the test builds it; there is no prebuilt-binary override) |

Build tags select tiers: `smoke` (smoke tests), `e2e` (tagged e2e scenarios, which also compiles smoke files), and `visual` (portal visual tests). `make test-browser` runs the `visual`-tagged tests together with the untagged portal browser continuity tests listed in `scripts/portal_browser_tests.txt`.

When gate vars are unset, expensive tests should skip themselves instead of doing real work.

## Test-process timeout

Go's default `-timeout` is 10 minutes. Real-agent smoke and e2e sub-tests
each pay a real `podman build` of the per-preset image plus a real `opencode
run` invocation; the cumulative wall time of any one suite exceeds that
default. Always pass an explicit `-timeout`:

| Suite | Suggested `-timeout` |
|-------|----------------------|
| Default unit tests (`make test`) | 10m (Go default) |
| Smoke (single provider) | 30m |
| Smoke (full preset matrix) | 60m |
| E2E (single gate) | 30m |
| E2E preset-matrix runner (`scripts/run-preset-matrix.sh`) | 90m (default, override with `SANDMAN_TEST_TIMEOUT`) |

Without an explicit `-timeout`, a sub-test that exceeds the budget is killed
mid-run; the orchestrator surfaces this as `batch.ErrAborted` → exit code
130 "batch aborted by operator", which looks like an orchestrator bug but is
actually a test-harness timeout.

## Fast-mode blocking shims

Some e2e tests use blocking agent shims that simulate long-running agent behavior. When `SANDMAN_TEST_FAST=1` is set, those shims should wait on a wakeup file instead of sleeping for the full duration.

Use this helper inside shell shims that need fast mode:

```sh
fast_test_wait() {
    _duration="$1"
    _wakeup_dir="${WAKEUP_DIR:-}"
    if [ "${SANDMAN_TEST_FAST:-}" = "1" ] && [ -n "$_wakeup_dir" ] && [ -d "$_wakeup_dir" ]; then
        _deadline=$(($(date +%s) + _duration))
        while [ $(date +%s) -lt $_deadline ]; do
            if [ -f "$_wakeup_dir/wakeup" ]; then
                return 0
            fi
            sleep 0.1
        done
    fi
    sleep "$_duration"
}
```

Then use `fast_test_wait 600` instead of `sleep 600`.

The test owns `WAKEUP_DIR`, sets `SANDMAN_TEST_FAST=1`, and creates `$WAKEUP_DIR/wakeup` when the shim should return. For container-based shims, mount the wakeup directory into the container at the same path and pass `WAKEUP_DIR` into the container environment.

## Fake GitHub client

Go tests that need a `github.Client` in process use `githubtest.Client` and its capability adapters; see [Preserve dependency-injection seams](architecture-guidelines.md#preserve-dependency-injection-seams).

## Hermetic `gh` shims

E2E tests use a fake `gh` command to avoid calling the real GitHub API. The shim should respond to the subcommands the code path under test needs, with JSON shaped like the real command output.

Common subcommands:

| Subcommand | Purpose | Required response fields |
|------------|---------|-------------------------|
| `gh repo view` | Resolve repo owner/name, or its default branch with `--json defaultBranchRef` | `owner.login`, `name`; `defaultBranchRef.name` |
| `gh api repos/{owner}/{repo}/issues/{n}` | Fetch work item data | `number`, `title`, `body`, `labels`, `blocked_by` |
| `gh api repos/{owner}/{repo}/issues/{n}/events` | Fetch dependency events | Array of event objects, often `[]` |
| `gh pr list` | List change requests | `number`, `state`, `mergedAt`, `headRefName`, `headRefOid`, `baseRefName` (a merged change request without a readable base fails the Run as `merged-pr-base-mismatch` only when the code is not Implemented into the Run's `base_branch`, or that could not be checked) |
| `gh pr create` | Create a change request | Writes args/body to test-owned state, outputs a URL |
| `gh pr checks` | Check status | Text output used to simulate passing checks |
| `gh pr comment` | Post a review command | Text output |
| `gh auth token` | Fake auth token | Token string |
| `gh auth status` | Auth status | Text output showing logged-in state |

When dependency relationships matter, include the `blocked_by` JSON field. If there are no blockers, omit the field instead of returning an empty array unless the test specifically needs that shape.

For container-based tests, write the shim into the path visible inside the container and keep the same command contract.

## Short Unix-socket paths

When a test binds a Unix domain socket, use `testenv.MkdirShort(t, dirHint)` instead of `t.TempDir()`.

`t.TempDir()` can create paths that exceed Unix socket path limits on macOS. `MkdirShort` creates a short directory under `/tmp/` and removes it with `t.Cleanup`.

Use a readable `dirHint` prefix so `/tmp` dumps are easy to inspect:

| Area | Prefix |
|------|--------|
| Review tests | `sm-review-` |
| Daemon/socket tests | `sm-daemon-` |
| Batch/orchestrator tests | `sm-orch-` |
| Portal tests | `sm-portal-` |
| Abort/stop tests | `sm-abort-` or `sm-stop-` |
| Auto-mode tests | `sm-auto-` |

```go
func TestSomething(t *testing.T) {
    dir := testenv.MkdirShort(t, "sm-review-")
    sock := NewControlSocket(dir, NewBroadcaster())
    if err := sock.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }
    defer sock.Stop()
}
```

## Test Runs stay out of the real repository

`NewOrchestrator` takes its repository root from the working directory, and Go runs tests in the package directory. A test in `internal/batch` that starts a Run without its own repository therefore works in the checkout you are testing. Its files land in `internal/batch/.sandman`, and its worktree and branch are visible to every other checkout of that repository.

Call `chdirTempRepo(t)` first in any `internal/batch` test that starts a Run. It creates a short temporary directory, makes it the working directory and initializes a Git repository with an `origin` remote. It changes the working directory, so do not use it in a parallel test. A test that passes every path itself can use a temporary directory without changing the working directory.

`TestMain` in `internal/batch` guards this rule for the whole package:

- Before any test runs, the guard clears the repository-specific variables listed by `git rev-parse --local-env-vars`, including `GIT_DIR` inherited from Git aliases or hooks. It sets `GIT_CEILING_DIRECTORIES` to the physical parent of the package directory and checks that Git cannot discover a repository from the package directory before any selected test runs.
- At the end of the package run, the guard compares `internal/batch/.sandman` with its initial snapshot. New entries and files whose size or modification time changed fail the run. The report lists paths. Run suspected tests individually with `-run` to identify the source, then remove the leaked files.

`TestNoLeakToRealBatchesDir` is a narrower check for `internal/cmd`: it only detects new entries in `internal/cmd/.sandman/batches`, and it does not hide the real repository from Git.

## Parallel test safety

Add `t.Parallel()` only when the test is isolated from process-global state and shared resources.

Safe candidates:

- Pure function tests
- Tests using per-test temp directories
- Tests using fake clients or injected stubs
- Tests with distinct sandbox layouts

Avoid `t.Parallel()` when the test uses:

- `t.Setenv()` or `t.Chdir()`
- Package-level mutable state
- Hard-coded paths outside a temp directory
- Shared network ports
- Pre-warmed shared resources
- Container runtime availability gates

Before adding `t.Parallel()`, check whether the test mutates globals, changes environment, writes outside its own temp directory, or depends on a shared external capability.

## Portal live-run atomicity invariant

Portal tests that exercise concurrent or parent-child run scenarios rely on a consistent snapshot of event-log state and active run discovery.

Two behaviors depend on that invariant:

1. When a parent run is terminal and a live review child exists, the parent keeps its terminal status while the child surfaces as a review row.
2. When two runs are live concurrently, the portal snapshot includes both runs with distinct identities.

Tests in this area should verify the rendered summary behavior, not just the presence of individual event records.
