#!/usr/bin/env bash
# Install the scanners and validators that scripts/pinned_tools.txt pins.
set -euo pipefail

usage() {
  echo 'usage: pinned_tools.sh install TOOL...' >&2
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

# Without a version, go install would take the latest one.
version_of() {
  local version
  version=$(awk -v tool="$1" '$1 == tool { print $2 }' scripts/pinned_tools.txt)
  if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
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

# The checksum is on the line of the version, so neither can change alone.
install_shellcheck() {
  local version=$1 checksum archive=$RUNNER_TEMP/shellcheck.tar.xz dir=$RUNNER_TEMP/shellcheck
  checksum=$(awk '$1 == "shellcheck" { print $3 }' scripts/pinned_tools.txt)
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
    [ "$tool" = shellcheck ] || package_of "$tool" >/dev/null
    version=$(version_of "$tool")
    [ "$tool" != shellcheck ] || check_shellcheck_platform "$version"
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

case "${1:-}" in
  install)
    shift
    [ "$#" -gt 0 ] || usage
    install_tools "$@"
    ;;
  *) usage ;;
esac
