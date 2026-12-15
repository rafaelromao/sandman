package scaffold

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const retiredOpenCodeMessage = "OpenCode v1 is no longer supported; re-run `sandman init`"

func writeSandmanDockerfile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestKnownAgents_AreOpenCodeAndClaude(t *testing.T) {
	if want := []string{"claude", "opencode"}; !reflect.DeepEqual(KnownAgents, want) {
		t.Fatalf("KnownAgents = %v, want %v", KnownAgents, want)
	}
}

func TestOpenCodeCatalogPinsOnlyTheV2Package(t *testing.T) {
	if got := builtInAgentVersionCatalog["opencode"]; len(got) != 1 || !strings.HasPrefix(got[0], "2.") {
		t.Fatalf("opencode catalog = %v, want a single OpenCode v2 pin", got)
	}
	if _, ok := builtInAgentVersionCatalog["opencode-v2"]; ok {
		t.Fatal("the deprecated alias must not be a catalog entry")
	}
	if got := agentInstallers["opencode"].InstallCommand("2.1.2"); got != "RUN npm install -g @opencode/cli@2.1.2\n" {
		t.Fatalf("install command = %q", got)
	}
}

func TestValidateDockerfileMetadata_RejectsAnOpenCodeV1Install(t *testing.T) {
	const scaffolded = "# sandman build-tools: generic\n# sandman default-agent: opencode\n# sandman installed-agents: opencode\n"
	for name, dockerfile := range map[string]string{
		"scaffolded v1 image":      scaffolded + "FROM debian:bookworm-slim\nRUN npm install -g opencode-ai@1.19.3\n",
		"without metadata":         "FROM debian:bookworm-slim\nRUN npm install -g opencode-ai@1.19.3\n",
		"unpinned package":         "FROM debian:bookworm-slim\nRUN npm i -g opencode-ai\n",
		"multiline install":        "FROM debian:bookworm-slim\nRUN apt-get update && \\\n    npm install -g \\\n      opencode-ai@1.19.3\n",
		"chained install":          "FROM debian:bookworm-slim\nRUN npm install -g typescript opencode-ai@1.19.3 && npm cache clean --force\n",
		"other package managers":   "FROM debian:bookworm-slim\nRUN pnpm add -g opencode-ai@1.19.3\n",
		"v1 beside the v2 package": "FROM debian:bookworm-slim\nRUN npm install -g @opencode/cli@2.1.2\nRUN npm install -g opencode-ai@1.19.3\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeSandmanDockerfile(t, dockerfile)

			err := ValidateDockerfileMetadata(dir, "generic", "", nil)

			if err == nil || !strings.Contains(err.Error(), retiredOpenCodeMessage) {
				t.Fatalf("error = %v, want %q", err, retiredOpenCodeMessage)
			}
		})
	}
}

func TestValidateDockerfileMetadata_AcceptsDockerfilesThatOnlyMentionOpenCodeV1(t *testing.T) {
	for name, dockerfile := range map[string]string{
		"v2 package":            "FROM debian:bookworm-slim\nRUN npm install -g @opencode/cli@2.1.2\n",
		"comment":               "FROM debian:bookworm-slim\n# was: RUN npm install -g opencode-ai@1.19.3\nRUN npm install -g @opencode/cli@2.1.2\n",
		"comment inside a RUN":  "FROM debian:bookworm-slim\nRUN npm install -g \\\n  # opencode-ai@1.19.3 is retired\n  @opencode/cli@2.1.2\n",
		"similar package name":  "FROM debian:bookworm-slim\nRUN npm install -g my-opencode-ai-tools@1.0.0\n",
		"label naming the pkg":  "FROM debian:bookworm-slim\nLABEL migrated-from=opencode-ai\nRUN npm install -g @opencode/cli@2.1.2\n",
		"custom image no agent": "FROM debian:bookworm-slim\nRUN apt-get install -y git\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeSandmanDockerfile(t, dockerfile)

			if err := ValidateDockerfileMetadata(dir, "generic", "", nil); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

func TestValidateDockerfileMetadata_AcceptsTheOpenCodeV2AliasHeaders(t *testing.T) {
	dir := writeSandmanDockerfile(t, "# sandman build-tools: generic\n# sandman default-agent: opencode-v2\n# sandman installed-agents: opencode-v2\nFROM debian:bookworm-slim\nRUN npm install -g @opencode/cli@2.1.2\n")

	if err := ValidateDockerfileMetadata(dir, "generic", "opencode", []string{"opencode"}); err != nil {
		t.Fatalf("an image built for the opencode-v2 spelling must pass preflight: %v", err)
	}
	meta, found, err := readDockerfileMetadata(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil || !found || meta.DefaultAgent != "opencode" || !reflect.DeepEqual(meta.InstalledAgents, []string{"opencode"}) {
		t.Fatalf("metadata = %+v, %t, %v; want the canonical agent names", meta, found, err)
	}
}

func scaffoldOpenCode(t *testing.T, hostVersion string, hostErr error, agent string) (dockerfile, diagnostics string, err error) {
	t.Helper()
	dir := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.25.0\n"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	previous := probeOpencodeVersion
	probeOpencodeVersion = func() (string, error) { return hostVersion, hostErr }
	t.Cleanup(func() { probeOpencodeVersion = previous })
	var diag bytes.Buffer

	err = (&Scaffolder{}).Scaffold(dir, Options{BuildTools: "generic", Agent: agent, WarningWriter: &diag}, &fakePrompter{confirm: true})

	data, readErr := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err == nil && readErr != nil {
		t.Fatalf("read Dockerfile: %v", readErr)
	}
	return string(data), diag.String(), err
}

func TestScaffold_HostOpenCodeV1UsesTheCatalogPinAndWarns(t *testing.T) {
	dockerfile, diagnostics, err := scaffoldOpenCode(t, "1.17.19", nil, "opencode")
	if err != nil {
		t.Fatalf("scaffold: %v", err)
	}

	want := "RUN npm install -g @opencode/cli@" + DefaultBuiltInAgentVersion("opencode")
	if !strings.Contains(dockerfile, want) || strings.Contains(dockerfile, "opencode-ai") {
		t.Fatalf("Dockerfile must pin the v2 catalog version %q:\n%s", want, dockerfile)
	}
	if !strings.Contains(diagnostics, "warning:") || !strings.Contains(diagnostics, "host OpenCode is v1") || strings.Count(diagnostics, "\n") != 1 {
		t.Fatalf("diagnostics = %q, want one warning that the host OpenCode is v1", diagnostics)
	}
}

func TestScaffold_DeprecatedAgentFlagScaffoldsOpenCode(t *testing.T) {
	dockerfile, _, err := scaffoldOpenCode(t, "", fmt.Errorf("no host"), "opencode-v2")
	if err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	for _, want := range []string{"# sandman default-agent: opencode\n", "# sandman installed-agents: opencode\n"} {
		if !strings.Contains(dockerfile, want) {
			t.Fatalf("Dockerfile lacks canonical header %q:\n%s", want, dockerfile)
		}
	}
}
