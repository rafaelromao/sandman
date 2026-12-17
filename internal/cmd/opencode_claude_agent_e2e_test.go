//go:build e2e

package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/testenv"
)

// openCodeClaudeAgentDefaultModel is the cheap Claude model the scenario runs
// through OpenCode's claude-agent provider; it mirrors local_live_model of the
// opencode-claude-agent provider in scripts/release_scenarios.json, and the
// local script exports it as SANDMAN_TEST_MODEL_OPENCODE_CLAUDE_AGENT.
const openCodeClaudeAgentDefaultModel = "claude-agent/claude-haiku-4-5-20251001"

const openCodeClaudeAgentImageTag = "sandman-preset-matrix-v2-opencode-claude"

// requireOpenCodeClaudeAgentE2E admits only explicit local live validation of
// the claude-agent scenario. It needs both agent CLIs on the host, a container
// runtime, and Claude authentication: a token from `claude setup-token` in
// CLAUDE_CODE_OAUTH_TOKEN, or file-backed credentials.
func requireOpenCodeClaudeAgentE2E(t *testing.T) {
	t.Helper()
	if !localLiveProvider(openCodeClaudeAgentProvider) {
		t.Skip("set SANDMAN_LOCAL_LIVE_PROVIDER=" + openCodeClaudeAgentProvider + " locally to run live validation")
	}
	containerRuntimeAvailable(t)
	for _, cli := range []string{"opencode", "claude"} {
		if _, err := exec.LookPath(cli); err != nil {
			t.Skipf("skip %s: %s unavailable on PATH: %v", openCodeClaudeAgentProvider, cli, err)
		}
	}
	realHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" && !hasSmokeAuth(realHome, []string{"~/.claude/.credentials.json"}, nil) {
		t.Skip("skip " + openCodeClaudeAgentProvider + ": set CLAUDE_CODE_OAUTH_TOKEN or sign in with `claude /login`")
	}
}

// TestPresetMatrixHarness_RealOpenCodeClaudeAgent runs a claude-agent model
// through OpenCode in a container whose image installs both agents:
//
//   - `init --agent opencode --install-agents opencode,claude` scaffolds both
//     install lines and the installed-agents header, and no default-agent one;
//   - `run --model claude-agent/<haiku>` completes the canonical real task on
//     the OpenCode strategy, so session.json records the opencode provider;
//   - the Claude token reaches the container by name only: its value is in no
//     file under .sandman/ and on no podman command line.
//
// It can consume Claude quota and never runs in CI.
func TestPresetMatrixHarness_RealOpenCodeClaudeAgent(t *testing.T) {
	requireOpenCodeClaudeAgentE2E(t)
	model := testenv.ResolveTestModel("opencode_claude_agent", openCodeClaudeAgentDefaultModel)
	podmanArgv := recordPodmanCommandLines(t)

	binPath, repoDir := runE2EScaffold(t, "generic", "", "", "--install-agents", "opencode,claude")
	assertOpenCodeClaudeScaffold(t, repoDir)

	baseline := runE2ERunWith(t, binPath, repoDir, "generic", e2eRunOptions{
		model:       model,
		imageTag:    openCodeClaudeAgentImageTag,
		prepareHome: copyClaudeAuthToTestHome,
	})
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
	assertRecordedSessionProvider(t, repoDir, "opencode")
	assertClaudeTokenReachesContainersByNameOnly(t, repoDir, podmanArgv, os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
}

// assertOpenCodeClaudeScaffold checks what `init --install-agents` wrote: one
// install line per installed agent plus the header, and no default-agent header.
func assertOpenCodeClaudeScaffold(t *testing.T, repoDir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(data)
	for _, want := range []string{"# sandman installed-agents: opencode, claude", "@opencode/cli@", "@anthropic-ai/claude-code@"} {
		if !strings.Contains(dockerfile, want) {
			t.Fatalf("scaffolded Dockerfile lacks %q:\n%s", want, dockerfile)
		}
	}
	if strings.Contains(dockerfile, "# sandman default-agent:") {
		t.Fatalf("scaffolded Dockerfile still writes the default-agent header:\n%s", dockerfile)
	}
}

// copyClaudeAuthToTestHome gives the test-owned HOME the Claude config and
// credentials the container borrows. The token, when set, stays in the
// environment: the run passes it by name.
func copyClaudeAuthToTestHome(t *testing.T, realHome, home string) {
	t.Helper()
	copySmokeAuthLayout(t, realHome, home, []string{"~/.claude/.credentials.json", "~/.claude.json"})
}

// recordPodmanCommandLines puts a podman wrapper first on PATH that appends
// every invocation's arguments, one per line, to a log before running the
// real podman, and returns the log path.
func recordPodmanCommandLines(t *testing.T) string {
	t.Helper()
	realPodman, err := exec.LookPath("podman")
	if err != nil {
		t.Skipf("podman unavailable: %v", err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "podman-argv.log")
	script := "#!/bin/sh\n{ printf '%s\\n' '--- podman'; printf '%s\\n' \"$@\"; } >> " + shellQuote(log) + "\nexec " + shellQuote(realPodman) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatalf("write podman recorder: %v", err)
	}
	prependPath(t, dir)
	return log
}

// assertRecordedSessionProvider requires every Run's session.json to record
// provider: a claude-agent model runs on the OpenCode strategy, never on the
// Claude one.
func assertRecordedSessionProvider(t *testing.T, repoDir, provider string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(repoDir, ".sandman", "batches", "*", "runs", "*", "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("the run recorded no session.json")
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			Provider string `json:"provider"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if record.Provider != provider {
			t.Fatalf("%s records provider %q, want %q", path, record.Provider, provider)
		}
	}
}

// assertClaudeTokenReachesContainersByNameOnly checks the token's reach: the
// container receives CLAUDE_CODE_OAUTH_TOKEN as a bare `--env NAME` argument,
// and its value is in no podman command line or .sandman file. Without a token
// (file-backed credentials) there is no value to look for.
func assertClaudeTokenReachesContainersByNameOnly(t *testing.T, repoDir, podmanArgv, token string) {
	t.Helper()
	if strings.TrimSpace(token) == "" {
		t.Log("CLAUDE_CODE_OAUTH_TOKEN is not set: the scenario ran on file-backed credentials, so the by-name token checks do not apply")
		return
	}
	argv, err := os.ReadFile(podmanArgv)
	if err != nil {
		t.Fatalf("read the recorded podman command lines: %v", err)
	}
	if !strings.Contains(string(argv), "--env\nCLAUDE_CODE_OAUTH_TOKEN\n") {
		t.Fatal("the container did not receive CLAUDE_CODE_OAUTH_TOKEN by name (--env CLAUDE_CODE_OAUTH_TOKEN)")
	}
	if strings.Contains(string(argv), token) {
		t.Fatal("the Claude token value appears on a podman command line")
	}
	err = filepath.WalkDir(filepath.Join(repoDir, ".sandman"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if strings.Contains(string(data), token) {
			t.Errorf("%s contains the Claude token value", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk .sandman: %v", err)
	}
}
