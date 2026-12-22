# ADR-0073: Verify host-selected downloads with checksums read at init

## Status

accepted

## Context

The Dockerfile `sandman init` writes downloads mise, RTK and PMD from their
GitHub releases. Sandman can record the checksums of the versions it bundles, but
[ADR-0067](0067-follow-host-tool-versions-only-where-the-image-can-install-them.md)
lets `init` pin the version installed on the machine instead, and Sandman cannot
know the checksum of a release it was not built with. Checking only the bundled
versions would leave the common case, a developer with a newer mise, unverified.

Three answers were considered:

- Read the checksums at `init` and write them into the Dockerfile.
- Keep `init` as it is and have the image build compare each download with the
  checksum file of the same release. The build would fetch the archive and its
  checksum from the same place at the same time, so a replaced release passes. It
  cannot work for PMD, which publishes no checksum file.
- Verify only the bundled versions.

mise and RTK publish checksum files; PMD does not. GitHub reports a SHA-256
digest for every file uploaded to a release since mid-2025, through an API that
needs no sign-in. Files uploaded earlier have none. The digest and a project's own
checksum file come from the same release, so neither proves more than the other.
Reading the digest covers the three tools with one lookup, at the cost of the
API's request limit.

## Decision

- `init` reads the checksums of a host mise, RTK or PMD from the GitHub releases
  API and writes them into the Dockerfile. The build checks a host version
  exactly as it checks a bundled one, and no unverified install step remains.
- A host version is used only when every file the Dockerfile can download for it,
  for amd64 and for arm64, has a published SHA-256. Any other answer keeps the
  bundled version, whose checksums are recorded in Sandman: a missing release or
  digest, a rate limit, a redirect, a timeout, no network.
- One lookup is one bounded request per tool, for the same URLs the Dockerfile
  downloads. A bundled version is never looked up.
- The lookup replaces ADR-0067's check that a host RTK archive exists, because a
  published checksum already proves it. ADR-0067's other rules stand, including
  the build records that confirm an Elixir/OTP pair.
- The lookup is injected at the `Scaffolder` and `Dependencies` seams, so tests
  never reach the network. The check against GitHub is opt-in.

## Consequences

A Dockerfile records what its downloads must be. Rebuilding it later, or on
another machine, fails if a release file was replaced after `init` ran. It does
not protect against a release that was already malicious when `init` read it.

`init` needs the network to follow a host mise or PMD, which it did not before;
offline it pins the bundled versions. A newer host mise that used to be accepted
without a lookup can therefore fall back. GitHub allows 60 unauthenticated API
requests an hour for each address, so machines behind a shared address can fall
back too.

Editing a mise, RTK or PMD version by hand in the Dockerfile also needs its
checksums. Existing Dockerfiles are not rewritten.
