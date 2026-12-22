package scaffold

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// A host tool version is only a candidate. The generated Dockerfile installs an
// exact release for it, so a host version is used only when that release is
// confirmed: a mise, RTK or PMD release by the checksums GitHub publishes for its
// files, an Elixir/OTP pair by its build records. Otherwise the bundled pin is
// kept. These functions are the single source of each URL, shared by the
// Dockerfile renderer and by the lookup, so the file that is looked up is the
// file that is downloaded.

// miseArchiveURL is the mise release archive for a Linux architecture, named as
// mise names it: x64 or arm64.
func miseArchiveURL(version, arch string) string {
	return fmt.Sprintf("https://github.com/jdx/mise/releases/download/%s/mise-%s-linux-%s.tar.gz", version, version, arch)
}

// rtkArchiveURL is the RTK release archive for amd64 images.
func rtkArchiveURL(version string) string {
	return fmt.Sprintf("https://github.com/rtk-ai/rtk/releases/download/%s/rtk-x86_64-unknown-linux-musl.tar.gz", version)
}

// rtkArm64ArchiveURL is the RTK release archive for arm64 images.
func rtkArm64ArchiveURL(version string) string {
	return fmt.Sprintf("https://github.com/rtk-ai/rtk/releases/download/%s/rtk-aarch64-unknown-linux-musl.tar.gz", version)
}

// pmdArchiveURL is the PMD release zip, which serves every architecture.
func pmdArchiveURL(version string) string {
	return fmt.Sprintf("https://github.com/pmd/pmd/releases/download/pmd_releases%%2F%s/pmd-dist-%s-bin.zip", version, version)
}

// otpBuildURL identifies the precompiled Erlang/OTP build record mise requires
// for `ImageOS=ubuntu22 MISE_ERLANG_COMPILE=false mise use erlang@<otp>`: the
// catalog mise reads, with the record's name as the fragment (never sent to the
// server). The archive existing is not enough. mise refuses a record that has no
// checksum ("Hex OTP build record for OTP-24.3.4 has no checksum"), and every
// OTP release before 27.2.1, and most later patches, has none.
func otpBuildURL(otp string) string {
	return "https://builds.hex.pm/builds/otp/amd64/ubuntu-22.04/builds.txt#OTP-" + otp
}

// elixirBuildURL identifies the precompiled Elixir build record mise installs
// for `mise use elixir@<elixir>`, where elixir keeps its `-otp-<N>` suffix.
func elixirBuildURL(elixir string) string {
	return "https://builds.hex.pm/builds/elixir/builds.txt#v" + elixir
}

// assetLookupTimeout bounds one lookup, so an unreachable network can only
// delay `sandman init`, never hang it.
const assetLookupTimeout = 5 * time.Second

// defaultAssetProbe is what a Scaffolder without an AssetAvailable seam uses.
var defaultAssetProbe = probeAssetAvailable

// assetAvailable reports whether the asset at url is confirmed to exist. A
// missing asset, an unreachable host and an unexpected answer are all "not
// confirmed", which keeps the bundled pin.
func (s *Scaffolder) assetAvailable(url string) bool {
	probe := s.AssetAvailable
	if probe == nil {
		probe = defaultAssetProbe
	}
	ok, err := probe(url)
	return err == nil && ok
}

// defaultReleaseChecksums is what a Scaffolder without a ReleaseChecksums seam
// uses.
var defaultReleaseChecksums = fetchReleaseChecksums

// releaseChecksums returns the published checksum of each file. The values go
// into the Dockerfile's RUN instructions, so anything but a SHA-256 for every
// file is an error, whatever the lookup answered.
func (s *Scaffolder) releaseChecksums(urls ...string) ([]string, error) {
	lookup := s.ReleaseChecksums
	if lookup == nil {
		lookup = defaultReleaseChecksums
	}
	sums, err := lookup(urls)
	if err != nil {
		return nil, err
	}
	if len(sums) != len(urls) {
		return nil, fmt.Errorf("got %d checksums for %d files", len(sums), len(urls))
	}
	for i, sum := range sums {
		if !sha256Pattern.MatchString(sum) {
			return nil, fmt.Errorf("no SHA-256 checksum for %s", urls[i])
		}
	}
	return sums, nil
}

func fetchReleaseChecksums(urls []string) ([]string, error) {
	return readReleaseChecksums(&http.Client{}, "https://api.github.com", urls, assetLookupTimeout)
}

// releaseFileURL splits the download URL of a GitHub release file into its
// repository, tag (still escaped) and file name.
var releaseFileURL = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/releases/download/([^/]+)/([^/]+)$`)

// readReleaseChecksums reads the release the files belong to from GitHub's API,
// which needs no sign-in, and returns the SHA-256 digest of each file. GitHub
// computes the digest when the file is uploaded. A file without one, a file the
// release does not have and any answer but the release itself are errors.
func readReleaseChecksums(base *http.Client, api string, urls []string, timeout time.Duration) ([]string, error) {
	var release string
	var names []string
	for _, url := range urls {
		parts := releaseFileURL.FindStringSubmatch(url)
		if parts == nil {
			return nil, fmt.Errorf("%s is not a GitHub release file", url)
		}
		path := "/repos/" + parts[1] + "/releases/tags/" + parts[2]
		if release != "" && path != release {
			return nil, fmt.Errorf("%s is from another release than %s", url, urls[0])
		}
		release = path
		names = append(names, parts[3])
	}
	if release == "" {
		return nil, errors.New("no release files to look up")
	}
	body, err := readLookup(base, api+release, timeout)
	if err != nil {
		return nil, err
	}
	var published struct {
		Assets []struct{ Name, Digest string }
	}
	if err := json.Unmarshal(body, &published); err != nil {
		return nil, fmt.Errorf("read %s: %w", api+release, err)
	}
	digests := map[string]string{}
	for _, asset := range published.Assets {
		digests[asset.Name] = asset.Digest
	}
	var sums []string
	for _, name := range names {
		sum, ok := strings.CutPrefix(digests[name], "sha256:")
		if !ok || !sha256Pattern.MatchString(sum) {
			return nil, fmt.Errorf("%s has no SHA-256 digest for %s", api+release, name)
		}
		sums = append(sums, sum)
	}
	return sums, nil
}

// maxLookupBytes bounds one answer. The largest catalog and release are about
// 100 KB.
const maxLookupBytes = 4 << 20

// readLookup reads one page with one bounded request. It does not follow
// redirects and only a 200 is read: a missing page, a login redirect, a rate
// limit and a "not modified" are all errors.
func readLookup(base *http.Client, url string, timeout time.Duration) ([]byte, error) {
	client := *base
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sandman-init")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected answer %d for %s", resp.StatusCode, url)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLookupBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxLookupBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", url, maxLookupBytes)
	}
	return body, nil
}

// probeAssetAvailable asks whether the build record at rawURL is confirmed to
// exist. Only the build catalogs of builds.hex.pm are read, over https; every
// other URL is an error.
func probeAssetAvailable(rawURL string) (bool, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false, err
	}
	if u.Scheme != "https" || u.Hostname() != "builds.hex.pm" {
		return false, fmt.Errorf("%s is not a build catalog", rawURL)
	}
	return confirmCatalogRecord(&http.Client{}, rawURL, assetLookupTimeout)
}

// confirmCatalogRecord reads the catalog at rawURL, whose lines are `<name> <sha>
// <date> [<checksum>]`, and reports whether it has the record named by the URL's
// fragment with a checksum, which is what mise requires before it installs a
// precompiled build. A page that is not a catalog simply has no such record.
func confirmCatalogRecord(base *http.Client, rawURL string, timeout time.Duration) (bool, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Fragment == "" {
		return false, fmt.Errorf("no record named in %s", rawURL)
	}
	name := u.Fragment
	u.Fragment = ""
	body, err := readLookup(base, u.String(), timeout)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 4 && fields[0] == name {
			return sha256Pattern.MatchString(fields[3]), nil
		}
	}
	return false, nil
}

// sha256Pattern is a SHA-256 as release and build records publish it.
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
