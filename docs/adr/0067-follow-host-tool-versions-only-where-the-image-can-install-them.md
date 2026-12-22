# ADR-0067: Follow host tool versions only where the image can install them

## Status

accepted

## Context

[ADR-0007](0007-buildtoolspreset-and-pinned-init-scaffolding.md) has
`sandman init` resolve exact pins from explicit selectors, repository hints and a
bundled catalog. Bundled pins drift from what developers run. The bundled RTK
predated the `rtk hook opencode` command that OpenCode V2's RTK plugin needs, so
the plugin disabled command rewriting inside sandboxes. Pinning the machine's own
versions keeps the sandbox aligned with where the work started.

A version that runs on the host is not necessarily one the image can install or
run. The image is Debian 12 with mise installing every toolchain. Checking host
candidates against real installs found an RTK release with no Linux archive;
Elixir/OTP pairs whose mise build record has no checksum, or whose OTP cannot
reach Hex; a .NET SDK that aborts on the image's ICU or OpenSSL; a Rust with no
`rustfmt` component; a mise too old to have the `dotnet` backend; an ESLint
outside the Node ranges it supports; and Python, Ruby and Java releases that mise
cannot install, because of unattested python-build-standalone builds, missing
precompiled Ruby builds and vendor-specific Java builds.

## Decision

- Add a host layer to ADR-0007's resolution: an explicit `--tool-version`, then a
  repository hint, then an eligible host version, then the bundled default.
  Tools without a selector (RTK, mise, OpenCode, Claude Code and the analyzers)
  use an eligible host version or the bundled pin. Interactive init offers
  `host` first.
- A host version is a candidate, never an instruction. It is eligible only when
  the Dockerfile generated for it can build and run in the image, and eligibility
  is explicit per tool: a minimum release where an older one cannot build or run
  a basic project (Go, Node, Rust, .NET); a host mise not older than the bundled
  one; an Elixir/OTP pair that matches, meets Credo's floor and has checksummed
  mise build records; an analyzer provisioned only on toolchains it supports,
  with one predicate shared by the metadata line and the install command.
  Anything else keeps the bundled pin.
- When eligibility depends on a release being published, confirm it from the
  source that decides, with one bounded request whose expected answer is strict
  for each host: a redirect to GitHub release storage, or a catalog record with a
  SHA-256 checksum. A missing, unexpected, throttled, timed-out or unreachable
  answer keeps the bundled pin. The bundled pin is never looked up.

  > **Later change (annotated 2026-12-22, #3142):** ADR-0073 confirms a host mise,
  > RTK or PMD by the SHA-256 GitHub publishes for each of its release files,
  > instead of by the redirect for RTK's archive. Offline, a host mise or PMD now
  > keeps the bundled pin too.

- Java, Python and Ruby never follow the host. Their installs depend on builds
  that mise publishes for only some releases, and a host release cannot be
  confirmed installable from its version alone.
- Probes and lookups are injected at the `Scaffolder` and `Dependencies` seams,
  so tests never read the machine or reach the network. Each floor and rule is
  verified by installing the release and running a basic project in the
  generated image; the checks against the live servers are opt-in.

## Consequences

Sandboxes match the developer's toolchains where that is safe, and a host choice
cannot produce a Dockerfile that fails to build. Offline `init` still works and
falls back to the bundled pins.

The rules and floors are point-in-time facts about upstream publications (mise's
build catalogs, the certificate `builds.hex.pm` serves) and the image's base
operating system. They need rechecking when the bundled pins or the base image
change. Offline machines cannot confirm a host RTK or Elixir/OTP pair, and
Elixir is effectively limited to recent OTP releases. Python, Ruby and Java users
choose versions with `--tool-version`.

ADR-0007's other decisions stand, and existing Dockerfiles are not rewritten.
