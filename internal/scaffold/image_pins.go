package scaffold

import (
	"fmt"
	"strings"
)

// The base image of every preset. The digest names Docker Hub's multi-architecture
// index for the tag, so amd64 and arm64 builds both resolve from it.
const (
	bookwormSlimTag    = "debian:bookworm-slim"
	bookwormSlimDigest = "sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c"
)

// renderBaseImage pins the image by digest, under a comment with the tag the
// digest was read from.
func renderBaseImage(tag, digest string) string {
	repository, _, _ := strings.Cut(tag, ":")
	return "# Base image: " + tag + "\nFROM " + repository + "@" + digest + "\n"
}

// archChecksums are the SHA-256 checksums of one release's files for the image
// architectures Sandman builds.
type archChecksums struct{ amd64, arm64 string }

// The checksums of the bundled releases, keyed by version so that a checksum is
// never applied to another release. Bump them together with the Default*Version
// constants; docs/development/releasing.md has the steps. A host version's are
// read from GitHub when init runs (see pinRelease).
var (
	// From SHASUMS256.txt in the mise release.
	miseChecksums = map[string]archChecksums{
		"v2026.11.16": {
			amd64: "c68e5f254cf95352e32d8d546a7eb8c21e7d1e8dab4a2f4bd8247d8b3c250a3f",
			arm64: "23f82897bf2e85e152b4b8567b6af4aae4c283671ee0430aec3da65b38fe743b",
		},
	}
	// From checksums.txt in the RTK release.
	rtkChecksums = map[string]archChecksums{
		"v1.3.0": {
			amd64: "cdef84131115926a1a9c42aa4ec24cdadfac430d757f90424d3c07876aa83163",
			arm64: "82c3f2e3e60dc11f7e2c55656ca262fd52108ebe521f5cd3cae90c6a17691dc9",
		},
	}
	// PMD publishes no checksum file: computed from the official release zip,
	// which is the same for every architecture.
	pmdChecksums = map[string]archChecksums{
		"7.27.0": everyArch("4ae396ffaf2b0d3ef0b73a10b2925e77066f73d57a4ce9078c60e7302bcddec9"),
	}
)

// everyArch is the checksum of a file that every architecture downloads.
func everyArch(sum string) archChecksums { return archChecksums{amd64: sum, arm64: sum} }

// releaseFile is a file the generated Dockerfile downloads, with the SHA-256 the
// build checks before it unpacks the file.
type releaseFile struct{ url, sha256 string }

type archFiles struct{ amd64, arm64 releaseFile }

func miseFiles(version string, sums archChecksums) archFiles {
	return archFiles{
		amd64: releaseFile{miseArchiveURL(version, "x64"), sums.amd64},
		arm64: releaseFile{miseArchiveURL(version, "arm64"), sums.arm64},
	}
}

func rtkFiles(version string, sums archChecksums) archFiles {
	return archFiles{
		amd64: releaseFile{rtkArchiveURL(version), sums.amd64},
		arm64: releaseFile{rtkArm64ArchiveURL(version), sums.arm64},
	}
}

// pmdFiles names the same zip twice: PMD runs on Java and has one release file.
func pmdFiles(version string, sums archChecksums) archFiles {
	return archFiles{
		amd64: releaseFile{pmdArchiveURL(version), sums.amd64},
		arm64: releaseFile{pmdArchiveURL(version), sums.arm64},
	}
}

// releaseTool is a tool the generated Dockerfile downloads from its GitHub
// release.
type releaseTool struct {
	bundled   string
	checksums map[string]archChecksums
	files     func(version string, sums archChecksums) archFiles
}

var (
	miseRelease = releaseTool{DefaultMISEVersion, miseChecksums, miseFiles}
	rtkRelease  = releaseTool{DefaultRTKVersion, rtkChecksums, rtkFiles}
	pmdRelease  = releaseTool{DefaultPMDVersion, pmdChecksums, pmdFiles}
)

// pinnedRelease is the release an install step downloads. Every file has the
// checksum of that release.
type pinnedRelease struct {
	version string
	files   archFiles
}

// pinRelease pins version, which is the bundled one or a host candidate. A host
// version needs a published checksum for every file the Dockerfile downloads;
// without them, for example offline, the bundled release is pinned instead.
func (s *Scaffolder) pinRelease(tool releaseTool, version string) pinnedRelease {
	sums, ok := tool.checksums[version]
	if !ok {
		files := tool.files(version, archChecksums{})
		published, err := s.releaseChecksums(files.amd64.url, files.arm64.url)
		if err != nil {
			version, sums = tool.bundled, tool.checksums[tool.bundled]
		} else {
			sums = archChecksums{amd64: published[0], arm64: published[1]}
		}
	}
	return pinnedRelease{version, tool.files(version, sums)}
}

// installDirs are the directories an install step writes to.
type installDirs struct{ bin, opt, tmp string }

// imageDirs are the ones every generated Dockerfile uses.
var imageDirs = installDirs{bin: "/usr/local/bin", opt: "/opt", tmp: "/tmp"}

// Debian's sh has no pipefail, so each install step below downloads to a file and
// is one unbroken && chain: a failed download, a checksum mismatch or an unknown
// architecture fails the step before anything is unpacked.

// renderArchDownload renders the start of an install step: it picks the file for
// the image's architecture, downloads it to archive and checks it.
func renderArchDownload(name, archive string, files archFiles) string {
	return fmt.Sprintf(`RUN case "$(dpkg --print-architecture)" in \
      amd64) url=%s; sha256=%s ;; \
      arm64) url=%s; sha256=%s ;; \
      *) echo "sandman: no %s build for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac && \
    curl -fsSL "$url" -o %s && \
    echo "$sha256  %s" | sha256sum -c - && \
`, files.amd64.url, files.amd64.sha256, files.arm64.url, files.arm64.sha256, name, archive, archive)
}

func renderMiseInstall(files archFiles, dirs installDirs) string {
	archive := dirs.tmp + "/mise.tar.gz"
	return renderArchDownload("mise", archive, files) + fmt.Sprintf(`    tar --no-same-owner --strip-components=2 -xzf %s -C %s mise/bin/mise && \
    rm -f %s && \
    %s/mise --version
`, archive, dirs.bin, archive, dirs.bin)
}

func renderRTKInstall(files archFiles, dirs installDirs) string {
	archive := dirs.tmp + "/rtk.tar.gz"
	return renderArchDownload("rtk", archive, files) + fmt.Sprintf(`    tar --no-same-owner -xzf %s -C %s && \
    rm -f %s
`, archive, dirs.bin, archive)
}

func renderPMDInstall(version string, file releaseFile, dirs installDirs) string {
	archive := dirs.tmp + "/pmd.zip"
	return fmt.Sprintf(`RUN curl -fsSL %s -o %s && \
    echo "%s  %s" | sha256sum -c - && \
    unzip -q %s -d %s && \
    ln -s %s/pmd-bin-%s/bin/pmd %s/pmd && \
    rm -f %s
`, file.url, archive, file.sha256, archive, archive, dirs.opt, dirs.opt, version, dirs.bin, archive)
}

// DefaultUVVersion is the uv release installed next to Python. It needs Python
// 3.8 or later; every bundled Python is newer.
const DefaultUVVersion = "0.14.0"

// bundlerReleases are the Bundler pins, newest first, each with the oldest Ruby
// its gem declares. The bundled mise compiles a Ruby it has no precompiled
// build for, even with MISE_RUBY_COMPILE=false (3.1.7 was tried), so an older Ruby
// still needs a Bundler that supports it.
var bundlerReleases = []struct{ minRuby, version string }{
	{"3.2.0", "4.1.2"},
	{"3.1.0", "2.6.9"},
	{"3.0.0", "2.5.23"},
	{"2.6.0", "2.4.22"},
	{"2.3.0", "2.3.27"},
}

// bundlerVersionForRuby returns the Bundler release to install on a Ruby version.
// A Ruby older than every entry gets the last one, and its build fails there.
func bundlerVersionForRuby(ruby string) string {
	for _, release := range bundlerReleases {
		if versionAtLeast(ruby, release.minRuby) {
			return release.version
		}
	}
	return bundlerReleases[len(bundlerReleases)-1].version
}
