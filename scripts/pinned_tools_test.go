package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The fixture versions are synthetic, so nothing passes by naming a real pin.
const fixturePins = `# tool version checksum
govulncheck v1.2.3
gitleaks    v8.24.3
actionlint  v2.0.10
`

// toolHost is a directory with fixture pins and stubs for the tools that reach
// the network. Each stub appends its arguments to the log of commands.
type toolHost struct{ dir string }

func newToolHost(t *testing.T, pins string) toolHost {
	t.Helper()
	host := toolHost{t.TempDir()}
	host.write(t, "scripts/pinned_tools.txt", pins)
	host.write(t, "commands", "")
	host.write(t, "bin/go", "#!/bin/sh\necho \"go $*\" >> \"$TOOL_LOG\"\n")
	host.write(t, "bin/uname", "#!/bin/sh\necho Linux x86_64\n")
	// Serves the file named like the last part of the URL, or fails as curl --fail does.
	host.write(t, "bin/curl", `#!/bin/sh
echo curl >> "$TOOL_LOG"
while [ $# -gt 0 ]; do
  case "$1" in
    https://*) url=$1 ;;
    -o) shift; out=$1 ;;
  esac
  shift
done
cp "$RELEASES/${url#https://}" "$out" || exit 22
`)
	return host
}

func (h toolHost) write(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// run returns the commands that reached the stubs, the output and the error.
func (h toolHost) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	output, err := runCIScript(t, h.dir, []string{
		"PATH=" + filepath.Join(h.dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TOOL_LOG=" + filepath.Join(h.dir, "commands"),
		"RELEASES=" + filepath.Join(h.dir, "releases"),
		"RUNNER_TEMP=" + h.dir,
		"GITHUB_PATH=" + filepath.Join(h.dir, "job-path"),
	}, "pinned_tools.sh", args...)
	return readFileText(t, filepath.Join(h.dir, "commands")), output, err
}

func TestPinnedToolInstallUsesThePinOfEachNamedTool(t *testing.T) {
	commands, output, err := newToolHost(t, fixturePins).run(t, "install", "govulncheck", "gitleaks")
	const want = "go install golang.org/x/vuln/cmd/govulncheck@v1.2.3\n" +
		"go install github.com/zricethezav/gitleaks/v8@v8.24.3\n"
	if err != nil || commands != want {
		t.Errorf("ran %q, want %q: %v\n%s", commands, want, err, output)
	}
}

// release publishes a ShellCheck archive whose binary prints its version, and
// returns the checksum of the archive.
func (h toolHost) release(t *testing.T, version string) string {
	t.Helper()
	var archive bytes.Buffer
	compressed := gzip.NewWriter(&archive)
	files := tar.NewWriter(compressed)
	binary := "#!/bin/sh\necho " + version + "\n"
	if err := files.WriteHeader(&tar.Header{Name: "shellcheck-" + version + "/shellcheck", Mode: 0o755, Size: int64(len(binary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Write([]byte(binary)); err != nil {
		t.Fatal(err)
	}
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	url := path.Join("github.com/koalaman/shellcheck/releases/download", version, "shellcheck-"+version+".linux.x86_64.tar.xz")
	h.write(t, filepath.Join("releases", url), archive.String())
	return fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))
}

func TestPinnedShellCheckMustMatchItsChecksum(t *testing.T) {
	const pinned, other = "v0.7.1", "v0.7.2"
	for _, tc := range []struct {
		name, version, checksumOf string
		installed                 bool
	}{
		{"pinned archive", pinned, pinned, true},
		{"only the version changed", other, pinned, false},
		{"only the checksum changed", pinned, other, false},
		{"no checksum", pinned, "", false},
		{"unpublished version", "v0.7.3", pinned, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newToolHost(t, "")
			checksums := map[string]string{pinned: host.release(t, pinned), other: host.release(t, other)}
			host.write(t, "scripts/pinned_tools.txt", "shellcheck "+tc.version+" "+checksums[tc.checksumOf]+"\n")
			host.write(t, "job-path", "")
			_, output, err := host.run(t, "install", "shellcheck")
			if (err == nil) != tc.installed {
				t.Errorf("exit = %v\n%s", err, output)
			}
			dir := strings.TrimSpace(readFileText(t, filepath.Join(host.dir, "job-path")))
			if !tc.installed {
				if dir != "" {
					t.Errorf("a rejected archive must not reach PATH, got %q", dir)
				}
				return
			}
			if got := readFileText(t, filepath.Join(dir, "shellcheck")); !strings.Contains(got, pinned) {
				t.Errorf("installed %q, want the binary of %s", got, pinned)
			}
		})
	}
}

func TestPinnedToolInstallRejectsTheWholeCallBeforeItStarts(t *testing.T) {
	const pins = fixturePins + "shellcheck v0.7.1 abc\n"
	for _, tc := range []struct {
		name, pins, platform string
		tools                []string
		message              string
	}{
		{"unknown tool", pins + "goimports v1.0.0\n", "Linux x86_64", []string{"gitleaks", "goimports"}, "goimports is not a pinned tool"},
		{"missing pin", "gitleaks v8.24.3\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"floating version", "gitleaks v8.24.3\nactionlint latest\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"two pins", pins + "actionlint v2.0.11\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"ShellCheck on another platform", pins, "Darwin arm64", []string{"gitleaks", "shellcheck"}, "install ShellCheck v0.7.1 from"},
		{"no tool", pins, "Linux x86_64", nil, "usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newToolHost(t, tc.pins)
			host.write(t, "bin/uname", "#!/bin/sh\necho "+tc.platform+"\n")
			commands, output, err := host.run(t, append([]string{"install"}, tc.tools...)...)
			if err == nil || commands != "" || !strings.Contains(output, tc.message) {
				t.Errorf("ran %q, exit = %v; want no command and %q in\n%s", commands, err, tc.message, output)
			}
		})
	}
}

// A second copy of a version would survive a bump of scripts/pinned_tools.txt.
func TestPinnedToolVersionsHaveOnePlace(t *testing.T) {
	docs, err := filepath.Glob("../docs/development/*.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) == 0 {
		t.Fatal("found no development docs")
	}
	copied := regexp.MustCompile(`(?i)\b(?:govulncheck|gitleaks(?:/v8)?|actionlint|shellcheck)[@\s-]+v?\d+\.\d+\S*`)
	for _, file := range append(automationFiles(t), append(docs, "../CONTRIBUTING.md")...) {
		for _, found := range copied.FindAllString(readRepositoryFile(t, file), -1) {
			t.Errorf("%s repeats a version: %q; refer to scripts/pinned_tools.txt", file, found)
		}
	}
}
