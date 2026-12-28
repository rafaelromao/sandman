package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// liveManifestProvider is a provider entry of release_scenarios.json.
type liveManifestProvider struct {
	CLI           string   `json:"cli"`
	Requires      []string `json:"requires"`
	LocalLiveHint string   `json:"local_live_model"`
}

func readLiveManifest(t *testing.T) (map[string]liveManifestProvider, []string) {
	t.Helper()
	raw := []byte(readRepositoryFile(t, "release_scenarios.json"))
	var manifest struct {
		Providers map[string]liveManifestProvider `json:"providers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	// Manifest order of the providers, which is the order the script runs them.
	var ordered struct {
		Providers json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(raw, &ordered); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(ordered.Providers)))
	if _, err := decoder.Token(); err != nil {
		t.Fatal(err)
	}
	var names []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, key.(string))
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return manifest.Providers, names
}

// liveScriptHarness runs scripts/local_live_provider.sh against fake host
// tools: version-printing opencode and claude, a podman stub, and a go that
// records each live scenario it is asked to run (with the provider and model
// the script selected) and reports it passed unless told to fail it.
type liveScriptHarness struct {
	t       *testing.T
	bin     string
	log     string
	pins    map[string]liveManifestProvider
	failing string
	// isolated limits PATH to the harness's own tools.
	isolated bool
}

func newLiveScriptHarness(t *testing.T) *liveScriptHarness {
	t.Helper()
	pins, _ := readLiveManifest(t)
	bin := t.TempDir()
	h := &liveScriptHarness{t: t, bin: bin, log: filepath.Join(bin, "go.log"), pins: pins}
	h.write("podman", "#!/bin/sh\n")
	h.write("opencode", "#!/bin/sh\necho 'opencode v"+pins["opencode"].CLI+"'\n")
	h.write("claude", "#!/bin/sh\necho '"+pins["claude"].CLI+" (Claude Code)'\n")
	h.write("go", `#!/bin/sh
run=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-run" ]; then run=$2; fi
  shift
done
name=${run#^}
name=${name%$}
printf '%s provider=%s opencode_model=%s claude_model=%s claude_agent_model=%s\n' "$name" "$SANDMAN_LOCAL_LIVE_PROVIDER" "${SANDMAN_TEST_MODEL_OPENCODE:-}" "${SANDMAN_TEST_MODEL_CLAUDE:-}" "${SANDMAN_TEST_MODEL_OPENCODE_CLAUDE_AGENT:-}" >> "$FAKE_GO_LOG"
if [ "$name" = "$FAKE_GO_FAIL" ]; then
  printf '{"Action":"fail","Test":"%s"}\n' "$name"
else
  printf '{"Action":"pass","Test":"%s"}\n' "$name"
fi
`)
	return h
}

// isolatePath makes the script see only the harness's fake tools plus the
// system tools it needs, so a CLI installed on the host cannot satisfy it.
func (h *liveScriptHarness) isolatePath() {
	h.t.Helper()
	for _, tool := range []string{"python3", "tr"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			h.t.Skipf("%s unavailable: %v", tool, err)
		}
		if err := os.Symlink(path, filepath.Join(h.bin, tool)); err != nil {
			h.t.Fatal(err)
		}
	}
	h.isolated = true
}

func (h *liveScriptHarness) write(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.bin, name), []byte(content), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// run executes the script from the repository root and returns its combined
// output and exit code.
func (h *liveScriptHarness) run(env []string, args ...string) (string, int) {
	h.t.Helper()
	cmd := exec.Command("bash", append([]string{"scripts/local_live_provider.sh"}, args...)...)
	cmd.Dir = ".."
	path := h.bin + string(os.PathListSeparator) + os.Getenv("PATH")
	if h.isolated {
		path = h.bin
	}
	cmd.Env = append([]string{
		"PATH=" + path,
		"HOME=" + h.t.TempDir(),
		"FAKE_GO_LOG=" + h.log,
		"FAKE_GO_FAIL=" + h.failing,
	}, env...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		h.t.Fatalf("run script: %v", err)
	}
	return string(out), exit.ExitCode()
}

func (h *liveScriptHarness) scenarios() []string {
	h.t.Helper()
	data, err := os.ReadFile(h.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestMakeTestLocalE2EDelegatesToTheLiveProviderScript(t *testing.T) {
	makefile := readRepositoryFile(t, "../Makefile")
	if !strings.Contains(makefile, "\ntest-local-e2e:\n\tbash scripts/local_live_provider.sh $(PROVIDER)\n") {
		t.Fatal("make test-local-e2e must delegate to scripts/local_live_provider.sh with PROVIDER")
	}
	phony := regexp.MustCompile(`(?m)^\.PHONY:.*\btest-local-e2e\b`)
	if !phony.MatchString(makefile) {
		t.Fatal("test-local-e2e must be a phony target")
	}
	entries, err := os.ReadDir("../.github/workflows")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		source := withLocalActions(t, readRepositoryFile(t, "../.github/workflows/"+entry.Name()))
		for _, forbidden := range []string{"test-local-e2e", "local_live_provider.sh"} {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s must not run local-only live validation: %s", entry.Name(), forbidden)
			}
		}
	}
}

func TestLocalLiveProviderScriptRefusesToRunInCI(t *testing.T) {
	for _, env := range []string{"CI=true", "GITHUB_ACTIONS=true"} {
		t.Run(env, func(t *testing.T) {
			h := newLiveScriptHarness(t)
			out, code := h.run([]string{env})
			if code != 2 || !strings.Contains(out, "local-only") {
				t.Fatalf("exit %d, output %q; want exit 2 refusing local-only validation", code, out)
			}
			if got := h.scenarios(); len(got) != 0 {
				t.Fatalf("a refused run reached go test: %v", got)
			}
		})
	}
}

func TestLocalLiveProviderScriptRunsEveryLiveScenarioInTurn(t *testing.T) {
	providers, order := readLiveManifest(t)
	h := newLiveScriptHarness(t)

	out, code := h.run(nil)
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	want := []string{}
	for _, name := range order {
		if providers[name].LocalLiveHint != "" {
			want = append(want, name)
		}
	}
	if strings.Join(want, ",") != "opencode,claude,opencode-claude-agent" {
		t.Fatalf("manifest live providers = %v, want opencode, claude, opencode-claude-agent", want)
	}
	got := h.scenarios()
	if len(got) != len(want) {
		t.Fatalf("ran %d scenarios %v, want one per live provider %v", len(got), got, want)
	}
	scenario := map[string]string{
		"opencode":              "TestPresetMatrixHarness_GenericRunExecutesRealTask",
		"claude":                "TestPresetMatrixHarness_RealClaudeAgentReuseSession",
		"opencode-claude-agent": "TestPresetMatrixHarness_RealOpenCodeClaudeAgent",
	}
	for i, name := range want {
		if !strings.HasPrefix(got[i], scenario[name]+" provider="+name+" ") {
			t.Fatalf("scenario %d = %q, want %s selected as provider %s", i, got[i], scenario[name], name)
		}
	}
	if !strings.Contains(got[2], "claude_agent_model="+providers["opencode-claude-agent"].LocalLiveHint) ||
		!strings.Contains(got[2], "claude_agent_model=claude-agent/") {
		t.Fatalf("the claude-agent scenario must default to the manifest's model: %q", got[2])
	}
}

func TestLocalLiveProviderScriptNarrowsToTheProviderOfPROVIDER(t *testing.T) {
	h := newLiveScriptHarness(t)

	out, code := h.run([]string{"SANDMAN_TEST_MODEL_OPENCODE_CLAUDE_AGENT=claude-agent/override"}, "opencode-claude-agent")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	got := h.scenarios()
	if len(got) != 1 || !strings.HasPrefix(got[0], "TestPresetMatrixHarness_RealOpenCodeClaudeAgent provider=opencode-claude-agent ") {
		t.Fatalf("scenarios = %v, want only the claude-agent scenario", got)
	}
	if !strings.Contains(got[0], "claude_agent_model=claude-agent/override") {
		t.Fatalf("scenario = %q, want the operator's model override kept", got[0])
	}
}

func TestLocalLiveProviderScriptRefusesAnUnknownProvider(t *testing.T) {
	h := newLiveScriptHarness(t)
	out, code := h.run(nil, "no-such-provider")
	if code != 2 || !strings.Contains(out, "Unknown live provider") {
		t.Fatalf("exit %d, output %q; want exit 2 for an unknown provider", code, out)
	}
	if got := h.scenarios(); len(got) != 0 {
		t.Fatalf("an unknown provider reached go test: %v", got)
	}
}

// Every CLI a scenario requires is checked against its own manifest pin before
// any scenario spends quota.
func TestLocalLiveProviderScriptVerifiesEveryRequiredCLIBeforeRunning(t *testing.T) {
	providers, _ := readLiveManifest(t)
	if got := providers["opencode-claude-agent"].Requires; strings.Join(got, ",") != "opencode,claude" {
		t.Fatalf("the claude-agent provider requires %v, want opencode and claude", got)
	}
	for _, tc := range []struct {
		name, cli, script, want string
	}{
		{"wrong opencode pin", "opencode", "#!/bin/sh\necho 'opencode v0.0.1'\n", "Expected opencode " + providers["opencode"].CLI},
		{"wrong claude pin", "claude", "#!/bin/sh\necho '0.0.1 (Claude Code)'\n", "Expected claude " + providers["claude"].CLI},
		{"missing claude", "claude", "", "Missing claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveScriptHarness(t)
			if tc.script == "" {
				// A host install of the CLI must not hide the missing one.
				h.isolatePath()
				if err := os.Remove(filepath.Join(h.bin, tc.cli)); err != nil {
					t.Fatal(err)
				}
			} else {
				h.write(tc.cli, tc.script)
			}
			out, code := h.run(nil, "opencode-claude-agent")
			if code != 2 || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, output %q; want exit 2 with %q", code, out, tc.want)
			}
			if got := h.scenarios(); len(got) != 0 {
				t.Fatalf("a failed preflight reached go test: %v", got)
			}
		})
	}
}

func TestLocalLiveProviderScriptReportsAFailedScenarioAndKeepsGoing(t *testing.T) {
	h := newLiveScriptHarness(t)
	h.failing = "TestPresetMatrixHarness_RealClaudeAgentReuseSession"

	out, code := h.run(nil)
	if code != 1 || !strings.Contains(out, "failed: claude") {
		t.Fatalf("exit %d, output %q; want exit 1 naming claude", code, out)
	}
	if got := h.scenarios(); len(got) != 3 {
		t.Fatalf("scenarios = %v, want every scenario to run in turn despite the failure", got)
	}
}

func TestLiveManifestProvidersAreLocalOnly(t *testing.T) {
	providers, _ := readLiveManifest(t)
	var manifest struct{ Scenarios []struct{ Test, Tier string } }
	if err := json.Unmarshal([]byte(readRepositoryFile(t, "release_scenarios.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	tiers := map[string]string{}
	for _, scenario := range manifest.Scenarios {
		tiers[scenario.Test] = scenario.Tier
	}
	for _, test := range []string{"TestPresetMatrixHarness_RealClaudeAgentReuseSession", "TestPresetMatrixHarness_RealOpenCodeClaudeAgent"} {
		if tiers[test] != "local-live" {
			t.Errorf("%s must belong only to local validation, tier %q", test, tiers[test])
		}
	}
	for name, provider := range providers {
		for _, required := range provider.Requires {
			if providers[required].CLI == "" {
				t.Errorf("provider %s requires %s, which has no pinned CLI", name, required)
			}
		}
	}
}
