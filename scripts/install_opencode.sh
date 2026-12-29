#!/usr/bin/env bash
# Install the OpenCode CLI at the version that scripts/release_scenarios.json pins.
set -euo pipefail
version=$(python3 -c 'import json; print(json.load(open("scripts/release_scenarios.json"))["providers"]["opencode"]["cli"])')
# Without a version, npm installs the latest one.
: "${version:?no OpenCode version in scripts/release_scenarios.json}"
npm install -g "@opencode/cli@$version"
echo "version=$version" >> "$GITHUB_OUTPUT"
