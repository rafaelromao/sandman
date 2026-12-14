//go:build smoke

package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/testenv"
)

type buildPrompter struct{}

func (buildPrompter) Confirm(string) (bool, error)            { return true, nil }
func (buildPrompter) Select(string, []string) (string, error) { return "", nil }

// buildPresetImageSkipRationale is emitted when the smoke pre-warm phase did
// not produce a matching image for this (agent, preset) pair. The per-test
// build path was removed because compiling language toolchains from source
// (notably Erlang/OTP 28 via mise, which alone takes 5-10 minutes) routinely
// exceeded the 10m per-test timeout, taking the whole test binary down with
// SIGQUIT. The smoke pre-warm already exercises every variant we want to
// assert against when the host can build it; on hosts where the pre-warm
// could not produce the image (or where SANDMAN_RUN_SMOKE_E2E=1 / SANDMAN_SMOKE_PREFETCH=1 were not set), the test
// is skipped instead of being retried. Full release validation has a 60-minute
// budget and builds missing variants on demand; those builds must not skip.
const buildPresetImageSkipRationale = "smoke pre-warm image not available for this (agent, preset) pair; per-test build skipped to stay inside the 10m timeout"

// The release matrix exercises the current OpenCode generation; v1 retains
// separate compatibility coverage without building its legacy image here.
func smokeBuildAgents() []string {
	var agents []string
	for agent := range config.BuiltInAgentPresets {
		if agent != "opencode" {
			agents = append(agents, agent)
		}
	}
	return agents
}

func TestSmokeBuildAgentsUseOpenCodeV2(t *testing.T) {
	agents := smokeBuildAgents()
	seen := map[string]bool{}
	for _, agent := range agents {
		if seen[agent] {
			t.Fatalf("duplicate smoke build agent %q", agent)
		}
		seen[agent] = true
	}
	if seen["opencode"] || !seen["opencode-v2"] || !seen["claude"] {
		t.Fatalf("smoke build agents = %v, want v2 and Claude without v1", agents)
	}
	for agent := range config.BuiltInAgentPresets {
		if agent != "opencode" && !seen[agent] {
			t.Errorf("built-in agent %q missing from smoke builds", agent)
		}
	}
}

func TestInit_ElixirPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "mix.exs"), []byte("defmodule Demo.MixProject do\n  use Mix.Project\n\n  def project do\n    [\n      app: :demo,\n      version: \"0.1.0\",\n      elixir: \"~> 1.18\",\n      elixirc_paths: elixirc_paths(Mix.env())\n    ]\n  end\n\n  defp deps do\n    [{:plug, \"~> 1.11\"}]\n  end\nend\n"), 0644); err != nil {
				t.Fatalf("write mix.exs: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "elixir")
		})
	}
}

func TestInit_PythonPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname = \"demo\"\n"), 0644); err != nil {
				t.Fatalf("write pyproject.toml: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "python")
		})
	}
}

func TestInit_DotnetPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(`{"sdk":{"version":"8.0.100"}}`), 0644); err != nil {
				t.Fatalf("write global.json: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "dotnet")
		})
	}
}

func TestInit_GoPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0644); err != nil {
				t.Fatalf("write go.mod: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "go")
		})
	}
}

func TestInit_NodePresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"demo","engines":{"node":"20"}}`), 0644); err != nil {
				t.Fatalf("write package.json: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "node")
		})
	}
}

func TestInit_RubyPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Gemfile"), []byte("source 'https://rubygems.org'\ngem 'rails'\n"), 0644); err != nil {
				t.Fatalf("write Gemfile: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "ruby")
		})
	}
}

func TestInit_JavaPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "pom.xml"), []byte("<project><properties><java.version>21</java.version></properties></project>\n"), 0644); err != nil {
				t.Fatalf("write pom.xml: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "java")
		})
	}
}

func TestInit_RustPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\nrust-version = \"1.77.0\"\n"), 0644); err != nil {
				t.Fatalf("write Cargo.toml: %v", err)
			}

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "rust")
		})
	}
}

func TestInit_GenericPresetBuildsForEveryBuiltInAgentProvider(t *testing.T) {
	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	for _, agent := range smokeBuildAgents() {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()

			pinBuildOnlySmokeOpenCodeProbe(t, agent)
			s := &scaffold.Scaffolder{}
			if err := s.Scaffold(dir, scaffold.Options{BuildTools: "generic", Agent: agent}, buildPrompter{}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}

			buildPresetImage(t, runtime, agent, "generic")
		})
	}
}

func buildPresetImage(t *testing.T, runtime, agent, preset string) {
	t.Helper()

	tag := smokePrewarmLookup(agent, preset)
	if tag == "" {
		if !testenv.FullRegression() {
			t.Skip(buildPresetImageSkipRationale)
		}
		// Release validation owns a 60-minute budget and cannot count a
		// missing pre-warm image as successful preset coverage.
		var err error
		tag, err = prewarmImageFunc(agent, preset)
		if err != nil {
			t.Fatalf("build required %s/%s image: %v", agent, preset, err)
		}
	}

	if err := exec.Command(runtime, "image", "exists", tag).Run(); err != nil {
		if testenv.FullRegression() {
			t.Fatalf("required image %q not present in %s: %v", tag, runtime, err)
		}
		t.Skipf("smoke pre-warm image %q not present in %s: %v", tag, runtime, err)
	}
}

func TestSmoke_AllPresetImagesExposeRuntimeTools(t *testing.T) {
	requireSmokeE2E(t)
	allowed, err := parseSmokeProviders(smokeProviderCases)
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["opencode"] {
		t.Skip("set SANDMAN_TEST_PROVIDERS=opencode and run `go test -tags smoke ./internal/cmd -run Smoke`")
	}

	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	tests := []struct {
		preset string
		check  string
	}{
		{"generic", "command -v gh >/dev/null; command -v git >/dev/null; command -v jq >/dev/null; command -v yq >/dev/null; command -v opencode >/dev/null; command -v rtk >/dev/null"},
		{"go", "go version; test \"$(go env GOPATH)\" = \"/.local/share/go\"; test \"$(go env GOMODCACHE)\" = \"/.cache/go/pkg/mod\"; mkdir -p \"$(go env GOPATH)\" \"$(go env GOMODCACHE)\"; test -w \"$(go env GOPATH)\"; test -w \"$(go env GOMODCACHE)\""},
		{"node", "node --version; npm --version; npx --version; corepack --version"},
		{"python", "python3 --version; pip3 --version; uv --version"},
		{"elixir", "elixir --version; mix --version"},
		{"dotnet", "dotnet --version"},
		{"rust", "rustc --version; cargo --version; rustfmt --version; cargo clippy --version; test -w \"$CARGO_HOME\""},
		{"java", "java --version"},
		{"ruby", "ruby --version; bundler --version"},
	}

	for _, tt := range tests {
		t.Run(tt.preset, func(t *testing.T) {
			tag := smokePrewarmLookup("opencode-v2", tt.preset)
			if tag == "" {
				var err error
				tag, err = prewarmSmokeImage("opencode-v2", tt.preset)
				if err != nil {
					t.Fatalf("build %s preset image: %v", tt.preset, err)
				}
			}
			container, err := sandbox.NewContainerRuntime(runtime).Start(t.Context(), tag, t.TempDir(), sandbox.StartOptions{UserID: fmt.Sprintf("%d", os.Getuid())})
			if err != nil {
				t.Fatalf("start %s preset container: %v", tt.preset, err)
			}
			defer container.Stop()

			check := exec.Command(runtime, "exec", container.ID(), "sh", "-ceu", tt.check)
			if out, err := check.CombinedOutput(); err != nil {
				t.Fatalf("%s preset runtime tools unavailable: %v\n%s", tt.preset, err, out)
			}
		})
	}
}

// Release validation must build a missing pre-warm artifact instead of skipping.
func TestReleasePresetBuildsMissingPrewarmImage(t *testing.T) {
	t.Setenv("SANDMAN_FULL_REGRESSION", "1")
	original := prewarmImageFunc
	t.Cleanup(func() { prewarmImageFunc = original })
	built := false
	prewarmImageFunc = func(agent, preset string) (string, error) {
		if agent != "release-test" || preset != "missing" {
			t.Fatalf("unexpected build %s/%s", agent, preset)
		}
		built = true
		return "required-image", nil
	}
	runtime := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtime, []byte("#!/bin/sh\ntest \"$1 $2 $3\" = \"image exists required-image\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	buildPresetImage(t, runtime, "release-test", "missing")
	if !built {
		t.Fatal("required preset image was not built")
	}
}
