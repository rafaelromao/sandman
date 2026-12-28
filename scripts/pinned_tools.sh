#!/usr/bin/env bash
# Install the scanners and validators that scripts/pinned_tools.txt pins, or
# report the pins that are older than the latest upstream version.
set -euo pipefail

usage() {
  echo 'usage: pinned_tools.sh install TOOL...|drift' >&2
  exit 2
}

package_of() {
  case "$1" in
    govulncheck) echo golang.org/x/vuln/cmd/govulncheck ;;
    gitleaks) echo github.com/zricethezav/gitleaks/v8 ;;
    actionlint) echo github.com/rhysd/actionlint/cmd/actionlint ;;
    *)
      echo "::error::$1 is not a pinned tool." >&2
      return 1
      ;;
  esac
}

is_version() { [[ $1 =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; }

# Rejects a missing, repeated or floating version, such as latest.
version_of() {
  local version
  version=$(awk -v tool="$1" '$1 == tool { print $2 }' scripts/pinned_tools.txt)
  if ! is_version "$version"; then
    echo "::error::scripts/pinned_tools.txt has no valid version for $1." >&2
    return 1
  fi
  echo "$version"
}

check_shellcheck_platform() {
  if [ "$(uname -sm)" != 'Linux x86_64' ] || [ -z "${RUNNER_TEMP:-}" ] || [ -z "${GITHUB_PATH:-}" ]; then
    echo "::error::This works only on a Linux x86_64 GitHub runner. Elsewhere, install ShellCheck $1 from https://github.com/koalaman/shellcheck/releases." >&2
    return 1
  fi
}

shellcheck_checksum() {
  local checksum
  checksum=$(awk '$1 == "shellcheck" { print $3 }' scripts/pinned_tools.txt)
  # shasum would also accept the digest of a weaker algorithm.
  if [[ ! $checksum =~ ^[0-9a-f]{64}$ ]]; then
    echo '::error::scripts/pinned_tools.txt has no SHA-256 for shellcheck.' >&2
    return 1
  fi
  echo "$checksum"
}

# The install fails when only the version or only the checksum changed.
install_shellcheck() {
  local version=$1 checksum archive=$RUNNER_TEMP/shellcheck.tar.xz dir=$RUNNER_TEMP/shellcheck
  checksum=$(shellcheck_checksum)
  curl --fail --silent --show-error --location \
    "https://github.com/koalaman/shellcheck/releases/download/$version/shellcheck-$version.linux.x86_64.tar.xz" -o "$archive"
  echo "$checksum  $archive" >"$archive.sha256"
  shasum -a 256 --check "$archive.sha256"
  mkdir -p "$dir"
  tar -xf "$archive" -C "$dir" --strip-components=1
  echo "$dir" >>"$GITHUB_PATH"
}

install_tools() {
  local tool version package
  # Check every tool first, so that a rejected call installs nothing.
  for tool in "$@"; do
    version=$(version_of "$tool")
    if [ "$tool" = shellcheck ]; then
      check_shellcheck_platform "$version"
      shellcheck_checksum >/dev/null
    else
      package_of "$tool" >/dev/null
    fi
  done
  for tool in "$@"; do
    version=$(version_of "$tool")
    if [ "$tool" = shellcheck ]; then
      install_shellcheck "$version"
    else
      package=$(package_of "$tool")
      go install "$package@$version"
    fi
  done
}

# The module proxy knows the latest version of a Go tool. GitHub does not: its
# latest govulncheck release is older than the latest version of the module.
latest_version() {
  local package latest
  if [ "$1" = shellcheck ]; then
    latest=$(gh api repos/koalaman/shellcheck/releases/latest --jq .tag_name) || return 1
  else
    package=$(package_of "$1")
    latest=$(go list -m -f '{{.Version}}' "${package%/cmd/*}@latest") || return 1
  fi
  is_version "$latest" && echo "$latest"
}

# Status 1 means that a newer version exists; status 2, that not every tool
# could be compared, whatever the others showed.
report_drift() {
  local tool version latest newer=0 incomplete=0
  for tool in govulncheck gitleaks actionlint shellcheck; do
    if ! version=$(version_of "$tool") || ! latest=$(latest_version "$tool"); then
      echo "::error title=Check incomplete::Could not compare $tool with its latest version. This is not drift."
      incomplete=1
    elif [ "$(printf '%s\n' "$version" "$latest" | sort -V | tail -n 1)" = "$version" ]; then
      echo "$tool $version is current."
    else
      echo "::error title=Newer version::$tool $version is pinned, but $latest is the latest version."
      newer=1
    fi
  done
  [ "$incomplete" -eq 0 ] || return 2
  return "$newer"
}

case "${1:-}" in
  install)
    shift
    [ "$#" -gt 0 ] || usage
    install_tools "$@"
    ;;
  drift) report_drift ;;
  *) usage ;;
esac
