#!/usr/bin/env bash
# Prepare Podman with runc on a Linux runner. The setup-podman action runs each
# phase as its own step, because the release evidence records them separately.
set -euo pipefail

case "${1:-}" in
  install)
    if command -v podman >/dev/null 2>&1; then
      echo "Podman already installed: $(podman --version)"
      exit 0
    fi
    sudo env DEBIAN_FRONTEND=noninteractive timeout --signal=TERM --kill-after=30s 3m bash -e -c '
      apt-get -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 update
      apt-get -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 -o DPkg::Lock::Timeout=120 install -y --no-install-recommends podman
    '
    ;;
  configure)
    export CONTAINERS_CONF="$RUNNER_TEMP/containers.conf"
    echo "CONTAINERS_CONF=$CONTAINERS_CONF" >> "$GITHUB_ENV"
    printf '%s\n' '[engine]' 'runtime = "runc"' > "$CONTAINERS_CONF"
    ;;
  mirror)
    # Use Google's public cache for official images when Docker Hub
    # rejects anonymous pulls from hosted runners. Podman falls back
    # to the original registry on a cache miss.
    sudo mkdir -p /etc/containers/registries.conf.d
    printf '%s\n' \
      '[[registry]]' 'location = "docker.io/library"' \
      '[[registry.mirror]]' 'location = "mirror.gcr.io/library"' |
      sudo tee /etc/containers/registries.conf.d/90-library-mirror.conf >/dev/null
    ;;
  validate)
    test "$(podman info --format '{{.Host.OCIRuntime.Name}}')" = "runc"
    podman run --rm alpine true
    ;;
  *)
    echo "usage: setup_podman.sh install|configure|mirror|validate" >&2
    exit 2
    ;;
esac
