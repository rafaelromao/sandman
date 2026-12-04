package scaffold

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// assetsConfirmed answers that every release asset exists.
func assetsConfirmed(string) (bool, error) { return true, nil }

// fakeAssets answers from a set of URLs that exist and records every lookup,
// so a test can assert which URL was asked about.
type fakeAssets struct {
	exists map[string]bool
	err    error
	asked  []string
}

func (f *fakeAssets) available(url string) (bool, error) {
	f.asked = append(f.asked, url)
	if f.err != nil {
		return false, f.err
	}
	return f.exists[url], nil
}

// The two shapes a host can publish an asset in. The rules mirror assetRules,
// pointed at the local TLS server.
var (
	directRule   = assetRule{directTypes: []string{"application/x-tar", "application/zip"}}
	redirectRule = assetRule{redirectHost: "127.0.0.1", redirectPath: "/github-production-release-asset"}
)

// "Not an error" is not confirmation: a missing archive can answer with a login
// redirect, an HTML page or a 304. Only the shape the host really sends for a
// published asset confirms it.
func TestConfirmAssetReadsOnlyThePublishedShape(t *testing.T) {
	var followed atomic.Int32
	mux := http.NewServeMux()
	archive := func(contentType string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("lookup used %s, want a HEAD that downloads nothing", r.Method)
			}
			w.Header().Set("Content-Type", contentType)
		}
	}
	redirect := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}
	}
	mux.HandleFunc("/tar", archive("application/x-tar"))
	mux.HandleFunc("/zip-with-charset", archive("application/zip; charset=binary"))
	mux.HandleFunc("/html", archive("text/html; charset=utf-8"))
	mux.HandleFunc("/no-type", archive(""))
	mux.HandleFunc("/published", redirect("/github-production-release-asset/1/asset"))
	mux.HandleFunc("/login", redirect("/login?return_to=%2Fdownload"))
	mux.HandleFunc("/other-path", redirect("/somewhere/else"))
	mux.HandleFunc("/lookalike-suffix", redirect("https://evil127.0.0.1/github-production-release-asset/1"))
	mux.HandleFunc("/lookalike-subdomain", redirect("https://127.0.0.1.evil.example/github-production-release-asset/1"))
	mux.HandleFunc("/no-location", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusFound) })
	mux.HandleFunc("/github-production-release-asset/", func(http.ResponseWriter, *http.Request) { followed.Add(1) })
	mux.HandleFunc("/not-modified", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) })
	mux.HandleFunc("/missing", http.NotFound)
	mux.HandleFunc("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/broken", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	plain := httptest.NewServer(redirect("/github-production-release-asset/1/asset"))
	defer plain.Close()

	for _, tc := range []struct {
		name    string
		rule    assetRule
		path    string
		want    bool
		wantErr bool
	}{
		{"archive served directly", directRule, "/tar", true, false},
		{"archive with a content-type parameter", directRule, "/zip-with-charset", true, false},
		{"HTML 200 is not an archive", directRule, "/html", false, true},
		{"200 without a content type", directRule, "/no-type", false, true},
		{"redirect where the archive must be direct", directRule, "/published", false, true},
		{"release storage redirect", redirectRule, "/published", true, false},
		{"login redirect", redirectRule, "/login", false, true},
		{"redirect to another path", redirectRule, "/other-path", false, true},
		{"redirect to a host that only ends like the storage host", redirectRule, "/lookalike-suffix", false, true},
		{"redirect to a subdomain of an unrelated domain", redirectRule, "/lookalike-subdomain", false, true},
		{"redirect without a location", redirectRule, "/no-location", false, true},
		{"archive where a redirect is required", redirectRule, "/tar", false, true},
		{"304 under a direct rule", directRule, "/not-modified", false, true},
		{"304 under a redirect rule", redirectRule, "/not-modified", false, true},
		{"missing under a direct rule", directRule, "/missing", false, false},
		{"missing under a redirect rule", redirectRule, "/missing", false, false},
		{"throttled", redirectRule, "/limited", false, true},
		{"server error", directRule, "/broken", false, true},
		{"slower than the bound", directRule, "/slow", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := confirmAsset(srv.Client(), srv.URL+tc.path, tc.rule, 300*time.Millisecond)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got %v, %v; want %v, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
	if n := followed.Load(); n != 0 {
		t.Fatalf("the redirect target was requested %d times; the first answer is enough", n)
	}

	t.Run("redirect over plain http", func(t *testing.T) {
		got, err := confirmAsset(plain.Client(), plain.URL+"/x", redirectRule, 300*time.Millisecond)
		if got || err == nil {
			t.Fatalf("a redirect to http must not confirm an asset: got %v, %v", got, err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		client, url := srv.Client(), srv.URL+"/tar"
		srv.Close()
		if got, err := confirmAsset(client, url, directRule, 300*time.Millisecond); got || err == nil {
			t.Fatalf("an unreachable host must not confirm an asset: got %v, %v", got, err)
		}
	})
}

// The lookup reads only hosts it has a rule for, over https, and every URL the
// scaffold asks about must have one: a new asset URL without a rule would
// silently never be confirmed.
func TestEveryAssetURLHasAConfirmationRule(t *testing.T) {
	for name, rawURL := range map[string]string{
		"rtk":    rtkArchiveURL("v1.4.0"),
		"otp":    otpArchiveURL("27.2.4"),
		"elixir": elixirArchiveURL("1.18.4-otp-27"),
	} {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme != "https" {
			t.Fatalf("%s: %q is not an https URL (%v)", name, rawURL, err)
		}
		if _, ok := assetRules[u.Hostname()]; !ok {
			t.Errorf("%s: no assetRules entry for %s", name, u.Hostname())
		}
	}
	for _, rawURL := range []string{"http://github.com/x", "https://example.com/x", "://bad"} {
		if ok, err := probeAssetAvailable(rawURL); ok || err == nil {
			t.Errorf("%s must be unconfirmed with an error, got %v, %v", rawURL, ok, err)
		}
	}
}

// A host RTK that passes the hook check can still have no published archive for
// the Linux image. The URL that is looked up must be the URL the Dockerfile
// downloads.
func TestScaffoldHostRTKRequiresAConfirmedArchive(t *testing.T) {
	download := regexp.MustCompile(`curl -fsSL (\S+rtk-x86_64-unknown-linux-musl\.tar\.gz) \|`)
	for _, tc := range []struct {
		name        string
		host        string
		exists      map[string]bool
		err         error
		wantVersion string
		wantAsked   []string
	}{
		{"published archive", "1.4.0", map[string]bool{rtkArchiveURL("v1.4.0"): true}, nil, "v1.4.0", []string{rtkArchiveURL("v1.4.0")}},
		{"archive that does not exist", "1.4.0", nil, nil, DefaultRTKVersion, []string{rtkArchiveURL("v1.4.0")}},
		{"lookup fails", "1.4.0", nil, errors.New("offline"), DefaultRTKVersion, []string{rtkArchiveURL("v1.4.0")}},
		{"bundled pin is never looked up", "1.3.0", nil, nil, DefaultRTKVersion, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets := &fakeAssets{exists: tc.exists, err: tc.err}
			s := &Scaffolder{AssetAvailable: assets.available, HostVersion: func(tool string) (string, error) {
				if tool == "rtk" {
					return tc.host, nil
				}
				return "", os.ErrNotExist
			}}
			dir := t.TempDir()
			if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode"}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			content := string(data)
			if !strings.Contains(content, "# sandman rtk-version: "+tc.wantVersion+"\n") {
				t.Errorf("want rtk-version %s:\n%s", tc.wantVersion, content)
			}
			match := download.FindStringSubmatch(content)
			if match == nil || match[1] != rtkArchiveURL(tc.wantVersion) {
				t.Errorf("Dockerfile downloads %v, want %s", match, rtkArchiveURL(tc.wantVersion))
			}
			if strings.Join(assets.asked, ",") != strings.Join(tc.wantAsked, ",") {
				t.Errorf("looked up %v, want %v", assets.asked, tc.wantAsked)
			}
			// The URL that was checked is the URL that is downloaded.
			if len(tc.wantAsked) == 1 && tc.wantVersion != DefaultRTKVersion && len(assets.asked) == 1 && match != nil && assets.asked[0] != match[1] {
				t.Errorf("checked %s but the Dockerfile downloads %s", assets.asked[0], match[1])
			}
		})
	}
}

// A matching Elixir and OTP major does not make the pair installable: mise has
// no Ubuntu 22.04 build for OTP before 24.3 or for every later patch, and the
// bundled Credo needs Elixir 1.13. Such a host pair is never offered; init keeps
// the bundled one.
func TestScaffoldHostElixirPairRequiresInstallableBuilds(t *testing.T) {
	bundled := scaffoldedDockerfile2(t, func(string) (string, error) { return "", os.ErrNotExist }, Options{BuildTools: "elixir"}, nil)
	pairLines := func(content string) string {
		var lines []string
		for _, line := range strings.Split(content, "\n") {
			if strings.HasPrefix(line, "# sandman elixir-version:") || strings.HasPrefix(line, "# sandman erlang-version:") {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	exists := func(otp, elixir string) map[string]bool {
		return map[string]bool{otpArchiveURL(otp): true, elixirArchiveURL(elixir): true}
	}

	for _, tc := range []struct {
		name      string
		elixir    string
		otp       string
		exists    map[string]bool
		err       error
		offered   bool
		wantAsked []string
	}{
		{
			name: "both builds exist", elixir: "1.18.4-otp-27", otp: "27.2.4",
			exists: exists("27.2.4", "1.18.4-otp-27"), offered: true,
			wantAsked: []string{otpArchiveURL("27.2.4"), elixirArchiveURL("1.18.4-otp-27")},
		},
		{
			// The pair the reviewer reproduced: OTP 23.3.4 has no Ubuntu 22.04
			// build, and Elixir 1.11.4 is below Credo's floor. The floor is checked
			// before any lookup, even though every asset "exists" here.
			name: "Elixir below the Credo floor", elixir: "1.11.4-otp-23", otp: "23.3.4",
			exists: exists("23.3.4", "1.11.4-otp-23"),
		},
		{
			name: "OTP build missing", elixir: "1.18.4-otp-27", otp: "27.2.4",
			exists:    map[string]bool{elixirArchiveURL("1.18.4-otp-27"): true},
			wantAsked: []string{otpArchiveURL("27.2.4")},
		},
		{
			name: "OTP 23 without a build on a supported Elixir", elixir: "1.13.4-otp-23", otp: "23.3.4",
			exists:    map[string]bool{elixirArchiveURL("1.13.4-otp-23"): true},
			wantAsked: []string{otpArchiveURL("23.3.4")},
		},
		{
			name: "Elixir build missing", elixir: "1.18.4-otp-27", otp: "27.2.4",
			exists:    map[string]bool{otpArchiveURL("27.2.4"): true},
			wantAsked: []string{otpArchiveURL("27.2.4"), elixirArchiveURL("1.18.4-otp-27")},
		},
		{
			name: "lookup fails", elixir: "1.18.4-otp-27", otp: "27.2.4",
			err: errors.New("offline"), wantAsked: []string{otpArchiveURL("27.2.4")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := func(tool string) (string, error) {
				switch tool {
				case "elixir":
					return tc.elixir, nil
				case "erlang":
					return tc.otp, nil
				}
				return "", os.ErrNotExist
			}
			newScaffolder := func(a *fakeAssets) *Scaffolder {
				return &Scaffolder{HostVersion: host, AssetAvailable: a.available}
			}

			// Interactive: is `host` among the choices?
			pickerAssets := &fakeAssets{exists: tc.exists, err: tc.err}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			if err := newScaffolder(pickerAssets).Scaffold(t.TempDir(), Options{BuildTools: "elixir"}, p); err != nil {
				t.Fatal(err)
			}
			var sawHost bool
			for _, offer := range p.offered {
				for _, choice := range offer {
					sawHost = sawHost || choice == "host"
				}
			}
			if sawHost != tc.offered {
				t.Fatalf("host offered = %v, want %v (picker: %v)", sawHost, tc.offered, p.offered)
			}
			if got, want := strings.Join(pickerAssets.asked, ","), strings.Join(tc.wantAsked, ","); got != want {
				t.Errorf("looked up %s, want %s", got, want)
			}

			// Unattended: the host pair is pinned, or the bundled one is kept.
			dir := t.TempDir()
			if err := newScaffolder(&fakeAssets{exists: tc.exists, err: tc.err}).Scaffold(dir, Options{BuildTools: "elixir"}, nil); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			got := pairLines(string(data))
			if tc.offered {
				want := "# sandman elixir-version: " + tc.elixir + "\n# sandman erlang-version: " + tc.otp
				if got != want {
					t.Fatalf("host pair not pinned:\n%s\nwant:\n%s", got, want)
				}
				return
			}
			if got != pairLines(bundled) {
				t.Fatalf("an unusable host pair replaced the bundled one:\n%s\nbundled:\n%s", got, pairLines(bundled))
			}
		})
	}
}

// TestReleaseAssetLookupsAgainstTheRealServers is opt-in because it contacts
// github.com and builds.hex.pm. It checks the one thing a fake server cannot:
// that each URL layout above still answers "exists" and "missing" the way the
// lookup reads them, so a host RTK or Elixir/OTP pair is confirmed against the
// archive the Dockerfile really downloads.
func TestReleaseAssetLookupsAgainstTheRealServers(t *testing.T) {
	if os.Getenv("SANDMAN_TEST_RELEASE_ASSETS") != "1" {
		t.Skip("set SANDMAN_TEST_RELEASE_ASSETS=1 to contact the release servers")
	}
	for _, tc := range []struct {
		name string
		url  string
		want bool
	}{
		{"bundled RTK archive", rtkArchiveURL(DefaultRTKVersion), true},
		{"RTK release that does not exist", rtkArchiveURL("v9.9.9"), false},
		{"OTP 24.3.4 build", otpArchiveURL("24.3.4"), true},
		{"OTP 26.2.5 build", otpArchiveURL("26.2.5"), true},
		{"OTP 23.3.4 has no Ubuntu 22.04 build", otpArchiveURL("23.3.4"), false},
		{"Elixir 1.18.4 on OTP 27 build", elixirArchiveURL("1.18.4-otp-27"), true},
		{"Elixir release that does not exist", elixirArchiveURL("1.99.0-otp-27"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probeAssetAvailable(tc.url)
			if err != nil || got != tc.want {
				t.Fatalf("%s: got %v, %v; want %v", tc.url, got, err, tc.want)
			}
		})
	}
}
