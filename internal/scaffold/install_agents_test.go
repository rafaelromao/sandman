package scaffold

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
)

func readScaffoldedDockerfile(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	return string(data)
}

func hostWith(binaries ...string) func(string) bool {
	return func(binary string) bool {
		for _, have := range binaries {
			if have == binary {
				return true
			}
		}
		return false
	}
}

func requireNothingScaffolded(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, ".sandman")); !os.IsNotExist(err) {
		t.Fatalf("a refused init must not write any file under .sandman: stat error = %v", err)
	}
}

func TestScaffold_InstallAgentsRendersEveryInstallLineAndTheHeader(t *testing.T) {
	dir := t.TempDir()
	var summary bytes.Buffer
	s := &Scaffolder{HostAgentOnPath: hostWith()}
	if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode", InstallAgents: []string{"opencode", "claude"}, Writer: &summary}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	dockerfile := readScaffoldedDockerfile(t, dir)
	for _, want := range []string{
		"# sandman installed-agents: opencode, claude\n",
		"RUN npm install -g @opencode/cli@" + DefaultBuiltInAgentVersion("opencode") + "\n",
		"RUN npm install -g @anthropic-ai/claude-code@" + DefaultBuiltInAgentVersion("claude") + "\n",
	} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("Dockerfile missing %q, got:\n%s", want, dockerfile)
		}
	}
	if strings.Contains(dockerfile, "default-agent") {
		t.Errorf("the default-agent header is no longer written:\n%s", dockerfile)
	}
	cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.DefaultAgent != "opencode" || cfg.DefaultReviewAgent != "opencode" {
		t.Fatalf("--agent keeps meaning the default agent: agent/review_agent = %q/%q", cfg.DefaultAgent, cfg.DefaultReviewAgent)
	}
	for _, want := range []string{"@opencode/cli@", "@anthropic-ai/claude-code@"} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("init summary %q does not list %s", summary.String(), want)
		}
	}
	if err := ValidateDockerfileMetadata(dir, "generic", []string{"opencode", "claude"}); err != nil {
		t.Fatalf("the scaffold must satisfy preflight for both agents: %v", err)
	}
}

func TestScaffold_InstallAgentsKeepsTheOrderGiven(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostAgentOnPath: hostWith()}
	if err := s.Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode", InstallAgents: []string{"claude", "opencode", "claude", "opencode-v2"}}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, "# sandman installed-agents: claude, opencode\n") {
		t.Fatalf("header must list each agent once in the order given, got:\n%s", got)
	}
}

func TestScaffold_WithoutInstallAgentsInstallsTheConfiguredAndHostAgents(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		host []string
		want string
	}{
		{name: "new project", opts: Options{}, want: "# sandman installed-agents: opencode\n"},
		{name: "new project with a claude host", opts: Options{}, host: []string{"claude"}, want: "# sandman installed-agents: opencode, claude\n"},
		{name: "claude default with an opencode host", opts: Options{Agent: "claude"}, host: []string{"opencode", "claude"}, want: "# sandman installed-agents: claude, opencode\n"},
		{name: "unrelated binaries are ignored", opts: Options{}, host: []string{"bash", "git"}, want: "# sandman installed-agents: opencode\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.opts.BuildTools = "generic"
			if err := (&Scaffolder{HostAgentOnPath: hostWith(tc.host...)}).Scaffold(dir, tc.opts, &fakePrompter{confirm: true}); err != nil {
				t.Fatalf("scaffold: %v", err)
			}
			if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, tc.want) {
				t.Fatalf("Dockerfile missing %q, got:\n%s", tc.want, got)
			}
		})
	}
}

func TestScaffold_ReInitNeverRemovesAnInstalledAgent(t *testing.T) {
	dir := t.TempDir()
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", InstallAgents: []string{"opencode", "claude"}}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("first scaffold: %v", err)
	}
	// A plain re-init, even on a host with no agent CLI, keeps both agents.
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("plain re-init: %v", err)
	}
	if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, "# sandman installed-agents: opencode, claude\n") {
		t.Fatalf("re-init dropped an agent:\n%s", got)
	}
	// Switching the default agent never drops one either, and an explicit set
	// is the only way to remove an agent.
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", Agent: "claude"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("re-init --agent claude: %v", err)
	}
	if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, "# sandman installed-agents: opencode, claude\n") {
		t.Fatalf("switching the default agent dropped an agent:\n%s", got)
	}
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", Agent: "claude", InstallAgents: []string{"claude"}}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("re-init with an explicit set: %v", err)
	}
	if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, "# sandman installed-agents: claude\n") || strings.Contains(got, "@opencode/cli") {
		t.Fatalf("an explicit set replaces the installed agents:\n%s", got)
	}
}

func TestScaffold_ReInitAddsHostDetectedAndConfiguredAgents(t *testing.T) {
	dir := t.TempDir()
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("first scaffold: %v", err)
	}
	if err := (&Scaffolder{HostAgentOnPath: hostWith("claude")}).Scaffold(dir, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("re-init on a claude host: %v", err)
	}
	if got := readScaffoldedDockerfile(t, dir); !strings.Contains(got, "# sandman installed-agents: opencode, claude\n") {
		t.Fatalf("the host-detected agent is added:\n%s", got)
	}

	// A configured review agent outside the header is added too.
	other := t.TempDir()
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(other, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("first scaffold: %v", err)
	}
	configPath := filepath.Join(other, ".sandman", "config.yaml")
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetValue("review_agent", "claude"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetValue("review_model", "sonnet"); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(other, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("re-init with a claude review agent: %v", err)
	}
	if got := readScaffoldedDockerfile(t, other); !strings.Contains(got, "# sandman installed-agents: opencode, claude\n") {
		t.Fatalf("the configured review agent is added:\n%s", got)
	}
}

func TestScaffold_ExplicitInstallAgentsMustContainTheAgentAndTheReviewAgent(t *testing.T) {
	t.Run("default agent missing", func(t *testing.T) {
		dir := t.TempDir()
		err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode", InstallAgents: []string{"claude"}}, &fakePrompter{confirm: true})
		if err == nil || !strings.Contains(err.Error(), `agent "opencode"`) || !strings.Contains(err.Error(), "--install-agents") {
			t.Fatalf("error = %v, want the missing agent and --install-agents named", err)
		}
		requireNothingScaffolded(t, dir)
	})
	t.Run("review agent missing", func(t *testing.T) {
		dir := t.TempDir()
		if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", InstallAgents: []string{"opencode", "claude"}}, &fakePrompter{confirm: true}); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(dir, ".sandman", "config.yaml")
		cfg, err := config.Load(configPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = cfg.SetValue("review_agent", "claude")
		_ = cfg.SetValue("review_model", "sonnet")
		if err := config.Save(configPath, cfg); err != nil {
			t.Fatal(err)
		}
		before := readScaffoldedDockerfile(t, dir)
		err = (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", InstallAgents: []string{"opencode"}}, &fakePrompter{confirm: true})
		if err == nil || !strings.Contains(err.Error(), `review_agent "claude"`) || !strings.Contains(err.Error(), "--install-agents opencode,claude") {
			t.Fatalf("error = %v, want review_agent claude named with the corrected set", err)
		}
		if after := readScaffoldedDockerfile(t, dir); after != before {
			t.Fatalf("a refused init rewrote the Dockerfile:\n%s", after)
		}
	})
	t.Run("an unknown agent", func(t *testing.T) {
		dir := t.TempDir()
		err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", InstallAgents: []string{"opencode", "pi"}}, &fakePrompter{confirm: true})
		if err == nil || !strings.Contains(err.Error(), `unknown agent "pi"`) || !strings.Contains(err.Error(), "claude, opencode") {
			t.Fatalf("error = %v, want the unknown agent and the supported list", err)
		}
		requireNothingScaffolded(t, dir)
	})
}

func TestScaffold_InitModelsAreCheckedAgainstTheInstalledAgents(t *testing.T) {
	dir := t.TempDir()
	err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode", Model: "claude-agent/claude-haiku-4-5-20251001", InstallAgents: []string{"opencode"}}, &fakePrompter{confirm: true})
	if err == nil || !strings.Contains(err.Error(), "needs the claude agent") || !strings.Contains(err.Error(), "--install-agents opencode,claude") {
		t.Fatalf("error = %v, want the claude agent required", err)
	}
	requireNothingScaffolded(t, dir)

	dir = t.TempDir()
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic", Agent: "opencode", Model: "claude-agent/claude-haiku-4-5-20251001", InstallAgents: []string{"opencode", "claude"}}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("both installed: %v", err)
	}
}

func TestScaffold_IgnoresADefaultAgentHeaderWhenReadingTheExistingImage(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := "# sandman build-tools: generic\n# sandman default-agent: claude\n# sandman installed-agents: opencode\nFROM debian:bookworm-slim\n"
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (&Scaffolder{HostAgentOnPath: hostWith()}).Scaffold(dir, Options{BuildTools: "generic"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	got := readScaffoldedDockerfile(t, dir)
	if !strings.Contains(got, "# sandman installed-agents: opencode\n") || strings.Contains(got, "default-agent") {
		t.Fatalf("a stale default-agent header must neither steer init nor survive it:\n%s", got)
	}
}
