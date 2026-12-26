#!/usr/bin/env bash
set -euo pipefail

# The comment bot uses the legacy GitHub command, not the v2 CLI used by
# Sandman's regression suite. Never resolve a moving release or trust a cache.
readonly asset=opencode-linux-x64.tar.gz
readonly releases=https://github.com/anomalyco/opencode/releases/download
readonly api=https://api.github.com/repos/anomalyco/opencode/releases/tags
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

fail() { echo "OpenCode GitHub CLI: $*" >&2; exit 1; }
valid_version() { [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; }
valid_digest() { [[ "$1" =~ ^[a-f0-9]{64}$ ]]; }

# Fetch an explicitly selected release's metadata for a maintainer's review.
# This mode never edits the checked-in pin, downloads a binary, or executes it.
if [[ ${1:-} == --candidate ]]; then
    [[ $# == 2 ]] && valid_version "$2" || fail 'usage: --candidate MAJOR.MINOR.PATCH'
    version=$2
    metadata=$(curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --max-time 30 "$api/v$version")
    digest=$(jq -er --arg tag "v$version" --arg asset "$asset" '
      select(.tag_name == $tag and .draft == false and .prerelease == false)
      | [.assets[] | select(.name == $asset and .state == "uploaded")]
      | select(length == 1) | .[0].digest | select(startswith("sha256:")) | sub("^sha256:"; "")
    ' <<< "$metadata")
    valid_digest "$digest" || fail 'release has no valid SHA-256 digest'
    jq -n --arg version "$version" --arg sha256 "$digest" '{version: $version, sha256: $sha256}'
    exit 0
fi
[[ $# == 0 ]] || fail 'usage: install_opencode_github.sh [--candidate MAJOR.MINOR.PATCH]'
[[ ${RUNNER_OS:-} == Linux && ${RUNNER_ARCH:-} == X64 ]] || fail 'only Linux x64 is pinned'
: "${RUNNER_TEMP:?RUNNER_TEMP required}" "${GITHUB_OUTPUT:?GITHUB_OUTPUT required}"

pin=$script_dir/opencode_github_pin.json
version=$(jq -er '.version | strings' "$pin")
digest=$(jq -er '.sha256 | strings' "$pin")
valid_version "$version" || fail 'invalid pinned release version'
valid_digest "$digest" || fail 'invalid pinned SHA-256 digest'

umask 077
work=$(mktemp -d "$RUNNER_TEMP/opencode-github.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
archive=$work/$asset
binary=$work/opencode
curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --retry 2 --max-time 240 --output "$archive" "$releases/v$version/$asset"
printf '%s  %s\n' "$digest" "$archive" | sha256sum --check --strict
# Extract only this regular executable's bytes, not other archive paths.
tar -xOzf "$archive" -- opencode > "$binary"
chmod 700 "$binary"
rm -- "$archive"

# A correctly hashed release can still be incompatible. Verify the actual
# version and GitHub command before the workflow exposes the provider key.
export OPENCODE_DISABLE_AUTOUPDATE=true
actual=$("$binary" --version)
[[ "$actual" == "$version" || "$actual" == "opencode v$version" ]] || fail 'executable version mismatch'
help=$("$binary" github run --help 2>&1)
grep -q '^opencode github run$' <<< "$help" || fail 'release does not provide the GitHub agent command'
printf 'executable=%s\n' "$binary" >> "$GITHUB_OUTPUT"
trap - EXIT
