package scaffold

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A host tool version is only a candidate. The generated Dockerfile downloads
// an exact release asset for it, so a host version is used only when that asset
// is confirmed to exist; otherwise the bundled pin is kept. These functions are
// the single source of each download URL, shared by the Dockerfile renderer and
// by the lookup, so the URL that is checked is the URL that is downloaded.

// rtkArchiveURL is the RTK release archive the Dockerfile downloads.
func rtkArchiveURL(version string) string {
	return fmt.Sprintf("https://github.com/rtk-ai/rtk/releases/download/%s/rtk-x86_64-unknown-linux-musl.tar.gz", version)
}

// otpArchiveURL is the precompiled Erlang/OTP build mise downloads for
// `ImageOS=ubuntu22 MISE_ERLANG_COMPILE=false mise use erlang@<otp>`. Builds
// exist only for some releases: OTP 24.3 and later, and not every patch.
func otpArchiveURL(otp string) string {
	return fmt.Sprintf("https://builds.hex.pm/builds/otp/amd64/ubuntu-22.04/OTP-%s.tar.gz", otp)
}

// elixirArchiveURL is the precompiled Elixir build mise downloads for
// `mise use elixir@<elixir>`, where elixir keeps its `-otp-<N>` suffix.
func elixirArchiveURL(elixir string) string {
	return fmt.Sprintf("https://builds.hex.pm/builds/elixir/v%s.zip", elixir)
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
	// directTypes: the asset is served at the URL itself, so HEAD must answer
	// 200 with one of these archive content types. Empty when the host
	// publishes through a redirect.
	directTypes []string
	// redirectHost and redirectPath: the asset is published through release
	// storage, so HEAD must answer a redirect to an https URL on this host (or a
	// subdomain) whose path starts with redirectPath. Empty when the host serves
	// the archive directly.
	redirectHost string
	redirectPath string
}

// assetRules are the hosts whose answers the lookup knows how to read, with
// the shape each really sends (checked by TestReleaseAssetLookupsAgainstTheRealServers):
// GitHub answers an existing release asset with a 302 to its release storage
// and a missing one with 404; builds.hex.pm answers 200 with the archive.
var assetRules = map[string]assetRule{
	"github.com": {redirectHost: "githubusercontent.com", redirectPath: "/github-production-release-asset"},
	"builds.hex.pm": {directTypes: []string{
		"application/x-tar", "application/zip", "application/gzip", "application/x-gzip", "application/octet-stream",
	}},
}

// probeAssetAvailable asks whether the asset at rawURL exists with one bounded
// HEAD request, without downloading it. Redirects are not followed: the first
// answer is read against the host's rule. A host without a rule, a missing
// asset (404) and every other answer are "not confirmed".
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
	if rule.redirectHost != "" {
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			target, err := resp.Location()
			if err == nil && target.Scheme == "https" && hostIsOrUnder(target.Hostname(), rule.redirectHost) && strings.HasPrefix(target.Path, rule.redirectPath) {
				return true, nil
			}
		}
		return false, fmt.Errorf("unexpected answer %d (location %q) for %s", resp.StatusCode, resp.Header.Get("Location"), rawURL)
	}
	if resp.StatusCode == http.StatusOK {
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		for _, want := range rule.directTypes {
			if mediaType == want {
				return true, nil
			}
		}
	}
	return false, fmt.Errorf("unexpected answer %d (%q) for %s", resp.StatusCode, resp.Header.Get("Content-Type"), rawURL)
}

// hostIsOrUnder reports whether host is domain or one of its subdomains.
func hostIsOrUnder(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}
