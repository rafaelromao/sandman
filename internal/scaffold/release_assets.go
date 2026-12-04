package scaffold

import (
	"fmt"
	"net/http"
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

// probeAssetAvailable asks whether the asset at url exists with one bounded
// HEAD request, without downloading it. Redirects are not followed: GitHub
// answers an existing release asset with a redirect to its storage, and a
// missing one with 404, so the first answer is enough.
func probeAssetAvailable(url string) (bool, error) {
	return probeAssetAvailableWithin(url, assetLookupTimeout)
}

func probeAssetAvailableWithin(url string, timeout time.Duration) (bool, error) {
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(http.MethodHead, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "sandman-init")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400:
		return true, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("unexpected status %d for %s", resp.StatusCode, url)
	}
}
