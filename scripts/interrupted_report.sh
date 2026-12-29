#!/usr/bin/env bash
# Note a validation that ended before scripts/ci_report.sh could report it.
set -euo pipefail
check="${1:?check name required}"
result="${2:?job result required}"
mkdir -p reports
if [ ! -f "reports/$check.json" ]; then
  note="reports/$check-setup.md"
  echo "## $check: $result; validation did not complete" > "$note"
  echo "See setup/validation step logs; artifact: $check-$RUNNER_OS." >> "$note"
  cat "$note" >> "$GITHUB_STEP_SUMMARY"
fi
