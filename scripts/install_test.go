package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestInstallScriptIsPortableAndVerifiesDownloads(t *testing.T) {
	script := readRepositoryFile(t, "install.sh")
	for _, required := range []string{
		"#!/bin/sh",
		"--version",
		"--install-dir",
		"--include-prerelease",
		"SANDMAN_VERSION",
		"SANDMAN_INSTALL_DIR",
		"Linux) OS=linux",
		"Darwin) OS=darwin",
		"amd64|x86_64) ARCH=amd64",
		"arm64|aarch64) ARCH=arm64",
		"checksums.txt",
		"sha256sum -c checksum-entry",
		"shasum -a 256 -c checksum-entry",
		"install -m 755",
	} {
		if !strings.Contains(script, required) {
			t.Errorf("installer missing %q", required)
		}
	}
}

func TestInstallScriptHasValidShellSyntax(t *testing.T) {
	if err := exec.Command("sh", "-n", "install.sh").Run(); err != nil {
		t.Fatalf("validate install.sh syntax: %v", err)
	}
}

func TestInstallScriptReportsSupportedPlatformsOnUnsupportedSystem(t *testing.T) {
	script := readRepositoryFile(t, "install.sh")

	supported := []string{
		"linux/amd64",
		"linux/arm64",
		"darwin/amd64",
		"darwin/arm64",
	}

	osFail := unsupportedOSFailLine(script)
	if osFail == "" {
		t.Fatal("installer must define an unsupported-OS failure branch (expected `*) fail \"unsupported operating system:`)")
	}
	for _, platform := range supported {
		if !strings.Contains(osFail, platform) {
			t.Errorf("unsupported-OS failure message must list %q; got %q", platform, osFail)
		}
	}

	archFail := unsupportedArchFailLine(script)
	if archFail == "" {
		t.Fatal("installer must define an unsupported-architecture failure branch (expected `*) fail \"unsupported architecture:`)")
	}
	for _, platform := range supported {
		if !strings.Contains(archFail, platform) {
			t.Errorf("unsupported-architecture failure message must list %q; got %q", platform, archFail)
		}
	}
}

func unsupportedOSFailLine(script string) string {
	return failLineAfter(script, "unsupported operating system")
}

func unsupportedArchFailLine(script string) string {
	return failLineAfter(script, "unsupported architecture")
}

func failLineAfter(script, marker string) string {
	idx := strings.Index(script, marker)
	if idx == -1 {
		return ""
	}
	prefix := script[:idx]
	lineStart := strings.LastIndexByte(prefix, '\n') + 1
	end := strings.IndexByte(script[idx:], '\n')
	if end == -1 {
		return script[lineStart:]
	}
	return script[lineStart : idx+end]
}

func TestInstallScriptInstallsTheRequestedRelease(t *testing.T) {
	for name, run := range map[string]func(*installerFixture) installerResult{
		"options": func(f *installerFixture) installerResult {
			return f.run("--version", "v1.2.3", "--install-dir", f.installDir)
		},
		"environment": func(f *installerFixture) installerResult {
			f.env = append(f.env, "SANDMAN_VERSION=v1.2.3", "SANDMAN_INSTALL_DIR="+f.installDir)
			return f.run()
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newInstallerFixture(t)
			fixture.addRelease("v1.2.3", publishedMembers)

			fixture.requireInstalled(run(fixture), "v1.2.3")
		})
	}
}

func TestInstallScriptPicksTheNewestReleaseWithoutAVersion(t *testing.T) {
	const none = ""
	for _, tc := range []struct {
		name     string
		releases []string
		args     []string
		env      []string
		want     string
	}{
		{"stable by default", []string{"v1.3.0-rc.1", "v1.2.3", "v1.2.2"}, nil, nil, "v1.2.3"},
		{"prerelease on request", []string{"v1.3.0-rc.1", "v1.2.3"}, []string{"--include-prerelease"}, nil, "v1.3.0-rc.1"},
		{"empty option", []string{"v1.2.3"}, []string{"--version", ""}, nil, "v1.2.3"},
		{"empty variable", []string{"v1.2.3"}, nil, []string{"SANDMAN_VERSION="}, "v1.2.3"},
		{"no stable release", []string{"v1.0.0-rc.3"}, nil, nil, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newInstallerFixture(t)
			for _, tag := range tc.releases {
				fixture.addRelease(tag, publishedMembers)
			}
			fixture.listReleases(tc.releases...)
			fixture.env = tc.env

			result := fixture.run(append(tc.args, "--install-dir", fixture.installDir)...)

			if tc.want == none {
				fixture.requireRefused(result, "no releases found")
				return
			}
			fixture.requireInstalled(result, tc.want)
		})
	}
}

func TestInstallScriptRequiresAMatchingChecksum(t *testing.T) {
	archive := installerArchiveName("v1.2.3")
	for _, tc := range []struct {
		name    string
		prepare func(*installerFixture)
		message string
	}{
		{"changed archive", func(f *installerFixture) {
			f.addRelease("v9.9.9", publishedMembers)
			f.copy("download/v9.9.9/"+installerArchiveName("v9.9.9"), "download/v1.2.3/"+archive)
		}, "checksum verification failed"},
		{"no entry for the archive", func(f *installerFixture) {
			f.write("download/v1.2.3/checksums.txt", strings.Repeat("0", 64)+"  other.tar.gz\n")
		}, "checksum entry not found for " + archive},
		{"no checksums file", func(f *installerFixture) {
			f.remove("download/v1.2.3/checksums.txt")
		}, "could not download checksums.txt"},
		{"no checksum tool", func(f *installerFixture) {
			f.limitPathTo("cat", "grep", "rm", "tee")
		}, "sha256sum or shasum is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newInstallerFixture(t)
			fixture.addRelease("v1.2.3", publishedMembers)
			tc.prepare(fixture)

			result := fixture.run("--version", "v1.2.3", "--install-dir", fixture.installDir)

			fixture.requireRefused(result, tc.message)
			if called(result, "tar") {
				t.Errorf("an archive that failed the check was unpacked: %q", result.calls)
			}
		})
	}
}

func TestInstallScriptStopsWhenAStepWithoutAMessageFails(t *testing.T) {
	// Each step is paired with the command that would run next.
	for step, next := range map[string]string{"mktemp": "curl", "mkdir": "install"} {
		t.Run(step, func(t *testing.T) {
			fixture := newInstallerFixture(t)
			fixture.addRelease("v1.2.3", publishedMembers)
			fixture.write("bin/"+step, "#!/bin/sh\nexit 1\n")
			// With the directory in place, only the failed step can stop the run.
			if err := os.MkdirAll(fixture.installDir, 0o755); err != nil {
				t.Fatal(err)
			}

			result := fixture.run("--version", "v1.2.3", "--install-dir", fixture.installDir)

			fixture.requireRefused(result, "")
			if called(result, next) || strings.Contains(result.output, "Installed") {
				t.Errorf("installer went on after %s failed: %q\n%s", step, result.calls, result.output)
			}
		})
	}
}

func TestInstallScriptCutShortRunsNothing(t *testing.T) {
	fixture := newInstallerFixture(t)
	fixture.addRelease("v1.2.3", publishedMembers)
	fixture.listReleases("v1.2.3")
	complete := strings.TrimRight(fixture.script, "\n")
	lastLine := strings.LastIndexByte(complete, '\n') + 1

	var cuts []int
	for index := range complete {
		// A cut inside an earlier line leaves an unfinished function or, between
		// functions, part of a name. The last line is where the installer starts.
		if index >= lastLine || complete[index] == '\n' {
			cuts = append(cuts, index)
		}
	}
	for _, cut := range cuts {
		fixture.script = complete[:cut]
		result := fixture.run("--version", "v1.2.3", "--install-dir", fixture.installDir)
		if len(result.calls) > 0 {
			t.Fatalf("a script cut after %q ran %q", complete[max(0, cut-40):cut], result.calls)
		}
		fixture.requireNothingInstalled()
	}
}

func TestInstallScriptDownloadsOnlyOverModernTLS(t *testing.T) {
	fixture := newInstallerFixture(t)
	fixture.addRelease("v1.2.3", publishedMembers)
	fixture.listReleases("v1.2.3")

	result := fixture.run("--install-dir", fixture.installDir)

	fixture.requireInstalled(result, "v1.2.3")
	downloads := 0
	for _, call := range result.calls {
		if !strings.HasPrefix(call, "curl ") {
			continue
		}
		downloads++
		// --proto also limits redirects; --tlsv1.2 sets the oldest version.
		for _, limit := range []string{" --proto =https ", " --tlsv1.2 "} {
			if !strings.Contains(call, limit) {
				t.Errorf("download lacks%s: %q", limit, call)
			}
		}
	}
	if downloads != 3 {
		t.Errorf("installer made %d downloads, want the release list, the archive and the checksums: %q", downloads, result.calls)
	}
}

func TestInstallScriptUnpacksOnlyTheBinary(t *testing.T) {
	fixture := newInstallerFixture(t)
	fixture.addRelease("v1.2.3", publishedMembers)

	result := fixture.run("--version", "v1.2.3", "--install-dir", fixture.installDir)

	fixture.requireInstalled(result, "v1.2.3")
	if !slices.Contains(result.workFiles, "sandman") {
		t.Errorf("no record of the unpacked binary in %q", result.workFiles)
	}
	for _, name := range publishedMembers {
		if name != "sandman" && slices.Contains(result.workFiles, name) {
			t.Errorf("installer also unpacked %s", name)
		}
	}
}

func TestInstallScriptRefusesAnArchiveWithoutTheBinary(t *testing.T) {
	fixture := newInstallerFixture(t)
	fixture.addRelease("v1.2.3", []string{"README.md"})

	result := fixture.run("--version", "v1.2.3", "--install-dir", fixture.installDir)

	fixture.requireRefused(result, "could not extract "+installerArchiveName("v1.2.3"))
}

func TestInstallScriptAcceptsReleaseTags(t *testing.T) {
	// The release workflow publishes no other form. After a change here, update
	// valid_version in install.sh and the tags in these tests.
	if gate := `re.fullmatch(r'v\d+\.\d+\.\d+(?:-rc\.\d+)?', `; !strings.Contains(readRepositoryFile(t, "publication_gate.py"), gate) {
		t.Errorf("publication_gate.py no longer checks release tags with %s", gate)
	}
	// The first three were published before the installer checked versions.
	for _, tag := range []string{"v1.0.0-rc.1", "v1.0.0-rc.2", "v1.0.0-rc.3", "v1.0.0-rc.12", "v1.0.0", "v10.20.30"} {
		t.Run(tag, func(t *testing.T) {
			fixture := newInstallerFixture(t)
			fixture.addRelease(tag, publishedMembers)

			fixture.requireInstalled(fixture.run("--version", tag, "--install-dir", fixture.installDir), tag)
		})
	}
}

func TestInstallScriptRefusesVersionsThatAreNotReleaseTags(t *testing.T) {
	for _, version := range []string{
		"1.2.3", "latest", "main", "v1.2", "v1.2.3.4", "V1.2.3", "v1.2.x", "v1.2.3-", "v1.2.3-rc", "v1.2.3-rc.", "v1.2.3-beta.1",
		"v1.2.3+build", " v1.2.3", "v1.2.3 ", "v1.2.3/", "v1.2.3\n", "v1.2.3\nmore", "more\nv1.2.3",
	} {
		t.Run(fmt.Sprintf("%q", version), func(t *testing.T) {
			fixture := newInstallerFixture(t)

			result := fixture.run("--version", version, "--install-dir", fixture.installDir)

			fixture.requireRefused(result, "is not a release tag")
			if called(result, "curl") {
				t.Errorf("installer used the version in a download: %q", result.calls)
			}
		})
	}

	t.Run("environment", func(t *testing.T) {
		fixture := newInstallerFixture(t)
		fixture.env = []string{"SANDMAN_VERSION=1.2.3"}

		result := fixture.run("--install-dir", fixture.installDir)

		fixture.requireRefused(result, "is not a release tag")
		if called(result, "curl") {
			t.Errorf("installer used the version in a download: %q", result.calls)
		}
	})

	t.Run("release list", func(t *testing.T) {
		fixture := newInstallerFixture(t)
		fixture.listReleases("nightly")

		result := fixture.run("--install-dir", fixture.installDir)

		fixture.requireRefused(result, "is not a release tag")
		if slices.ContainsFunc(result.calls, func(call string) bool { return strings.Contains(call, "nightly") }) {
			t.Errorf("installer used the version in a download: %q", result.calls)
		}
	})
}

// installerFixture runs install.sh the way the documentation does, piped into
// sh, against releases on disk. It replaces curl and uname, so a run needs no
// network and always sees Linux on amd64. It records each use of curl, uname,
// mktemp, tar, mkdir and install.
type installerFixture struct {
	t          *testing.T
	root       string
	installDir string
	script     string
	path       string
	env        []string
}

type installerResult struct {
	err    error
	output string
	// tempDir is the directory that the installer worked in, if it made one.
	tempDir string
	// workFiles are the names in tempDir when the binary was installed.
	workFiles []string
	// calls holds one line for each recorded command, with its arguments.
	calls []string
}

const installerFakeCurl = `#!/bin/sh
printf '%s\n' "curl $*" >> "$FIXTURE/calls"
url= output=
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) output=$2; shift 2 ;;
        --proto) shift 2 ;;
        -*) shift ;;
        *) url=$1; shift ;;
    esac
done
case "$url" in
    https://api.github.com/repos/rafaelromao/sandman/releases) file=releases.json ;;
    https://github.com/rafaelromao/sandman/releases/download/*) file=download/${url#*/download/} ;;
    *) file=missing ;;
esac
[ -f "$FIXTURE/$file" ] || { echo "curl: (22) 404" >&2; exit 22; }
if [ -n "$output" ]; then cat "$FIXTURE/$file" > "$output"; else cat "$FIXTURE/$file"; fi
`

const installerFakeUname = `#!/bin/sh
printf '%s\n' "uname $*" >> "$FIXTURE/calls"
case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; esac
`

func newInstallerFixture(t *testing.T) *installerFixture {
	t.Helper()
	root := t.TempDir()
	fixture := &installerFixture{
		t:          t,
		root:       root,
		installDir: filepath.Join(root, "home", "chosen dir"),
		script:     readRepositoryFile(t, "install.sh"),
		path:       filepath.Join(root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	fixture.write("bin/curl", installerFakeCurl)
	fixture.write("bin/uname", installerFakeUname)
	for name, script := range map[string]string{
		"tar":     `exec "$command" "$@"`,
		"mkdir":   `exec "$command" "$@"`,
		"install": `ls -A "$(cat "$FIXTURE/temp-dir")" > "$FIXTURE/work-files"; exec "$command" "$@"`,
		"mktemp":  `"$command" "$@" | tee "$FIXTURE/temp-dir"`,
	} {
		command, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		fixture.write("bin/"+name, fmt.Sprintf("#!/bin/sh\ncommand='%s'\nprintf '%%s\\n' \"%s $*\" >> \"$FIXTURE/calls\"\n%s\n", command, name, script))
	}
	return fixture
}

func (f *installerFixture) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func installerArchiveName(tag string) string {
	return fmt.Sprintf("sandman_%s_linux_amd64.tar.gz", strings.TrimPrefix(tag, "v"))
}

// publishedMembers are the files in every published archive.
var publishedMembers = []string{"CHANGELOG.md", "LICENSE", "README.md", "sandman"}

func (f *installerFixture) addRelease(tag string, members []string) {
	f.t.Helper()
	var archive bytes.Buffer
	compressed := gzip.NewWriter(&archive)
	files := tar.NewWriter(compressed)
	for _, name := range members {
		content := name + " " + tag
		if err := files.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
			f.t.Fatal(err)
		}
		if _, err := files.Write([]byte(content)); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := files.Close(); err != nil {
		f.t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		f.t.Fatal(err)
	}
	name := installerArchiveName(tag)
	f.write("download/"+tag+"/"+name, archive.String())
	f.write("download/"+tag+"/checksums.txt", fmt.Sprintf("%x  %s\n", sha256.Sum256(archive.Bytes()), name))
}

// listReleases sets what the release list returns, newest first, in the layout
// of the GitHub API.
func (f *installerFixture) listReleases(tags ...string) {
	f.t.Helper()
	entries := make([]string, 0, len(tags))
	for _, tag := range tags {
		entries = append(entries, fmt.Sprintf("  {\n    \"tag_name\": %q,\n    \"draft\": false,\n    \"prerelease\": %t\n  }", tag, strings.Contains(tag, "-")))
	}
	f.write("releases.json", "[\n"+strings.Join(entries, ",\n")+"\n]\n")
}

func (f *installerFixture) copy(from, to string) {
	f.t.Helper()
	content, err := os.ReadFile(filepath.Join(f.root, from))
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(to, string(content))
}

func (f *installerFixture) remove(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.root, name)); err != nil {
		f.t.Fatal(err)
	}
}

// limitPathTo leaves the installer the recorded commands and the named tools.
func (f *installerFixture) limitPathTo(tools ...string) {
	f.t.Helper()
	bin := filepath.Join(f.root, "bin")
	for _, name := range tools {
		tool, err := exec.LookPath(name)
		if err != nil {
			f.t.Fatalf("find %s: %v", name, err)
		}
		if err := os.Symlink(tool, filepath.Join(bin, name)); err != nil {
			f.t.Fatal(err)
		}
	}
	f.path = bin
}

func (f *installerFixture) run(args ...string) installerResult {
	f.t.Helper()
	for _, record := range []string{"calls", "temp-dir", "work-files"} {
		if err := os.RemoveAll(filepath.Join(f.root, record)); err != nil {
			f.t.Fatal(err)
		}
	}
	command := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
	command.Stdin = strings.NewReader(f.script)
	command.Env = append([]string{"PATH=" + f.path, "HOME=" + filepath.Join(f.root, "home"), "FIXTURE=" + f.root}, f.env...)
	output, err := command.CombinedOutput()
	result := installerResult{err: err, output: string(output)}
	if recorded, readErr := os.ReadFile(filepath.Join(f.root, "calls")); readErr == nil {
		result.calls = strings.Split(strings.TrimSpace(string(recorded)), "\n")
	}
	if recorded, readErr := os.ReadFile(filepath.Join(f.root, "temp-dir")); readErr == nil {
		result.tempDir = strings.TrimSpace(string(recorded))
	}
	if recorded, readErr := os.ReadFile(filepath.Join(f.root, "work-files")); readErr == nil {
		result.workFiles = strings.Fields(string(recorded))
	}
	if result.tempDir != "" {
		if _, statErr := os.Lstat(result.tempDir); !os.IsNotExist(statErr) {
			f.t.Errorf("installer left its temporary directory behind (%v)", statErr)
		}
	}
	return result
}

func (f *installerFixture) requireInstalled(result installerResult, tag string) {
	f.t.Helper()
	if result.err != nil {
		f.t.Fatalf("install %s: %v\n%s", tag, result.err, result.output)
	}
	installed, err := os.ReadFile(filepath.Join(f.installDir, "sandman"))
	if err != nil {
		f.t.Fatal(err)
	}
	if want := "sandman " + tag; string(installed) != want {
		f.t.Errorf("installed %q, want %q", installed, want)
	}
	if result.tempDir == "" {
		f.t.Error("no temporary directory was recorded, so its removal was not checked")
	}
}

// requireRefused checks that the installer failed with message and installed
// nothing.
func (f *installerFixture) requireRefused(result installerResult, message string) {
	f.t.Helper()
	if result.err == nil || !strings.Contains(result.output, message) {
		f.t.Errorf("installer returned %v with %q, want a failure that says %q", result.err, result.output, message)
	}
	f.requireNothingInstalled()
}

func (f *installerFixture) requireNothingInstalled() {
	f.t.Helper()
	if _, err := os.Lstat(filepath.Join(f.installDir, "sandman")); !os.IsNotExist(err) {
		f.t.Errorf("installer left %s behind (%v)", filepath.Join(f.installDir, "sandman"), err)
	}
}

// called reports whether the installer ran the named command.
func called(result installerResult, name string) bool {
	return slices.ContainsFunc(result.calls, func(call string) bool { return strings.HasPrefix(call, name+" ") })
}
