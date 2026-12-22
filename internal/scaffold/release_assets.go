package scaffold

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// A host tool version is only a candidate. The generated Dockerfile downloads
// an exact release asset for it, so a host version is used only when that asset
// is confirmed to exist; otherwise the bundled pin is kept. These functions are
// the single source of each download URL, shared by the Dockerfile renderer and
// by the lookup, so the URL that is checked is the URL that is downloaded.

// miseArchiveURL is the mise release archive for a Linux architecture, named as
// mise names it: x64 or arm64.
func miseArchiveURL(version, arch string) string {
	return fmt.Sprintf("https://github.com/jdx/mise/releases/download/%s/mise-%s-linux-%s.tar.gz", version, version, arch)
}

// rtkArchiveURL is the RTK release archive for amd64 images, and the one a host
// RTK version is confirmed with.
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

// assetRule is the one response shape that confirms an asset on a host. A
// server also answers a missing asset with a login redirect, a captive-portal
// page or a "not modified", so "not an error" is never confirmation.
type assetRule struct {
	// redirectHost and redirectPath: the asset is published through release
	// storage, so HEAD must answer a redirect to an https URL on this host (or a
	// subdomain) whose path starts with redirectPath.
	redirectHost string
	redirectPath string
	// catalog: the URL's fragment names a record in a build catalog served at
	// the URL itself, and the record must carry a checksum.
	catalog bool
}

// assetRules are the hosts whose answers the lookup knows how to read, with
// the shape each really sends (checked by TestReleaseAssetLookupsAgainstTheRealServers):
// GitHub answers an existing release asset with a 302 to its release storage
// and a missing one with 404; builds.hex.pm publishes a catalog of lines
// `<name> <sha> <date> [<checksum>]`.
var assetRules = map[string]assetRule{
	"github.com":    {redirectHost: "githubusercontent.com", redirectPath: "/github-production-release-asset"},
	"builds.hex.pm": {catalog: true},
}

// maxCatalogBytes bounds a catalog read; the largest is about 100 KB.
const maxCatalogBytes = 4 << 20

// probeAssetAvailable asks whether the asset at rawURL is confirmed to exist
// with one bounded request that downloads no archive. A host without a rule,
// a missing asset and every other answer are "not confirmed".
func probeAssetAvailable(rawURL string) (bool, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false, err
	}
	rule, ok := assetRules[u.Hostname()]
	if u.Scheme != "https" || !ok {
		return false, fmt.Errorf("no confirmation rule for %s", rawURL)
	}
	return confirmAsset(&http.Client{}, rawURL, rule, assetLookupTimeout)
}

func confirmAsset(base *http.Client, rawURL string, rule assetRule, timeout time.Duration) (bool, error) {
	client := *base
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if rule.catalog {
		return confirmCatalogRecord(&client, rawURL)
	}
	req, err := http.NewRequest(http.MethodHead, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "sandman-init")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		target, err := resp.Location()
		if err == nil && target.Scheme == "https" && hostIsOrUnder(target.Hostname(), rule.redirectHost) && strings.HasPrefix(target.Path, rule.redirectPath) {
			return true, nil
		}
	}
	return false, fmt.Errorf("unexpected answer %d (location %q) for %s", resp.StatusCode, resp.Header.Get("Location"), rawURL)
}

// confirmCatalogRecord reads the catalog at rawURL and reports whether it has
// the record named by the URL's fragment with a checksum, which is what mise
// requires before it installs a precompiled build. Only a 200 is read, the read
// is bounded, and a page that is not a catalog simply has no such record.
func confirmCatalogRecord(client *http.Client, rawURL string) (bool, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Fragment == "" {
		return false, fmt.Errorf("no record named in %s", rawURL)
	}
	name := u.Fragment
	u.Fragment = ""
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "sandman-init")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("unexpected answer %d for %s", resp.StatusCode, u)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return false, err
	}
	if len(body) > maxCatalogBytes {
		return false, fmt.Errorf("catalog %s is larger than %d bytes", u, maxCatalogBytes)
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 4 && fields[0] == name {
			return catalogChecksum.MatchString(fields[3]), nil
		}
	}
	return false, nil
}

// catalogChecksum is the SHA-256 a build record carries when mise can verify it.
var catalogChecksum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// hostIsOrUnder reports whether host is domain or one of its subdomains.
func hostIsOrUnder(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}
