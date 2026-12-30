package scaffold

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var noHostTools = func(string) (string, error) { return "", os.ErrNotExist }

// publishedChecksum is the checksum releasesPublished gives a file. It differs
// per file, so a checksum rendered next to the wrong URL is caught.
func publishedChecksum(url string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(url)))
}

// releasesPublished answers as if every release had every file.
func releasesPublished(urls []string) ([]string, error) {
	var sums []string
	for _, url := range urls {
		sums = append(sums, publishedChecksum(url))
	}
	return sums, nil
}

// hostTools reports the given versions as the ones installed on this machine.
func hostTools(versions map[string]string) func(string) (string, error) {
	return func(tool string) (string, error) {
		if version, ok := versions[tool]; ok {
			return version, nil
		}
		return "", os.ErrNotExist
	}
}

// dockerfileFrom scaffolds with s and returns the generated Dockerfile.
func dockerfileFrom(t *testing.T, s *Scaffolder, opts Options) string {
	t.Helper()
	dir := t.TempDir()
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// dockerfileFor scaffolds preset with the given host tool versions and returns
// the generated Dockerfile. Every release is published.
func dockerfileFor(t *testing.T, opts Options, host map[string]string) string {
	t.Helper()
	return dockerfileFrom(t, &Scaffolder{ReleaseChecksums: releasesPublished, HostVersion: hostTools(host)}, opts)
}

// miseInstallFor is the install step for a mise release, bundled or published.
func miseInstallFor(version string) string {
	pinned := (&Scaffolder{ReleaseChecksums: releasesPublished}).pinRelease(miseRelease, version)
	return renderMiseInstall(pinned.files, imageDirs)
}

// A host version is downloaded and checked exactly as the bundled one is, with
// the checksums published for its own release.
func TestHostSelectedDownloadsAreCheckedWithTheirOwnChecksums(t *testing.T) {
	content := dockerfileFor(t, Options{BuildTools: "java"}, map[string]string{"mise": "2026.12.21", "rtk": "1.4.0", "pmd": "7.27.1"})
	published := func(urls ...string) archChecksums {
		return archChecksums{amd64: publishedChecksum(urls[0]), arm64: publishedChecksum(urls[len(urls)-1])}
	}
	for _, want := range []string{
		"# sandman mise-version: v2026.12.21\n",
		"# sandman rtk-version: v1.4.0\n",
		"# sandman analyzers: pmd@7.27.1\n",
		renderMiseInstall(miseFiles("v2026.12.21", published(miseArchiveURL("v2026.12.21", "x64"), miseArchiveURL("v2026.12.21", "arm64"))), imageDirs),
		renderRTKInstall(rtkFiles("v1.4.0", published(rtkArchiveURL("v1.4.0"), rtkArm64ArchiveURL("v1.4.0"))), imageDirs),
		renderPMDInstall("7.27.1", releaseFile{pmdArchiveURL("7.27.1"), publishedChecksum(pmdArchiveURL("7.27.1"))}, imageDirs),
	} {
		if !strings.Contains(content, want) {
			t.Errorf("Dockerfile missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "https://mise.run") || strings.Contains(content, "| tar") {
		t.Errorf("a host version is installed unchecked:\n%s", content)
	}
}

// Without a checksum for every file it would download, a host version is not
// used: the Dockerfile is the one a machine without that tool gets.
func TestHostVersionWithoutPublishedChecksumsKeepsTheBundledRelease(t *testing.T) {
	java := Options{BuildTools: "java"}
	bundled := dockerfileFor(t, java, nil)
	sum := publishedChecksum("file")
	for _, answer := range []struct {
		name string
		sums []string
		err  error
	}{
		{"lookup fails", nil, errors.New("offline")},
		{"lookup fails after a partial read", []string{sum, sum}, errors.New("truncated")},
		{"no checksum for the amd64 file", []string{"", sum}, nil},
		{"no checksum for the arm64 file", []string{sum, ""}, nil},
		{"one checksum for two files", []string{sum}, nil},
		{"nothing published", nil, nil},
		{"not a SHA-256", []string{sum[:40], sum[:40]}, nil},
		{"shell syntax", []string{sum, sum + "; true"}, nil},
		{"a line break", []string{sum + "\n", sum}, nil},
	} {
		for tool, version := range map[string]string{"mise": "2026.12.21", "rtk": "1.4.0", "pmd": "7.27.1"} {
			t.Run(answer.name+"/"+tool, func(t *testing.T) {
				s := &Scaffolder{
					HostVersion:      hostTools(map[string]string{tool: version}),
					ReleaseChecksums: func([]string) ([]string, error) { return answer.sums, answer.err },
				}
				if got := dockerfileFrom(t, s, java); got != bundled {
					t.Errorf("host %s %s changed the Dockerfile:\n%s", tool, version, got)
				}
			})
		}
	}
}

// init asks once per host release, for exactly the files the Dockerfile
// downloads, and never for a bundled one.
func TestReleaseChecksumsAreLookedUpOncePerHostRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		host map[string]string
		want [][]string
	}{
		{"no host tools", nil, nil},
		{"the bundled versions", map[string]string{"mise": DefaultMISEVersion, "rtk": DefaultRTKVersion, "pmd": DefaultPMDVersion}, nil},
		{"versions that do not qualify", map[string]string{"mise": "2024.12.14", "rtk": "1.2.9", "pmd": "7.28.0"}, nil},
		{"host versions", map[string]string{"mise": "2026.12.21", "rtk": "1.4.0", "pmd": "7.27.1"}, [][]string{
			{miseArchiveURL("v2026.12.21", "x64"), miseArchiveURL("v2026.12.21", "arm64")},
			{rtkArchiveURL("v1.4.0"), rtkArm64ArchiveURL("v1.4.0")},
			{pmdArchiveURL("7.27.1"), pmdArchiveURL("7.27.1")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked [][]string
			content := dockerfileFrom(t, &Scaffolder{
				HostVersion: hostTools(tc.host),
				ReleaseChecksums: func(urls []string) ([]string, error) {
					asked = append(asked, urls)
					return releasesPublished(urls)
				},
			}, Options{BuildTools: "java"})
			if !reflect.DeepEqual(asked, tc.want) {
				t.Errorf("looked up %v, want %v", asked, tc.want)
			}
			for _, url := range slices.Concat(asked...) {
				if !strings.Contains(content, url) {
					t.Errorf("looked up %s, which the Dockerfile does not download", url)
				}
			}
		})
	}
}

// The bundled releases are the ones Sandman has checksums for, so their
// downloads are always checked, on every preset.
func TestBundledDownloadsAreVerifiedInEveryPreset(t *testing.T) {
	for _, preset := range KnownBuildToolsPresets {
		t.Run(preset, func(t *testing.T) {
			content := dockerfileFor(t, Options{BuildTools: preset}, nil)
			want := []string{
				renderMiseInstall(miseFiles(DefaultMISEVersion, miseChecksums[DefaultMISEVersion]), imageDirs),
				renderRTKInstall(rtkFiles(DefaultRTKVersion, rtkChecksums[DefaultRTKVersion]), imageDirs),
			}
			if preset == javaBuildToolsPreset {
				want = append(want, renderPMDInstall(DefaultPMDVersion, pmdFiles(DefaultPMDVersion, pmdChecksums[DefaultPMDVersion]).amd64, imageDirs))
			}
			for _, step := range want {
				if !strings.Contains(content, step) {
					t.Errorf("Dockerfile missing verified step:\n%s\ngot:\n%s", step, content)
				}
			}
			for _, url := range []string{
				"https://github.com/jdx/mise/releases/download/" + DefaultMISEVersion + "/mise-" + DefaultMISEVersion + "-linux-x64.tar.gz",
				"https://github.com/jdx/mise/releases/download/" + DefaultMISEVersion + "/mise-" + DefaultMISEVersion + "-linux-arm64.tar.gz",
				"https://github.com/rtk-ai/rtk/releases/download/" + DefaultRTKVersion + "/rtk-x86_64-unknown-linux-musl.tar.gz",
				"https://github.com/rtk-ai/rtk/releases/download/" + DefaultRTKVersion + "/rtk-aarch64-unknown-linux-musl.tar.gz",
			} {
				if !strings.Contains(content, url) {
					t.Errorf("Dockerfile does not download %s", url)
				}
			}
			if strings.Contains(content, "mise.run") {
				t.Errorf("Dockerfile runs the mise.run script:\n%s", content)
			}
			// Every instruction that downloads a file checks it, and none feeds
			// curl into another program.
			for _, instruction := range dockerfileInstructions(content) {
				if !strings.Contains(instruction, "curl -fsSL") {
					continue
				}
				if !strings.Contains(instruction, "sha256sum -c -") || regexp.MustCompile(`curl [^&]*[^|]\|[^|]`).MatchString(instruction) {
					t.Errorf("unverified download: %s", instruction)
				}
			}
		})
	}
}

// dockerfileInstructions joins continued lines, so each entry is one instruction.
func dockerfileInstructions(content string) []string {
	return strings.Split(strings.ReplaceAll(content, "\\\n", " "), "\n")
}

// A version bump without new checksums would leave init nothing to pin offline.
func TestEveryBundledDownloadHasAChecksum(t *testing.T) {
	sum := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for name, got := range map[string]archChecksums{
		"mise " + DefaultMISEVersion: miseChecksums[DefaultMISEVersion],
		"rtk " + DefaultRTKVersion:   rtkChecksums[DefaultRTKVersion],
		"pmd " + DefaultPMDVersion:   pmdChecksums[DefaultPMDVersion],
	} {
		if !sum.MatchString(got.amd64) || !sum.MatchString(got.arm64) {
			t.Errorf("%s has no SHA-256 for both architectures: %+v; see docs/development/releasing.md", name, got)
		}
	}
}

// installStep runs one rendered RUN instruction the way the image build does,
// with every directory inside a sandbox and curl and dpkg replaced by fakes.
type installStep struct {
	dirs installDirs
	// served maps each URL to the file curl downloads; any other URL fails the
	// way `curl -f` does.
	served map[string]string
	stubs  string
}

func newInstallStep(t *testing.T) installStep {
	t.Helper()
	root := t.TempDir()
	step := installStep{
		dirs:   installDirs{bin: filepath.Join(root, "bin"), opt: filepath.Join(root, "opt"), tmp: filepath.Join(root, "tmp")},
		served: map[string]string{},
		stubs:  filepath.Join(root, "stubs"),
	}
	for _, dir := range []string{step.dirs.bin, step.dirs.opt, step.dirs.tmp, step.stubs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return step
}

func (s installStep) run(t *testing.T, arch, instruction string) (string, error) {
	t.Helper()
	curl := "#!/bin/sh\nfor last; do :; done\ncase \"$2\" in\n"
	for url, file := range s.served {
		curl += fmt.Sprintf("'%s') cp '%s' \"$last\" ;;\n", url, file)
	}
	curl += "*) echo \"curl: (22) $2 returned error: 404\" >&2; exit 22 ;;\nesac\n"
	for name, script := range map[string]string{"curl": curl, "dpkg": "#!/bin/sh\necho " + arch + "\n"} {
		if err := os.WriteFile(filepath.Join(s.stubs, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shell := "sh"
	if _, err := exec.LookPath("dash"); err == nil {
		shell = "dash" // Debian's /bin/sh
	}
	body, ok := strings.CutPrefix(instruction, "RUN ")
	if !ok {
		t.Fatalf("not a RUN instruction: %s", instruction)
	}
	cmd := exec.Command(shell, "-c", body)
	cmd.Env = append(os.Environ(), "PATH="+s.stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// installed lists what the step left in the directories the image keeps.
func (s installStep) installed(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, dir := range []string{s.dirs.bin, s.dirs.opt} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
	}
	return names
}

// packed builds an archive from files with the named packer and returns its path
// and SHA-256.
func packed(t *testing.T, name string, files map[string]string, pack ...string) (string, string) {
	t.Helper()
	src := t.TempDir()
	for file, content := range files {
		path := filepath.Join(src, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), name)
	args := append(append([]string{}, pack[1:]...), archive)
	for file := range files {
		args = append(args, strings.Split(file, "/")[0])
	}
	cmd := exec.Command(pack[0], args...)
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return archive, hex.EncodeToString(sum[:])
}

// needsTools skips a test that runs an install step where a program the image
// always has is missing.
func needsTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
}

func TestVerifiedInstallStepsRunOnlyACheckedArchive(t *testing.T) {
	needsTools(t, "sha256sum")
	const fakeTool = "#!/bin/sh\necho fake-tool\n"
	miseArchive, miseSum := packed(t, "mise.tar.gz", map[string]string{"mise/bin/mise": fakeTool, "mise/README.md": "docs"}, "tar", "-czf")
	rtkArchive, rtkSum := packed(t, "rtk.tar.gz", map[string]string{"rtk": fakeTool}, "tar", "-czf")
	other := strings.Repeat("0", 64)

	for _, tool := range []struct {
		name, binary, archive, sum string
		files                      func(archChecksums) archFiles
		render                     func(archFiles, installDirs) string
	}{
		{"mise", "mise", miseArchive, miseSum, func(s archChecksums) archFiles { return miseFiles("v1.2.3", s) }, renderMiseInstall},
		{"rtk", "rtk", rtkArchive, rtkSum, func(s archChecksums) archFiles { return rtkFiles("v1.2.3", s) }, renderRTKInstall},
	} {
		for _, tc := range []struct {
			name    string
			arch    string
			sums    archChecksums
			missing bool
			wantErr string
		}{
			{"amd64", "amd64", archChecksums{amd64: tool.sum, arm64: other}, false, ""},
			{"arm64", "arm64", archChecksums{amd64: other, arm64: tool.sum}, false, ""},
			{"tampered", "amd64", archChecksums{amd64: other, arm64: tool.sum}, false, "FAILED"},
			{"download fails", "arm64", archChecksums{amd64: tool.sum, arm64: tool.sum}, true, "curl: (22)"},
			{"architecture without a checksum", "armhf", archChecksums{amd64: tool.sum, arm64: tool.sum}, false, "no " + tool.name + " build for armhf"},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				step := newInstallStep(t)
				files := tool.files(tc.sums)
				if !tc.missing {
					// Only the architecture's own URL is served.
					step.served[map[string]string{"amd64": files.amd64.url, "arm64": files.arm64.url}[tc.arch]] = tool.archive
				}
				out, err := step.run(t, tc.arch, tool.render(files, step.dirs))
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(out, tc.wantErr) {
						t.Fatalf("want a failure containing %q, got %v:\n%s", tc.wantErr, err, out)
					}
					if got := step.installed(t); len(got) != 0 {
						t.Fatalf("a failed step installed %v", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("install failed: %v\n%s", err, out)
				}
				if got, err := os.ReadFile(filepath.Join(step.dirs.bin, tool.binary)); err != nil || string(got) != fakeTool {
					t.Fatalf("installed %q, %v", got, err)
				}
				if left, _ := os.ReadDir(step.dirs.tmp); len(left) != 0 {
					t.Errorf("the download was left in the image: %v", left)
				}
			})
		}
	}
}

func TestVerifiedPMDInstallRunsOnlyACheckedZip(t *testing.T) {
	needsTools(t, "sha256sum", "unzip")
	var zipped bytes.Buffer
	writer := zip.NewWriter(&zipped)
	if file, err := writer.Create("pmd-bin-1.2.3/bin/pmd"); err != nil {
		t.Fatal(err)
	} else if _, err := file.Write([]byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "pmd.zip")
	if err := os.WriteFile(archive, zipped.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(zipped.Bytes()))
	url := pmdArchiveURL("1.2.3")
	for _, tc := range []struct {
		name, sum string
		served    map[string]string
		wantErr   bool
	}{
		{"matching", sum, map[string]string{url: archive}, false},
		{"tampered", strings.Repeat("0", 64), map[string]string{url: archive}, true},
		{"failed download", sum, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := newInstallStep(t)
			step.served = tc.served
			out, err := step.run(t, "arm64", renderPMDInstall("1.2.3", releaseFile{url, tc.sum}, step.dirs))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want failure %v:\n%s", err, tc.wantErr, out)
			}
			if tc.wantErr {
				if got := step.installed(t); len(got) != 0 {
					t.Fatalf("a failed step installed %v", got)
				}
				return
			}
			if _, err := os.Stat(filepath.Join(step.dirs.bin, "pmd")); err != nil {
				t.Fatalf("pmd is not on the path: %v", err)
			}
		})
	}
}

// pip and gem install the newest release unless the version is exact.
func TestPythonAndRubyCompanionsAreInstalledAtAnExactVersion(t *testing.T) {
	if content := dockerfileFor(t, Options{BuildTools: "python"}, nil); !strings.Contains(content, "RUN pip3 install uv=="+DefaultUVVersion+"\n") {
		t.Errorf("uv is not pinned:\n%s", content)
	}
	for _, tc := range []struct{ selector, bundler string }{
		{"latest", "4.1.2"},
		{"3.2", "4.1.2"},
		{"3.1", "2.6.9"},
	} {
		content := dockerfileFor(t, Options{BuildTools: "ruby", ToolVersion: tc.selector}, nil)
		if !strings.Contains(content, "RUN gem install bundler -v "+tc.bundler+"\n") {
			t.Errorf("ruby %s: want bundler %s:\n%s", tc.selector, tc.bundler, content)
		}
	}
}

// The minimums are the `required_ruby_version` each Bundler release declares.
func TestBundlerPinSupportsTheSelectedRuby(t *testing.T) {
	for ruby, want := range map[string]string{
		"4.0.1": "4.1.2", "3.4.5": "4.1.2", "3.2": "4.1.2", "3.2.0": "4.1.2",
		"3.1.7": "2.6.9", "3.0.7": "2.5.23", "2.7.8": "2.4.22", "2.6.0": "2.4.22",
		"2.5.9": "2.3.27", "2.3.0": "2.3.27",
	} {
		if got := bundlerVersionForRuby(ruby); got != want {
			t.Errorf("ruby %s: bundler %s, want %s", ruby, got, want)
		}
	}
}

func TestEveryPresetPinsTheBaseImageByDigest(t *testing.T) {
	from := regexp.MustCompile(`(?m)^# Base image: debian:bookworm-slim\nFROM debian@sha256:[0-9a-f]{64}$`)
	for _, preset := range KnownBuildToolsPresets {
		t.Run(preset, func(t *testing.T) {
			dir := t.TempDir()
			ca := newTestCA(t, "Corp Root")
			opts := Options{BuildTools: preset, CACerts: []string{writeTestFile(t, ca.pem)}}
			if err := (&Scaffolder{HostVersion: noHostTools}).Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, ".sandman", "Dockerfile")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !from.Match(data) || strings.Count(string(data), "\nFROM ") != 1 {
				t.Fatalf("base image is not pinned by digest under its tag:\n%s", data)
			}
			// The tag comment ends the metadata block without hiding any of it.
			meta, found, err := readDockerfileMetadata(path)
			if err != nil || !found || meta.Analyzers == "" || len(meta.CACerts) != 1 {
				t.Fatalf("metadata no longer reads back: %+v, %v, %v", meta, found, err)
			}
		})
	}
}

// Sandman must not hand out an older Go than the one it is built with, which is
// kept on the current security patch.
func TestBundledGoLatestIsAtLeastTheRepositoryToolchain(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".go-version"))
	if err != nil {
		t.Fatal(err)
	}
	if toolchain := strings.TrimSpace(string(data)); !versionAtLeast(BundledGoVersionLatest(), toolchain) {
		t.Fatalf("bundled Go latest is %s, older than .go-version %s", BundledGoVersionLatest(), toolchain)
	}
}

// Without mise on the host, only the catalog can answer.
func TestBundledGoSelectorsResolveOffline(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for selector, want := range map[string]string{"latest": "1.27.5", "lts": "1.26.12", "1.27": "1.27.5", "1.26": "1.26.12", "1.25": "1.25.14", "1.24": "1.24.13"} {
		got, err := resolveVersion(goResolver, t.TempDir(), selector, &fakePrompter{confirm: true})
		if err != nil || got != want {
			t.Errorf("%s resolved to %q, %v; want %s", selector, got, err, want)
		}
	}
}

// TestImagePinsMatchTheRealServers is opt-in because it contacts GitHub and
// Docker Hub. It compares every pinned checksum with the digest GitHub reports
// for the release file, and checks that the base image digest still names an
// image for both architectures.
func TestImagePinsMatchTheRealServers(t *testing.T) {
	if os.Getenv("SANDMAN_TEST_RELEASE_ASSETS") != "1" {
		t.Skip("set SANDMAN_TEST_RELEASE_ASSETS=1 to contact GitHub and Docker Hub")
	}
	for _, tool := range []releaseTool{miseRelease, rtkRelease, pmdRelease} {
		files := tool.files(tool.bundled, tool.checksums[tool.bundled])
		published, err := fetchReleaseChecksums([]string{files.amd64.url, files.arm64.url})
		if err != nil {
			t.Fatal(err)
		}
		if published[0] != files.amd64.sha256 || published[1] != files.arm64.sha256 {
			t.Errorf("GitHub publishes %v, pinned %+v", published, files)
		}
	}

	var auth struct{ Token string }
	if err := getJSON("https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/debian:pull", nil, &auth); err != nil {
		t.Fatal(err)
	}
	var index struct {
		Manifests []struct {
			Platform    struct{ OS, Architecture string }
			Annotations map[string]string
		}
	}
	header := http.Header{"Authorization": {"Bearer " + auth.Token}, "Accept": {"application/vnd.oci.image.index.v1+json"}}
	if err := getJSON("https://registry-1.docker.io/v2/library/debian/manifests/"+bookwormSlimDigest, header, &index); err != nil {
		t.Fatal(err)
	}
	platforms := map[string]bool{}
	_, tag, _ := strings.Cut(bookwormSlimTag, ":")
	for _, manifest := range index.Manifests {
		// Docker's official images record the tag they were built for. Attestations
		// in the same index have no real platform and no tag.
		if name := manifest.Annotations["org.opencontainers.image.version"]; name != tag && manifest.Platform.OS == "linux" {
			t.Errorf("the pinned digest is %q for %s, not %s", name, manifest.Platform.Architecture, tag)
		}
		platforms[manifest.Platform.OS+"/"+manifest.Platform.Architecture] = true
	}
	if !platforms["linux/amd64"] || !platforms["linux/arm64"] {
		t.Errorf("base image digest covers %v", platforms)
	}
}

func getJSON(url string, header http.Header, into any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if header != nil {
		req.Header = header
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(url + ": " + resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}
