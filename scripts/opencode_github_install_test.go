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
	"strings"
	"testing"
)

// Exercise the actual installer with local release fixtures. No network,
// real provider credentials, or agent call is needed for these tests.
func TestOpenCodeGitHubInstaller(t *testing.T) {
	for _, tool := range []string{"bash", "jq", "sha256sum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("Linux installer requires %s", tool)
		}
	}
	for _, tc := range []struct {
		name, version, help string
		badDigest           bool
		wantError           string
	}{
		{"valid", "1.19.6", "opencode github run", false, ""},
		{"wrong digest", "1.19.6", "opencode github run", true, "FAILED"},
		{"wrong version", "1.19.5", "opencode github run", false, "version mismatch"},
		{"no github command", "1.19.6", "OpenCode command line interface", false, "does not provide"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, value string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("install_opencode_github.sh", readRepositoryFile(t, "install_opencode_github.sh"), 0700)
			// The sentinel is written only if the downloaded executable executes.
			binary := fmt.Sprintf("#!/bin/sh\n: > \"$RAN\"\ncase \"$*\" in\n--version) echo '%s';;\n'github run --help') echo '%s';;\n*) exit 99;;\nesac\n", tc.version, tc.help)
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(&tar.Header{Name: "opencode", Mode: 0700, Size: int64(len(binary))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(binary)); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
			if tc.badDigest {
				digest = strings.Repeat("0", 64)
			}
			write("opencode_github_pin.json", fmt.Sprintf(`{"version":"1.19.6","sha256":"%s"}`, digest), 0600)
			write("fixture.tar.gz", buf.String(), 0600)
			write("curl", `#!/bin/sh
set -eu
out=''
url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) out=$2; shift;;
    https://*) url=$1;;
  esac
  shift
done
[ "$url" = 'https://github.com/anomalyco/opencode/releases/download/v1.19.6/opencode-linux-x64.tar.gz' ]
cp "$FIXTURE" "$out"
`, 0700)
			output := filepath.Join(dir, "output")
			ran := filepath.Join(dir, "ran")
			cmd := exec.Command("bash", filepath.Join(dir, "install_opencode_github.sh"))
			cmd.Env = append([]string{}, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNNER_OS=Linux", "RUNNER_ARCH=X64", "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output, "FIXTURE="+filepath.Join(dir, "fixture.tar.gz"), "RAN="+ran)
			logs, err := cmd.CombinedOutput()
			if tc.wantError != "" {
				if err == nil || !strings.Contains(string(logs), tc.wantError) {
					t.Fatalf("expected failure %q, got %v: %s", tc.wantError, err, logs)
				}
				if _, err := os.Stat(output); !os.IsNotExist(err) {
					t.Fatal("failed installation published executable")
				}
				if tc.badDigest {
					if _, err := os.Stat(ran); !os.IsNotExist(err) {
						t.Fatal("unverified executable ran")
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("install: %v: %s", err, logs)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			path, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "executable=")
			if !ok || !strings.HasPrefix(path, dir+string(os.PathSeparator)) {
				t.Fatalf("unexpected output %q", data)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != binary {
				t.Fatalf("installed bytes differ: %v", err)
			}
		})
	}
}

func TestOpenCodeGitHubCandidateDoesNotChangePin(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("candidate mode needs jq")
	}
	dir := t.TempDir()
	installer := filepath.Join(dir, "install_opencode_github.sh")
	if err := os.WriteFile(installer, []byte(readRepositoryFile(t, "install_opencode_github.sh")), 0700); err != nil {
		t.Fatal(err)
	}
	pin := filepath.Join(dir, "opencode_github_pin.json")
	if err := os.WriteFile(pin, []byte("original pin"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	curl := filepath.Join(dir, "curl")
	if err := os.WriteFile(curl, []byte(`#!/bin/sh
set -eu
for arg in "$@"; do case "$arg" in https://*) url=$arg;; esac; done
[ "$url" = 'https://api.github.com/repos/anomalyco/opencode/releases/tags/v1.19.7' ]
printf '%s\n' "$METADATA"
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, metadata string
		valid          bool
	}{
		{"stable release", fmt.Sprintf(`{"tag_name":"v1.19.7","draft":false,"prerelease":false,"assets":[{"name":"opencode-linux-x64.tar.gz","state":"uploaded","digest":"sha256:%s"}]}`, digest), true},
		{"missing digest", `{"tag_name":"v1.19.7","draft":false,"prerelease":false,"assets":[{"name":"opencode-linux-x64.tar.gz","state":"uploaded","digest":null}]}`, false},
		{"prerelease", fmt.Sprintf(`{"tag_name":"v1.19.7","draft":false,"prerelease":true,"assets":[{"name":"opencode-linux-x64.tar.gz","state":"uploaded","digest":"sha256:%s"}]}`, digest), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", installer, "--candidate", "1.19.7")
			cmd.Env = append([]string{}, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "METADATA="+tc.metadata)
			out, err := cmd.CombinedOutput()
			if tc.valid && (err != nil || !strings.Contains(string(out), digest) || !strings.Contains(string(out), "1.19.7")) {
				t.Fatalf("candidate: %v: %s", err, out)
			}
			if !tc.valid && err == nil {
				t.Fatal("accepted invalid release metadata")
			}
			if data, err := os.ReadFile(pin); err != nil || string(data) != "original pin" {
				t.Fatal("candidate mutated reviewed pin")
			}
		})
	}
}
