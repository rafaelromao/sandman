//go:build e2e

// e2e harness for the scaffold preset matrix (issue #2057).
//
// This file extends the existing `//go:build e2e` test surface in
// `internal/cmd` (where the rest of the e2e tests live) so the rest of
// the preset matrix (#2059+) has a single scaffolding helper to reuse.
// The harness:
//
//   - probes the available container runtime (podman or docker) and
//     skips with a clear message when neither is available;
//   - runs `sandman init --build-tools <preset>` through the public CLI
//     entry point so the test exercises the same seam as the user;
//   - supports both the CLI-options path and the edited-Dockerfile path
//     for adding extra tools to a scaffold;
//   - for the CLI-options path: runs `sandman run` in container mode
//     driving the REAL opencode agent (installed by the scaffolded image,
//     using the host's opencode auth snapshotted into the container)
//     against one faked GitHub issue, with a canonical language-agnostic
//     task body that is identical for every preset; asserts the run
//     advanced the agent branch (the agent committed real work,
//     observable in the branch tree) and wrote the expected
//     run.started/run.finished events.
//
// The real-agent tests are gated by `SANDMAN_RUN_AGENT_E2E=1`; without it
// they skip at runtime so no live opencode provider is needed to run the
// suite with `go test -tags e2e`. (Per Go's build-constraint system,
// per-function `//go:build` lines are absorbed into the file-level OR list,
// so a compile-time `//go:build agent` gate is not applied to individual
// functions; the runtime skip is the effective gate.) The edited-Dockerfile
// path is pinned by a build-only test that runs `podman build` and exits
// without driving an agent, satisfying the "still builds" contract without
// burning an agent invocation.
//
// Only `gh` is faked (host + in-container shims); no real GitHub repo,
// issue, or PR is ever created. The `generic` preset is the canonical
// carrier for both tool-add paths (CLI-options and edited-Dockerfile) per
// the parent issue (#2056); the language-specific children (#2059+)
// reuse the same harness helpers.
package cmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// TestPresetMatrixHarness_SkipsWhenNoContainerRuntime pins the
// runtime-probe slice of the harness: the test self-skips with a
// clear message when no container runtime is available, matching the
// existing `containerRuntimeAvailable` helper in portal_e2e_test.go.
//
// The probe path is exercised directly so the test stays hermetic and
// does not depend on the rest of the harness being wired up yet.
func TestPresetMatrixHarness_SkipsWhenNoContainerRuntime(t *testing.T) {
	if containerRuntimeAvailable(t) {
		t.Skip("container runtime is available; the no-runtime skip path is not reachable here")
	}
}

// TestPresetMatrixHarness_GenericScaffolds pins the scaffold-only
// slice of the harness: running `sandman init --build-tools generic`
// through the real binary produces `.sandman/{config.yaml,Dockerfile}`
// in the test repo. This proves the harness path works end to end
// without needing a `sandman run` step, so the rest of the matrix can
// layer on the same seam.
func TestPresetMatrixHarness_GenericScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	// `sandman init` follows the host's mise version when it can read one. Pin
	// the host to the catalog version for this subprocess so the assertion
	// below does not depend on the machine running the test. The stub lives
	// outside the repository: a pre-existing `.sandman/` would make init ask
	// before overwriting.
	hostBin := t.TempDir()
	hostMise := "#!/bin/sh\nprintf '%s\\n' '" + strings.TrimPrefix(scaffold.DefaultMISEVersion, "v") + " linux-x64'\n"
	if err := os.WriteFile(filepath.Join(hostBin, "mise"), []byte(hostMise), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", hostBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "generic")
	if err != nil {
		t.Fatalf("sandman init --build-tools generic failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	// The generic preset must surface the live MISE version in the
	// scaffolded Dockerfile header so the harness can read it back
	// without duplicating a literal.
	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	want := "# sandman mise-version: " + scaffold.DefaultMISEVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_GenericRunExecutesRealTask pins the end-to-end
// `generic` CLI-options path: scaffold → `podman build` → `sandman run 1`
// driving the REAL opencode agent (installed by the scaffolded image, host
// opencode auth snapshotted in) against the canonical language-agnostic
// task. The agent branch advances beyond baseline (it committed real work)
// and the events log has exactly one run.started and one run.finished. Only
// `gh` is faked; no real GitHub repo, issue, or PR is created.
//
// This is the canonical carrier for the CLI-options tool-add path
// (issue #2056 user story 12). The edited-Dockerfile variant is pinned by
// TestPresetMatrixHarness_GenericBuildsWithEditedDockerfile.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_GenericRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffold(t, "generic", "", "")
	baseline := runE2ERun(t, binPath, repoDir, "generic")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_GenericBuildsWithEditedDockerfile pins the
// `generic` edited-Dockerfile path: scaffold → append a known `RUN`
// line to `.sandman/Dockerfile` → `podman build` (must still succeed).
// The build-only test verifies the edited-Dockerfile contract without
// burning an agent invocation. The CLI-options agent run is pinned by
// TestPresetMatrixHarness_GenericRunExecutesRealTask (behind
// `//go:build agent` and SANDMAN_RUN_AGENT_E2E=1).
func TestPresetMatrixHarness_GenericBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffold(t, "generic", "", "RUN touch /etc/sandman-preset-matrix-edited")
	runE2EBuild(t, binPath, repoDir, "generic")
}

// TestPresetMatrixHarness_GoScaffolds pins the scaffold-only slice
// of the Go preset: running `sandman init --build-tools go` through
// the real binary with `--tool-version latest` produces
// `.sandman/{config.yaml,Dockerfile}` with the go-version header
// set to the bundled catalog's latest. This proves the Go preset
// scaffold path works end to end and that the version is resolved
// from the catalog rather than hardcoded.
func TestPresetMatrixHarness_GoScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "go", "--tool-version", "latest")
	if err != nil {
		t.Fatalf("sandman init --build-tools go failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	want := "# sandman go-version: " + scaffold.BundledGoVersionLatest()
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (version must be resolved from catalog, not hardcoded):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_GoRunExecutesRealTask pins the end-to-end
// `go` CLI-options path: scaffold with the Go preset container → `podman build` →
// `sandman run 1` driving the REAL opencode agent against the canonical
// task. The agent branch advances beyond baseline and the events log has
// exactly one run.started and one run.finished. Only `gh` is faked.
//
// This mirrors TestPresetMatrixHarness_GenericRunExecutesRealTask but for
// the Go preset instead of generic.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_GoRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldGo(t, "go", "")
	baseline := runE2ERun(t, binPath, repoDir, "go")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_GoBuildsWithEditedDockerfile pins the
// `go` edited-Dockerfile path: scaffold with the Go preset container →
// append a `RUN` line to `.sandman/Dockerfile` → `podman build` (still
// succeeds). The build-only test verifies the edited-Dockerfile contract
// without burning an agent invocation.
func TestPresetMatrixHarness_GoBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldGo(t, "go", "RUN touch /etc/sandman-preset-matrix-edited")
	runE2EBuild(t, binPath, repoDir, "go")
}

// runE2EScaffoldGo scaffolds a repo for the Go preset without leaving a
// module file in the runtime repo. The scaffold uses `--tool-version latest`
// to pin the Go toolchain in the image while the agent sees the smallest Go
// project surface when it runs.
func runE2EScaffoldGo(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)

	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "latest")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// TestPresetMatrixHarness_NodeScaffolds pins the scaffold-only
// slice of the node harness: running `sandman init --build-tools
// node --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned node version from the catalog.
func TestPresetMatrixHarness_NodeScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "node", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools node --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.DefaultNodeLTSVersion()
	if wantVersion == "" {
		t.Fatalf("DefaultNodeLTSVersion() returned empty; catalog may have drifted")
	}
	want := "# sandman node-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_NodeRunExecutesRealTask pins the
// end-to-end `node` CLI-options path: scaffold with node+lts → podman
// build → sandman run 1 driving the REAL opencode agent against the
// canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only
// `gh` is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_NodeRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldNode(t, "node", "")
	baseline := runE2ERun(t, binPath, repoDir, "node")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_NodeBuildsWithEditedDockerfile pins the
// `node` edited-Dockerfile path: scaffold with node+lts, append a RUN
// line to the Dockerfile → podman build (still succeeds). The build-only
// test verifies the edited-Dockerfile contract without burning an agent
// invocation.
func TestPresetMatrixHarness_NodeBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldNode(t, "node", "RUN touch /etc/sandman-preset-matrix-node-edited")
	runE2EBuild(t, binPath, repoDir, "node")
}

// runE2EScaffoldNode scaffolds a repo for the node preset with
// --tool-version lts. It follows the same pattern as runE2EScaffold
// but adds the tool-version flag so the scaffolder resolves the node
// version through the catalog rather than prompting.
func runE2EScaffoldNode(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)
	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "lts")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// presetMatrixBranch is the agent branch sandman creates for issue #1
// (title "Fix failing test" from the faked gh shim). The slug is stable
// and matches the opencode_subagent_e2e_test.go convention, so the
// post-run assertions can read the agent's committed work from the
// branch tip (the orchestrator removes the worktree after the run).
const presetMatrixBranch = "1-fix-failing-test"

// requirePresetMatrixE2E gates the real-opencode preset-matrix run tests.
// They need a container runtime and, for live runs, a working opencode CLI. Its
// credentials are imported into an isolated test-owned data directory, and
// they never run in CI (CI does not build the e2e tag and has no provider
// auth). Each precondition skips cleanly so the suite degrades gracefully on
// a machine that cannot run the real agent.
func requirePresetMatrixE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "" && !testenv.FullRegression() {
		t.Skip("skip preset-matrix e2e in CI")
	}
	containerRuntimeAvailable(t)
	if !localLiveProvider("opencode") {
		return
	}
	if _, err := exec.LookPath("opencode"); err != nil {
		t.Skipf("skip preset-matrix e2e: opencode unavailable on PATH: %v", err)
	}
}

// requireSandmanAgentE2E selects the container execution cases independently
// of scaffold-only coverage. The default model endpoint is local.
func requireSandmanAgentE2E(t *testing.T) {
	t.Helper()
	requirePresetMatrixE2E(t)
	if os.Getenv("SANDMAN_RUN_AGENT_E2E") != "1" {
		t.Skip("skip preset-matrix e2e agent smoke: SANDMAN_RUN_AGENT_E2E=1 not set")
	}
}

func TestPresetMatrixHarness_RealAgentOverride(t *testing.T) {
	requireSandmanAgentE2E(t)
	runSmokeProviderTwice(t, smokeProviderCases[0], "--override")
}

func TestPresetMatrixHarness_RealAgentContinue(t *testing.T) {
	requireSandmanAgentE2E(t)
	runSmokeProviderTwice(t, smokeProviderCases[0], "--continue")
}

func TestPresetMatrixHarness_ScriptedOpenCodeReuseSession(t *testing.T) {
	requireSandmanAgentE2E(t)
	if localLiveProvider("opencode") {
		t.Skip("scripted-only session test")
	}
	runSmokeProviderTwice(t, smokeProviderCases[0], "--continue", "--reuse-session")
}

// requireClaudeAgentE2E admits only explicit local live validation. The
// shared smoke preparation checks the CLI and operator authentication.
func requireClaudeAgentE2E(t *testing.T) smokeProviderCase {
	t.Helper()
	if !localLiveProvider("claude") {
		t.Skip("set SANDMAN_LOCAL_LIVE_PROVIDER=claude locally to run live validation")
	}
	containerRuntimeAvailable(t)
	for _, tc := range smokeProviderCases {
		if tc.name == "claude" {
			return tc
		}
	}
	t.Fatal("claude smoke provider case missing")
	return smokeProviderCase{}
}

// TestPresetMatrixHarness_RealClaudeAgentReuseSession runs the claude preset
// in a container, then continues the same row with --reuse-session, which
// resumes the exact session the first Run recorded (--resume <id>); the
// continued Run must record that same session.
func TestPresetMatrixHarness_RealClaudeAgentReuseSession(t *testing.T) {
	tc := requireClaudeAgentE2E(t)
	runSmokeProviderTwice(t, tc, "--continue", "--reuse-session")
}

// customizePresetMatrixOpencodeAgent selects the isolated v2 CLI, the
// in-container gh shim and the resolved test model. Scripted executions
// ignore operator model overrides.
func customizePresetMatrixOpencodeAgent(t *testing.T, repoDir, modelOverride string) {
	t.Helper()
	model := testenv.ResolveTestModel("opencode", config.DefaultModel)
	if modelOverride != "" {
		model = modelOverride
	}
	if !localLiveProvider("opencode") {
		model = scriptedOpenCodeModel
	}
	cfgPath := filepath.Join(repoDir, ".sandman", "config.yaml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatalf("resolve opencode agent: %v", err)
	}
	agent.Model = model
	// The scaffold sets a global default, which otherwise overrides the agent
	// model when sandman run launches the default preset.
	cfg.DefaultModel = model
	putContainerShimsOnPath(t, repoDir)
	pinOpenCodeToModel(&agent, model)
	if cfg.AgentProviders == nil {
		cfg.AgentProviders = map[string]config.Agent{}
	}
	cfg.AgentProviders["opencode"] = agent
	if cfg.Agents == nil {
		cfg.Agents = map[string]config.Agent{}
	}
	cfg.Agents["opencode"] = agent
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
}

// This contract uses the same saved config and model resolution as runE2ERun,
// without needing a container or a live provider.
func TestPresetMatrixHarness_ScriptedModelSurvivesScaffoldDefaults(t *testing.T) {
	t.Setenv("SANDMAN_LOCAL_LIVE_PROVIDER", "")
	t.Setenv("SANDMAN_TEST_MODEL_OPENCODE", config.DefaultModel)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	if out, err := initPRFlowBuildFixture(t, repoDir, "opencode"); err != nil {
		t.Fatalf("scaffold fixture: %v\n%s", err, out)
	}
	customizePresetMatrixOpencodeAgent(t, repoDir, "")
	cfg, err := config.Load(filepath.Join(repoDir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := cfg.ResolveAgentProvider("opencode")
	if err != nil {
		t.Fatal(err)
	}
	if got := resolveModel("", cfg, agent); got != scriptedOpenCodeModel {
		t.Fatalf("effective model = %q, want %q", got, scriptedOpenCodeModel)
	}
	if got := agent.Env[testenv.OpenCodeConfigEnv]; got != testenv.OpenCodeSingleModelConfig(scriptedOpenCodeModel) {
		t.Fatalf("secondary model config = %q, want fixture-only model", got)
	}
}

// writePresetMatrixTaskTemplate writes the canonical language-agnostic task
// the REAL opencode agent executes for EVERY preset to a dedicated template
// file and returns its absolute path. runE2ERun passes it via `sandman run
// --template`, which the prompt engine reads directly (prompt/engine.go) and
// which makes MaterializePromptFile a no-op — so the lean task template is
// used verbatim regardless of the scaffolded .sandman/prompt.md (which the
// orchestrator would otherwise re-materialize with the heavy default
// workflow). The task body is identical across presets; the faked gh issue
// only supplies the title/number the prompt engine substitutes. The prompt
// requires shell-tool execution and verification of a commit on the current
// branch (so the harness can assert the branch advanced), rather than a final
// response containing an unexecuted commit command. It forbids pushing or
// opening a PR.
func writePresetMatrixTaskTemplate(t *testing.T, repoDir string) string {
	t.Helper()
	templatePath := filepath.Join(repoDir, ".sandman", "preset-matrix-task.md")
	prompt := `# Task

This repository's main language has a source file that currently contains the wrong value (0). Change it so it uses 42 instead.

Then create a file named answer.txt at the root of the repository whose entire contents are exactly 42 (just those two digits, no newline, no other text).

Complete the work using your tools before sending your final response:

1. Record the current commit with the shell tool: git rev-parse HEAD.
2. Edit the source file and create answer.txt as described above.
3. Stage the changes and use the shell tool to create one commit with the message Set answer to 42.
4. Use the shell tool to verify that git rev-parse HEAD differs from the starting commit, git status --porcelain is empty, and git show HEAD:answer.txt contains exactly the two bytes 42. If a check fails, finish the work and repeat the checks.

The task is complete only after exactly one new commit exists on the current branch and these checks pass. Writing a git command in your final response does not execute it. Your final response should report the verified commit hash.

Do not push, do not run gh, and do not open a pull request.
`
	if err := os.WriteFile(templatePath, []byte(prompt), 0644); err != nil {
		t.Fatalf("write task template: %v", err)
	}
	abs, err := filepath.Abs(templatePath)
	if err != nil {
		t.Fatalf("resolve task template path: %v", err)
	}
	return abs
}

func presetMatrixFirstExchange(sourcePath string) scriptedOpenCodeTurn {
	// Validate the task the CLI actually saw, not just the filename. Keep these
	// expectations independent of the template so changing the task cannot
	// silently preserve passing evidence from fixed tool replies.
	return scriptedOpenCodeTurn{"user", []string{
		"source file that currently contains the wrong value (0). Change it so it uses 42 instead.",
		"create a file named answer.txt at the root of the repository whose entire contents are exactly 42 (just those two digits, no newline, no other text).",
		"Stage the changes and use the shell tool to create one commit with the message Set answer to 42.",
		"exactly one new commit exists on the current branch",
		"Do not push, do not run gh, and do not open a pull request.",
	}, scriptedOpenCodeBash(`git rev-parse HEAD && grep 0 -- ` + shellQuote(sourcePath) + ` && printf '\nVERIFIED_SEED\n'`)}
}

func TestPresetMatrixRejectsContradictoryTask(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".sandman"), 0o700); err != nil {
		t.Fatal(err)
	}
	original := writePresetMatrixTaskTemplate(t, dir)
	data, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to, reason string }{
		{"source", "Change it so it uses 42 instead.", "Leave the source unchanged.", "source file that currently contains"},
		{"answer", "whose entire contents are exactly 42", "whose entire contents are exactly 99", "create a file named answer.txt"},
		{"commit", "Stage the changes and use the shell tool to create one commit with the message Set answer to 42.", "Do not commit.", "Stage the changes and use the shell tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contradictory := strings.Replace(string(data), tc.from, tc.to, 1)
			if contradictory == string(data) || !strings.Contains(contradictory, "answer.txt") {
				t.Fatal("negative control must change the task while retaining answer.txt")
			}
			assertScriptedOpenCodeRejectsPrompt(t, presetMatrixFirstExchange("answer.sh"), contradictory, tc.reason)
		})
	}
}

// seedPresetMatrixProject writes a single source file in the preset's language
// that prints 0, giving the real opencode agent a concrete, language-specific
// starting point for the canonical task. The seed is never compiled by the
// scaffolded image build (the Dockerfile only installs the toolchain), so a
// root-level source file that a given language's build would not pick up is
// fine — opencode edits it as part of the task, which is what proves the
// preset's container + toolchain + opencode path works end to end.
func seedPresetMatrixProject(t *testing.T, repoDir, preset string) {
	t.Helper()
	path, body := presetMatrixSeed(t, preset)
	if err := os.WriteFile(filepath.Join(repoDir, path), []byte(body), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func presetMatrixSeed(t *testing.T, preset string) (string, string) {
	t.Helper()
	var path, body string
	switch preset {
	case "generic":
		path, body = "answer.sh", "#!/bin/sh\necho 0\n"
	case "go":
		path, body = "answer.go", "package answer\n\nconst Answer = 0\n"
	case "node":
		path, body = "answer.js", "console.log(0)\n"
	case "dotnet":
		path, body = "answer.cs", "using System;\n\nclass Answer\n{\n\tstatic void Main()\n\t{\n\t\tConsole.WriteLine(0);\n\t}\n}\n"
	case "python":
		path, body = "answer.py", "print(0)\n"
	case "elixir":
		path, body = "answer.exs", "IO.puts(0)\n"
	case "rust":
		path, body = "answer.rs", "fn main() { println!(\"0\"); }\n"
	case "ruby":
		path, body = "answer.rb", "puts 0\n"
	case "java":
		path, body = "Answer.java", "public class Answer {\n\tpublic static void main(String[] args) {\n\t\tSystem.out.println(0);\n\t}\n}\n"
	default:
		t.Fatalf("unknown preset %q for seedPresetMatrixProject", preset)
	}
	return path, body
}

// appendDockerfileRun appends a single RUN line to the scaffolded
// Dockerfile. The text is appended verbatim with a leading newline so
// it always lands on its own line.
func appendDockerfileRun(t *testing.T, repoDir, runLine string) {
	t.Helper()
	dockerfilePath := filepath.Join(repoDir, ".sandman", "Dockerfile")
	body, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	appendLine := "\n" + strings.TrimSpace(runLine) + "\n"
	if err := os.WriteFile(dockerfilePath, append(body, []byte(appendLine)...), 0644); err != nil {
		t.Fatalf("append RUN to Dockerfile: %v", err)
	}
}

// assertRunStartedAndFinished reads <repo>/.sandman/events.jsonl and
// asserts it contains exactly one `run.started` and one `run.finished`
// for the given issue. No internal payload assertions: only
// externally observable events, per the issue AC.
func assertRunStartedAndFinished(t *testing.T, repoDir string, issue int) {
	t.Helper()
	logPath := filepath.Join(repoDir, ".sandman", "events.jsonl")
	logger := &events.JSONLLogger{Path: logPath}
	written, err := logger.Read()
	if err != nil {
		t.Fatalf("read events log %s: %v", logPath, err)
	}
	var started, finished int
	for _, e := range written {
		if e.Issue != issue {
			continue
		}
		switch e.Type {
		case "run.started":
			started++
		case "run.finished":
			finished++
		}
	}
	if started != 1 {
		t.Fatalf("expected exactly 1 run.started event for issue %d, got %d (events=%s)", issue, started, summarizeEvents(written, issue))
	}
	if finished != 1 {
		t.Fatalf("expected exactly 1 run.finished event for issue %d, got %d (events=%s)", issue, finished, summarizeEvents(written, issue))
	}
}

// summarizeEvents returns a short, human-readable summary of the
// events the test saw for the given issue. Used in failure messages
// so the operator can see what was emitted without dumping the full
// event log.
func summarizeEvents(all []events.Event, issue int) string {
	type minimal struct {
		Type      string `json:"type"`
		Timestamp string `json:"ts"`
		RunID     string `json:"run_id"`
	}
	var kept []minimal
	for _, e := range all {
		if e.Issue != issue {
			continue
		}
		kept = append(kept, minimal{Type: e.Type, Timestamp: e.Timestamp.Format(time.RFC3339Nano), RunID: e.RunID})
	}
	data, _ := json.Marshal(kept)
	return string(data)
}

// prFlowDepsForPresetMatrix returns the Dependencies wired the way
// prflow_e2e_test.go wires its prflow e2e surface: the real
// `github.CLIClient` (no new fake), the real `events.JSONLLogger`,
// and the real `prompt.Engine`. The fake GitHub surface comes from the
// `gh` shim that `runE2ERun` installs on PATH (host) and into
// `.sandman/bin` (container) before driving `sandman` through the public
// CLI binary, so the orchestrator's `FetchIssue` path goes through the
// shim and the harness never has to pre-seed a fake GitHub client. The
// real opencode agent is driven by the canonical task body in
// `.sandman/prompt.md`, which the production prompt engine renders, so
// the prompt engine still exercises the real seam.
func prFlowDepsForPresetMatrix(t *testing.T, repoDir string) Dependencies {
	t.Helper()
	pinPresetMatrixHost(t)
	return prFlowDeps(repoDir)
}

// Scripted builds pin the probe; live diagnostics must retain the actual CLI
// for the credential export and import performed after scaffolding.
func pinPresetMatrixHost(t *testing.T) {
	t.Helper()
	if localLiveProvider("opencode") {
		return
	}
	installInitHostVersion(t, "opencode v"+scaffold.DefaultBuiltInAgentVersion("opencode"))
}

func TestPresetMatrixLiveHostKeepsCredentialCLI(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("SANDMAN_LOCAL_LIVE_PROVIDER", "opencode")
	installFakeOpenCodeCredentialCLI(t, `[]`)
	before, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal(err)
	}
	pinPresetMatrixHost(t)
	after, err := exec.LookPath("opencode")
	if err != nil || before != after {
		t.Fatalf("live OpenCode CLI changed: before=%q after=%q err=%v", before, after, err)
	}
}

// runPresetMatrixInit runs `sandman init` and reports its own error instead of
// letting a later step trip over the missing config it would have written.
func runPresetMatrixInit(t *testing.T, repoDir string, args ...string) {
	t.Helper()
	out, err := runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), args...)
	if err != nil {
		t.Fatalf("sandman init failed: %v\noutput:\n%s", err, out)
	}
}

// runSandmanBinaryWithEnv is runSandmanBinary plus a per-call env
// override (PATH, GH_TOKEN, GITHUB_TOKEN). It is the same shape as
// runSandmanBinary in prflow_e2e_test.go but exposes the env so the
// harness can prepend its gh shim without mutating the process env
// for the whole test binary. Allow fifteen minutes for slow live-provider
// responses, bounded by the remaining suite deadline with time for cleanup.
// A five-minute cap cut off progressing .NET and Python agents in CI.
func runSandmanBinaryWithEnv(t *testing.T, binPath, workDir, ghBinDir string, args []string) (string, error) {
	t.Helper()
	ctx, cancel := presetMatrixRunContext(t)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, args...)
	// Give Sandman its normal cancellation path so it can stop the owned
	// agent/container and close its snapshot before TempDir cleanup runs.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"PATH="+ghBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_TOKEN=fake",
		"GITHUB_TOKEN=fake",
	)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), context.DeadlineExceeded
	}
	return string(out), err
}

func presetMatrixRunContext(t interface{ Deadline() (time.Time, bool) }) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(15 * time.Minute)
	if suiteDeadline, ok := t.Deadline(); ok {
		if cleanupDeadline := suiteDeadline.Add(-30 * time.Second); cleanupDeadline.Before(deadline) {
			deadline = cleanupDeadline
		}
	}
	return context.WithDeadline(context.Background(), deadline)
}

// runE2EScaffold sets up a fresh e2e repo for the preset matrix:
// it inits the integration repo, runs `sandman init --build-tools
// <preset> --tool-version <toolVersion>`, forces `sandbox: podman`,
// and sets the review daemon guard the way prflow_e2e_test.go does
// it. The returned dir is the repo root on disk. The CLI-options
// path passes an empty dockerfileAppend; the edited-Dockerfile path
// passes a single `RUN ...` line to append after scaffolding. The
// toolVersion param is passed as --tool-version when non-empty.
func runE2EScaffold(t *testing.T, preset, toolVersion, dockerfileAppend string, extraInitArgs ...string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)
	initArgs := []string{"init", "--agent", "opencode", "--build-tools", preset}
	if toolVersion != "" {
		initArgs = append(initArgs, "--tool-version", toolVersion)
	}
	initArgs = append(initArgs, extraInitArgs...)
	runPresetMatrixInit(t, repoDir, initArgs...)
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// runE2ERun drives the image's real OpenCode binary against issue #1.
// GitHub and the model endpoint are fixtures unless an operator explicitly
// selects the local live provider. The canonical task is rendered so it is
// identical for every preset. The image is built explicitly first so a broken
// Dockerfile fails fast before the orchestrator is invoked. The returned
// baseline is the repo HEAD before the run; callers assert the agent advanced
// its branch beyond it.
func runE2ERun(t *testing.T, binPath, repoDir, preset string) string {
	t.Helper()
	return runE2ERunWith(t, binPath, repoDir, preset, e2eRunOptions{})
}

// e2eRunOptions varies runE2ERun for a scenario that is not the plain preset
// run: the model of the run, the pooled image's tag (an image installing other
// agents is not the preset's pooled image) and extra preparation of the
// test-owned HOME.
type e2eRunOptions struct {
	// model, when set, is the model of the agent and of `sandman run --model`.
	model string
	// imageTag, when set, replaces the preset's pooled image tag.
	imageTag string
	// prepareHome runs once the test-owned HOME exists.
	prepareHome func(t *testing.T, realHome, home string)
}

func runE2ERunWith(t *testing.T, binPath, repoDir, preset string, opts e2eRunOptions) string {
	t.Helper()
	requirePresetMatrixE2E(t)
	realHome := preparePresetMatrixHome(t, localLiveProvider("opencode"))
	if opts.prepareHome != nil {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		opts.prepareHome(t, realHome, home)
	}
	seedPresetMatrixProject(t, repoDir, preset)
	if !localLiveProvider("opencode") {
		path, _ := presetMatrixSeed(t, preset)
		quoted := shellQuote(path)
		prepareContainerModel(t, []scriptedOpenCodeTurn{
			presetMatrixFirstExchange(path),
			{"tool", "VERIFIED_SEED", scriptedOpenCodeBash("sed -i 's/0/42/g' " + quoted +
				` && printf 42 > answer.txt && git add -- ` + quoted + ` answer.txt && git commit -m "Set answer to 42"` +
				` && test -z "$(git status --porcelain)" && test "$(git show HEAD:answer.txt)" = 42 && git rev-parse HEAD && printf '\nVERIFIED_COMMIT\n'`)},
			{"tool", "VERIFIED_COMMIT", "Verified the answer commit."},
		})
	}
	seedCommit := exec.Command("git", "-C", repoDir, "add", ".")
	if out, err := seedCommit.CombinedOutput(); err != nil {
		t.Fatalf("stage preset seed: %v\n%s", err, out)
	}
	seedCommit = exec.Command("git", "-C", repoDir, "commit", "-m", "Seed preset matrix task")
	if out, err := seedCommit.CombinedOutput(); err != nil {
		t.Fatalf("commit preset seed: %v\n%s", err, out)
	}
	// Managed runs cut their worktree from origin/main, not local main.
	runGit(t, repoDir, "push", "origin", "main")
	customizePresetMatrixOpencodeAgent(t, repoDir, opts.model)
	taskTemplate := writePresetMatrixTaskTemplate(t, repoDir)

	ghShimDir := t.TempDir()
	writeFakeGHShim(t, ghShimDir)
	writeFakeGHShimForContainer(t, filepath.Join(repoDir, ".sandman", "bin"))
	prependPath(t, ghShimDir)

	// Podman stores its image layers under the user's container store, but its
	// build temp (blob extraction) follows TMPDIR — which defaults to /tmp, a
	// small tmpfs on most dev machines. Big toolchain images (rust, java,
	// dotnet) overflow it with "disk quota exceeded". Relocate TMPDIR onto a
	// larger filesystem for this test so both the harness build and the
	// orchestrator's build (sandman run inherits the env) have room.
	// Use the original home: a nested test HOME makes conmon's terminal socket
	// path exceed Unix sun_path even though its agent credentials are isolated.
	largeTemp := filepath.Join(realHome, ".cache", "sandman-e2e-podman")
	if os.MkdirAll(largeTemp, 0755) == nil {
		t.Setenv("TMPDIR", largeTemp)
	}

	imageTag := "sandman-preset-matrix-v2-" + strings.ToLower(preset)
	if opts.imageTag != "" {
		imageTag = opts.imageTag
	}
	// Each preset image carries a full language toolchain (rust/java/dotnet
	// images are multiple GB), and the matrix builds one per preset.
	// The full preset-matrix run tests should build at most one image per
	// preset (issue #2115). Use a preset-level tag so the CLI-options and
	// edited-Dockerfile variants for the same preset pool the same image.
	// Check if the preset image already exists before building.
	imageExists := func(tag string) bool {
		inspect := exec.Command("podman", "image", "inspect", tag)
		inspect.Stdout = nil
		inspect.Run()
		return inspect.ProcessState.ExitCode() == 0
	}
	existedBefore := imageExists(imageTag)
	if existedBefore {
		t.Logf("pooled image %q already exists; skipping build", imageTag)
	} else {
		t.Logf("building pooled image %q", imageTag)
	}
	_ = exec.Command("podman", "image", "prune", "-f").Run()
	if !existedBefore {
		t.Cleanup(func() {
			_ = exec.Command("podman", "rmi", "-f", imageTag).Run()
			_ = exec.Command("podman", "image", "prune", "-f").Run()
		})
		buildCmd := exec.Command("podman", sandbox.ImageBuildArgs(imageTag, filepath.Join(repoDir, ".sandman", "Dockerfile"), repoDir)...)
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build image %q: %v\n%s", imageTag, err, out)
		}
	}

	baselineOut, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD before run: %v", err)
	}
	baseline := strings.TrimSpace(string(baselineOut))

	runArgs := []string{"run", "--sandbox", "podman", "--agent", "opencode", "--template", taskTemplate}
	if opts.model != "" {
		runArgs = append(runArgs, "--model", opts.model)
	}
	runArgs = append(runArgs, "1")
	out, err := runSandmanBinaryWithEnv(t, binPath, repoDir, ghShimDir, runArgs)
	t.Logf("sandman run returned err=%v\noutput:\n%s", err, out)
	if err != nil {
		t.Fatalf("sandman run failed: %v\noutput:\n%s", err, out)
	}
	if !localLiveProvider("opencode") && !strings.Contains(out, "SANDMAN_SCRIPTED_EXCHANGES_VERIFIED") {
		t.Fatalf("scripted OpenCode exchange not verified:\n%s", out)
	}
	return baseline
}

// Live tests import credentials without the operator's plugins or session
// history. Podman retains its real storage location.
func preparePresetMatrixAgentHome(t *testing.T) string {
	return preparePresetMatrixHome(t, true)
}

func preparePresetMatrixHome(t *testing.T, live bool) string {
	t.Helper()
	realHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if live {
		copyOpenCodeV2Credentials(t, realHome, home)
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(realHome, ".local", "share")
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", dataHome)
	return realHome
}

func TestPresetMatrixAgentHomeIsolatesStateAndPreservesContainerStorage(t *testing.T) {
	for _, dataHome := range []string{"", "/shared/container-storage"} {
		t.Run(dataHome, func(t *testing.T) {
			realHome := t.TempDir()
			installFakeOpenCodeCredentialCLI(t, `[]`)
			t.Setenv("HOME", realHome)
			t.Setenv("XDG_DATA_HOME", dataHome)
			t.Setenv("TEST_SOURCE_HOME", realHome)
			// The destination is allocated by preparePresetMatrixHome; use a
			// fake CLI that captures it without requiring a preselected path.
			t.Setenv("TEST_DEST_HOME", "")
			preparePresetMatrixAgentHome(t)
			home, err := os.UserHomeDir()
			if err != nil || home == realHome || os.Getenv("XDG_CONFIG_HOME") != filepath.Join(home, ".config") {
				t.Fatalf("agent still uses host configuration: home=%s err=%v", home, err)
			}
			wantData := dataHome
			if wantData == "" {
				wantData = filepath.Join(realHome, ".local", "share")
			}
			if os.Getenv("XDG_DATA_HOME") != wantData {
				t.Fatal("test redirected Podman's real container store into its temporary HOME")
			}
			if _, err := os.Stat(filepath.Join(home, "imported-credentials.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// runE2EBuild scaffolds a repo, optionally appends a RUN line to the
// Dockerfile, and runs `podman build`. It returns the image tag on success.
// It is used by build-only tests (the edited-Dockerfile pin) that need to
// verify the image still builds without burning an agent invocation.
// The caller is responsible for ensuring the repo has been scaffolded
// before calling this helper.
func runE2EBuild(t *testing.T, binPath, repoDir, preset string) string {
	t.Helper()
	containerRuntimeAvailable(t)

	imageTag := "sandman-preset-matrix-" + strings.ToLower(t.Name())

	if home, err := os.UserHomeDir(); err == nil {
		largeTemp := filepath.Join(home, ".cache", "sandman-e2e-podman")
		if os.MkdirAll(largeTemp, 0755) == nil {
			t.Setenv("TMPDIR", largeTemp)
		}
	}

	_ = exec.Command("podman", "image", "prune", "-f").Run()
	t.Cleanup(func() {
		_ = exec.Command("podman", "rmi", "-f", imageTag).Run()
		_ = exec.Command("podman", "image", "prune", "-f").Run()
	})

	buildCmd := exec.Command("podman", sandbox.ImageBuildArgs(imageTag, filepath.Join(repoDir, ".sandman", "Dockerfile"), repoDir)...)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build image %q: %v\n%s", imageTag, err, out)
	}
	return imageTag
}

// assertPresetMatrixAgentWorked asserts the real opencode run did real work:
// the agent branch advanced beyond the pre-run baseline (the agent committed),
// and the canonical answer.txt artifact (content "42") is present in that
// branch's tree. The orchestrator removes the worktree after the run, so the
// assertions read from the branch tip rather than the worktree directory.
// Together with assertRunStartedAndFinished this proves the full
// init->build->run path worked end to end for the preset under test.
func assertPresetMatrixAgentWorked(t *testing.T, repoDir, baseline string) {
	t.Helper()
	branchOut, err := exec.Command("git", "-C", repoDir, "rev-parse", presetMatrixBranch).Output()
	if err != nil {
		t.Fatalf("rev-parse agent branch %s: %v (did the run create it?)", presetMatrixBranch, err)
	}
	branchHash := strings.TrimSpace(string(branchOut))
	if branchHash == "" || branchHash == baseline {
		t.Fatalf("expected agent branch %s to advance beyond baseline %s; got %q (the agent did not commit)", presetMatrixBranch, baseline, branchHash)
	}
	parent, err := exec.Command("git", "-C", repoDir, "rev-parse", presetMatrixBranch+"^").Output()
	if err != nil || strings.TrimSpace(string(parent)) != baseline {
		t.Fatalf("want exactly one new commit over %s; parent=%q, error=%v", baseline, parent, err)
	}
	artifact, err := exec.Command("git", "-C", repoDir, "show", presetMatrixBranch+":answer.txt").Output()
	if err != nil {
		t.Fatalf("read answer.txt from branch %s: %v (did the agent create and commit it?)", presetMatrixBranch, err)
	}
	if string(artifact) != "42" {
		t.Fatalf("agent branch %s answer.txt = %q, want exactly %q", presetMatrixBranch, artifact, "42")
	}
}

// TestPresetMatrixHarness_DotnetScaffolds pins the scaffold-only
// slice of the dotnet harness: running `sandman init --build-tools
// dotnet --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned dotnet version from the catalog.
func TestPresetMatrixHarness_DotnetScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "dotnet", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools dotnet --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.BundledDotnetVersion("lts")
	if wantVersion == "" {
		t.Fatalf("BundledDotnetVersion(\"lts\") returned empty; catalog may have drifted")
	}
	want := "# sandman dotnet-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_DotnetRunExecutesRealTask pins the
// end-to-end `dotnet` CLI-options path: scaffold with dotnet+lts →
// podman build → sandman run 1 driving the REAL opencode agent against
// the canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_DotnetRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffold(t, "dotnet", "lts", "")
	baseline := runE2ERun(t, binPath, repoDir, "dotnet")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_DotnetBuildsWithEditedDockerfile pins the
// `dotnet` edited-Dockerfile path: scaffold with dotnet+lts, append a
// RUN line to the Dockerfile → podman build (still succeeds). The
// build-only test verifies the edited-Dockerfile contract without
// burning an agent invocation.
func TestPresetMatrixHarness_DotnetBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffold(t, "dotnet", "lts", "RUN touch /etc/sandman-preset-matrix-edited")
	runE2EBuild(t, binPath, repoDir, "dotnet")
}

// runE2EScaffoldElixir scaffolds a repo for the elixir preset with
// --tool-version lts. It follows the same pattern as runE2EScaffoldNode
// but writes a mix.exs fixture before scaffolding so the elixir
// preset has a version hint to resolve from.
func runE2EScaffoldElixir(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)

	mixExs := `defmodule Demo.MixProject do
  use Mix.Project
  def project do
    [app: :demo, version: "0.1.0", elixir: "~> 1.18"]
  end
end
`
	if err := os.WriteFile(filepath.Join(repoDir, "mix.exs"), []byte(mixExs), 0644); err != nil {
		t.Fatalf("write mix.exs: %v", err)
	}

	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "lts")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// TestPresetMatrixHarness_ElixirScaffolds pins the scaffold-only
// slice of the elixir harness: running `sandman init --build-tools
// elixir --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned elixir version from the catalog.
func TestPresetMatrixHarness_ElixirScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	mixExs := `defmodule Demo.MixProject do
  use Mix.Project
  def project do
    [app: :demo, version: "0.1.0", elixir: "~> 1.18"]
  end
end
`
	if err := os.WriteFile(filepath.Join(repoDir, "mix.exs"), []byte(mixExs), 0644); err != nil {
		t.Fatalf("write mix.exs: %v", err)
	}

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "elixir", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools elixir --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.BundledElixirVersion("lts")
	if wantVersion == "" {
		t.Fatalf("BundledElixirVersion(\"lts\") returned empty; catalog may have drifted")
	}
	want := "# sandman elixir-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_ElixirRunExecutesRealTask pins the
// end-to-end `elixir` CLI-options path: scaffold with elixir+lts →
// podman build → sandman run 1 driving the REAL opencode agent against
// the canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_ElixirRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldElixir(t, "elixir", "")
	baseline := runE2ERun(t, binPath, repoDir, "elixir")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_ElixirBuildsWithEditedDockerfile pins the
// `elixir` edited-Dockerfile path: scaffold with elixir+lts, append a
// RUN line to the Dockerfile → podman build (still succeeds). The
// build-only test verifies the edited-Dockerfile contract without
// burning an agent invocation.
func TestPresetMatrixHarness_ElixirBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldElixir(t, "elixir", "RUN touch /etc/sandman-preset-matrix-elixir-edited")
	runE2EBuild(t, binPath, repoDir, "elixir")
}

// TestPresetMatrixHarness_RustScaffolds pins the scaffold-only
// slice of the rust harness: running `sandman init --build-tools
// rust --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned rust version from the catalog.
func TestPresetMatrixHarness_RustScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0644); err != nil {
		t.Fatalf("write Cargo.toml: %v", err)
	}

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "rust", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools rust --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.BundledRustVersion("lts")
	if wantVersion == "" {
		t.Fatalf("BundledRustVersion(\"lts\") returned empty; catalog may have drifted")
	}
	want := "# sandman rust-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_RustRunExecutesRealTask pins the
// end-to-end `rust` CLI-options path: scaffold with rust+lts →
// podman build → sandman run 1 driving the REAL opencode agent against
// the canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_RustRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldRust(t, "rust", "")
	baseline := runE2ERun(t, binPath, repoDir, "rust")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_RustBuildsWithEditedDockerfile pins the
// `rust` edited-Dockerfile path: scaffold with rust+lts, append a RUN
// line to the Dockerfile → podman build (still succeeds). The build-only
// test verifies the edited-Dockerfile contract without burning an agent
// invocation.
func TestPresetMatrixHarness_RustBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldRust(t, "rust", "RUN touch /etc/sandman-preset-matrix-rust-edited")
	runE2EBuild(t, binPath, repoDir, "rust")
}

// runE2EScaffoldRust scaffolds a repo for the rust preset with
// --tool-version lts. It follows the same pattern as runE2EScaffoldNode
// but writes a Cargo.toml fixture before init so the scaffolder
// detects the repo as a Rust project and activates the rust preset.
func runE2EScaffoldRust(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0644); err != nil {
		t.Fatalf("write Cargo.toml: %v", err)
	}
	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "lts")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// TestPresetMatrixHarness_JavaScaffolds pins the scaffold-only
// slice of the java harness: running `sandman init --build-tools
// java --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned java version from the catalog.
func TestPresetMatrixHarness_JavaScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	if err := os.WriteFile(filepath.Join(repoDir, "pom.xml"), []byte("<project></project>\n"), 0644); err != nil {
		t.Fatalf("write pom.xml: %v", err)
	}

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "java", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools java --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.BundledJavaVersion("lts")
	if wantVersion == "" {
		t.Fatalf("BundledJavaVersion(\"lts\") returned empty; catalog may have drifted")
	}
	want := "# sandman java-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_JavaRunExecutesRealTask pins the
// end-to-end `java` CLI-options path: scaffold with pom.xml+lts →
// podman build → sandman run 1 driving the REAL opencode agent against
// the canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_JavaRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldJava(t, "java", "")
	baseline := runE2ERun(t, binPath, repoDir, "java")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_JavaBuildsWithEditedDockerfile pins the
// `java` edited-Dockerfile path: scaffold with pom.xml+lts, append a
// RUN line to the Dockerfile → podman build (still succeeds). The
// build-only test verifies the edited-Dockerfile contract without burning
// an agent invocation.
func TestPresetMatrixHarness_JavaBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldJava(t, "java", "RUN touch /etc/sandman-preset-matrix-java-edited")
	runE2EBuild(t, binPath, repoDir, "java")
}

// runE2EScaffoldJava scaffolds a repo for the java preset with
// --tool-version lts. It follows the same pattern as runE2EScaffoldRust
// but writes a pom.xml fixture before init so the scaffolder
// detects the repo as a Java project and activates the java preset.
func runE2EScaffoldJava(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "pom.xml"), []byte("<project></project>\n"), 0644); err != nil {
		t.Fatalf("write pom.xml: %v", err)
	}
	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "lts")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// TestPresetMatrixHarness_RubyScaffolds pins the scaffold-only slice
// of the Ruby preset: running `sandman init --build-tools ruby` through
// the real binary with `--tool-version lts` produces
// `.sandman/{config.yaml,Dockerfile}` with the ruby-version header
// set to the bundled catalog's lts. This proves the Ruby preset
// scaffold path works end to end and that the version is resolved
// from the catalog rather than hardcoded.
func TestPresetMatrixHarness_RubyScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	os.WriteFile(filepath.Join(repoDir, "Gemfile"), []byte("source 'https://rubygems.org'\ngem 'rails'\n"), 0644)

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "ruby", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools ruby failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.BundledRubyVersion("lts")
	if wantVersion == "" {
		t.Fatalf("BundledRubyVersion(\"lts\") returned empty; catalog may have drifted")
	}
	want := "# sandman ruby-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_RubyRunExecutesRealTask pins the
// end-to-end `ruby` CLI-options path: scaffold with Gemfile → podman
// build → sandman run 1 driving the REAL opencode agent against the
// canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_RubyRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffoldRuby(t, "ruby", "")
	baseline := runE2ERun(t, binPath, repoDir, "ruby")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_RubyBuildsWithEditedDockerfile pins the
// `ruby` edited-Dockerfile path: scaffold with Gemfile, append a RUN
// line to the Dockerfile → podman build (still succeeds). The build-only
// test verifies the edited-Dockerfile contract without burning an agent
// invocation.
func TestPresetMatrixHarness_RubyBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffoldRuby(t, "ruby", "RUN touch /etc/sandman-preset-matrix-ruby-edited")
	runE2EBuild(t, binPath, repoDir, "ruby")
}

// runE2EScaffoldRuby scaffolds a repo for the ruby preset with
// --tool-version lts. It follows the same pattern as runE2EScaffoldNode
// but writes a Gemfile fixture before init so the scaffolder detects
// the repo as a Ruby project and activates the ruby preset.
func runE2EScaffoldRuby(t *testing.T, preset, dockerfileAppend string) (string, string) {
	t.Helper()
	containerRuntimeAvailable(t)
	binPath := buildSandmanBinary(t)
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepoWithRemote(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "Gemfile"), []byte("source 'https://rubygems.org'\ngem 'rails'\n"), 0644); err != nil {
		t.Fatalf("write Gemfile: %v", err)
	}
	runPresetMatrixInit(t, repoDir, "init", "--agent", "opencode", "--build-tools", preset, "--tool-version", "lts")
	forcePodmanSandbox(t, repoDir)
	runRootCommand(t, prFlowDepsForPresetMatrix(t, repoDir), "config", "set", "review_command", "/oc review")
	if dockerfileAppend != "" {
		appendDockerfileRun(t, repoDir, dockerfileAppend)
	}
	return binPath, repoDir
}

// TestPresetMatrixHarness_PythonScaffolds pins the scaffold-only
// slice of the python harness: running `sandman init --build-tools
// python --tool-version lts` through the real binary produces
// `.sandman/{config.yaml,Dockerfile}` in the test repo and the
// Dockerfile contains the pinned python version from the catalog,
// resolved via the ltsFromLatest hook (one minor back from latest).
func TestPresetMatrixHarness_PythonScaffolds(t *testing.T) {
	containerRuntimeAvailable(t)

	pinPresetMatrixHost(t)
	binPath := buildSandmanBinary(t)

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	initRunIntegrationRepo(t, repoDir)

	out, err := runSandmanBinary(t, binPath, repoDir, "init", "--agent", "opencode", "--build-tools", "python", "--tool-version", "lts")
	if err != nil {
		t.Fatalf("sandman init --build-tools python --tool-version lts failed: %v\noutput:\n%s", err, out)
	}
	for _, rel := range []string{".sandman/config.yaml", ".sandman/Dockerfile", ".sandman/prompt.md"} {
		if _, err := os.Stat(filepath.Join(repoDir, rel)); err != nil {
			t.Fatalf("expected scaffolded %s: %v", rel, err)
		}
	}

	dockerfile, err := os.ReadFile(filepath.Join(repoDir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	wantVersion := scaffold.DefaultPythonLTSVersion()
	if wantVersion == "" {
		t.Fatalf("DefaultPythonLTSVersion() returned empty; catalog may have drifted")
	}
	want := "# sandman python-version: " + wantVersion
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("scaffolded Dockerfile missing %q (the toolchain-version-from-catalog AC):\n%s", want, dockerfile)
	}
}

// TestPresetMatrixHarness_PythonRunExecutesRealTask pins the
// end-to-end `python` CLI-options path: scaffold with python+lts →
// podman build → sandman run 1 driving the REAL opencode agent against
// the canonical task. The agent branch advances beyond baseline and the
// events log has exactly one run.started and one run.finished. Only `gh`
// is faked.
//
// This test requires `-tags e2e,agent` to compile AND `SANDMAN_RUN_AGENT_E2E=1`
// to run; `go test -tags e2e` never runs it.

func TestPresetMatrixHarness_PythonRunExecutesRealTask(t *testing.T) {
	requireSandmanAgentE2E(t)
	binPath, repoDir := runE2EScaffold(t, "python", "lts", "")
	baseline := runE2ERun(t, binPath, repoDir, "python")
	assertRunStartedAndFinished(t, repoDir, 1)
	assertPresetMatrixAgentWorked(t, repoDir, baseline)
}

// TestPresetMatrixHarness_PythonBuildsWithEditedDockerfile pins the
// `python` edited-Dockerfile path: scaffold with python+lts, append a RUN
// line to the Dockerfile → podman build (still succeeds). The build-only
// test verifies the edited-Dockerfile contract without burning an agent
// invocation.
func TestPresetMatrixHarness_PythonBuildsWithEditedDockerfile(t *testing.T) {
	binPath, repoDir := runE2EScaffold(t, "python", "lts", "RUN touch /etc/sandman-preset-matrix-python-edited")
	runE2EBuild(t, binPath, repoDir, "python")
}

// putContainerShimsOnPath makes the shims the e2e scenarios mount at
// /workspace/.sandman/bin (a gh stand-in) win over the image's own tools. A
// config can no longer prefix the agent command with a PATH assignment, so the
// scaffolded Dockerfile sets the path instead.
func putContainerShimsOnPath(t *testing.T, repoDir string) {
	t.Helper()
	dockerfile := filepath.Join(repoDir, ".sandman", "Dockerfile")
	data, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	const line = "ENV PATH=/workspace/.sandman/bin:${PATH}"
	if strings.Contains(string(data), line) {
		return
	}
	if err := os.WriteFile(dockerfile, append(data, []byte("\n"+line+"\n")...), 0o644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
}
