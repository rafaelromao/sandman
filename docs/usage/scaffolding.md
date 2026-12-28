# Scaffolding and Supported Languages

`sandman init` prepares a repository for Sandman by creating the `.sandman/` control directory, choosing a build-tools preset, and writing the files that future runs use.

## What `sandman init` writes

```bash
sandman init
```

Creates or updates:

| Path | Purpose |
|------|---------|
| `.sandman/config.yaml` | Project configuration: agent, model, sandbox, build tools, concurrency, retries, idle/review timeouts, and git base branch |
| `.sandman/Dockerfile` | Container image recipe used by Podman/Docker sandboxes |
| `.sandman/prompt.md` | Project Prompt Template used to render each agent task |
| `.sandman/reviews/review-prompt.md` | Review-agent prompt template used by `sandman review` |
| `.sandman/reviews/quality-rules.md` | Review quality rules used by the review prompt |
| `.sandman/agent-quota.md` | [Usage-limit phrases](agent-compatibility.md#usage-limit-phrases) that make a run wait for a provider quota reset |
| `.sandman/certs/*.crt` | Trusted CA certificates baked into the image; written only with `--ca-cert` |

The scaffolded `.sandman/Dockerfile` is a **minimal BuildToolsPreset** for the detected project type. It includes the shared baseline packages and the preset-specific toolchain, but it is intentionally lightweight. Before starting work with Sandman, **review and extend `.sandman/Dockerfile`** with the project-specific tools, runtimes, and system packages you need — then rebuild the container image so the sandbox has everything your work requires.

It also installs the shared Sandman skill folder into `~/.agents/skills/sandman/` when needed and links it into `~/.claude/skills/` for Claude Code.

## Re-running init

If `.sandman/` already exists, `sandman init` asks before overwriting in an interactive terminal.

A valid existing `.sandman/config.yaml` is preserved, with two exceptions: an explicit `--base-branch` replaces `git.base_branch`, and an explicit `--agent` switches the agent. `agent` becomes the new preset and `model` becomes `--model` or the preset's default model. A `review_agent` that followed the previous default agent moves too, with the new preset's default `review_model`; a separately chosen review agent is kept. `init` prints the keys it changed. Without `--agent`, re-running `init` keeps the configured built-in agent in the regenerated Dockerfile.

`init` also offers the opt-in [`status_labels`](configuration.md#status-labels) setting, as its last question and only when the config does not already set the key (a fresh config and a preserved one without the key are both asked). Answering yes writes `status_labels: true`, prints the change when it patches a preserved config, and creates both status labels in the repository; any other answer, or closed stdin, writes nothing and makes no GitHub call. A failure to create the labels only warns.

Trusted CA certificates in `.sandman/certs/` survive re-initialization: `init` without `--ca-cert` keeps them and renders them into the regenerated Dockerfile.

Review prompt files and the quota phrase file are write-if-missing: existing `.sandman/reviews/review-prompt.md`, `.sandman/reviews/quality-rules.md`, and `.sandman/agent-quota.md` files are preserved so local edits survive re-initialization. Sandman also writes `.sandman/agent-quota.md` on first use when it is missing, so repositories initialized before it existed get the shipped phrases.

### Upgrading an existing Dockerfile

Existing Dockerfiles and images are not upgraded automatically. New Dockerfiles
pin the versions described in [Version selection](#version-selection): the
machine's own where they qualify, the bundled ones otherwise. That includes RTK
(the bundled pin is currently `v1.3.0`, the first release with the
`rtk hook opencode` command that OpenCode V2's RTK plugin needs) and mise. A
host mise older than the one bundled with your Sandman release is never used, so
regenerating cannot downgrade it.

To regenerate, back up any edits to `.sandman/Dockerfile` and `.sandman/prompt.md`,
then run `sandman init --build-tools <preset>` with the `build_tools` value from
`.sandman/config.yaml`, accept the overwrite, and reapply those edits. Valid
configuration is preserved except for the explicit overrides described above.

Pass the configured preset explicitly. `init` keeps `build_tools` in
`config.yaml` but renders the Dockerfile for the preset chosen on this run, and
without `--build-tools` that is the repository's detected preset or the
`generic` default. If it differs from the configured one, runs stop with
`scaffold metadata drift: Dockerfile build-tools "generic" does not match
expected "node"`. Language versions are resolved again too: pass
`--tool-version` to keep a specific one.

Alternatively, as the minimal upgrade of only RTK in a customized Dockerfile,
replace the `# sandman rtk-version:` header and the RTK install step with the ones
from a new Dockerfile, then leave everything else alone. To get a new Dockerfile
without touching yours, run `sandman init` in an empty directory. Rebuild the image
from the updated Dockerfile before using it; an existing image keeps its old
binary. The step picks the x86_64 or arm64 Linux musl archive to match the image
and holds a checksum for each, so change the version, both URLs and both checksums
together.

## Trusted CA certificates

Behind a TLS-inspection proxy, HTTPS downloads inside the image build fail with `curl: (60) SSL certificate problem: unable to get local issuer certificate`, because the Debian base image does not trust the proxy's certificate authority. `sandman init --ca-cert` bakes that authority into the image:

```bash
sandman init --ca-cert auto
sandman init --ca-cert ./corp-root.pem
sandman init --ca-cert none
```

- **`<path>`** reads a PEM file holding one or more certificates. Each certificate is stored as `.sandman/certs/<fingerprint>.crt`.
- **`auto`** probes `mise.run`, `github.com` and `registry.npmjs.org` over HTTPS, honoring `HTTPS_PROXY`, and trusts any root that this host trusts but that is not a public root of the operating system. On macOS the public set is the system root keychain; on Linux it is the distro's Mozilla bundle. Without a public set, `auto` trusts a root only when every probed host shares it; that heuristic can pick a public root, so check the root it prints. It prints each captured root, or `no TLS interception detected` and leaves the trusted set unchanged. When this host cannot verify those hosts either, it fails and asks for `--ca-cert <path>`.
- **`none`** removes every trusted certificate. It cannot be combined with other values.

Paths and `auto` can be combined; together they replace the trusted set. The regenerated Dockerfile copies `.sandman/certs/` into the image, runs `update-ca-certificates` right after the `apt-get` step, and points `SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, and `CURL_CA_BUNDLE` at the system bundle so curl, mise, npm, Python, and the agent CLIs all trust it. A `# sandman ca-certs:` header records the fingerprints; a run fails before building when `.sandman/certs/` no longer matches it, asking you to rerun `sandman init`.

The image is built with the repository root as its context, so a `.dockerignore` or `.containerignore` that excludes `.sandman/` breaks the certificate copy.

## Build-tools presets

The `build_tools` config value controls the toolchain installed into the scaffolded container image. It does not limit what files an agent can edit in worktree mode; it only controls the default container environment.

| Preset | Intended repos | Container additions |
|--------|----------------|---------------------|
| `generic` | Unknown or mixed-language projects | Shared baseline tools only |
| `go` | Go modules | Go toolchain via mise |
| `dotnet` | .NET solutions/projects | .NET SDK via mise |
| `node` | Node, npm, pnpm, Yarn, Bun projects | Node via mise |
| `python` | Python projects | Python via mise |
| `elixir` | Elixir/Mix projects | Elixir and Erlang/OTP via mise, plus ncurses headers |
| `ruby` | Ruby/Bundler projects | Ruby via mise |
| `rust` | Rust/Cargo projects | Rust via mise |
| `java` | Maven/Gradle projects | Java via mise |

Every preset starts from `debian:bookworm-slim`, pinned by digest with the tag in a comment above `FROM`, and includes the shared baseline packages: bash, build tools, certificates, curl, file, `fontconfig`, `fonts-liberation`, `gh`, git, jq, Node/npm, OpenSSH client, Python/pip, ripgrep, unzip, xz-utils, and yq.

### Pinned and verified downloads

The Dockerfile names exact versions, and checks what it downloads outside a
package manager:

- **mise, RTK and PMD** (`java` preset): the release archive is downloaded to a
  file and checked against a SHA-256 in the Dockerfile before it is unpacked. mise
  and RTK have one checksum for amd64 and one for arm64, chosen by the image's
  architecture. A mismatch, a failed download or any other architecture stops the
  build at that step. Sandman records the checksums of the versions it bundles;
  for a [host version](#host-versions), `init` reads them from GitHub and writes
  them into the Dockerfile. If you edit one of these versions by hand, change its
  URLs and checksums too.
- **uv** (`python` preset) and **Bundler** (`ruby` preset) are installed at an
  exact version. Bundler's depends on the Ruby version, because Bundler 4 needs
  Ruby 3.2 or later.
- **The base image** is pinned by its multi-architecture digest, so a rebuild
  starts from the same image until you change the digest. `apt-get` still installs
  Debian's current packages.

The `elixir` preset installs Hex and Rebar with `mix local.hex` and
`mix local.rebar`, which choose the release for the installed Elixir.

## Auto-detection

When `--build-tools` is omitted, Sandman checks repository files and picks the most likely preset.

| Preset | Detection hints |
|--------|-----------------|
| `dotnet` | `global.json`, `Directory.Build.props`, `Directory.Build.targets`, `Directory.Packages.props`, `.csproj`, `.fsproj`, `.vbproj`, `.sln`, `.slnx` |
| `go` | Go version hints such as `go.mod` |
| `node` | `package.json`, lockfiles, `.node-version`, `.nvmrc`, Node entries in `.tool-versions` |
| `python` | `pyproject.toml`, `setup.py`, `setup.cfg`, `Pipfile`, `.python-version` |
| `elixir` | `mix.exs`, `.formatter.exs`, `.elixir_version`, Elixir entries in `.tool-versions` |
| `ruby` | `Gemfile`, `.ruby-version`, `.gemspec`, Ruby entries in `.tool-versions` |
| `rust` | `Cargo.toml`, `Cargo.lock`, `rust-toolchain`, `rust-toolchain.toml`, `.rust-version`, Rust entries in `.tool-versions` |
| `java` | `pom.xml`, `build.gradle`, `build.gradle.kts`, Java entries in `.tool-versions` |

If no hint matches, Sandman falls back to `generic`. In an interactive terminal, some ambiguous cases ask you to choose from the supported presets.

## Version selection

For language presets, `--tool-version` controls the version selector written into the Dockerfile.

```bash
sandman init --build-tools node --tool-version lts
sandman init --build-tools go --tool-version 1.24
sandman init --build-tools python --tool-version 3.12
```

Supported selectors vary by preset, but the common choices are:

| Selector | Meaning |
|----------|---------|
| `repo` | Use the version hint from the repository when one exists |
| `latest` | Use Sandman's latest bundled version for that tool |
| `lts` | Use the long-term-support selector or nearest supported equivalent |
| Version shorthand | Use a version such as `20`, `22`, `3.12`, `1.24`, or `17` |

### Which version `init` writes

For Go, .NET, Node, Rust and Elixir, `init` takes the first of these that applies:

1. **An explicit `--tool-version`.**
2. **A repository version hint**, such as `go.mod` or `.nvmrc` (see
   [Auto-detection](#auto-detection)). Interactively you choose between `repo`,
   `latest` and `lts`; unattended init uses the hint.
3. **The host version**: the toolchain installed on this machine, when it
   qualifies (see [Host versions](#host-versions)). Interactively `host` is the
   first choice; unattended init uses it.
4. **The bundled default**: Sandman's `latest` for that tool. Interactively you
   choose `latest` or `lts`.

Python, Ruby and Java skip step 3 and always resolve to bundled versions. RTK,
mise, OpenCode, Claude Code and the analyzers have no selector: they use the host
version when it qualifies and the bundled pin otherwise.

Whichever step decides, the version `init` writes may contain only letters,
digits, `.`, `+`, `_` and `-`, because it goes into the Dockerfile's `RUN`
instructions verbatim. A version with whitespace, a line break or shell syntax
is refused with an error that names the toolchain, and `init` writes neither
`config.yaml` nor the Dockerfile. A Rust hint that mise cannot resolve is pinned
only when it is a rustup toolchain name, such as `1.77.0`, `nightly-2024-01-01`
or `1.77.0-x86_64-unknown-linux-gnu`.

### Host versions

A host version is only a candidate. It is used when the Dockerfile generated for
it can build and run in the image (Debian 12, `debian:bookworm-slim`, with mise
installing the toolchain). Otherwise `init` keeps the bundled pin and does not
offer `host`. Only a stable, exact version (`X.Y.Z`) can qualify; a pre-release
or an unrecognized format keeps the bundled pin. Each rule below was checked by
installing the release the way the recipe does and running a basic project in
the resulting image.

| Tool | Follows the host | Qualifies when |
|------|------------------|----------------|
| Go | Yes | 1.18 or later |
| Node | Yes | 18 or later |
| Rust | Yes | 1.31 or later |
| .NET SDK | Yes | 6.0 or later |
| Elixir and OTP | Yes | the pair passes the [Elixir and OTP](#elixir-and-otp) checks |
| RTK | Yes | supports `rtk hook opencode`, is 1.3.0 or later, and its [checksums are published](#confirming-a-release) |
| mise | Yes | not older than the bundled mise, and its [checksums are published](#confirming-a-release) |
| OpenCode | Yes | an OpenCode v2 host pins its version; an unsupported major fails `init`, and an OpenCode v1 host only warns and uses the fallback pin (see [OpenCode](agent-compatibility.md#opencode)) |
| Claude Code | Yes | major version 2, 2.1.277 or later |
| Analyzers | Patch releases | on the bundled major/minor line, and for PMD its [checksums are published](#confirming-a-release); see [Analyzers](#analyzers) |
| Python, Ruby, Java | No | never; see [Python, Ruby and Java](#python-ruby-and-java) |

Why each floor exists:

- **Go.** The recipe installs gocyclo with `go install <module>@<version>`,
  which older releases cannot run.
- **Node.** Older releases cannot run `corepack enable`. Node 25 and later no
  longer ship corepack, so the Dockerfile installs the exact pinned release
  (`corepack@0.36.0`) with npm before `corepack enable`.
- **Rust.** The recipe runs `rustup component add rustfmt clippy`, and Rust 1.28
  to 1.30 have no `rustfmt` component.
- **.NET SDK.** On the image's ICU 72, .NET Core 3.1 aborts at
  `dotnet --version`, so `mise use -g --pin dotnet@3.1.426` fails its own
  post-install check. .NET 5 passes that but aborts at `dotnet new console`
  with "No usable version of libssl was found", because it needs OpenSSL 1.x and
  the image has OpenSSL 3. 6.0.100 and later create, build and run a project.
- **mise.** Every preset installs its toolchain with mise, and older releases can
  lack a backend a recipe needs: mise 2024.12.14 has no core `dotnet` backend, so
  it cannot install any SDK, an explicitly selected one included. A newer host
  mise is used.

### Elixir and OTP

The running OTP version must match the version Elixir was compiled with, and its
exact patch version must be readable. The pair qualifies only when all of these
hold:

- Elixir is `1.13.0` or later, the oldest the bundled Credo supports.
- OTP is `27.2.2` or later. OTP 27.2.1's TLS client rejects the certificate
  `builds.hex.pm` serves, so `mix local.hex` fails.
- mise has a **checksummed** record for both precompiled builds in the catalogs
  it reads (`builds/otp/amd64/ubuntu-22.04/builds.txt` and
  `builds/elixir/builds.txt`). The archive existing is not enough: mise refuses
  an OTP record without a checksum ("Hex OTP build record for OTP-26.2.5 has no
  checksum"), and the Ubuntu 22.04 catalog has checksummed records only from OTP
  27.2.1.

A distribution's Erlang (Ubuntu 22.04 ships OTP 24, Debian 12 OTP 25) is
therefore not offered; a matching major version alone is never enough.

### Confirming a release

A version that runs on the host may have no published build for the image, so
`init` looks these up before it uses them:

- **mise, RTK and PMD.** `init` reads the release from GitHub's API
  (`api.github.com`, without signing in) and needs a SHA-256 for every file the
  Dockerfile downloads: the amd64 and the arm64 archive for mise and RTK, the zip
  for PMD. It writes those checksums into the Dockerfile, so the build checks a
  host version the same way as a bundled one.
- **Elixir and OTP.** `init` reads the build catalogs of `builds.hex.pm` and needs
  a record with a SHA-256 for both.

Each lookup is one bounded request (5 seconds, at most 4 MiB, redirects not
followed, no archive downloaded). A missing release or checksum, a redirect, an
HTML page, any status other than `200` and a timeout all mean "not confirmed", and
`init` keeps the bundled pin. So does a machine that is offline, or one that has
used up GitHub's 60 unauthenticated API requests an hour, which machines behind
the same address share. If the host version equals the bundled pin, no lookup
happens.

OpenCode, Claude Code and the other analyzers are not looked up: `init` pins them
from what the tool reports, so a host build that was never released is not
detected.

### Analyzers

An analyzer is provisioned only when the selected toolchain can run it, and the
`# sandman analyzers:` line and the install command always agree. ESLint
declares `^20.19.0 || ^22.13.0 || >=24` for Node, which is not one minimum: Node
21, 23 and 22.0 to 22.12 fall between its ranges. On those the toolchain is
still pinned and the analyzers line reads `manual`, because ESLint would crash
there.

Analyzer pins may follow a detected host patch release on the bundled
major/minor compatibility line; otherwise Sandman keeps its bundled pin.
`init` reads each tool's own version output: ESLint, Radon and PMD report it
with `--version`, and the Go analyzers (gocognit, gocyclo) through the module
metadata that `go version -m` reads from their binaries. Crap4DotNet must be a
global tool on `PATH`. Flog's `--version` does not report a version, so Flog
keeps its bundled pin. Clippy follows the selected Rust toolchain.

### Python, Ruby and Java

These three never follow the host, because ready-made builds exist for only some
releases, and a distribution's release is often not among them.

- **Python.** mise installs Python from python-build-standalone builds and
  verifies each one's GitHub attestation, so builds from before attestations
  existed fail (`python@3.10.2` and `python@3.12.1` do; Ubuntu 24.04 ships
  3.12.3).
- **Ruby.** Even with `MISE_RUBY_COMPILE=false`, which the recipe sets, mise
  compiles a release that has no precompiled build, such as `ruby@3.1.0` or
  `ruby@2.7.8`. Compiling takes minutes and uses the image's compiler and
  libraries, so `init` does not count on it for a host release.
- **Java.** mise's Java builds are vendor-specific, so a host release cannot be
  installed exactly.

All three keep their bundled pins. The Java pin follows
[ADR-0007](../adr/0007-buildtoolspreset-and-pinned-init-scaffolding.md)'s
exact-pin rule with one existing exception: the bundled LTS pin is recorded
exactly (`# sandman java-version: 17.0.10`) but installed by its major version
(`mise use -g --pin java@17`), because mise cannot install that patch release.
Use `--tool-version` to choose another release.

## Non-interactive init

Use flags when running in automation:

```bash
sandman init \
  --agent opencode \
  --build-tools node \
  --tool-version lts \
  --parallel 2 \
  --review-command "/sandman review" \
  --review-timeout 1800
```

Omitting `--review-command` records an empty `review_command`, which selects
blind review. Pass a non-empty command, such as `/sandman review`, to delegate
to the review daemon, or another command to use a different external reviewer.
`--review-timeout` applies only to delegated review.

Useful init flags:

| Flag | Purpose |
|------|---------|
| `--agent` | Default built-in agent preset (`opencode` or `claude`); written as `agent` and `review_agent`, with the preset's default model, and always installed in the image |
| `--install-agents` | The agents the image installs, repeatable or comma-separated (`--install-agents opencode,claude`); see [Agents in the image](#agents-in-the-image) |
| `--model` | Default agent model |
| `--variant` | Default provider-specific implementation model variant |
| `--build-tools` | Build-tools preset |
| `--tool-version` | Language/tool version selector |
| `--parallel` | Default concurrent agent runs |
| `--parallel-reviews` | Default concurrent review runs |
| `--review-command` | Review command stored as `review_command`; empty selects blind review, a non-empty command selects delegated review; each Run's Task carries it, and the shared skills read it when used directly |
| `--base-branch` | Base branch stored as `git.base_branch`; omitted, `init` records the repository's default branch (`origin/HEAD`), else `main` |
| `--retries` | Persist default retry count |
| `--run-idle-timeout` | Persist idle timeout in seconds |
| `--review-timeout` | Persist delegated review response timeout in seconds; minimum `240`, default `1800`; blind review has no timeout |

The `opencode` preset installs `@opencode/cli@2.x` and pins the detected host
version, or its fallback pin when the CLI is absent. A host on an unsupported
major fails before writing the scaffold. A host still on OpenCode v1 scaffolds
the v2 pin and prints a warning, because worktree runs need OpenCode v2 on the
host. `--agent opencode-v2` is a deprecated spelling of `--agent opencode`.
Re-run `sandman init` to replace an image that installs `opencode-ai`; a
Dockerfile that still installs it is rejected before any container starts. See
[OpenCode](agent-compatibility.md#opencode).

## Changing presets later

To change the preset after initialization:

```bash
sandman config set build_tools python
sandman init --build-tools python --tool-version 3.12
```

The config value controls future runs, and re-running `init` regenerates the scaffolded Dockerfile for the selected preset.

## Agents in the image

The repository chooses which agents the image installs. The scaffolded Dockerfile starts with `# sandman ...` metadata comments, and `# sandman installed-agents:` lists the built-in agent presets installed in the image: one install line per agent, plus the header.

```bash
sandman init --agent opencode --install-agents opencode,claude
```

`--install-agents` is repeatable or comma-separated, and `--agent` still means only the default agent. Without it, the installed agents are the agents already in the header, plus the built-in agent CLIs found on the host `PATH`, plus the default agent and the review agent, so re-running `init` never removes an agent from the image. An explicit set must contain `agent` and `review_agent`; otherwise `init` fails before it writes any file. There is no interactive prompt.

In a container sandbox mode, Sandman checks the header before any GitHub lookup, worktree or container work:

- `sandman run --agent` / `--model` (also with `--continue`), `sandman review --agent` / `--model`, `sandman config set agent|review_agent|model|review_model`, each batch of a running review daemon, and the container preflight refuse an agent that is not installed, and a `claude-agent/<model>` model whose owner (`claude`) is not installed.
- The error names the missing agent and the fix, for example ``re-run `sandman init --install-agents opencode,claude` ``.
- Worktree sandbox mode runs the host's own tools and credentials, so it skips these checks.

`# sandman default-agent:` is no longer written and is ignored when read; an image scaffolded by an earlier version keeps working. Dockerfiles without `# sandman` metadata are treated as custom and are not validated.

## See also

- [Installation](../get-started/install.md) — first project setup
- [Configuration](configuration.md) — full config schema
- [Sandbox Modes](sandbox-modes.md) — how the scaffolded Dockerfile is used
- [Agent Compatibility](agent-compatibility.md) — built-in agent preset behavior, including Claude Code auth and limitations
