# Sandman

Sleep while your agents code.

AFK coding agents orchestration in isolated sandboxes.

## Install

```bash
go install github.com/rafaelromao/sandman/cmd/sandman@latest
```

If Go is not installed, download a prebuilt binary from the
[latest release](https://github.com/rafaelromao/sandman/releases).
For a checksum-verified install with automatic platform detection:

```bash
curl -fsSL https://raw.githubusercontent.com/rafaelromao/sandman/main/scripts/install.sh | sh -s -- --include-prerelease
```

That command runs the installer from `main`. To run the installer of one
release instead, set `TAG` to its tag from the
[releases page](https://github.com/rafaelromao/sandman/releases):

```bash
TAG=vX.Y.Z
curl -fsSL "https://raw.githubusercontent.com/rafaelromao/sandman/${TAG}/scripts/install.sh" | sh -s -- --version "$TAG"
```

### Verify where a release was built

The installer checks the archive against `checksums.txt` from the same release.
This shows that the download is intact, not who built it. Releases after
`v1.0.0-rc.3` also have build provenance for each archive and for `checksums.txt`:
a signed record of the repository, workflow and commit that built the file.

To check it, sign in to the [GitHub CLI](https://cli.github.com) (2.68.0 or later)
and set `TAG` to the release tag. For another platform, replace `linux_amd64` with
`linux_arm64`, `darwin_amd64` or `darwin_arm64`. On macOS, also replace `sha256sum`
with `shasum -a 256`:

```bash
TAG=vX.Y.Z
ARCHIVE="sandman_${TAG#v}_linux_amd64.tar.gz"
check_provenance() {
  gh attestation verify "$1" \
    --repo rafaelromao/sandman \
    --signer-workflow rafaelromao/sandman/.github/workflows/release.yml \
    --source-ref refs/heads/main
}
gh release download "$TAG" --repo rafaelromao/sandman --pattern "$ARCHIVE" --pattern checksums.txt &&
  check_provenance "$ARCHIVE" && check_provenance checksums.txt &&
  grep -F "  ${ARCHIVE}" checksums.txt > checksum-entry && sha256sum -c checksum-entry &&
  tar -xzf "$ARCHIVE" sandman &&
  mkdir -p "${HOME}/.local/bin" &&
  install -m 755 sandman "${HOME}/.local/bin/sandman"
```

Each step runs only if the one before it passed. The checksum step is there because
`gh attestation verify` checks a file's content, not its name or version. This
installs the archive you checked; the installer downloads its own copy.

## Quick Start

```bash
# Prerequisites: Git, gh and OpenCode (or Claude Code, experimental in v1) properly configured

# 1. Initialize a project (use `sandman init --agent claude` for experimental Claude Code support)
cd my-repo && sandman init

# 2. Run the review daemon (optional)
sandman review

# 3. Open the browser portal (optional)
sandman portal

# 4. Implement your GitHub issues AFK
sandman run 42 43
```

## Overview

Sandman manages the lifecycle of automated coding workflows:

- Fetches GitHub issues via the `gh` CLI
- Renders prompt templates for AI coding agents
- Creates isolated sandboxes (git worktrees or containers)
- Orchestrates parallel agent execution with dependency-aware scheduling
- Logs structured events for observability
- Serves a local portal for watching current repo runs in the browser (binds to `127.0.0.1` by default; use `--host 0.0.0.0` or `SANDMAN_PORTAL_HOST=0.0.0.0` to expose on all interfaces)

## Documentation

| Guide | Description |
|-------|-------------|
| [Overview](docs/get-started/overview.md) | What Sandman is, the delivery loop, and what it is not |
| [Quick Start](docs/get-started/quickstart.md) | The five-minute path from install to first run |
| [Installation](docs/get-started/install.md) | Prerequisites, installation, OpenCode or Claude Code setup, and project setup |
| [Concepts](docs/get-started/concepts.md) | The Batch / AgentRun / Sandbox / Specification model in prose |
| [Commands Reference](docs/usage/commands.md) | All CLI commands, flags, and issue selection modes |
| [Scaffolding and Supported Languages](docs/usage/scaffolding.md) | `sandman init`, generated files, build-tool presets, and language version selection |
| [Configuration](docs/usage/configuration.md) | Full config schema, default agent, and CLI config |
| [Workflows](docs/usage/workflows.md) | Running agents, dependency-aware execution, continue and cleanup |
| [Sandbox Modes](docs/usage/sandbox-modes.md) | Worktree vs container-backed sandboxing |
| [Portal](docs/usage/portal.md) | Local browser dashboard for repo-scoped Sandman runs |
| [Reviews](docs/usage/reviews.md) | Review daemon and review-run output |
| [Default Task Prompt](docs/usage/default-task-prompt.md) | Bootstrap task prompt, lifecycle, and task file |
| [Skills](docs/usage/skills.md) | Shared Sandman skill installation and workflow |
| [Badge](docs/usage/badge.md) | Built with Sandman badge — trigger, idempotency, and opt-out |
| [Monitoring and Debugging](docs/usage/monitoring.md) | Status, history, event log, and idle timeout |
| [Troubleshooting](docs/help/troubleshooting.md) | Common failure modes and the first thing to try for each |
| [Agent Compatibility](docs/usage/agent-compatibility.md) | Built-in agent presets (OpenCode and experimental-in-v1 Claude Code), container auth model, and limitations |
| [FAQ](docs/help/faq.md) | Questions people ask before installing |

Other:

- [Architecture Overview](docs/architecture/overview.md) and [Disk Layout](docs/architecture/disk-layout.md)
- [Overview](docs/get-started/overview.md) — what Sandman is, the delivery loop, and the recommended workflow
- [Development docs](docs/development/README.md) — contributor setup, project structure, architecture guidance, testing, and the [Documentation page](docs/development/documentation.md) covering docs and embedded-skill rules

## Development

Contributing to Sandman? See the [Development docs](docs/development/README.md).

## License

MIT

<a href="https://github.com/rafaelromao/sandman">
  <img src="https://raw.githubusercontent.com/rafaelromao/sandman/main/assets/badge-built-with-sandman.svg" alt="Built with Sandman" width="154" />
</a>
