//go:build smoke || e2e

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/events"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/testenv"
)

const smokePrompt = `# Smoke test

Issue #{{ISSUE_NUMBER}}: {{ISSUE_TITLE}}

{{ISSUE_BODY}}

Return exactly SMOKE_OK and do not modify files.
`

const (
	smokeGitName  = "Smoke User"
	smokeGitEmail = "smoke@example.com"
)

type smokeProviderCase struct {
	name         string
	hostCLI      string
	buildTools   string
	model        string
	issue        github.Issue
	requiredAuth []string
	authPaths    []string
	// authEnv names an environment variable that authenticates the agent
	// without file-backed credentials (for example a Claude Code OAuth token
	// on macOS, where login credentials live in the Keychain). When it is
	// set, requiredAuth is not consulted and the value reaches the agent
	// through its env config.
	authEnv    string
	wantBranch string
}

// smokeGitHub is the harness's fake GitHub. A merged PR is what lets a Run
// complete, but it also makes a continuation finish without launching its
// agent, so a continuation hides the PR until the continued agent has produced
// its result.
type smokeGitHub struct {
	*fakeGitHubClient
	pr     *github.PR
	merged atomic.Bool
}

func (g *smokeGitHub) FindPRByBranch(context.Context, string) (*github.PR, error) {
	if g.merged.Load() {
		return g.pr, nil
	}
	return nil, nil
}

type smokePrompter struct{}

func (smokePrompter) Confirm(string) (bool, error) {
	return false, nil
}

func (smokePrompter) Select(string, []string) (string, error) {
	return "", nil
}

var smokeProviderCases = []smokeProviderCase{
	{
		name:       "opencode",
		hostCLI:    "opencode",
		buildTools: "generic",
		model:      "opencode/big-pickle",
		issue: github.Issue{
			Number: 421,
			Title:  "Smoke opencode",
			Body:   "Reply with exactly SMOKE_OK.",
		},
		wantBranch: "421-smoke-opencode",
		// Retained for the legacy authentication snapshot compatibility test.
		authPaths: []string{"~/.local/share/opencode/auth.json"},
	},
	{
		name:       "claude",
		hostCLI:    "claude",
		buildTools: "generic",
		// The cheapest alias keeps smoke runs light on subscription quota;
		// override with SANDMAN_TEST_MODEL_CLAUDE.
		model: "haiku",
		issue: github.Issue{
			Number: 422,
			Title:  "Smoke claude",
			Body:   "Reply with exactly SMOKE_OK.",
		},
		wantBranch: "422-smoke-claude",
		requiredAuth: []string{
			"~/.claude/.credentials.json",
		},
		authPaths: []string{
			"~/.claude",
			"~/.claude.json",
		},
		authEnv: "CLAUDE_CODE_OAUTH_TOKEN",
	},
}

// applySmokeModelOverrides lets operators steer the smoke tests at a
// different model per agent via the SANDMAN_TEST_MODEL_<AGENT> env
// vars. When unset, the literal model in smokeProviderCases is used.
func applySmokeModelOverrides() {
	for i := range smokeProviderCases {
		tc := &smokeProviderCases[i]
		tc.model = testenv.ResolveTestModel(tc.name, tc.model)
	}
}

// Smoke covers both OpenCode generations in one process. The installed host
// CLI cannot serve as the version probe for both generated images.
func pinBuildOnlySmokeOpenCodeProbe(t *testing.T, agent string) {
	t.Helper()
	switch agent {
	case "opencode", "opencode-v2":
		installInitHostVersion(t, scaffold.DefaultBuiltInAgentVersion(agent))
	}
}

func smokeAgentPreset(provider string) string {
	if provider == "opencode" {
		return "opencode-v2"
	}
	return provider
}

func TestSmokeAgentPresetUsesOpenCodeV2(t *testing.T) {
	if got := smokeAgentPreset("opencode"); got != "opencode-v2" {
		t.Fatalf("OpenCode smoke preset = %q, want opencode-v2", got)
	}
	if got := smokeAgentPreset("claude"); got != "claude" {
		t.Fatalf("Claude smoke preset = %q, want claude", got)
	}
}

// prepareSmokeProvider builds the real-agent smoke harness. The CLI and the
// orchestrator normally get unconnected fakes, which suits a fresh or
// overridden Run. A continuation finds its predecessor through the event log
// the orchestrator writes, as in production, so a continuing harness shares one
// log between them; without it --continue silently promotes itself to
// --override and drops the previous Run and its agent session.
func prepareSmokeProvider(t *testing.T, tc smokeProviderCase, continuation, reuseSession bool) (runtime string, repoDir string, deps Dependencies, issue github.Issue, gh *smokeGitHub) {
	t.Helper()
	scripted := tc.name == "opencode" && !localLiveProvider("opencode")
	tc.name = smokeAgentPreset(tc.name)
	if scripted {
		tc.model = scriptedOpenCodeModel
		tc.requiredAuth, tc.authPaths = nil, nil
		prepareContainerModel(t, []scriptedOpenCodeTurn{
			{Role: "user", Contains: "Return exactly SMOKE_OK and do not modify files.", Reply: "SMOKE_OK"},
		})
	} else {
		ensureSmokeHostCLI(t, tc)
	}

	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	repoDir = t.TempDir()
	t.Chdir(repoDir)
	remoteDir := initRunIntegrationRepoWithRemote(t, repoDir)
	runGit(t, repoDir, "remote", "set-url", "origin", "git@github.com:rafaelromao/sandman.git")

	realHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("resolve home dir: %v", err)
	}
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".ssh"), 0755); err != nil {
		t.Fatalf("create ssh dir: %v", err)
	}
	authToken := ""
	if tc.authEnv != "" {
		authToken = os.Getenv(tc.authEnv)
	}
	if !scripted && tc.name == "opencode-v2" {
		copyOpenCodeV2Credentials(t, realHome, homeDir)
	} else if !scripted && authToken == "" && !hasSmokeAuth(realHome, tc.requiredAuth, tc.authPaths) {
		probePaths := tc.requiredAuth
		if len(probePaths) == 0 {
			probePaths = tc.authPaths
		}
		t.Skipf("missing file-backed auth for %s; expected one of %s under %s", tc.name, strings.Join(probePaths, ", "), realHome)
	}
	if !scripted && tc.name != "opencode-v2" && !copySmokeAuthLayout(t, realHome, homeDir, tc.authPaths) && authToken == "" {
		t.Skipf("missing file-backed auth for %s; expected one of %s under %s", tc.name, strings.Join(tc.authPaths, ", "), realHome)
	}
	ensureSmokeWritableDirs(t, homeDir, tc.name)
	if err := writeSmokeGitConfig(homeDir, remoteDir); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))

	// Keep podman's rootless container store rooted in the REAL data home
	// instead of the isolated temp HOME. With an isolated HOME, rootless
	// podman creates its storage under $HOME/.local/share/containers; the
	// container runs with a user-namespace-mapped root, so the overlay
	// layers end up owned by the mapped root UID. The unprivileged test
	// process then cannot remove them and t.TempDir() cleanup fails the
	// test even though the run itself succeeded (SMOKE_OK printed twice).
	// Redirecting XDG_DATA_HOME keeps the store out of the test tempdir
	// and reuses the runner's warm podman layer cache.
	realDataHome := os.Getenv("XDG_DATA_HOME")
	if realDataHome == "" {
		realDataHome = filepath.Join(realHome, ".local", "share")
	}
	t.Setenv("XDG_DATA_HOME", realDataHome)

	warmSmokeRuntime(t, runtime)

	if scripted {
		pinBuildOnlySmokeOpenCodeProbe(t, tc.name)
	}
	s := &scaffold.Scaffolder{}
	if err := s.Scaffold(repoDir, scaffold.Options{BuildTools: tc.buildTools, Agent: tc.name}, smokePrompter{}); err != nil {
		t.Fatalf("scaffold repo: %v", err)
	}
	if err := addSmokeDockerDeps(repoDir, tc.name, tc.buildTools); err != nil {
		t.Fatalf("update Dockerfile: %v", err)
	}
	depsCfg, err := customizeSmokeConfig(repoDir, tc.name, tc.model)
	if err != nil {
		t.Fatalf("update config: %v", err)
	}
	if scripted && reuseSession {
		agent := depsCfg.Agents[tc.name]
		agent.Command = config.BuiltInAgentPresets["opencode-v2"].Command
		depsCfg.Agents[tc.name], depsCfg.AgentProviders[tc.name] = agent, agent
	}
	if authToken != "" {
		agent := depsCfg.Agents[tc.name]
		if agent.Env == nil {
			agent.Env = map[string]string{}
		}
		agent.Env[tc.authEnv] = authToken
		depsCfg.Agents[tc.name] = agent
		depsCfg.AgentProviders[tc.name] = agent
	}
	imageTag := preflightSmokeImage(t, runtime, repoDir, tc.name, tc.buildTools)
	preflightSmokeContainer(t, runtime, imageTag, repoDir, homeDir, tc.name, tc.buildTools, tc.authPaths)
	preflightSmokeWorktree(t, repoDir, tc.wantBranch)

	issue = tc.issue
	branch := tc.wantBranch
	gh = &smokeGitHub{
		fakeGitHubClient: &fakeGitHubClient{issues: map[int]*github.Issue{issue.Number: &issue}},
		pr:               mergedPR(branch, issue.Number),
	}
	gh.merged.Store(true)
	store := &fakeStore{config: depsCfg}
	var cliLog events.EventLog = &recordingEventLog{}
	var orchestratorLog events.EventLog
	if continuation {
		shared := &recordingEventLog{}
		cliLog, orchestratorLog = shared, shared
	}
	deps = Dependencies{
		BatchRunner:  batch.NewOrchestrator(gh, &prompt.Engine{}, store, orchestratorLog),
		ConfigStore:  store,
		EventLog:     cliLog,
		GitHubClient: gh,
		Renderer:     &prompt.Engine{},
		IsTTY:        func() bool { return false },
	}
	return runtime, repoDir, deps, issue, gh
}

func assertSmokeProviderRun(t *testing.T, out string, tc smokeProviderCase, repoDir string, issue github.Issue) {
	t.Helper()
	if !strings.Contains(out, "Summary: 1 succeeded") {
		t.Fatalf("expected success summary, got:\n%s", out)
	}
	if !strings.Contains(out, tc.wantBranch) {
		t.Fatalf("expected branch %q in output, got:\n%s", tc.wantBranch, out)
	}

	logData, err := findFirstRunLog(t, repoDir)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logData), "SMOKE_OK") {
		t.Fatalf("expected log to include SMOKE_OK, got:\n%s", logData)
	}
	if tc.name == "opencode" && !localLiveProvider("opencode") &&
		!bytes.Contains(logData, []byte("SANDMAN_SCRIPTED_EXCHANGES_VERIFIED")) {
		t.Fatalf("scripted OpenCode exchange not verified:\n%s", logData)
	}

	worktreePath := filepath.Join(repoDir, ".sandman", "worktrees", tc.wantBranch)
	if _, err := os.Stat(worktreePath); err != nil {
		t.Fatalf("expected worktree to be preserved, got: %v", err)
	}
}

func runSmokeProvider(t *testing.T, tc smokeProviderCase) {
	t.Helper()
	runtime, repoDir, deps, issue, _ := prepareSmokeProvider(t, tc, false, false)
	out, err := executeSmokeRun(t, deps, runtime, issue.Number)
	if err != nil {
		worktreePath := filepath.Join(repoDir, ".sandman", "worktrees", tc.wantBranch)
		promptPath := filepath.Join(worktreePath, ".sandman", "task.md")
		if _, statErr := os.Stat(worktreePath); statErr == nil {
			if promptData, promptErr := os.ReadFile(promptPath); promptErr == nil {
				t.Fatalf("unexpected error: %v\noutput:\n%s\nworktree exists: %s\nprompt:\n%s", err, out, worktreePath, promptData)
			}
			t.Fatalf("unexpected error: %v\noutput:\n%s\nworktree exists: %s\nprompt read error: %v", err, out, worktreePath, statErr)
		}
		logData, readErr := findFirstRunLog(t, repoDir)
		if readErr == nil {
			t.Fatalf("unexpected error: %v\noutput:\n%s\nlog:\n%s", err, out, logData)
		} else {
			t.Fatalf("unexpected error: %v\noutput:\n%s\nlog read error: %v", err, out, readErr)
		}
	}

	assertSmokeProviderRun(t, out, tc, repoDir, issue)
}

func mergedPR(branch string, issueNumber int) *github.PR {
	return &github.PR{Number: issueNumber, State: "closed", Merged: true, HeadRefName: branch, BaseRefName: "main", Body: fmt.Sprintf("Fixes #%d", issueNumber)}
}

func runSmokeProviderTwice(t *testing.T, tc smokeProviderCase, secondArgs ...string) {
	t.Helper()
	continuing := slices.Contains(secondArgs, "--continue")
	runtime, repoDir, deps, issue, gh := prepareSmokeProvider(t, tc, continuing, slices.Contains(secondArgs, "--reuse-session"))
	out, err := executeSmokeRun(t, deps, runtime, issue.Number)
	if err != nil {
		t.Fatalf("first smoke run failed: %v\noutput:\n%s", err, out)
	}
	assertSmokeProviderRun(t, out, tc, repoDir, issue)
	first := recordedAgentSessions(t, repoDir)

	if continuing {
		withholdMergedPRUntilAgentAnswers(t, gh, repoDir, 2)
	}
	out, err = executeSmokeRun(t, deps, runtime, issue.Number, secondArgs...)
	if err != nil {
		t.Fatalf("second smoke run failed: %v\noutput:\n%s", err, out)
	}
	assertSmokeProviderRun(t, out, tc, repoDir, issue)
	if tc.name == "opencode" && !localLiveProvider("opencode") {
		logs, err := filepath.Glob(filepath.Join(repoDir, ".sandman", "batches", "*", "runs", "*", "run.log"))
		if err != nil {
			t.Fatal(err)
		}
		verified := 0
		for _, path := range logs {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			verified += bytes.Count(data, []byte("SANDMAN_SCRIPTED_EXCHANGES_VERIFIED"))
		}
		if verified != 2 {
			t.Fatalf("got %d verified scripted exchanges, want one per run", verified)
		}
	}
	if slices.Contains(secondArgs, "--reuse-session") {
		assertReusedAgentSession(t, first, recordedAgentSessions(t, repoDir))
	}
}

// withholdMergedPRUntilAgentAnswers reports the PR as unmerged, so --continue
// accepts the branch and launches its agent, then as merged once answers Run
// logs carry the smoke answer, so the continued Run can complete.
func withholdMergedPRUntilAgentAnswers(t *testing.T, gh *smokeGitHub, repoDir string, answers int) {
	t.Helper()
	gh.merged.Store(false)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		logs := filepath.Join(repoDir, ".sandman", "batches", "*", "runs", "*", "run.log")
		for {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			paths, _ := filepath.Glob(logs)
			answered := 0
			for _, path := range paths {
				if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte("SMOKE_OK")) {
					answered++
				}
			}
			if answered >= answers {
				gh.merged.Store(true)
				return
			}
		}
	}()
}

// assertReusedAgentSession checks that a reuse-session continuation kept the
// agent's conversation: the continued Run records the same session the first
// Run recorded, so the resumed agent retains what it learned before.
func assertReusedAgentSession(t *testing.T, first, all map[string]string) {
	t.Helper()
	if len(first) != 1 {
		t.Fatalf("first run recorded sessions %v, want exactly one", first)
	}
	var want string
	for _, id := range first {
		want = id
	}
	for dir, id := range all {
		if _, ok := first[dir]; ok {
			continue
		}
		if id != want {
			t.Fatalf("continued Run %s recorded session %q, want the reused session %q", dir, id, want)
		}
		return
	}
	t.Fatalf("continued Run recorded no session; sessions = %v", all)
}

func requireSmokeE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("SANDMAN_RUN_SMOKE_E2E") != "1" {
		t.Skip("skip smoke real-agent e2e: SANDMAN_RUN_SMOKE_E2E=1 not set")
	}
}

func TestSmoke_ScriptedOpenCode(t *testing.T) {
	requireSmokeE2E(t)
	if localLiveProvider("opencode") {
		t.Skip("scripted-only smoke test")
	}
	runSmokeProvider(t, smokeProviderCases[0])
}

func parseSmokeProviders(cases []smokeProviderCase) (map[string]bool, error) {
	return testenv.ResolveProviderAllowlist(smokeProviderNames(cases))
}

func runSmokeProviderCases(t *testing.T, cases []smokeProviderCase) {
	requireSmokeE2E(t)

	allowed, err := parseSmokeProviders(cases)
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) == 0 {
		t.Skip("set SANDMAN_TEST_PROVIDERS=opencode and run `go test -tags smoke ./internal/cmd -run Smoke`")
	}

	for _, tc := range cases {
		if tc.name == "claude" && !localLiveProvider("claude") {
			continue
		}
		tc := tc
		if !allowed[tc.name] {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			runSmokeProvider(t, tc)
		})
	}
}

func smokeProviderNames(cases []smokeProviderCase) []string {
	names := make([]string, len(cases))
	for i, tc := range cases {
		names[i] = tc.name
	}
	return names
}

func executeSmokeRun(t *testing.T, deps Dependencies, runtime string, issueNumber int, extraArgs ...string) (string, error) {
	t.Helper()

	var buf bytes.Buffer
	cmd := NewRootCmd(deps)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	args := []string{
		"run",
		"--sandbox", runtime,
		"--parallel", "1",
		"--prompt", smokePrompt,
	}
	args = append(args, extraArgs...)
	args = append(args, fmt.Sprintf("%d", issueNumber))
	cmd.SetArgs(args)

	ctx, cancel := smokeContext(t)
	defer cancel()
	cmd.SetContext(ctx)

	err := cmd.Execute()
	return buf.String(), err
}

func smokeContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()

	if deadline, ok := t.Deadline(); ok {
		timeout := time.Until(deadline) - 30*time.Second
		if timeout > 0 {
			return context.WithTimeout(context.Background(), timeout)
		}
	}

	return context.WithTimeout(context.Background(), 15*time.Minute)
}

func warmSmokeRuntime(t *testing.T, runtime string) {
	t.Helper()

	cmd := exec.Command(runtime, "run", "--rm", "alpine", "echo", "ok")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("warm %s: %v: %s", runtime, err, out)
	}
}

func writeSmokeGitConfig(homeDir, remoteDir string) error {
	gitConfig := fmt.Sprintf("[url %q]\n\tinsteadOf = git@github.com:rafaelromao/sandman.git\n[user]\n\tname = %s\n\temail = %s\n", "file://"+remoteDir, smokeGitName, smokeGitEmail)
	return os.WriteFile(filepath.Join(homeDir, ".gitconfig"), []byte(gitConfig), 0644)
}

// Export credentials through the pinned CLI rather than copying its database:
// the latter also contains the operator's sessions. Empty exports are valid for
// credential-free models. Never include exported data or command output in logs.
func copyOpenCodeV2Credentials(t *testing.T, realHome, tempHome string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	export := exec.CommandContext(ctx, "opencode", "auth", "export", "--standalone")
	export.Env = openCodeCredentialEnv(realHome, tempHome, filepath.Join(realHome, ".local", "share"))
	credentials, err := export.Output()
	if err != nil {
		t.Fatalf("export OpenCode v2 credentials: %v", err)
	}
	importCmd := exec.CommandContext(ctx, "opencode", "auth", "import", "--standalone")
	importCmd.Env = openCodeCredentialEnv(tempHome, tempHome, filepath.Join(tempHome, ".local", "share"))
	importCmd.Stdin = bytes.NewReader(credentials)
	if err := importCmd.Run(); err != nil {
		t.Fatalf("import OpenCode v2 credentials into isolated HOME: %v", err)
	}
}

func openCodeCredentialEnv(home, isolationHome, dataHome string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "HOME" || strings.HasPrefix(key, "XDG_") || strings.HasPrefix(key, "OPENCODE_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+home,
		"XDG_DATA_HOME="+dataHome,
		"XDG_CONFIG_HOME="+filepath.Join(isolationHome, ".config"),
		"XDG_CACHE_HOME="+filepath.Join(isolationHome, ".cache"),
		"XDG_STATE_HOME="+filepath.Join(isolationHome, ".local", "state"),
	)
}

func installFakeOpenCodeCredentialCLI(t *testing.T, exported string) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
set -eu
case "$1 $2 $3" in
  "auth export --standalone")
    test "$HOME" = "$TEST_SOURCE_HOME"
    test "$XDG_DATA_HOME" = "$TEST_SOURCE_HOME/.local/share"
    if [ -n "$TEST_DEST_HOME" ]; then test "$XDG_CONFIG_HOME" = "$TEST_DEST_HOME/.config"; fi
    test -z "${OPENCODE_DB:-}"
    printf '%s' "$TEST_CREDENTIAL_EXPORT"
    ;;
  "auth import --standalone")
    if [ -n "$TEST_DEST_HOME" ]; then test "$HOME" = "$TEST_DEST_HOME"; fi
    test "$XDG_DATA_HOME" = "$HOME/.local/share"
    test -z "${OPENCODE_DB:-}"
    cat > "$HOME/imported-credentials.json"
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_CREDENTIAL_EXPORT", exported)
}

func TestOpenCodeV2CredentialTransferIsolated(t *testing.T) {
	for _, exported := range []string{`[]`, `[{"provider":"example","credential":"fixture"}]`} {
		t.Run(exported, func(t *testing.T) {
			source, dest := t.TempDir(), t.TempDir()
			installFakeOpenCodeCredentialCLI(t, exported)
			t.Setenv("TEST_SOURCE_HOME", source)
			t.Setenv("TEST_DEST_HOME", dest)
			t.Setenv("OPENCODE_DB", "/operator/session.db")
			if err := os.WriteFile(filepath.Join(source, "session-history"), []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
			copyOpenCodeV2Credentials(t, source, dest)
			got, err := os.ReadFile(filepath.Join(dest, "imported-credentials.json"))
			if err != nil || string(got) != exported {
				t.Fatalf("credential transfer = %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dest, "session-history")); !os.IsNotExist(err) {
				t.Fatalf("operator session history copied: %v", err)
			}
			if _, err := os.Stat(homePath(source, "~/.local/share/opencode/auth.json")); !os.IsNotExist(err) {
				t.Fatalf("test requires no legacy auth.json: %v", err)
			}
		})
	}
}

func copySmokeAuthLayout(t *testing.T, realHome, tempHome string, paths []string) bool {
	t.Helper()

	copied := false
	for _, rel := range paths {
		src := homePath(realHome, rel)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		dst := homePath(tempHome, rel)
		if err := copySmokePath(src, dst); err != nil {
			t.Fatalf("copy %s: %v", rel, err)
		}
		copied = true
	}
	for _, rel := range paths {
		if strings.HasSuffix(rel, ".json") {
			continue
		}
		dst := homePath(tempHome, rel)
		if err := os.MkdirAll(dst, 0755); err != nil {
			t.Fatalf("ensure %s: %v", rel, err)
		}
		if err := os.Chmod(dst, 0777); err != nil {
			t.Fatalf("chmod %s: %v", rel, err)
		}
	}
	cacheDir := homePath(tempHome, "~/.cache")
	if err := os.MkdirAll(cacheDir, 0777); err != nil {
		t.Fatalf("ensure cache dir: %v", err)
	}
	if err := os.Chmod(cacheDir, 0777); err != nil {
		t.Fatalf("chmod cache dir: %v", err)
	}
	return copied
}

func hasSmokeAuth(realHome string, requiredPaths, fallbackPaths []string) bool {
	paths := requiredPaths
	if len(paths) == 0 {
		paths = fallbackPaths
	}
	for _, rel := range paths {
		if _, err := os.Stat(homePath(realHome, rel)); err == nil {
			return true
		}
	}
	return false
}

func copySmokePath(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return copySmokeDir(src, dst)
	}
	if !info.Mode().IsRegular() {
		// Skip sockets, FIFOs, and device nodes: e.g. a live opencode
		// token-optimizer git repo leaves a fsmonitor--daemon.ipc unix
		// socket under ~/.local/share/opencode that cannot be opened as
		// a regular file. The agent never needs these in the snapshot.
		return nil
	}
	return copySmokeFile(src, dst, info.Mode())
}

func copySmokeDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "opencode.db") {
			continue
		}
		srcPath := filepath.Join(src, entry.Name())
		if smokeAgentStateExcluded(srcPath) {
			continue
		}
		dstPath := filepath.Join(dst, entry.Name())
		if err := copySmokePath(srcPath, dstPath); err != nil {
			return err
		}
	}
	return os.Chmod(dst, 0777)
}

// Keep auth fixtures aligned with preset snapshot exclusions: agent history,
// repository snapshots and databases are unnecessary for authenticated runs.
func smokeAgentStateExcluded(srcPath string) bool {
	slashed := filepath.ToSlash(srcPath)
	for _, preset := range config.BuiltInAgentPresets {
		for _, exclude := range preset.SnapshotExcludes {
			if strings.HasSuffix(slashed, strings.TrimPrefix(exclude, "~")) {
				return true
			}
		}
	}
	return false
}

func copySmokeFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode.Perm())
}

var smokeDockerDeps = map[string]string{
	"elixir": "RUN command -v mix >/dev/null\n",
	"node":   "RUN command -v node >/dev/null && command -v npm >/dev/null\n",
	"dotnet": "RUN command -v dotnet >/dev/null\n",
	"rust":   "RUN command -v rustc >/dev/null && command -v cargo >/dev/null && command -v rustfmt >/dev/null && cargo clippy --version >/dev/null\n",
	"java":   "RUN command -v java >/dev/null\n",
	"ruby":   "RUN command -v ruby >/dev/null && command -v bundler >/dev/null\n",
}

var smokeContainerAssertions = map[string]string{
	"go":     "; command -v go >/dev/null; test \"$(go env GOPATH)\" = \"/.local/share/go\"; test \"$(go env GOMODCACHE)\" = \"/.cache/go/pkg/mod\"; mkdir -p /.cache/go/pkg/mod /.local/share/go; test -w /.cache/go/pkg/mod; test -w /.local/share/go",
	"python": "; command -v python >/dev/null || command -v python3 >/dev/null",
	"elixir": "; command -v mix >/dev/null; command -v elixir >/dev/null",
	"node":   "; command -v node >/dev/null; command -v npm >/dev/null",
	"dotnet": "; command -v dotnet >/dev/null",
	"rust":   "; rustc --version >/dev/null; cargo --version >/dev/null; rustfmt --version >/dev/null; cargo clippy --version >/dev/null; test -w \"$CARGO_HOME\"",
	"java":   "; command -v java >/dev/null",
	"ruby":   "; command -v ruby >/dev/null; command -v bundler >/dev/null",
}

func addSmokeDockerDeps(repoDir, provider, buildTools string) error {
	dockerfilePath := filepath.Join(repoDir, ".sandman", "Dockerfile")
	data, err := os.ReadFile(dockerfilePath)
	if err != nil {
		return err
	}
	if _, ok := config.BuiltInAgentPresets[provider]; ok {
		// Resolve the executable from the preset command: OpenCode v2, for
		// example, is a distinct protocol preset but still installs `opencode`.
		command := strings.Fields(config.BuiltInAgentPresets[provider].Command)
		if len(command) == 0 {
			return fmt.Errorf("built-in agent %q has an empty command", provider)
		}
		data = append(data, []byte(fmt.Sprintf("RUN command -v %s >/dev/null\n", command[0]))...)
	}
	if dep, ok := smokeDockerDeps[buildTools]; ok {
		data = append(data, []byte(dep)...)
	}
	return os.WriteFile(dockerfilePath, data, 0644)
}

func TestAddSmokeDockerDepsUsesPresetCommandExecutable(t *testing.T) {
	repoDir := t.TempDir()
	sandmanDir := filepath.Join(repoDir, ".sandman")
	if err := os.MkdirAll(sandmanDir, 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}
	dockerfilePath := filepath.Join(sandmanDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, []byte("FROM debian:stable-slim\n"), 0644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	if err := addSmokeDockerDeps(repoDir, "opencode-v2", "generic"); err != nil {
		t.Fatalf("add smoke dependencies: %v", err)
	}
	got, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	if !strings.Contains(string(got), "RUN command -v opencode >/dev/null\n") || strings.Contains(string(got), "RUN command -v opencode-v2 >/dev/null\n") {
		t.Fatalf("OpenCode v2 smoke executable assertion = %q, want the preset command executable opencode", got)
	}
}

func customizeSmokeConfig(repoDir, provider, model string) (*config.Config, error) {
	configPath := filepath.Join(repoDir, ".sandman", "config.yaml")
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	resolved, err := cfg.ResolveAgentProvider(provider)
	if err != nil {
		return nil, err
	}
	resolved.Model = model
	// The built-in claude command receives the model through --model, and a
	// run without --model forwards the global model, so pin it there too.
	cfg.DefaultModel = model
	if provider == "opencode" || provider == "opencode-v2" {
		command := openCodeRunCommand(model)
		if provider == "opencode-v2" {
			command = openCodeV2RunCommand(model)
		}
		resolved.Command = strings.Join([]string{
			fmt.Sprintf(`test "$(git config user.name)" = %q`, smokeGitName),
			fmt.Sprintf(`test "$(git config user.email)" = %q`, smokeGitEmail),
			command,
		}, " && ")
		pinOpenCodeToModel(&resolved, model)
		for _, dir := range []string{"~/.cache/opencode", "~/.cache/opencode/bin"} {
			if !containsSmokePath(resolved.ConfigDirs, dir) {
				resolved.ConfigDirs = append(resolved.ConfigDirs, dir)
			}
		}
	}
	if cfg.AgentProviders == nil {
		cfg.AgentProviders = map[string]config.Agent{}
	}
	cfg.AgentProviders[provider] = resolved
	if cfg.Agents == nil {
		cfg.Agents = map[string]config.Agent{}
	}
	cfg.Agents[provider] = resolved
	cleanupWorktrees := false
	cfg.CleanupWorktrees = &cleanupWorktrees
	cfg.ReviewCommand = "/oc review"
	return cfg, nil
}

// openCodeTestTitle names every real-agent OpenCode session. Without a title
// OpenCode makes one more provider request, to its default small model, to
// write one.
const openCodeTestTitle = "sandman-e2e"

// openCodeRunCommand is the `opencode run` invocation the real-agent tests give
// an agent for model. Together with pinOpenCodeToModel it keeps model the only
// model such a test ever requests.
func openCodeRunCommand(model string) string {
	return fmt.Sprintf(`opencode run --pure --dangerously-skip-permissions --title %s -m %s "$(cat {{.PromptFile}})"`, openCodeTestTitle, model)
}

func openCodeV2RunCommand(model string) string {
	return fmt.Sprintf(`opencode run --standalone --auto --title %s -m %s < "{{.PromptFile}}"`, openCodeTestTitle, model)
}

// pinOpenCodeToModel makes model the small model of agent's OpenCode runs too,
// so no side task can reach a model the test did not choose. The Env map is
// copied, never mutated in place, because it may be shared with a preset.
func pinOpenCodeToModel(agent *config.Agent, model string) {
	pinned := testenv.OpenCodeSingleModelConfig(model)
	if pinned == "" {
		return
	}
	env := make(map[string]string, len(agent.Env)+1)
	for key, value := range agent.Env {
		env[key] = value
	}
	env[testenv.OpenCodeConfigEnv] = pinned
	agent.Env = env
}

func ensureSmokeHostCLI(t *testing.T, tc smokeProviderCase) {
	t.Helper()

	if _, err := cachedLookPath(tc.hostCLI); err != nil {
		t.Skipf("skip %s smoke: host CLI %q not installed", tc.name, tc.hostCLI)
	}
}

func containsSmokePath(paths []string, want string) bool {
	for _, path := range paths {
		if path == want {
			return true
		}
	}
	return false
}

func ensureSmokeWritableDirs(t *testing.T, homeDir, provider string) {
	t.Helper()

	dirs := []string{"~/.cache"}
	if provider == "opencode" || provider == "opencode-v2" {
		dirs = append(dirs, "~/.cache/opencode", "~/.cache/opencode/bin")
	}
	for _, rel := range dirs {
		path := homePath(homeDir, rel)
		if err := os.MkdirAll(path, 0777); err != nil {
			t.Fatalf("ensure %s: %v", rel, err)
		}
		if err := os.Chmod(path, 0777); err != nil {
			t.Fatalf("chmod %s: %v", rel, err)
		}
	}
}

func preflightSmokeImage(t *testing.T, runtime, repoDir, provider, buildTools string) string {
	t.Helper()

	// If TestMain pre-warmed a matching image, reuse it. The pre-warmed
	// image is shared across tests for the same (provider, buildTools)
	// pair, so we do not register a Cleanup to remove it; the next
	// pre-warm (or the developer's manual `podman rmi`) handles it.
	if tag := smokePrewarmLookup(provider, buildTools); tag != "" {
		return tag
	}

	// Fall back to the in-test build path. The tag is unique per test
	// (UnixNano) so concurrent tests do not collide, and Cleanup
	// removes it when the test finishes.
	tag := fmt.Sprintf("sandman-smoke-%s-%d:latest", provider, time.Now().UnixNano())
	cmd := exec.Command(runtime, sandbox.ImageBuildArgs(tag, filepath.Join(repoDir, ".sandman", "Dockerfile"), repoDir)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("skip %s smoke: container image build unavailable: %v\n%s", provider, err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command(runtime, "rmi", "-f", tag).Run()
	})
	return tag
}

func preflightSmokeContainer(t *testing.T, runtime, imageTag, repoDir, homeDir, provider, buildTools string, authPaths []string) {
	t.Helper()

	startOpts := sandbox.StartOptions{
		UserID:       fmt.Sprintf("%d", os.Getuid()),
		SSH:          true,
		RemoteScheme: "ssh",
	}
	gitConfigPath := filepath.Join(homeDir, ".gitconfig")
	if _, err := os.Stat(gitConfigPath); err == nil {
		startOpts.GitConfigPath = gitConfigPath
	}
	gitConfigDir := filepath.Join(homeDir, ".config", "git")
	if _, err := os.Stat(gitConfigDir); err == nil {
		startOpts.AgentConfigDirs = append(startOpts.AgentConfigDirs, gitConfigDir)
	}
	for _, rel := range authPaths {
		path := homePath(homeDir, rel)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.IsDir() {
			startOpts.AgentConfigDirs = append(startOpts.AgentConfigDirs, path)
			continue
		}
		startOpts.AgentConfigFiles = append(startOpts.AgentConfigFiles, path)
	}
	if provider == "opencode" || provider == "opencode-v2" {
		startOpts.AgentConfigDirs = append(startOpts.AgentConfigDirs,
			homePath(homeDir, "~/.cache/opencode"),
			homePath(homeDir, "~/.cache/opencode/bin"),
		)
	}
	cleanup, err := batch.PrepareContainerConfigMounts(context.Background(), repoDir, "", &startOpts, func(context.Context) (string, error) {
		return "", fmt.Errorf("smoke test does not provide a gh token lookup")
	})
	if err != nil {
		t.Skipf("skip %s smoke: prepare config mounts unavailable: %v", provider, err)
	}
	defer cleanup()

	rt := sandbox.NewContainerRuntime(runtime)
	container, err := rt.Start(t.Context(), imageTag, repoDir, startOpts)
	if err != nil {
		t.Skipf("skip %s smoke: container start unavailable: %v", provider, err)
	}
	defer container.Stop()

	assertCmd := "set -eu; command -v gh >/dev/null; test -w /.cache; test -w /.local; test -w /.config"
	if assertion, ok := smokeContainerAssertions[buildTools]; ok {
		assertCmd += assertion
	}
	check := exec.Command(runtime, "exec", container.ID(), "sh", "-c", assertCmd)
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("preflight assertions failed for %s/%s: %v\n%s", provider, buildTools, err, out)
	}
}

func preflightSmokeWorktree(t *testing.T, repoDir, branch string) {
	t.Helper()

	preflightBranch := branch + "-preflight"

	if err := sandbox.SyncBaseBranch(repoDir, "main"); err != nil {
		t.Skipf("skip smoke: default branch sync unavailable: %v", err)
	}

	wt := sandbox.NewWorktreeSandbox(repoDir, filepath.Join(repoDir, ".sandman", "worktrees"), preflightBranch, "main")
	if err := wt.Start(sandbox.SandboxStart{StrandedReconcile: true}); err != nil {
		t.Skipf("skip smoke: worktree start unavailable: %v", err)
	}
	_ = wt.Stop()
	if out, err := exec.Command("git", "branch", "-D", preflightBranch).CombinedOutput(); err != nil {
		t.Skipf("skip smoke: worktree cleanup unavailable: %v\n%s", err, out)
	}
}

func TestSmoke_ContainerBuildFailure(t *testing.T) {
	requireSmokeE2E(t)

	allowed, err := parseSmokeProviders(smokeProviderCases)
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) == 0 || !allowed[smokeProviderCases[0].name] {
		t.Skip("set SANDMAN_TEST_PROVIDERS=opencode and run `go test -tags smoke ./internal/cmd -run Smoke`")
	}

	runtime, err := sandbox.ResolveRuntime("podman")
	if err != nil {
		t.Skipf("container runtime unavailable: %v", err)
	}

	repoDir := t.TempDir()
	t.Chdir(repoDir)
	_ = initRunIntegrationRepoWithRemote(t, repoDir)
	runGit(t, repoDir, "remote", "set-url", "origin", "git@github.com:rafaelromao/sandman.git")

	s := &scaffold.Scaffolder{}
	if err := s.Scaffold(repoDir, scaffold.Options{BuildTools: "generic", Agent: "opencode-v2"}, smokePrompter{}); err != nil {
		t.Fatalf("scaffold repo: %v", err)
	}

	dockerfilePath := filepath.Join(repoDir, ".sandman", "Dockerfile")
	data, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read .sandman/Dockerfile: %v", err)
	}
	data = append(data, []byte("\nINVALID\n")...)
	if err := os.WriteFile(dockerfilePath, data, 0644); err != nil {
		t.Fatalf("write broken .sandman/Dockerfile: %v", err)
	}

	warmSmokeRuntime(t, runtime)

	cfg, err := config.Load(filepath.Join(repoDir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.ReviewCommand = "/oc review"

	issue := github.Issue{
		Number: 2430,
		Title:  "Container build failure smoke test",
		Body:   "Test container image build failure handling.",
	}
	branch := "2430-container-build-failure"
	gh := &fakeGitHubClient{
		issues: map[int]*github.Issue{issue.Number: &issue},
		prs:    map[string]*github.PR{branch: mergedPR(branch, issue.Number)},
	}
	store := &fakeStore{config: cfg}
	deps := Dependencies{
		BatchRunner:  batch.NewOrchestrator(gh, &prompt.Engine{}, store, nil),
		ConfigStore:  store,
		EventLog:     &recordingEventLog{},
		GitHubClient: gh,
		Renderer:     &prompt.Engine{},
		IsTTY:        func() bool { return false },
	}

	containersBefore, cErr := exec.Command(runtime, "ps", "-a", "-q").Output()
	if cErr != nil {
		t.Fatalf("list containers before run: %v", cErr)
	}

	out, err := executeSmokeRun(t, deps, runtime, issue.Number)
	if err == nil {
		t.Fatalf("expected error when Dockerfile has invalid instruction, got nil\noutput:\n%s", out)
	}
	if !strings.Contains(err.Error(), "build container image") {
		t.Fatalf("expected error mentioning build container image, got: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(err.Error(), "INVALID") && !strings.Contains(out, "INVALID") {
		t.Fatalf("expected build error detail (INVALID instruction) in error or output, got err=%v out=%s", err, out)
	}

	worktreesDir := filepath.Join(repoDir, ".sandman", "worktrees")
	if entries, err := os.ReadDir(worktreesDir); err == nil && len(entries) > 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected no worktrees after build failure, found: %v", names)
	}

	containersAfter, cErr := exec.Command(runtime, "ps", "-a", "-q").Output()
	if cErr != nil {
		t.Fatalf("list containers after run: %v", cErr)
	}
	if string(containersBefore) != string(containersAfter) {
		t.Errorf("stale containers detected: before=%q after=%q",
			strings.TrimSpace(string(containersBefore)),
			strings.TrimSpace(string(containersAfter)))
	}
}

func TestCopySmokeAuthLayout_SkipsOpencodeDB(t *testing.T) {
	realHome := t.TempDir()
	tempHome := t.TempDir()

	opencodeDir := filepath.Join(realHome, ".local", "share", "opencode")
	if err := os.MkdirAll(opencodeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opencodeDir, "auth.json"), []byte(`{"token":"test"}`), 0644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(opencodeDir, "opencode.db")
	if err := os.WriteFile(dbPath, make([]byte, 1024*100), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-shm", make([]byte, 1024*10), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", make([]byte, 1024*10), 0644); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(opencodeDir, "snapshot", "repository", "objects", "pack")
	if err := os.MkdirAll(snapshot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshot, "large.pack"), []byte("unrelated repository history"), 0o600); err != nil {
		t.Fatal(err)
	}

	copySmokeAuthLayout(t, realHome, tempHome, []string{"~/.local/share/opencode"})

	for _, name := range []string{"opencode.db", "opencode.db-shm", "opencode.db-wal", "snapshot"} {
		path := filepath.Join(tempHome, ".local", "share", "opencode", name)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be absent from copied auth layout, found it at %s", name, path)
		}
	}
	authPath := filepath.Join(tempHome, ".local", "share", "opencode", "auth.json")
	if _, err := os.Stat(authPath); err != nil {
		t.Errorf("expected auth.json to be copied, got error: %v", err)
	}
}

func TestCopySmokeAuthLayout_OpenCodeCopiesOnlyAuthentication(t *testing.T) {
	realHome, tempHome := t.TempDir(), t.TempDir()
	authPath := homePath(realHome, "~/.local/share/opencode/auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(`{"test-provider":{"type":"api","key":"test"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	modules := homePath(realHome, "~/.config/opencode/node_modules")
	if err := os.MkdirAll(modules, 0755); err != nil {
		t.Fatal(err)
	}
	// A live dependency installation can delete an entry between enumeration
	// and copying. Authenticated tests must not depend on that mutable tree.
	if err := os.Symlink("disappeared-plugin.js", filepath.Join(modules, "plugin.js")); err != nil {
		t.Fatal(err)
	}
	tc := smokeProviderCases[0]
	if !copySmokeAuthLayout(t, realHome, tempHome, tc.authPaths) {
		t.Fatal("authentication snapshot was not copied")
	}
	if _, err := os.Stat(homePath(tempHome, "~/.local/share/opencode/auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(homePath(tempHome, "~/.config/opencode/node_modules")); !os.IsNotExist(err) {
		t.Fatal("smoke fixture copied the host's mutable plugin dependencies")
	}
}

// recordedAgentSessions returns the agent session IDs recorded in the Run
// folders of repoDir, keyed by Run folder.
func recordedAgentSessions(t *testing.T, repoDir string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(repoDir, ".sandman", "batches", "*", "runs", "*", "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	sessions := make(map[string]string, len(paths))
	for _, path := range paths {
		if id, ok := batch.ReadAgentSessionID(filepath.Dir(path)); ok {
			sessions[filepath.Dir(path)] = id
		}
	}
	return sessions
}
