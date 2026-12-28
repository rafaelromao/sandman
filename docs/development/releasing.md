# Releasing Sandman

This guide is the canonical release procedure for maintainers. It describes the
automation committed in this repository; it does not replace the focused work
on release authorization ([#2389](https://github.com/rafaelromao/sandman/issues/2389)),
the first-release bootstrap ([#2390](https://github.com/rafaelromao/sandman/issues/2390)),
Go prerequisites ([#2391](https://github.com/rafaelromao/sandman/issues/2391)), or
binary installation ([#2392](https://github.com/rafaelromao/sandman/issues/2392)).

## Release Flow

1. Merge a change request into `main` after the required CI checks pass.
2. The `Release` workflow runs on the push to `main`. Release Please reads
   `release-please-config.json` and `.release-please-manifest.json`, then opens
   or updates a release change request when the commit history contains a
   release-bearing change.
   The workflow then refreshes any pending release branch from current `main`,
   even when Release Please reports that its generated release content is
   unchanged. This includes merged test, documentation, and CI repairs without
   changing their SemVer effect. The refresh uses the release credential and
   an expected-head guard; conflicts or concurrent head changes fail visibly
   instead of force-updating the branch. A branch that already contains `main`
   is left alone, so an unchanged run does not restart validation unnecessarily.
3. Review the generated release change request. It is the authorization point
   for the next version and release notes. Release Please branch updates run the
   exhaustive `Full Regression - Linux` suite and the focused `Native
   Compatibility` suite (four parallel arch-specific jobs: `Native
   Compatibility (linux/amd64)` on `ubuntu-latest`, `Native
   Compatibility (darwin/amd64)` on `macos-15-intel`, `Native Compatibility
   (darwin/arm64)` on `macos-15`, and `Native Compatibility (linux/arm64)` on
   `ubuntu-24.04-arm`, then `Native Compatibility gate`, which requires a passing
   report from all four). Their results appear on the release change request.
   Reviewers must not merge a failed or incomplete suite. Check the SHA-bound
   scenario and prerequisite reports described in `testing.md`, including the
   independent unit/browser, smoke, integration and scripted host/container results.
   Release Please now calculates later RC versions from merged release-bearing
   Conventional Commits.
4. Merging the release change request triggers fresh CI, regression and native
   validation of the exact merged main SHA. Prior release-branch results cannot
   authorize publication of this new commit.
5. After the publication gate succeeds, the publisher creates an immutable tag
   and draft release, sets up the patched Go toolchain from `.go-version`, and
   runs GoReleaser `v2.10.1` with `release --clean --draft`. It then signs
   [build provenance](#build-provenance) for the packaged files. Finalization verifies
   all four archives and the signed checksums before exposing the release. Go `1.26.0` from `go.mod`
   remains the language minimum; `.go-version` selects the patched build toolchain.
   The workflow never moves a tag, but nothing else enforces this until the
   [tag ruleset](#maintainer-follow-up-protect-release-tags) is active.

If Release fails at startup with no jobs, inspect its workflow annotations first.
The reusable CI call must grant `contents: read`, `actions: read` and
`pull-requests: read`; GitHub validates nested job permissions even when the
candidate condition would skip validation. A startup failure also prevents
Release Please maintenance from refreshing the pending branch. After merging a
workflow repair, dispatch Release on current `main` to refresh that branch;
rerunning an old run retains its old workflow source.

To diagnose a release, inspect the Release run's publication gate, the SHA-bound
validation reports, then the draft and GoReleaser output. A failed or incomplete
gate prevents tag and release creation. See recovery instructions below.

Release validation uses real OpenCode with a scripted local model endpoint.
The one exception is the review smoke, which asks the anonymous OpenCode free
tier to review and grade a few code-review cases and gates publication; a
free-tier limit fails it, so rerun the job after the limit resets. No provider
credential and no Claude hosted model runs in CI or gates publication.
Use the explicit local diagnostics in [testing.md](testing.md#local-live-provider-diagnostics)
when hosted behavior needs investigation.

The configured release targets are:

- `sandman_<version>_linux_amd64.tar.gz`
- `sandman_<version>_linux_arm64.tar.gz`
- `sandman_<version>_darwin_amd64.tar.gz`
- `sandman_<version>_darwin_arm64.tar.gz`
- `checksums.txt`

The exact archive names are produced by `.goreleaser.yml`; use the assets on
the published release rather than guessing a version string.

## Build Provenance

`checksums.txt` comes from the same release as the archives, so it proves that a
download is intact, not where it was built. For that, the `publish` job signs one
[artifact attestation](https://docs.github.com/en/actions/concepts/security/artifact-attestations)
that covers the four archives and `checksums.txt`. Releases up to `v1.0.0-rc.3`
have none.

GitHub stores the attestation with the repository. It is not a release asset, so
a release still has exactly the five files above. `scripts/install.sh` neither
needs nor checks it, and works the same for releases with and without one.

After each release, download an archive and `checksums.txt`, and check both. This
needs GitHub CLI 2.68.0 or later. On macOS, replace `sha256sum` with `shasum -a 256`:

```bash
TAG=vX.Y.Z
ARCHIVE="sandman_${TAG#v}_linux_amd64.tar.gz"
SHA=$(gh api "repos/rafaelromao/sandman/commits/${TAG}" --jq .sha) || SHA=
check_provenance() {
  gh attestation verify "$1" \
    --repo rafaelromao/sandman \
    --signer-workflow rafaelromao/sandman/.github/workflows/release.yml \
    --source-ref refs/heads/main \
    --source-digest "${SHA:?}"
}
gh release download "$TAG" --repo rafaelromao/sandman --pattern "$ARCHIVE" --pattern checksums.txt &&
  check_provenance "$ARCHIVE" && check_provenance checksums.txt &&
  grep -F "  ${ARCHIVE}" checksums.txt > checksum-entry && sha256sum -c checksum-entry
```

- `--source-ref` is `refs/heads/main`, not the tag, because the Release workflow
  runs on `main`. Without this flag, an edited `release.yml` on any other branch
  would also pass.
- `--source-digest` ties the files to the commit that the tag names now. `gh`
  ignores an empty value, so `SHA` is cleared when the lookup fails and `${SHA:?}`
  then stops the check.
- `gh attestation verify` checks a file's content, not its name. The entries in
  `checksums.txt` tie each archive name and version to its content, so the last
  command compares the archive with its entry.

To install one release with that release's own installer, pin the installer URL to
the tag instead of `main`:

```bash
TAG=vX.Y.Z
curl -fsSL "https://raw.githubusercontent.com/rafaelromao/sandman/${TAG}/scripts/install.sh" | sh -s -- --version "$TAG"
```

### Maintainer follow-up: protect release tags

No tag ruleset protects release tags yet, so anyone with write access can move or
delete one. In the repository settings, under Rules / Rulesets, create a tag ruleset:

1. Set enforcement to Active and target the tags `v*`.
2. Turn on **Restrict updates** and **Restrict deletions**, with no bypass actors.
3. Leave **Restrict creations** off. The `publish` job creates each tag with its
   workflow token and would fail.
4. Read the result back with `gh api repos/rafaelromao/sandman/rulesets`, and
   update this section.

## Versioning Policy

Release Please uses the Conventional Commits in merged commit history to
decide whether a release is needed and which SemVer component changes. The
repository's current policy is:

| Commit | Version effect |
|--------|----------------|
| `feat:` | Minor release |
| `fix:` or `perf:` | Patch release |
| `feat!:` / `fix!:` / `perf!:` | Major release |
| `docs:`, `chore:`, `refactor:`, `test:`, `build:`, `ci:`, `revert:` | No release bump |

Use a `!` after the type or scope for a breaking `feat`, `fix`, or `perf`.
Conventional Commits also defines a `BREAKING CHANGE:` footer. Release Please
can use either marker when parsing a release-bearing commit; either marker
changes that commit's effect to a major release. For this repository, use the
accepted `feat!`, `fix!`, or `perf!` title form as well so the commit history,
change-request title, and CI policy agree. The title gate does not accept
arbitrary breaking variants such as `docs!:`.

This is separate from pull-request title validation. The
`semantic-pull-request` job validates the title of every change request using
the regex in [`AGENTS.md`](../../AGENTS.md#branching-and-versioning-rules),
including non-release-bearing types. That check does not inspect the complete
commit history and does not itself create a release. Release Please evaluates
the merged history after changes land on `main`.

The exact title policy is also summarized in
[`CONTRIBUTING.md`](../../CONTRIBUTING.md#conventional-commits) and enforced by
[`.github/workflows/go.yml`](../../.github/workflows/go.yml).

## Changelog Ownership

`CHANGELOG.md` is a curated, repository-owned changelog. It contains the
reconstructed `0.2.0` entry and the `Unreleased` section, and the pull-request
template asks contributors to update it for user-facing changes. Release Please
reads this file when preparing the bootstrap release, so its generated notes
must preserve the curated entry.

The RC1 bootstrap override was removed after `v1.0.0-rc.1` was verified.
Release Please now calculates subsequent RC versions automatically from merged
release-bearing Conventional Commits and the prerelease strategy. Maintainers
continue to own the curated changelog and release contributors should update it
in the same change request as user-facing behavior.

## Version Output

Both commands use the same build version and prefix it with `sandman`:

```console
$ sandman --version
sandman 1.0.0-rc.1
$ sandman version
sandman 1.0.0-rc.1
```

The sources of that value differ by build path:

| Build path | Version value |
|------------|---------------|
| Release binary | GoReleaser injects `.Version` into `main.version`; the release tag is `v1.0.0-rc.1`, while GoReleaser's version value is displayed without the tag's `v` prefix (for example `1.0.0-rc.1`) |
| `make build` | `VERSION` may be supplied explicitly; otherwise it comes from `git describe --tags --always --dirty`, so it can be `v1.0.0-rc.1`, a commit hash, or a dirty description |
| `go install ./cmd/sandman` | The Makefile is bypassed; a local checkout normally reports Go's `(devel)` build-info version, while a module install from a versioned source can report a pseudo-version; the final fallback is `dev` |
| `go install github.com/rafaelromao/sandman/cmd/sandman@v1.0.0-rc.1` | Go embeds the requested module version, normally `v1.0.0-rc.1` |

The intentional policy is to preserve the `v` prefix on Git tags and Go module
versions, while accepting the GoReleaser and local-build differences described
above. A release artifact's version output should therefore be checked with
`sandman --version`, not inferred from the archive filename alone.

The prompt guidance repeats the title/history distinction so agents do not
mistake the CI title gate for release calculation. Its wording was checked
against the regex in `AGENTS.md`, `.github/workflows/go.yml`, the Release Please
config, and the version command tests; no sandbox behavior change is claimed.

## Toolchain Determinism

The production release job explicitly installs the Go version declared by
`.go-version` and pins GoReleaser to `v2.10.1`. Both steps require the publication
gate to succeed and are skipped for an already public release. The pull-request
snapshot workflow shares these toolchain selections.

## Refreshing the Scaffolded Image Pins

`sandman init` writes pins that live in `internal/scaffold`. When you change one,
change what goes with it:

| Pin | Where | Also update |
|-----|-------|-------------|
| `DefaultMISEVersion` | `scaffolder.go` | `miseChecksums`, from `SHASUMS256.txt` in the mise release (`linux-x64.tar.gz` and `linux-arm64.tar.gz`) |
| `DefaultRTKVersion` | `scaffolder.go` | `rtkChecksums`, from `checksums.txt` in the RTK release (the two `unknown-linux-musl` archives) |
| `DefaultPMDVersion` | `scaffolder.go` | `pmdChecksums`: PMD publishes no checksum file, so run `sha256sum` on the release's `-bin.zip` |
| `bookwormSlimDigest` | `image_pins.go` | nothing; use the index digest of `debian:bookworm-slim`, not one architecture's |
| `DefaultUVVersion`, `bundlerReleases` | `image_pins.go` | the minimum Ruby of each Bundler release |
| Go `latest` in `bundledGoVersionCatalog` | `scaffolder.go` | the entries for its own minor and the previous one, which `lts` resolves to |

`internal/scaffold/scaffolder_test.go` and `internal/cmd/init_test.go` spell out the
bundled mise and RTK steps on purpose, so update them too. The unit tests fail when
a bundled version has no checksum and when the Go `latest` is older than
`.go-version`. Then check the mise, RTK and PMD checksums against GitHub, and that
Docker Hub serves the digest as `bookworm-slim` for both architectures:

```bash
SANDMAN_TEST_RELEASE_ASSETS=1 go test ./internal/scaffold -run '^TestImagePinsMatchTheRealServers$' -count=1 -v
```

## First RC Verification

`v1.0.0-rc.1` has been verified: GitHub shows the tag and release as a
prerelease, all four platform archives and `checksums.txt` are present, and the
released binary reports version `1.0.0-rc.1`. Leave the manifest at the
Release Please-generated RC1 state; the next release-bearing merged history
determines the next version automatically.

### Validated-source publication and recovery

Release Please creates/refreshes PRs with `skip-github-release: true`, independently
of release validation failures. The Release workflow recognizes a candidate only
when the main commit changes `.release-please-manifest.json` from its first parent.
The immutable merged SHA, rather than release-branch evidence, runs the reusable
CI, regression and native workflows. These expensive checks remain outside the
ordinary PR path. The production release job explicitly installs the pinned Go
and GoReleaser versions after the publication gate succeeds.

Only after that gate succeeds does publication create an immutable tag and draft
release. GoReleaser uses `release.use_existing_draft: true` to upload to the prepared
draft, with `release.draft: true` and `--draft` retaining draft state. The job then signs
provenance for the packaged files. Finalization downloads every asset and
verifies exactly the four platform archives against `checksums.txt`, and that
`checksums.txt` is the signed file, before making
the draft public. A failed validation creates no tag/release; failed packaging,
upload, signing or finalization leaves a draft, never a complete public release. Existing tags must resolve
to the candidate SHA. Tags are never moved and assets are never overwritten.
Publication runs serialize without cancelling validation. Later main commits do
not change the candidate's SHA; strict up-to-date PR protection handles concurrent
merges before admission (see testing.md for live enforcement verification).

Rerun the failed Release run, or dispatch Release at the same main release commit.
A fully published release at that immutable tag is a no-op. An empty draft can be
retried. A partially uploaded draft fails closed: inspect the failed run, confirm
the tag SHA, then remove only that draft's partial assets and rerun. Never delete
or replace assets of an already public release. Do not dispatch a later unrelated
main commit expecting it to publish an earlier version; rerun the original run.
If a tag points elsewhere, stop and investigate rather than force-update it.
The manual recovery operation must retain the same reviewed source and rerun all
validation. GitHub Actions logs retain the run ID/attempt and SHA of each required
job; regression/native artifacts retain scenario, platform and tool evidence.

When signing or finalization fails, for example during a Sigstore or GitHub outage,
the draft is private but already holds all five files. Remove all five from that draft,
then rerun: the rerun builds, signs and uploads new ones. If finalization failed, the
earlier attestation stays in the repository, but it covers files that were never
published. If finalization reports `unsigned checksums`, `checksums.txt` in the draft is
not the file that was signed. Find out who changed the draft before you remove anything.

A rerun uses the workflow and scripts of the candidate commit, so it cannot pick up a
repair. If the job fails the same way each time, leave the draft private, repair `main`
and publish the next version. That needs a release-bearing commit such as `fix:`,
because `ci:` and `build:` commits do not cause a release.
