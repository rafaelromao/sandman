#!/usr/bin/env bash
# Explicit operator-only validation. Never invoked by GitHub Actions.
#
# Usage: bash scripts/local_live_provider.sh [PROVIDER]
#
# Without PROVIDER it runs every local-live provider of
# scripts/release_scenarios.json in turn (make test-local-e2e); with one it runs
# only that provider (make test-local-e2e PROVIDER=...).
set -euo pipefail

if [[ -n "${CI:-}" || -n "${GITHUB_ACTIONS:-}" ]]; then
  echo "Live provider validation is local-only." >&2
  exit 2
fi
if [[ $# -gt 1 ]]; then
  echo "Usage: bash scripts/local_live_provider.sh [PROVIDER]" >&2
  exit 2
fi

manifest=scripts/release_scenarios.json

# manifest_get prints one provider field of the manifest: its pinned CLI, its
# local live model, or the CLIs it requires, one per line.
manifest_get() {
  python3 -c '
import json, sys
provider, field = sys.argv[1], sys.argv[2]
entry = json.load(open(sys.argv[3]))["providers"][provider]
if field == "requires":
    print("\n".join(entry.get("requires", [provider])))
else:
    print(entry.get(field, ""))
' "$1" "$2" "$manifest"
}

# live_providers lists the providers that have a local live model, in manifest
# order.
live_providers() {
  python3 -c '
import json, sys
for name, entry in json.load(open(sys.argv[1]))["providers"].items():
    if entry.get("local_live_model"):
        print(name)
' "$manifest"
}

# scenario_for prints the Go test that is the provider's live scenario.
scenario_for() {
  case "$1" in
    opencode) echo TestPresetMatrixHarness_GenericRunExecutesRealTask ;;
    claude) echo TestPresetMatrixHarness_RealClaudeAgentReuseSession ;;
    opencode-claude-agent) echo TestPresetMatrixHarness_RealOpenCodeClaudeAgent ;;
    *) return 1 ;;
  esac
}

# require_cli checks that the host CLI is installed at the manifest's pin.
require_cli() {
  local cli=$1 pin version expected
  command -v "$cli" >/dev/null || { echo "Missing $cli on PATH." >&2; exit 2; }
  pin=$(manifest_get "$cli" cli)
  version=$("$cli" --version)
  expected=$pin
  if [[ $cli == opencode ]]; then
    expected="opencode v$pin"
  else
    version=${version%% *}
  fi
  if [[ $version != "$expected" ]]; then
    echo "Expected $cli $pin, got $version." >&2
    exit 2
  fi
}

# model_variable prints the environment variable that overrides the provider's
# live model: SANDMAN_TEST_MODEL_<PROVIDER>, upper-cased with `-` as `_`.
model_variable() {
  echo "SANDMAN_TEST_MODEL_$(echo "$1" | tr 'a-z-' 'A-Z_')"
}

if [[ $# == 1 ]]; then
  providers=("$1")
else
  # macOS ships Bash 3.2, which has no mapfile.
  provider_list=$(live_providers)
  providers=()
  while IFS= read -r provider; do
    if [[ -n $provider ]]; then
      providers+=("$provider")
    fi
  done <<< "$provider_list"
fi

# Bash 3.2 with nounset needs an explicit fallback for an empty array.
for provider in ${providers[@]+"${providers[@]}"}; do
  if ! scenario_for "$provider" >/dev/null || [[ -z $(manifest_get "$provider" local_live_model 2>/dev/null) ]]; then
    echo "Unknown live provider: $provider" >&2
    exit 2
  fi
done

# Preflight every selected provider before the first one spends quota.
command -v podman >/dev/null || { echo "Missing podman on PATH." >&2; exit 2; }
for provider in ${providers[@]+"${providers[@]}"}; do
  while read -r cli; do
    require_cli "$cli"
  done < <(manifest_get "$provider" requires)
done

run_scenario() {
  local provider=$1 test_name variable
  test_name=$(scenario_for "$provider")
  variable=$(model_variable "$provider")
  export SANDMAN_LOCAL_LIVE_PROVIDER=$provider SANDMAN_RUN_AGENT_E2E=1
  export "$variable=${!variable:-$(manifest_get "$provider" local_live_model)}"
  echo "Local live-provider diagnostics: $provider (may use provider quota)"
  go test -tags e2e -json -count=1 -timeout 90m ./internal/cmd -run "^$test_name$" |
    python3 -c '
import json, sys
name = sys.argv[1]
passed = False
for line in sys.stdin:
    try:
        event = json.loads(line)
    except ValueError:
        print(line, end="")
        continue
    if event.get("Action") == "output":
        print(event.get("Output", ""), end="", flush=True)
    if event.get("Action") == "pass" and event.get("Test") == name:
        passed = True
if not passed:
    sys.exit("The local provider scenario failed or did not execute.")
' "$test_name"
}

failed=()
for provider in ${providers[@]+"${providers[@]}"}; do
  if ! (run_scenario "$provider"); then
    failed+=("$provider")
  fi
done
if [[ -n ${failed[0]:-} ]]; then
  echo "Local live-provider scenarios failed: ${failed[*]}" >&2
  exit 1
fi
