package scaffold

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestInstalledAgentsFor_ReadsTheHeaderInContainerModes(t *testing.T) {
	dir := writeSandmanDockerfile(t, "# sandman build-tools: generic\n# sandman installed-agents: opencode-v2, claude\nFROM debian:bookworm-slim\n")
	for _, mode := range []string{"podman", "docker", ""} {
		installed := InstalledAgentsFor(dir, mode)
		if !installed.Enforced() || !reflect.DeepEqual(installed.Presets(), []string{"opencode", "claude"}) {
			t.Fatalf("mode %q: installed = enforced %t %v, want [opencode claude] enforced", mode, installed.Enforced(), installed.Presets())
		}
	}
}

// A scaffold from before the installed-agents header carried only
// `default-agent`. That header is ignored, so the image records no agent at all
// and every agent is refused with the re-init advice, not silently accepted.
func TestInstalledAgentsFor_AScaffoldWithoutTheInstalledAgentsHeaderInstallsNothing(t *testing.T) {
	dir := writeSandmanDockerfile(t, "# sandman build-tools: generic\n# sandman default-agent: opencode\nFROM debian:bookworm-slim\n")
	installed := InstalledAgentsFor(dir, "podman")
	if !installed.Enforced() || installed.Has("opencode") || len(installed.Presets()) != 0 {
		t.Fatalf("installed = enforced %t %v, want an enforced empty set", installed.Enforced(), installed.Presets())
	}
}

func TestInstalledAgentsFor_ImposesNothingWhereTheImageIsNotInPlay(t *testing.T) {
	scaffolded := "# sandman build-tools: generic\n# sandman installed-agents: opencode\nFROM debian:bookworm-slim\n"
	opaque := "FROM debian:bookworm-slim\nRUN echo custom\n"
	for name, tc := range map[string]struct {
		dockerfile string
		mode       string
	}{
		"worktree mode":         {scaffolded, "worktree"},
		"custom Dockerfile":     {opaque, "podman"},
		"no Dockerfile at all":  {"", "podman"},
		"worktree and no image": {"", "worktree"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.dockerfile != "" {
				dir = writeSandmanDockerfile(t, tc.dockerfile)
			}
			if installed := InstalledAgentsFor(dir, tc.mode); installed.Enforced() || !installed.Has("claude") {
				t.Fatalf("installed = enforced %t, want an unenforced set", installed.Enforced())
			}
		})
	}
	if InstalledAgentsFor("", "podman").Enforced() {
		t.Fatal("an unknown repository root cannot be enforced")
	}
}

func TestInstalledAgentsAt_ReadsTheDockerfileNextToTheConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(path, []byte("# sandman build-tools: go\n# sandman installed-agents: claude\nFROM x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := InstalledAgentsAt(path, "podman").Presets(); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Fatalf("presets = %v, want [claude]", got)
	}
}
