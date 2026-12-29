#!/usr/bin/env bash
set -euo pipefail
# Gate (make security-check):  scripts/security_check.sh
#   govulncheck plus a secret scan of the full history. It takes no arguments
#   and reads no scope or option from the environment, so it cannot be narrowed.
# Diagnostic (make security-secrets):  scripts/security_check.sh secrets [--no-exceptions] [REVISION_SCOPE]
#   The same secret scan with the same scanner, configuration and policy, for
#   local diagnosis only. A scope narrows what is scanned; --no-exceptions only
#   removes the reviewed exception list, so neither can hide a finding the gate
#   would report.
export LC_ALL=C
cd "$(dirname "${BASH_SOURCE[0]}")/.."

usage() {
  echo 'Usage: scripts/security_check.sh [secrets [--no-exceptions] [REVISION_SCOPE]]' >&2
  exit 2
}

mode=gate
scope=--all
apply_exceptions=1
if [ "$#" -gt 0 ]; then
  [ "$1" = secrets ] || usage
  mode=secrets
  shift
  if [ "${1:-}" = --no-exceptions ]; then
    apply_exceptions=0
    shift
  fi
  [ "$#" -le 1 ] || usage
  if [ "$#" -eq 1 ]; then
    scope=$1
    case "$scope" in
      '' | -* | *[!A-Za-z0-9._/@^~+-]*) usage ;;
    esac
    git rev-list -n1 --end-of-options "$scope" >/dev/null 2>&1 || usage
  fi
fi

# Scanner settings come only from the arguments below, never from GITLEAKS_*.
for name in $(compgen -e | grep '^GITLEAKS_' || true); do unset "$name"; done

# Never stream scanner output: even diagnostics can contain source fragments.
# Only sanitized metadata is public; temporary raw reports are removed on every exit.
scan_dir=$(mktemp -d)
trap 'rm -rf "$scan_dir"' EXIT
if [ "$apply_exceptions" -eq 1 ]; then
  python3 scripts/security_policy.py "$scan_dir/ignore"
else
  : >"$scan_dir/ignore"
fi

# govulncheck judges the standard library that go selects, so select the toolchain
# in .go-version, as CI installs it, whichever Go is on PATH. go ignores GOTOOLCHAIN
# when modules are off, and keeps an inherited GOROOT when it does not switch.
scan_vulnerabilities() {
  local -x GOROOT='' GO111MODULE=on GOTOOLCHAIN
  GOTOOLCHAIN="go$(cat .go-version)"
  if ! go env GOROOT >/dev/null 2>&1; then
    echo '::error::Go vulnerability scan could not run: the Go toolchain in .go-version is unavailable. Go downloads it on first use; see docs/development/testing.md.'
    return 1
  fi
  if ! govulncheck ./... >"$scan_dir/vulnerabilities" 2>&1; then
    echo '::error::Go vulnerability scan failed or found reachable vulnerabilities. Reproduce with make security-check.'
    return 1
  fi
}

# The scanner's exit code is the only verdict; the report only shapes output.
scan_secrets() {
  local code=0
  # A shallow boundary commit is scanned as if it added the whole tree, so the
  # findings cannot match reviewed history fingerprints and real history is unseen.
  if [ "$scope" = --all ] && [ "$(git rev-parse --is-shallow-repository)" = true ]; then
    echo '::error::Secret scan needs full history but this clone is shallow. Run git fetch --unshallow, or diagnose a range with make security-secrets SECRET_SCOPE=origin/main..HEAD.'
    return 1
  fi
  if ! command -v gitleaks >/dev/null 2>&1; then
    echo '::error::Secret scan could not run: gitleaks is not installed. Install the pinned version described in docs/development/testing.md.'
    return 1
  fi
  gitleaks git --config .gitleaks.toml --gitleaks-ignore-path "$scan_dir/ignore" \
    --redact=100 --no-banner --exit-code 1 --ignore-gitleaks-allow \
    --report-format json --report-path "$scan_dir/report.json" \
    --log-opts="$scope" >"$scan_dir/secrets" 2>&1 || code=$?
  if [ "$code" -eq 0 ]; then
    return 0
  fi
  if [ "$code" -eq 1 ]; then
    echo '::error::Secret scan failed or found committed secrets. Reproduce with make security-secrets (add SECRET_SCOPE=<revision range> to narrow the diagnosis).'
  else
    echo "::error::Secret scanner exited with status $code and gave no verdict. Reproduce with make security-secrets."
  fi
  python3 scripts/security_report.py "$scan_dir/report.json"
  return 1
}

status=0
if [ "$mode" = gate ]; then
  if ! scan_vulnerabilities; then
    status=1
  fi
else
  exceptions=applied
  [ "$apply_exceptions" -eq 1 ] || exceptions=ignored
  echo "Diagnostic secret scan, not the CI gate: scope ${scope#--}, exceptions $exceptions."
fi
if ! scan_secrets; then
  status=1
fi
exit "$status"
