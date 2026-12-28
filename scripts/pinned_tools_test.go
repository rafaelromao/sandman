package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The fixture versions are synthetic, so nothing passes by naming a real pin.
const fixturePins = `# tool version checksum
govulncheck v1.2.3
gitleaks    v8.9.3
actionlint  v2.0.10
`

// toolHost is a directory with fixture pins and stubs for the commands that
// reach the network. The go and curl stubs log their calls.
type toolHost struct{ dir string }

func newToolHost(t *testing.T, pins string) toolHost {
	t.Helper()
	host := toolHost{t.TempDir()}
	host.write(t, "scripts/pinned_tools.txt", pins)
	host.write(t, "commands", "")
	// Prints the latest version of a module, or fails when the test sets none.
	host.write(t, "bin/go", `#!/bin/sh
echo "go $*" >> "$TOOL_LOG"
[ "$1" = list ] || exit 0
for module; do :; done
cat "$LATEST/$module"
`)
	host.write(t, "bin/gh", `#!/bin/sh
cat "$LATEST/$2" || { echo '{"message":"Not Found"}'; exit 1; }
`)
	host.write(t, "bin/uname", "#!/bin/sh\necho Linux x86_64\n")
	// Serves the file at the path of the URL, or fails as curl --fail does.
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
		"LATEST=" + filepath.Join(h.dir, "latest"),
		"RUNNER_TEMP=" + h.dir,
		"GITHUB_PATH=" + filepath.Join(h.dir, "job-path"),
	}, "pinned_tools.sh", args...)
	return readFileText(t, filepath.Join(h.dir, "commands")), output, err
}

func TestPinnedToolInstallUsesThePinOfEachNamedTool(t *testing.T) {
	commands, output, err := newToolHost(t, fixturePins).run(t, "install", "govulncheck", "gitleaks")
	const want = "go install golang.org/x/vuln/cmd/govulncheck@v1.2.3\n" +
		"go install github.com/zricethezav/gitleaks/v8@v8.9.3\n"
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
	pins := fixturePins + "shellcheck v0.7.1 " + strings.Repeat("a", 64) + "\n"
	for _, tc := range []struct {
		name, pins, platform string
		tools                []string
		message              string
	}{
		{"unknown tool", pins + "goimports v1.0.0\n", "Linux x86_64", []string{"gitleaks", "goimports"}, "goimports is not a pinned tool"},
		{"missing pin", "gitleaks v8.9.3\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"floating version", "gitleaks v8.9.3\nactionlint latest\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"two pins", pins + "actionlint v2.0.11\n", "Linux x86_64", []string{"gitleaks", "actionlint"}, "no valid version for actionlint"},
		{"ShellCheck on another platform", pins, "Darwin arm64", []string{"gitleaks", "shellcheck"}, "install ShellCheck v0.7.1 from"},
		{"no checksum", fixturePins + "shellcheck v0.7.1\n", "Linux x86_64", []string{"gitleaks", "shellcheck"}, "no SHA-256 for shellcheck"},
		{"SHA-1 checksum", fixturePins + "shellcheck v0.7.1 " + strings.Repeat("a", 40) + "\n", "Linux x86_64", []string{"gitleaks", "shellcheck"}, "no SHA-256 for shellcheck"},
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
	copied := regexp.MustCompile(`(?i)(?:govulncheck|gitleaks|actionlint|shellcheck)(?:/v8)?(?:[_\s]version)?\W{1,5}v?\d+\.\d+\S*`)
	for _, example := range []string{"go install example.com/gitleaks/v8@v8.9.3", "shellcheck-v0.7.1.linux.x86_64", "ACTIONLINT_VERSION: 2.0.10", "Gitleaks\nversion `v8.9.3`", "ShellCheck (v0.7.1)"} {
		if !copied.MatchString(example) {
			t.Errorf("the search misses %q", example)
		}
	}
	for _, file := range append(automationFiles(t), append(docs, "../CONTRIBUTING.md")...) {
		for _, found := range copied.FindAllString(readRepositoryFile(t, file), -1) {
			t.Errorf("%s repeats a version: %q; refer to scripts/pinned_tools.txt", file, found)
		}
	}
}

// Where the latest version of each tool comes from.
var latestSources = map[string]string{
	"govulncheck": "golang.org/x/vuln@latest",
	"gitleaks":    "github.com/zricethezav/gitleaks/v8@latest",
	"actionlint":  "github.com/rhysd/actionlint@latest",
	"shellcheck":  "repos/koalaman/shellcheck/releases/latest",
}

func TestToolDriftReportsNewerVersions(t *testing.T) {
	// The last line must count without its newline as well.
	const pins = fixturePins + "shellcheck v0.7.1 abc"
	for _, tc := range []struct {
		name   string
		latest map[string]string
		want   []string
	}{
		{"every pin is current", nil, nil},
		{"a pin is ahead", map[string]string{"gitleaks": "v8.9.2"}, nil},
		{"newer by number, not by text", map[string]string{"gitleaks": "v8.10.0"}, []string{"gitleaks v8.9.3 is pinned, but v8.10.0 is the latest version."}},
		{"several", map[string]string{"govulncheck": "v1.11.0", "shellcheck": "v0.10.0"}, []string{
			"govulncheck v1.2.3 is pinned, but v1.11.0 is the latest version.",
			"shellcheck v0.7.1 is pinned, but v0.10.0 is the latest version.",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newToolHost(t, pins)
			host.publish(t, tc.latest)
			_, output, err := host.run(t, "drift")
			if want := min(len(tc.want), 1); exitCode(t, err) != want {
				t.Errorf("exit = %v, want status %d", err, want)
			}
			if got := strings.Count(output, "::error"); got != len(tc.want) {
				t.Errorf("%d errors, want %d\n%s", got, len(tc.want), output)
			}
			for _, message := range tc.want {
				if !strings.Contains(output, "::error title=Newer version::"+message+"\n") {
					t.Errorf("missing %q in\n%s", message, output)
				}
			}
		})
	}
}

// A check that could not compare every tool must not look like a clean run or
// like drift, but it still reports the drift that it found.
func TestToolDriftReportsAnIncompleteCheck(t *testing.T) {
	const pins = fixturePins + "shellcheck v0.7.1 abc"
	for _, tc := range []struct {
		name, pins        string
		latest            map[string]string
		unreachable       string
		incomplete, newer []string
	}{
		{name: "failed module lookup", pins: pins, unreachable: "govulncheck", incomplete: []string{"govulncheck"}},
		{name: "failed release lookup", pins: pins, unreachable: "shellcheck", incomplete: []string{"shellcheck"}},
		{name: "reply without a version", pins: pins, latest: map[string]string{"actionlint": "<html>"}, incomplete: []string{"actionlint"}},
		{name: "failed lookup and drift", pins: pins, latest: map[string]string{"shellcheck": "v0.8.0"}, unreachable: "gitleaks", incomplete: []string{"gitleaks"}, newer: []string{"shellcheck"}},
		{name: "missing pin", pins: strings.Replace(pins, "actionlint", "#", 1), incomplete: []string{"actionlint"}},
		{name: "no pins", incomplete: []string{"govulncheck", "gitleaks", "actionlint", "shellcheck"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newToolHost(t, tc.pins)
			host.publish(t, tc.latest)
			if tc.unreachable != "" {
				if err := os.Remove(filepath.Join(host.dir, "latest", latestSources[tc.unreachable])); err != nil {
					t.Fatal(err)
				}
			}
			_, output, err := host.run(t, "drift")
			if exitCode(t, err) != 2 {
				t.Errorf("exit = %v, want status 2", err)
			}
			for title, tools := range map[string][]string{"Check incomplete::Could not compare ": tc.incomplete, "Newer version::": tc.newer} {
				var got []string
				for _, found := range regexp.MustCompile(`(?m)^::error title=`+title+`(\w+)`).FindAllStringSubmatch(output, -1) {
					got = append(got, found[1])
				}
				if !slices.Equal(got, tools) {
					t.Errorf("%q names %q, want %q in\n%s", title, got, tools, output)
				}
			}
			if strings.Contains(output, "<html>") {
				t.Errorf("an unexpected reply must not reach the log:\n%s", output)
			}
		})
	}
}

// A new upstream version must not block unrelated work, so no pull request, push
// or other workflow may start the check.
func TestToolDriftWorkflowOnlyReports(t *testing.T) {
	type permissions map[string]string
	var workflow struct {
		On          map[string]any `yaml:"on"`
		Permissions permissions    `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions permissions `yaml:"permissions"`
			Steps       []struct {
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, "../.github/workflows/tool-drift.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(workflow.On)); !slices.Equal(got, []string{"schedule", "workflow_dispatch"}) {
		t.Errorf("triggers = %q, want only the schedule and a manual run", got)
	}
	if want := (permissions{"contents": "read"}); !maps.Equal(workflow.Permissions, want) {
		t.Errorf("permissions = %v, want %v", workflow.Permissions, want)
	}
	for _, file := range automationFiles(t) {
		source := readRepositoryFile(t, file)
		if name := automationName(file); name != "tool-drift.yml" && strings.Contains(source, "pinned_tools.sh drift") {
			t.Errorf("%s must not run the drift check", name)
		} else if name == "tool-drift.yml" && strings.Contains(source, "continue-on-error") {
			t.Error("the check must fail visibly")
		}
	}
	checks := 0
	for name, job := range workflow.Jobs {
		if job.Permissions != nil {
			t.Errorf("%s must not change the workflow permissions", name)
		}
		for _, step := range job.Steps {
			if step.Run != "bash scripts/pinned_tools.sh drift" {
				continue
			}
			checks++
			// gh refuses to run in a workflow without it.
			if step.Env["GH_TOKEN"] != "${{ github.token }}" {
				t.Errorf("GH_TOKEN = %q, want the workflow token", step.Env["GH_TOKEN"])
			}
		}
	}
	if checks != 1 {
		t.Errorf("found %d drift checks, want 1", checks)
	}
}

// publish makes every fixture pin current except for the given latest versions.
func (h toolHost) publish(t *testing.T, latest map[string]string) {
	t.Helper()
	versions := map[string]string{"govulncheck": "v1.2.3", "gitleaks": "v8.9.3", "actionlint": "v2.0.10", "shellcheck": "v0.7.1"}
	maps.Copy(versions, latest)
	for tool, version := range versions {
		h.write(t, filepath.Join("latest", latestSources[tool]), version+"\n")
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatal(err)
	}
	return exit.ExitCode()
}
