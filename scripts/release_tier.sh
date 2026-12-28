#!/usr/bin/env bash
# Each tier owns its process tree; GNU timeout sends TERM then KILL to the group.
set -euo pipefail
selector() {
  python3 - "$1" <<'PYSELECT'
import json, sys
names = sorted({scenario['test'].split('/')[0] for scenario in json.load(open('scripts/release_scenarios.json'))['scenarios'] if scenario['tier'] in sys.argv[1].split(',')})
print('^(' + '|'.join(names) + ')$')
PYSELECT
}
scripted_pattern=$(selector scripted)
host_pattern=$(selector scripted-host)
separate_pattern=$(selector scripted,scripted-host,local-live,smoke)
smoke_pattern=$(selector smoke)
unset SANDMAN_LOCAL_LIVE_PROVIDER
case "$RELEASE_TIER" in
  unit) command=(go test -race -tags visual -json -count=1 -timeout 25m ./...); budget=30m ;;
  smoke) export SANDMAN_RUN_SMOKE_E2E=1 SANDMAN_SMOKE_PREFETCH=1
         command=(go test -tags smoke -json -count=1 -timeout 60m ./internal/cmd -run "$smoke_pattern"); budget=65m ;;
  integration) export SANDMAN_RUN_AGENT_E2E=1
               # The edited Generic Dockerfile build uses the shared Podman
               # store and prunes dangling images. Run it after the other
               # packages finish, under the same tier deadline, to avoid
               # concurrent build/cleanup interference. Preserve a failing
               # exit code and all JSON evidence, even if both phases fail.
               generic_pattern='^TestPresetMatrixHarness_GenericBuildsWithEditedDockerfile$'
               command=(bash -c '
                 first=0
                 go test -tags e2e -json -count=1 -timeout 90m ./... -skip "$1|$2" || first=$?
                 second=0
                 go test -tags e2e -json -count=1 -timeout 90m ./internal/cmd -run "$2" || second=$?
                 if (( first != 0 )); then exit "$first"; fi
                 exit "$second"
               ' bash "$separate_pattern" "$generic_pattern"); budget=95m ;;
  scripted) export SANDMAN_RUN_AGENT_E2E=1 SANDMAN_RUN_SMOKE_E2E=1
            command=(go test -tags e2e -json -count=1 -timeout 90m ./internal/cmd -run "$scripted_pattern"); budget=95m ;;
  scripted-host) export SANDMAN_RUN_AGENT_E2E=1
                 command=(go test -tags e2e -json -count=1 -timeout 90m ./internal/cmd -run "$host_pattern"); budget=95m ;;
  *) exit 2 ;;
esac
set +e
timeout --verbose --signal=TERM --kill-after=30s "$budget" "${command[@]}" 2>&1 | tee regression-artifacts/events.jsonl
rc=${PIPESTATUS[0]}
set -e
printf '%s\n' "$rc" > regression-artifacts/exit-code
exit "$rc"
