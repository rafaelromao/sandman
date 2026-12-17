package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// writeInstalledAgentsDockerfile writes a scaffolded-looking Dockerfile whose
// installed-agents header lists agents (for example "opencode, claude") into
// repoRoot/.sandman, the record container-mode commands check agents against.
func writeInstalledAgentsDockerfile(t *testing.T, repoRoot, agents string) {
	t.Helper()
	writeDockerfileWithAgents(t, filepath.Join(repoRoot, ".sandman"), agents)
}

// writeDockerfileWithAgents writes that Dockerfile into dir, next to a config.
func writeDockerfileWithAgents(t *testing.T, dir, agents string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "# sandman build-tools: generic\n# sandman installed-agents: " + agents + "\nFROM debian:bookworm-slim\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
