package scaffold

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

const testChecksum = "98257c51bb8d0042c417638b4a109ce073b7044e60550887dfde5223cdea9c93"

// "Not an error" is not confirmation: a missing catalog can answer with a login
// redirect, an HTML page or a 304, and mise refuses a build record without a
// checksum even when the archive exists. Only a checksummed record confirms it.
func TestConfirmCatalogRecordReadsOnlyThePublishedShape(t *testing.T) {
	mux := http.NewServeMux()
	redirect := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}
	}
	mux.HandleFunc("/catalog", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("catalog read used %s", r.Method)
		}
		fmt.Fprintf(w, "OTP-26.2.5 412bff 2024-05-02T16:02:47Z \n")
		fmt.Fprintf(w, "OTP-27.2.1 6bf99d 2024-12-11T10:17:42Z %s\n", testChecksum)
		fmt.Fprintf(w, "OTP-27.9.9 6bf99d 2024-12-11T10:17:42Z not-a-checksum\n")
		fmt.Fprintf(w, "OTP-28.0.1 6bf99d 2025-05-01T10:17:42Z %s\n", testChecksum)
	})
	mux.HandleFunc("/html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>Sign in to continue OTP-27.2.1</body></html>")
	})
	mux.HandleFunc("/moved-catalog", redirect("/catalog"))
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, maxLookupBytes+10))
	})
	mux.HandleFunc("/not-modified", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) })
	mux.HandleFunc("/missing", http.NotFound)
	mux.HandleFunc("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/broken", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	// Keep the response blocked until the client has observed its timeout.
	// Returning on request cancellation can race with the client deadline and
	// implicitly send an empty HTTP 200 before the timeout error is observed.
	slowResponse := make(chan struct{})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		<-slowResponse
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	for _, tc := range []struct {
		name    string
		path    string
		want    bool
		wantErr bool
	}{
		{"catalog record with a checksum", "/catalog#OTP-27.2.1", true, false},
		{"another record with a checksum", "/catalog#OTP-28.0.1", true, false},
		{"record without a checksum", "/catalog#OTP-26.2.5", false, false},
		{"record with a malformed checksum", "/catalog#OTP-27.9.9", false, false},
		{"record that is not in the catalog", "/catalog#OTP-23.3.4", false, false},
		{"a name that only prefixes a record", "/catalog#OTP-27.2", false, false},
		{"an HTML page is not a catalog", "/html#OTP-27.2.1", false, false},
		{"no record named", "/catalog", false, true},
		{"catalog not found", "/missing#OTP-27.2.1", false, true},
		{"catalog behind a redirect", "/moved-catalog#OTP-27.2.1", false, true},
		{"catalog larger than the bound", "/big#OTP-27.2.1", false, true},
		{"catalog server error", "/broken#OTP-27.2.1", false, true},
		{"catalog not modified", "/not-modified#OTP-27.2.1", false, true},
		{"catalog throttled", "/limited#OTP-27.2.1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := confirmCatalogRecord(srv.Client(), srv.URL+tc.path, 300*time.Millisecond)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got %v, %v; want %v, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
	t.Run("catalog slower than the bound", func(t *testing.T) {
		defer close(slowResponse)
		got, err := confirmCatalogRecord(srv.Client(), srv.URL+"/slow#OTP-27.2.1", 300*time.Millisecond)
		if got || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, %v; want false, deadline exceeded", got, err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		client, url := srv.Client(), srv.URL+"/catalog#OTP-27.2.1"
		srv.Close()
		if got, err := confirmCatalogRecord(client, url, 300*time.Millisecond); got || err == nil {
			t.Fatalf("an unreachable host must not confirm an asset: got %v, %v", got, err)
		}
	})
}

// The release API is read strictly: only its own JSON answer, with a SHA-256
// digest for every file that is asked about, gives a host version checksums.
func TestReadReleaseChecksumsReadsOnlyCompleteReleases(t *testing.T) {
	const tool = "https://github.com/owner/tool/releases/download/"
	other := strings.Repeat("ab", 32)
	var requests atomic.Int32
	mux := http.NewServeMux()
	release := func(tag, body string) {
		mux.HandleFunc("/repos/owner/tool/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			fmt.Fprint(w, body)
		})
	}
	asset := func(name, digest string) string { return fmt.Sprintf(`{"name":%q,"digest":%s}`, name, digest) }
	assets := func(list ...string) string { return `{"assets":[` + strings.Join(list, ",") + `]}` }
	quoted := func(sum string) string { return `"sha256:` + sum + `"` }
	release("v1.0.0", assets(asset("tool-arm64.tgz", quoted(other)), asset("tool-amd64.tgz.sig", quoted(other)), asset("tool-amd64.tgz", quoted(testChecksum))))
	release("v1.1.0", assets(asset("tool-amd64.tgz", quoted(testChecksum)), asset("tool-arm64.tgz", "null")))
	release("v1.2.0", assets(asset("tool-amd64.tgz", quoted(testChecksum))))
	release("v1.3.0", assets(asset("tool-amd64.tgz", quoted(testChecksum)), asset("tool-arm64.tgz", `"sha512:`+other+`"`)))
	release("v1.4.0", assets(asset("tool-amd64.tgz", quoted(testChecksum)), asset("tool-arm64.tgz", `"sha256:`+other+`; true"`)))
	release("v1.5.0", "<html><body>Sign in to continue</body></html>")
	release("v1.6.0", assets(asset("tool-amd64.tgz", quoted(testChecksum)))+strings.Repeat(" ", maxLookupBytes))
	mux.HandleFunc("/repos/owner/tool/releases/tags/v1.7.0", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/repos/owner/tool/releases/tags/v1.0.0", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/repos/owner/tool/releases/tags/v1.8.0", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
	})
	mux.HandleFunc("/repos/owner/tool/releases/tags/v1.9.0", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	// ServeMux decodes the path, so a tag with a slash needs its own check.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/repos/owner/tool/releases/tags/tool_releases%2F2.0.0" {
			fmt.Fprint(w, assets(asset("tool.zip", quoted(testChecksum))))
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	both := func(tag string) []string {
		return []string{tool + tag + "/tool-amd64.tgz", tool + tag + "/tool-arm64.tgz"}
	}
	for _, tc := range []struct {
		name string
		urls []string
		want []string
	}{
		{"every file has a digest", both("v1.0.0"), []string{testChecksum, other}},
		{"a tag with an escaped slash, one file for both architectures", []string{tool + "tool_releases%2F2.0.0/tool.zip", tool + "tool_releases%2F2.0.0/tool.zip"}, []string{testChecksum, testChecksum}},
		{"a file without a digest", both("v1.1.0"), nil},
		{"a file that is not in the release", both("v1.2.0"), nil},
		{"another digest algorithm", both("v1.3.0"), nil},
		{"text after the digest", both("v1.4.0"), nil},
		{"an HTML page", both("v1.5.0"), nil},
		{"an answer larger than the bound", []string{tool + "v1.6.0/tool-amd64.tgz"}, nil},
		{"a redirect", both("v1.7.0"), nil},
		{"rate limited", both("v1.8.0"), nil},
		{"slower than the bound", both("v1.9.0"), nil},
		{"a release that does not exist", both("v9.9.9"), nil},
		{"files of two releases", []string{tool + "v1.0.0/tool-amd64.tgz", tool + "v1.2.0/tool-amd64.tgz"}, nil},
		{"not a GitHub release file", []string{"https://example.com/owner/tool/releases/download/v1.0.0/tool-amd64.tgz"}, nil},
		{"plain http", []string{"http://github.com/owner/tool/releases/download/v1.0.0/tool-amd64.tgz"}, nil},
		{"no files", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readReleaseChecksums(srv.Client(), srv.URL, tc.urls, 300*time.Millisecond)
			if (err == nil) != (tc.want != nil) || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	requests.Store(0)
	if _, err := readReleaseChecksums(srv.Client(), srv.URL, both("v1.0.0"), time.Second); err != nil || requests.Load() != 1 {
		t.Fatalf("one release took %d requests (%v), want 1", requests.Load(), err)
	}
	t.Run("unreachable", func(t *testing.T) {
		client, api := srv.Client(), srv.URL
		srv.Close()
		if got, err := readReleaseChecksums(client, api, both("v1.0.0"), 300*time.Millisecond); err == nil {
			t.Fatalf("an unreachable host gave checksums %v", got)
		}
	})
}

// A URL its lookup does not recognize would silently never be confirmed.
func TestEveryLookedUpURLIsOneItsLookupReads(t *testing.T) {
	for _, tool := range []releaseTool{miseRelease, rtkRelease, pmdRelease} {
		files := tool.files("1.2.3", archChecksums{})
		for _, url := range []string{files.amd64.url, files.arm64.url} {
			if !releaseFileURL.MatchString(url) {
				t.Errorf("%s is not read as a GitHub release file", url)
			}
		}
	}
	for _, url := range []string{otpBuildURL("27.2.4"), elixirBuildURL("1.18.4-otp-27")} {
		if !strings.HasPrefix(url, "https://builds.hex.pm/") {
			t.Errorf("%s is not read as a build catalog", url)
		}
	}
}

// Only the build catalogs are read, over https. No request is made for any other
// URL.
func TestProbeAssetAvailableRefusesOtherURLs(t *testing.T) {
	for _, rawURL := range []string{"http://builds.hex.pm/builds/otp/amd64/ubuntu-22.04/builds.txt#OTP-27.2.1", "https://github.com/x", "https://example.com/x", "://bad"} {
		if ok, err := probeAssetAvailable(rawURL); ok || err == nil {
			t.Errorf("%s must be unconfirmed with an error, got %v, %v", rawURL, ok, err)
		}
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
		return map[string]bool{otpBuildURL(otp): true, elixirBuildURL(elixir): true}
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
			wantAsked: []string{otpBuildURL("27.2.4"), elixirBuildURL("1.18.4-otp-27")},
		},
		{
			// The pair the reviewer reproduced: OTP 23.3.4 has no Ubuntu 22.04
			// build, and Elixir 1.11.4 is below Credo's floor. The floor is checked
			// before any lookup, even though every asset "exists" here.
			name: "Elixir below the Credo floor", elixir: "1.11.4-otp-23", otp: "23.3.4",
			exists: exists("23.3.4", "1.11.4-otp-23"),
		},
		{
			name: "OTP build record missing or without a checksum", elixir: "1.18.4-otp-27", otp: "27.2.4",
			exists:    map[string]bool{elixirBuildURL("1.18.4-otp-27"): true},
			wantAsked: []string{otpBuildURL("27.2.4")},
		},
		{
			// OTP 23 is below the OTP floor, so it is rejected before any lookup,
			// even though its Elixir build exists.
			name: "OTP 23 on a supported Elixir", elixir: "1.13.4-otp-23", otp: "23.3.4",
			exists: map[string]bool{elixirBuildURL("1.13.4-otp-23"): true},
		},
		{
			// 27.2.1 has a checksummed record, but its TLS client rejects the
			// certificate builds.hex.pm serves, so `mix local.hex` fails.
			name: "OTP 27.2.1 cannot reach Hex", elixir: "1.18.4-otp-27", otp: "27.2.1",
			exists: exists("27.2.1", "1.18.4-otp-27"),
		},
		{
			name: "OTP 27.2.2 is the first that can", elixir: "1.18.4-otp-27", otp: "27.2.2",
			exists: exists("27.2.2", "1.18.4-otp-27"), offered: true,
			wantAsked: []string{otpBuildURL("27.2.2"), elixirBuildURL("1.18.4-otp-27")},
		},
		{
			name: "Elixir build record missing", elixir: "1.18.4-otp-27", otp: "27.2.4",
			exists:    map[string]bool{otpBuildURL("27.2.4"): true},
			wantAsked: []string{otpBuildURL("27.2.4"), elixirBuildURL("1.18.4-otp-27")},
		},
		{
			name: "lookup fails", elixir: "1.18.4-otp-27", otp: "27.2.4",
			err: errors.New("offline"), wantAsked: []string{otpBuildURL("27.2.4")},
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
// builds.hex.pm. It checks the one thing a fake server cannot: that the catalogs
// still answer "exists" and "missing" the way the lookup reads them.
// TestImagePinsMatchTheRealServers does the same for the GitHub releases.
func TestReleaseAssetLookupsAgainstTheRealServers(t *testing.T) {
	if os.Getenv("SANDMAN_TEST_RELEASE_ASSETS") != "1" {
		t.Skip("set SANDMAN_TEST_RELEASE_ASSETS=1 to contact the release servers")
	}
	for _, tc := range []struct {
		name string
		url  string
		want bool
	}{
		{"OTP 27.2.1 has a checksummed build record", otpBuildURL("27.2.1"), true},
		{"OTP 29.1.2 has a checksummed build record", otpBuildURL("29.1.2"), true},
		{"OTP 26.2.5 has a record but no checksum", otpBuildURL("26.2.5"), false},
		{"OTP 24.3.4 has a record but no checksum", otpBuildURL("24.3.4"), false},
		{"OTP 23.3.4 has no Ubuntu 22.04 build", otpBuildURL("23.3.4"), false},
		{"Elixir 1.18.4 on OTP 27 build", elixirBuildURL("1.18.4-otp-27"), true},
		{"Elixir 1.13.4 on OTP 25 build", elixirBuildURL("1.13.4-otp-25"), true},
		{"Elixir release that does not exist", elixirBuildURL("1.99.0-otp-27"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probeAssetAvailable(tc.url)
			if err != nil || got != tc.want {
				t.Fatalf("%s: got %v, %v; want %v", tc.url, got, err, tc.want)
			}
		})
	}
}
