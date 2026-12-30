package scaffold

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScaffoldHostSharedToolVersions(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{ReleaseChecksums: releasesPublished, HostVersion: func(tool string) (string, error) {
		switch tool {
		case "rtk":
			return "1.4.0", nil
		case "mise":
			return "2026.12.21", nil
		default:
			return "", os.ErrNotExist
		}
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# sandman rtk-version: v1.4.0",
		"releases/download/v1.4.0/rtk-x86_64-unknown-linux-musl.tar.gz",
		"# sandman mise-version: v2026.12.21",
		"releases/download/v2026.12.21/mise-v2026.12.21-linux-x64.tar.gz",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("generated Dockerfile missing %q", want)
		}
	}
}

func TestScaffoldHostClaudeVersion(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		if tool == "claude" {
			return "2.2.10", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "claude"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "npm install -g @anthropic-ai/claude-code@2.2.10") {
		t.Fatal("generated Dockerfile did not select host Claude version")
	}
}

func TestScaffoldHostSharedToolFallback(t *testing.T) {
	for _, version := range []string{"", "0.42.0", "1.3.0; touch /tmp/bad", "1.3.0-beta"} {
		t.Run(version, func(t *testing.T) {
			s := &Scaffolder{HostVersion: func(string) (string, error) { return version, nil }}
			if got := s.hostSharedVersion("rtk", DefaultRTKVersion); got != DefaultRTKVersion {
				t.Fatalf("unsafe or incompatible RTK version selected: %s", got)
			}
		})
	}
}

func TestScaffoldRTKOpenCodePin(t *testing.T) {
	for _, preset := range KnownBuildToolsPresets {
		t.Run(preset, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{HostVersion: func(string) (string, error) { return "", os.ErrNotExist }}
			if err := s.Scaffold(dir, Options{BuildTools: preset}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"# sandman rtk-version: v1.3.0",
				"https://github.com/rtk-ai/rtk/releases/download/v1.3.0/rtk-x86_64-unknown-linux-musl.tar.gz",
			} {
				if !strings.Contains(string(data), want) {
					t.Errorf("generated Dockerfile missing %q", want)
				}
			}
		})
	}
}

// TestScaffoldRTKImage is opt-in because it builds the complete sandbox image
// and downloads its pinned tools. It does not use the operator's agent config.
func TestScaffoldRTKImage(t *testing.T) {
	if os.Getenv("SANDMAN_TEST_RTK_IMAGE") != "1" {
		t.Skip("set SANDMAN_TEST_RTK_IMAGE=1 to build the sandbox image")
	}
	dir := t.TempDir()
	// The image is built from the bundled pin, whatever RTK this machine has:
	// that is what init writes when the host has no usable RTK or no archive
	// is confirmed for it, and it is the pin known to publish a Linux archive.
	s := &Scaffolder{HostVersion: func(string) (string, error) { return "", os.ErrNotExist }}
	if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	meta, found, err := readDockerfileMetadata(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil || !found {
		t.Fatalf("read generated metadata: found=%v err=%v", found, err)
	}
	if meta.RtkVersion != DefaultRTKVersion {
		t.Fatalf("image test must build the bundled RTK pin %s, scaffold wrote %s", DefaultRTKVersion, meta.RtkVersion)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "podman", "build", "-q", "-f", filepath.Join(dir, ".sandman", "Dockerfile"), dir)
	var stderr bytes.Buffer
	build.Stderr = &stderr
	image, err := build.Output()
	if err != nil {
		t.Fatalf("build generated sandbox: %v\n%s", err, stderr.String())
	}
	id := strings.TrimSpace(string(image))
	run := func(args ...string) string {
		t.Helper()
		command := append([]string{"run", "--rm", "--network", "none", "-e", "HOME=/tmp", id, "rtk"}, args...)
		out, err := exec.CommandContext(ctx, "podman", command...).CombinedOutput()
		if err != nil {
			t.Fatalf("rtk %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := run("--version"); got != "rtk "+strings.TrimPrefix(meta.RtkVersion, "v") {
		t.Fatalf("unexpected version: %s", got)
	}
	run("hook", "opencode", "--help")
	var result struct {
		Command string `json:"command"`
	}
	if out := run("hook", "opencode", "git status"); json.Unmarshal([]byte(out), &result) != nil || result.Command != "rtk git status" {
		t.Fatalf("git status was not rewritten: %s", out)
	}
	if out := run("hook", "opencode", "echo hello"); out != "{}" {
		t.Fatalf("unsupported command was rewritten: %s", out)
	}
}

// TestRTKLocalAIIntegration exercises the installed local-AI policy, which is
// not part of Sandman. The caller supplies its native-policy.mjs path.
func TestRTKLocalAIIntegration(t *testing.T) {
	policy := os.Getenv("SANDMAN_LOCAL_AI_POLICY")
	if policy == "" {
		t.Skip("set SANDMAN_LOCAL_AI_POLICY to the installed native-policy.mjs")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	const js = `
import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";
const { inspectNative } = await import(pathToFileURL(process.env.SANDMAN_LOCAL_AI_POLICY));
const command = "go test ./internal/scaffold -run TestScaffoldHostJavaVersion";
const rewritten = JSON.parse(execFileSync("rtk", ["hook", "opencode", command], {encoding:"utf8"})).command;
if (typeof rewritten !== "string" || !rewritten.startsWith("rtk ")) throw Error("RTK did not rewrite command");
const args = rewritten.split(" ");
const output = execFileSync(args[0], args.slice(1), {encoding:"utf8"});
const result = inspectNative({tool:"shell",status:"completed",input:{command:rewritten},
  result:{output:{output,exitCode:0},metadata:{status:"completed",exit:0,truncated:false},content:[{type:"text",text:output}]}});
if (result.family !== "go:test" || result.reason !== "eligible") throw Error(JSON.stringify(result));
`
	cmd := exec.Command("node", "--input-type=module", "-e", js)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("RTK/local-AI interaction: %v\n%s", err, out)
	}
}

// The documented upgrade is `sandman init --build-tools <configured preset>`.
// It must keep the configured preset, so the regenerated Dockerfile still
// passes the metadata check that rejects a build-tools mismatch.
func TestScaffoldRTKUpgradeKeepsConfiguredPreset(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(string) (string, error) { return "", os.ErrNotExist }}
	opts := Options{BuildTools: "node", ToolVersion: "latest", Agent: "opencode"}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	dockerfilePath := filepath.Join(dir, ".sandman", "Dockerfile")
	current, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(string(current), DefaultRTKVersion, "v0.42.0")
	if err := os.WriteFile(dockerfilePath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}

	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	upgraded, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# sandman build-tools: node\n", "# sandman rtk-version: v1.3.0\n", "/releases/download/v1.3.0/"} {
		if !strings.Contains(string(upgraded), want) {
			t.Errorf("regenerated Dockerfile missing %q", want)
		}
	}
	if strings.Contains(string(upgraded), "v0.42.0") {
		t.Error("regenerated Dockerfile still pins the old RTK")
	}
	if err := ValidateDockerfileMetadata(dir, "node", []string{"opencode"}); err != nil {
		t.Fatalf("regenerated Dockerfile does not match the configured preset: %v", err)
	}
}

func TestScaffoldRTKUpgradePreservesConfig(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{}
	opts := Options{BuildTools: "generic", Agent: "opencode"}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, ".sandman", "config.yaml")
	dockerfilePath := filepath.Join(dir, ".sandman", "Dockerfile")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = []byte(strings.Replace(string(config), "retries: 3", "retries: 7", 1))
	if !strings.Contains(string(config), "retries: 7") {
		t.Fatal("could not customize retries")
	}
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(string(dockerfile), "v1.3.0", "v0.42.0")
	if err := os.WriteFile(dockerfilePath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: false}); err == nil {
		t.Fatal("declined re-init succeeded")
	}
	unchanged, err := os.ReadFile(dockerfilePath)
	if err != nil || string(unchanged) != old {
		t.Fatalf("declined re-init changed Dockerfile: %v", err)
	}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	gotConfig, err := os.ReadFile(configPath)
	if err != nil || string(gotConfig) != string(config) {
		t.Fatalf("re-init changed config: %v", err)
	}
	upgraded, err := os.ReadFile(dockerfilePath)
	if err != nil || string(upgraded) != string(dockerfile) {
		t.Fatalf("re-init did not regenerate Dockerfile: %v", err)
	}
	if err := ValidateDockerfileMetadata(dir, "generic", []string{"opencode"}); err != nil {
		t.Fatal(err)
	}
}

// Every preset installs its toolchain with mise, so a host mise older than the
// bundled one is never used: mise 2024.12.14 has no core dotnet backend, and
// `mise use -g --pin dotnet@<any SDK>` fails with "asdf plugin dotnet is not
// installed" even for an SDK the user selected explicitly.
func TestScaffoldHostMiseBelowTheBundledVersionIsNotUsed(t *testing.T) {
	bundled := DefaultMISEVersion
	for _, tc := range []struct {
		name, host, want string
	}{
		{"the reviewer's older mise", "2024.12.14", bundled},
		{"one release before the bundled mise", "2026.11.15", bundled},
		{"the bundled mise", strings.TrimPrefix(bundled, "v"), bundled},
		{"a newer mise", "2026.12.21", "v2026.12.21"},
	} {
		for _, preset := range []struct{ name, toolVersion string }{
			{"generic", ""},
			{"dotnet", "latest"},
		} {
			t.Run(tc.name+"/"+preset.name, func(t *testing.T) {
				host := func(tool string) (string, error) {
					if tool == "mise" {
						return tc.host, nil
					}
					return "", os.ErrNotExist
				}
				dir := t.TempDir()
				s := &Scaffolder{HostVersion: host, ReleaseChecksums: releasesPublished}
				if err := s.Scaffold(dir, Options{BuildTools: preset.name, ToolVersion: preset.toolVersion}, nil); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
				if err != nil {
					t.Fatal(err)
				}
				for _, line := range []string{"# sandman mise-version: " + tc.want + "\n", miseInstallFor(tc.want)} {
					if !strings.Contains(string(data), line) {
						t.Errorf("Dockerfile missing %q:\n%s", line, data)
					}
				}
			})
		}
	}
}
