package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/scaffold"
	"github.com/rafaelromao/sandman/internal/skill"
	"github.com/spf13/cobra"
)

func init() {
	syncSandmanSkill = func(skill.SyncOptions) error { return nil }
}

func installInitHostVersion(t *testing.T, output string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\nprintf '%s\\n' '"+output+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// hermeticHostVersion reports no host tools, so init pins the bundled versions
// whatever the machine running the test has installed.
func hermeticHostVersion(string) (string, error) { return "", os.ErrNotExist }

// hermeticHostAgentOnPath reports no agent CLI on the PATH, so init installs
// only the configured agents whatever the machine running the tests has.
func hermeticHostAgentOnPath(string) bool { return false }

// hermeticAssetAvailable confirms no release asset, so a test never reaches the
// network: init keeps the bundled pins unless the test injects its own lookup.
func hermeticAssetAvailable(string) (bool, error) { return false, errors.New("no network in tests") }

// hermeticReleaseChecksums publishes no checksums, for the same reason.
func hermeticReleaseChecksums([]string) ([]string, error) {
	return nil, errors.New("no network in tests")
}

func newInitCommandForTest(t *testing.T) *cobra.Command {
	t.Helper()
	installInitHostVersion(t, scaffold.DefaultBuiltInAgentVersion("opencode"))
	return NewInitCmd(WithHostVersion(hermeticHostVersion), WithAssetAvailable(hermeticAssetAvailable), WithReleaseChecksums(hermeticReleaseChecksums), WithHostAgentOnPath(hermeticHostAgentOnPath))
}

// initMiseInstall is the verified install of the bundled mise that `sandman init`
// scaffolds, from the choice of archive to its checksum.
const initMiseInstall = `RUN case "$(dpkg --print-architecture)" in \
      amd64) url=https://github.com/jdx/mise/releases/download/` + scaffold.DefaultMISEVersion + `/mise-` + scaffold.DefaultMISEVersion + `-linux-x64.tar.gz; sha256=c68e5f254cf95352e32d8d546a7eb8c21e7d1e8dab4a2f4bd8247d8b3c250a3f ;; \
      arm64) url=https://github.com/jdx/mise/releases/download/` + scaffold.DefaultMISEVersion + `/mise-` + scaffold.DefaultMISEVersion + `-linux-arm64.tar.gz; sha256=23f82897bf2e85e152b4b8567b6af4aae4c283671ee0430aec3da65b38fe743b ;; \
      *) echo "sandman: no mise build for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac && \
    curl -fsSL "$url" -o /tmp/mise.tar.gz && \
    echo "$sha256  /tmp/mise.tar.gz" | sha256sum -c - && \
`

// Host tool versions reach init through cmd.Dependencies, not package state.
func TestInitViaRoot_UsesTheInjectedHostVersions(t *testing.T) {
	installInitHostVersion(t, "2.1.2")
	deps := newTestDeps(t)
	deps.HostVersion = func(tool string) (string, error) {
		switch tool {
		case "rtk":
			return "1.4.0", nil
		case "mise":
			return "2026.12.21", nil
		}
		return "", os.ErrNotExist
	}
	sums := map[string]string{
		"https://github.com/jdx/mise/releases/download/v2026.12.21/mise-v2026.12.21-linux-x64.tar.gz":   strings.Repeat("a1", 32),
		"https://github.com/jdx/mise/releases/download/v2026.12.21/mise-v2026.12.21-linux-arm64.tar.gz": strings.Repeat("a2", 32),
		"https://github.com/rtk-ai/rtk/releases/download/v1.4.0/rtk-x86_64-unknown-linux-musl.tar.gz":   strings.Repeat("b1", 32),
		"https://github.com/rtk-ai/rtk/releases/download/v1.4.0/rtk-aarch64-unknown-linux-musl.tar.gz":  strings.Repeat("b2", 32),
	}
	deps.ReleaseChecksums = func(urls []string) ([]string, error) {
		var published []string
		for _, url := range urls {
			published = append(published, sums[url])
		}
		return published, nil
	}
	dir := t.TempDir()
	t.Chdir(dir)

	rootCmd := NewRootCmd(deps)
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs([]string{"init", "--build-tools", "generic"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v\n%s", err, buf.String())
	}

	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"# sandman rtk-version: v1.4.0\n", "# sandman mise-version: v2026.12.21\n"}
	for url, sum := range sums {
		want = append(want, "url="+url+"; sha256="+sum+" ;;")
	}
	for _, want := range want {
		if !strings.Contains(string(data), want) {
			t.Errorf("Dockerfile missing %q:\n%s", want, data)
		}
	}
}

// A host version without published checksums must not reach the Dockerfile: the
// bundled pins are kept, in the header and in the download.
func TestInitViaRoot_KeepsTheBundledVersionsWithoutPublishedChecksums(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func([]string) ([]string, error)
	}{
		{"no checksum published", func(urls []string) ([]string, error) { return make([]string, len(urls)), nil }},
		{"lookup fails", func([]string) ([]string, error) { return nil, errors.New("offline") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installInitHostVersion(t, "2.1.2")
			deps := newTestDeps(t)
			deps.HostVersion = func(tool string) (string, error) {
				switch tool {
				case "rtk":
					return "1.4.0", nil
				case "mise":
					return "2026.12.21", nil
				}
				return "", os.ErrNotExist
			}
			deps.ReleaseChecksums = tc.answer
			dir := t.TempDir()
			t.Chdir(dir)

			rootCmd := NewRootCmd(deps)
			var buf bytes.Buffer
			rootCmd.SetOut(&buf)
			rootCmd.SetErr(&buf)
			rootCmd.SetIn(strings.NewReader(""))
			rootCmd.SetArgs([]string{"init", "--build-tools", "generic"})
			if err := rootCmd.Execute(); err != nil {
				t.Fatalf("unexpected error: %v\n%s", err, buf.String())
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			want := scaffold.DefaultRTKVersion
			for _, line := range []string{"# sandman rtk-version: " + want + "\n", "/rtk-ai/rtk/releases/download/" + want + "/rtk-x86_64-unknown-linux-musl.tar.gz", "# sandman mise-version: " + scaffold.DefaultMISEVersion + "\n", initMiseInstall} {
				if !strings.Contains(string(data), line) {
					t.Errorf("Dockerfile missing %q:\n%s", line, data)
				}
			}
			if strings.Contains(string(data), "v1.4.0") || strings.Contains(string(data), "v2026.12.21") {
				t.Errorf("a host version without checksums reached the Dockerfile:\n%s", data)
			}
		})
	}
}

func TestInit_CreatesSandmanFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	called := 0
	oldInstall := syncSandmanSkill
	syncSandmanSkill = func(skill.SyncOptions) error {
		called++
		return nil
	}
	t.Cleanup(func() { syncSandmanSkill = oldInstall })

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called != 1 {
		t.Fatalf("expected sandman skill installer to be called once, got %d", called)
	}

	if _, err := os.Stat(filepath.Join(dir, ".sandman", "config.yaml")); err != nil {
		t.Errorf("config.yaml not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".sandman", "Dockerfile")); err != nil {
		t.Errorf("Dockerfile not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".sandman", "prompt.md")); err != nil {
		t.Errorf("prompt.md not created: %v", err)
	}
	cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAgent != "opencode" || cfg.DefaultReviewAgent != "opencode" {
		t.Fatalf("new project agents = %q/%q, want opencode", cfg.DefaultAgent, cfg.DefaultReviewAgent)
	}
}

func TestInit_OpenCodeHostGenerations(t *testing.T) {
	catalog := scaffold.DefaultBuiltInAgentVersion("opencode")
	for _, tc := range []struct {
		version     string
		wantPin     string
		wantWarning bool
		supported   bool
	}{
		{version: "2.1.2", wantPin: "2.1.2", supported: true},
		{version: "2.9.0", wantPin: "2.9.0", supported: true},
		{version: "1.19.3", wantPin: catalog, wantWarning: true, supported: true},
		{version: "0.9.0"},
		{version: "3.0.0"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			installInitHostVersion(t, "opencode v"+tc.version)
			cmd := NewInitCmd(WithHostVersion(hermeticHostVersion), WithAssetAvailable(hermeticAssetAvailable), WithReleaseChecksums(hermeticReleaseChecksums), WithHostAgentOnPath(hermeticHostAgentOnPath))
			var stderr bytes.Buffer
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"--build-tools", "generic", "--agent", "opencode"})
			err := cmd.Execute()
			if !tc.supported {
				if err == nil || !strings.Contains(err.Error(), "retry init") {
					t.Fatalf("unsupported generation must fail with guidance: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, ".sandman")); !os.IsNotExist(err) {
					t.Fatalf("unsupported host wrote scaffold files: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "RUN npm install -g @opencode/cli@"+tc.wantPin+"\n") || strings.Contains(string(data), "opencode-ai") {
				t.Fatalf("wrong installer: %s", data)
			}
			if got := strings.Contains(stderr.String(), "host OpenCode is v1"); got != tc.wantWarning {
				t.Fatalf("host v1 warning = %t, want %t; stderr = %q", got, tc.wantWarning, stderr.String())
			}
		})
	}
}

func TestInit_VerboseFlagSupportsLongAndShortForms(t *testing.T) {
	for _, args := range [][]string{{"--verbose"}, {"-v"}} {
		cmd := newInitCommandForTest(t)
		flag := cmd.Flags().Lookup("verbose")
		if flag == nil {
			t.Fatal("--verbose flag missing")
		}
		if flag.Shorthand != "v" {
			t.Fatalf("--verbose shorthand = %q, want %q", flag.Shorthand, "v")
		}
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatalf("%v should parse: %v", args, err)
		}
		verbose, err := cmd.Flags().GetBool("verbose")
		if err != nil {
			t.Fatalf("read verbose flag: %v", err)
		}
		if !verbose {
			t.Fatalf("%v did not enable verbose output", args)
		}
	}
}

func TestInit_VerboseControlsScaffoldDiagnostics(t *testing.T) {
	tests := []struct {
		name       string
		verboseArg string
		wantWarn   bool
	}{
		{name: "default is quiet", wantWarn: false},
		{name: "long form", verboseArg: "--verbose", wantWarn: true},
		{name: "short form", verboseArg: "-v", wantWarn: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
				t.Fatalf("create .sandman: %v", err)
			}
			hooksDir := filepath.Join(dir, ".git", "hooks")
			if err := os.MkdirAll(hooksDir, 0755); err != nil {
				t.Fatalf("create hooks directory: %v", err)
			}
			existingHook := "#!/bin/sh\necho user hook\nexit 0\n"
			hookPath := filepath.Join(hooksDir, "pre-commit")
			if err := os.WriteFile(hookPath, []byte(existingHook), 0755); err != nil {
				t.Fatalf("create pre-commit hook: %v", err)
			}

			var out bytes.Buffer
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&out)
			cmd.SetIn(strings.NewReader("y\n"))
			args := []string{"--build-tools", "generic"}
			if tt.verboseArg != "" {
				args = append(args, tt.verboseArg)
			}
			cmd.SetArgs(args)

			if err := cmd.Execute(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(out.String(), "Directory .sandman/ already exists. Overwrite?") {
				t.Fatalf("overwrite prompt missing from output: %q", out.String())
			}
			gotWarn := strings.Contains(out.String(), "pre-commit hook already exists")
			if gotWarn != tt.wantWarn {
				t.Fatalf("diagnostic warning present = %t, want %t; output: %q", gotWarn, tt.wantWarn, out.String())
			}
			if tt.wantWarn && !strings.Contains(out.String(), hookPath) {
				t.Fatalf("diagnostic warning missing hook path %q; output: %q", hookPath, out.String())
			}
			gotHook, err := os.ReadFile(hookPath)
			if err != nil {
				t.Fatalf("read pre-commit hook: %v", err)
			}
			if string(gotHook) != existingHook {
				t.Fatalf("existing pre-commit hook changed: got %q, want %q", string(gotHook), existingHook)
			}
			if !strings.Contains(out.String(), "Scaffold complete.") {
				t.Fatalf("init summary missing from output: %q", out.String())
			}
		})
	}
}

func TestInit_ReviewCommandFlagStoredInConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// The flag only stores configuration; the shared skill tree it installs
	// is the same for every repository.
	synced := 0
	oldInstall := syncSandmanSkill
	syncSandmanSkill = func(skill.SyncOptions) error {
		synced++
		return nil
	}
	t.Cleanup(func() { syncSandmanSkill = oldInstall })

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic", "--review-command", "/custom review"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if synced != 1 {
		t.Fatalf("init synchronized the shared skills %d times, want once", synced)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "review_command: /custom review") {
		t.Fatalf("config missing review command override, got:\n%s", configData)
	}
}

// A repository whose base branch is not main records it once, at init, so
// later Runs need no --base-branch flag.
func TestInit_BaseBranchFlagStoredInConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic", "--base-branch", "develop"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Git.BaseBranch != "develop" {
		t.Fatalf("git.base_branch = %q, want develop", cfg.Git.BaseBranch)
	}
}

func TestInit_GenericBuildToolsScaffoldsPinnedDockerfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}
	if !strings.Contains(string(configData), "review_command: \"\"") {
		t.Fatalf("config missing review_command default, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: generic") {
		t.Fatalf("Dockerfile missing build-tools metadata, got:\n%s", dockerfile)
	}
	if strings.Contains(dockerfile, "default-agent") {
		t.Fatalf("Dockerfile must not carry a default-agent header, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman installed-agents: opencode") {
		t.Fatalf("Dockerfile missing installed-agents metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "\n# Base image: debian:bookworm-slim\nFROM debian@sha256:") {
		t.Fatalf("Dockerfile missing Debian base image, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, initMiseInstall) {
		t.Fatalf("Dockerfile missing pinned mise install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, " gh ") {
		t.Fatalf("Dockerfile missing gh shared package, got:\n%s", dockerfile)
	}
	if strings.Contains(dockerfile, "/root/.local/share/mise") {
		t.Fatalf("Dockerfile should not depend on /root mise paths, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN npm install -g @opencode/cli@") {
		t.Fatalf("Dockerfile missing opencode install, got:\n%s", dockerfile)
	}

	promptData, err := os.ReadFile(filepath.Join(dir, ".sandman", "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	promptText := string(promptData)
	if want := prompt.DefaultPrompt(); promptText != want {
		t.Fatalf("prompt.md mismatch\nwant:\n%s\ngot:\n%s", want, promptText)
	}
}

func TestInit_RustBuildToolsScaffoldsPinnedDockerfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\nrust-version = \"1.77.0\"\n"), 0644); err != nil {
		t.Fatalf("write Cargo.toml: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(nil)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: rust") {
		t.Fatalf("config missing rust build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: rust") {
		t.Fatalf("Dockerfile missing build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman rust-version: 1.77.0") {
		t.Fatalf("Dockerfile missing rust-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mise use -g --pin rust@1.77.0") {
		t.Fatalf("Dockerfile missing pinned rust install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN npm install -g @opencode/cli@") {
		t.Fatalf("Dockerfile missing opencode install, got:\n%s", dockerfile)
	}
}

func TestInit_GenericBuildToolsStillWinsOnRustRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\nversion = \"0.1.0\"\nrust-version = \"1.77.0\"\n"), 0644); err != nil {
		t.Fatalf("write Cargo.toml: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: generic") {
		t.Fatalf("Dockerfile missing generic metadata, got:\n%s", dockerfile)
	}
	if strings.Contains(dockerfile, "# sandman rust-version:") {
		t.Fatalf("Dockerfile unexpectedly contains rust metadata, got:\n%s", dockerfile)
	}
}

func TestInit_PythonBuildToolsScaffoldsPinnedDockerfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "python"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: python") {
		t.Fatalf("config missing python build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: python") {
		t.Fatalf("Dockerfile missing build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman python-version:") {
		t.Fatalf("Dockerfile missing python-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "mise use -g --pin python@") {
		t.Fatalf("Dockerfile missing pinned python install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN pip3 install uv=="+scaffold.DefaultUVVersion+"\n") {
		t.Fatalf("Dockerfile missing uv install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "\n# Base image: debian:bookworm-slim\nFROM debian@sha256:") {
		t.Fatalf("Dockerfile missing Debian base image, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, initMiseInstall) {
		t.Fatalf("Dockerfile missing pinned mise install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, " gh ") {
		t.Fatalf("Dockerfile missing gh shared package, got:\n%s", dockerfile)
	}

	promptData, err := os.ReadFile(filepath.Join(dir, ".sandman", "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	promptText := string(promptData)
	if want := prompt.DefaultPrompt(); promptText != want {
		t.Fatalf("prompt.md mismatch\nwant:\n%s\ngot:\n%s", want, promptText)
	}
}

func TestInit_ElixirBuildToolsScaffoldsPinnedDockerfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "elixir"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: elixir") {
		t.Fatalf("config missing elixir build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: elixir") {
		t.Fatalf("Dockerfile missing build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman elixir-version:") {
		t.Fatalf("Dockerfile missing elixir-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman erlang-version:") {
		t.Fatalf("Dockerfile missing erlang-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mise use -g --pin elixir@") {
		t.Fatalf("Dockerfile missing pinned elixir install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN ImageOS=ubuntu22 MISE_ERLANG_COMPILE=false mise use -g --pin erlang@") {
		t.Fatalf("Dockerfile missing pinned erlang install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mix local.hex --force") {
		t.Fatalf("Dockerfile missing hex install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mix local.rebar --force") {
		t.Fatalf("Dockerfile missing rebar3 install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "\n# Base image: debian:bookworm-slim\nFROM debian@sha256:") {
		t.Fatalf("Dockerfile missing Debian base image, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, initMiseInstall) {
		t.Fatalf("Dockerfile missing pinned mise install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, " gh ") {
		t.Fatalf("Dockerfile missing gh shared package, got:\n%s", dockerfile)
	}

	promptData, err := os.ReadFile(filepath.Join(dir, ".sandman", "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	promptText := string(promptData)
	if want := prompt.DefaultPrompt(); promptText != want {
		t.Fatalf("prompt.md mismatch\nwant:\n%s\ngot:\n%s", want, promptText)
	}
}

func TestInit_DefaultsToElixirPresetForElixirRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "mix.exs"), []byte("defmodule Demo.MixProject do\n  use Mix.Project\n  def project do\n    [app: :demo, version: \"0.1.0\", elixir: \"~> 1.18\"]\n  end\nend\n"), 0644); err != nil {
		t.Fatalf("write mix.exs: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: elixir") {
		t.Fatalf("config missing elixir build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: elixir") {
		t.Fatalf("Dockerfile missing elixir build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman elixir-version:") {
		t.Fatalf("Dockerfile missing elixir-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mise use -g --pin elixir@") {
		t.Fatalf("Dockerfile missing pinned elixir install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mix local.rebar --force") {
		t.Fatalf("Dockerfile missing rebar3 install, got:\n%s", dockerfile)
	}
}

func TestInit_ExplicitGenericOverridesElixirRepoHint(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "mix.exs"), []byte("defmodule Demo.MixProject do\n  use Mix.Project\n  def project do\n    [app: :demo, version: \"0.1.0\", elixir: \"~> 1.18\"]\n  end\nend\n"), 0644); err != nil {
		t.Fatalf("write mix.exs: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}
}

func TestInit_ElixirBuildToolsFlagHelpTextMentionsElixir(t *testing.T) {
	cmd := newInitCommandForTest(t)
	flag := cmd.Flags().Lookup("build-tools")
	if flag == nil {
		t.Fatalf("--build-tools flag missing")
	}
	if !strings.Contains(flag.Usage, "elixir") {
		t.Fatalf("--build-tools help text missing elixir, got: %q", flag.Usage)
	}
}

func TestInit_DefaultsToPythonPresetForPythonRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname = \"demo\"\n"), 0644); err != nil {
		t.Fatalf("write pyproject.toml: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: python") {
		t.Fatalf("config missing python build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: python") {
		t.Fatalf("Dockerfile missing python build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman python-version:") {
		t.Fatalf("Dockerfile missing python-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "mise use -g --pin python@") {
		t.Fatalf("Dockerfile missing pinned python install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN pip3 install uv=="+scaffold.DefaultUVVersion+"\n") {
		t.Fatalf("Dockerfile missing uv install, got:\n%s", dockerfile)
	}
}

func TestInit_DefaultsToGoPresetForGoRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: go") {
		t.Fatalf("config missing go build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: go") {
		t.Fatalf("Dockerfile missing go build-tools metadata, got:\n%s", dockerfile)
	}
	wantGoVersion := "1.24.13"
	if !strings.Contains(dockerfile, "RUN mise use -g --pin go@"+wantGoVersion) {
		t.Fatalf("Dockerfile missing pinned go install %q, got:\n%s", wantGoVersion, dockerfile)
	}
	if !strings.Contains(dockerfile, "ENV GOPATH=\"/.local/share/go\"") {
		t.Fatalf("Dockerfile missing GOPATH env, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "ENV GOMODCACHE=\"/.cache/go/pkg/mod\"") {
		t.Fatalf("Dockerfile missing GOMODCACHE env, got:\n%s", dockerfile)
	}
}

func TestInit_DefaultsToNodePresetForNodeRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"demo","engines":{"node":"20"}}`), 0644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: node") {
		t.Fatalf("config missing node build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: node") {
		t.Fatalf("Dockerfile missing node build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN corepack enable") {
		t.Fatalf("Dockerfile missing corepack enable, got:\n%s", dockerfile)
	}
}

func TestInit_DefaultsToDotnetPresetForDotnetRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(`{"sdk":{"version":"8.0.100"}}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: dotnet") {
		t.Fatalf("config missing dotnet build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: dotnet") {
		t.Fatalf("Dockerfile missing dotnet build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman dotnet-version:") {
		t.Fatalf("Dockerfile missing dotnet-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN mise use -g --pin dotnet@") {
		t.Fatalf("Dockerfile missing pinned dotnet install, got:\n%s", dockerfile)
	}
}

func TestInit_RubyBuildToolsScaffoldsPinnedDockerfile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "ruby"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: ruby") {
		t.Fatalf("config missing ruby build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: ruby") {
		t.Fatalf("Dockerfile missing build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman ruby-version:") {
		t.Fatalf("Dockerfile missing ruby-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN MISE_RUBY_COMPILE=false mise use -g --pin ruby@") {
		t.Fatalf("Dockerfile missing pinned ruby install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN gem install bundler -v 4.1.2\n") {
		t.Fatalf("Dockerfile missing bundler install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "\n# Base image: debian:bookworm-slim\nFROM debian@sha256:") {
		t.Fatalf("Dockerfile missing Debian base image, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, initMiseInstall) {
		t.Fatalf("Dockerfile missing pinned mise install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, " gh ") {
		t.Fatalf("Dockerfile missing gh shared package, got:\n%s", dockerfile)
	}

	promptData, err := os.ReadFile(filepath.Join(dir, ".sandman", "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	promptText := string(promptData)
	if want := prompt.DefaultPrompt(); promptText != want {
		t.Fatalf("prompt.md mismatch\nwant:\n%s\ngot:\n%s", want, promptText)
	}
}

func TestInit_DefaultsToRubyPresetForRubyRepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "Gemfile"), []byte("source 'https://rubygems.org'\ngem 'rails'\n"), 0644); err != nil {
		t.Fatalf("write Gemfile: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: ruby") {
		t.Fatalf("config missing ruby build_tools preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)
	if !strings.Contains(dockerfile, "# sandman build-tools: ruby") {
		t.Fatalf("Dockerfile missing ruby build-tools metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "# sandman ruby-version:") {
		t.Fatalf("Dockerfile missing ruby-version metadata, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN MISE_RUBY_COMPILE=false mise use -g --pin ruby@") {
		t.Fatalf("Dockerfile missing pinned ruby install, got:\n%s", dockerfile)
	}
	if !strings.Contains(dockerfile, "RUN gem install bundler -v 4.1.2\n") {
		t.Fatalf("Dockerfile missing bundler install, got:\n%s", dockerfile)
	}
}

func TestInit_ExplicitGenericOverridesRubyRepoHint(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "Gemfile"), []byte("source 'https://rubygems.org'\ngem 'rails'\n"), 0644); err != nil {
		t.Fatalf("write Gemfile: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}
}

func TestInit_RubyBuildToolsFlagHelpTextMentionsRuby(t *testing.T) {
	cmd := newInitCommandForTest(t)
	flag := cmd.Flags().Lookup("build-tools")
	if flag == nil {
		t.Fatalf("--build-tools flag missing")
	}
	if !strings.Contains(flag.Usage, "ruby") {
		t.Fatalf("--build-tools help text missing ruby, got: %q", flag.Usage)
	}
}

func TestInit_ExplicitGenericOverridesNodeRepoHint(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"demo","engines":{"node":"20"}}`), 0644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}
}

func TestInit_DefaultAgentFlagSelectsConfigPreset(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic", "--agent", "opencode"})
	installInitHostVersion(t, scaffold.DefaultBuiltInAgentVersion("opencode"))

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configData, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(configData), "build_tools: generic") {
		t.Fatalf("config missing generic build_tools preset, got:\n%s", configData)
	}
	if !strings.Contains(string(configData), "agent: opencode") {
		t.Errorf("config missing agent preset, got:\n%s", configData)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	if !strings.Contains(string(dockerfileData), "RUN npm install -g @opencode/cli@") {
		t.Errorf("Dockerfile missing opencode install, got:\n%s", dockerfileData)
	}
}

func TestInit_InfersToolVersionRepoWhenUnset(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	dockerfileData, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	if !strings.Contains(string(dockerfileData), "# sandman installed-agents: opencode") {
		t.Fatalf("expected installed-agents metadata, got:\n%s", dockerfileData)
	}
}

func TestInit_ExistingDirectoryPrompts(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatalf("create .sandman: %v", err)
	}

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetArgs([]string{"--build-tools", "generic"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when declining overwrite")
	}
}

func TestInit_ParallelReviewsFlagOverridesPersistedDefault(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantInYAML  string
		wantErr     bool
		errContains string
	}{
		{
			name:       "default persists 1",
			args:       []string{"--build-tools", "generic"},
			wantInYAML: "parallel_reviews: 1",
		},
		{
			name:       "explicit 8 persists 8",
			args:       []string{"--build-tools", "generic", "--parallel-reviews", "8"},
			wantInYAML: "parallel_reviews: 8",
		},
		{
			name:       "explicit 0 persists 1",
			args:       []string{"--build-tools", "generic", "--parallel-reviews", "0"},
			wantInYAML: "parallel_reviews: 1",
		},
		{
			name:       "sentinel -1 persists 1",
			args:       []string{"--build-tools", "generic", "--parallel-reviews", "-1"},
			wantInYAML: "parallel_reviews: 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			var out bytes.Buffer
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("error should contain %q, got %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatalf("read config.yaml: %v", err)
			}
			if !strings.Contains(string(data), tt.wantInYAML) {
				t.Fatalf("config.yaml missing %q, got:\n%s", tt.wantInYAML, data)
			}
		})
	}
}

func TestInit_ParallelFlagOverridesPersistedDefault(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantInYAML string
	}{
		{
			name:       "default persists 1",
			args:       []string{"--build-tools", "generic"},
			wantInYAML: "parallel: 1",
		},
		{
			name:       "explicit 8 persists 8",
			args:       []string{"--build-tools", "generic", "--parallel", "8"},
			wantInYAML: "parallel: 8",
		},
		{
			name:       "explicit 0 persists 1",
			args:       []string{"--build-tools", "generic", "--parallel", "0"},
			wantInYAML: "parallel: 1",
		},
		{
			name:       "sentinel -1 persists 1",
			args:       []string{"--build-tools", "generic", "--parallel", "-1"},
			wantInYAML: "parallel: 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			var out bytes.Buffer
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatalf("read config.yaml: %v", err)
			}
			if !strings.Contains(string(data), tt.wantInYAML) {
				t.Fatalf("config.yaml missing %q, got:\n%s", tt.wantInYAML, data)
			}
		})
	}
}

func TestInit_RetriesFlagOverridesPersistedDefault(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantInYAML  string
		wantErr     bool
		errContains string
	}{
		{
			name:       "default persists 3",
			args:       []string{"--build-tools", "generic"},
			wantInYAML: "retries: 3",
		},
		{
			name:       "explicit 5 persists 5",
			args:       []string{"--build-tools", "generic", "--retries", "5"},
			wantInYAML: "retries: 5",
		},
		{
			name:       "explicit 0 persists 0",
			args:       []string{"--build-tools", "generic", "--retries", "0"},
			wantInYAML: "retries: 0",
		},
		{
			name:       "sentinel -1 persists 3",
			args:       []string{"--build-tools", "generic", "--retries", "-1"},
			wantInYAML: "retries: 3",
		},
		{
			name:        "below sentinel rejected",
			args:        []string{"--build-tools", "generic", "--retries", "-2"},
			wantErr:     true,
			errContains: "retries",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			var out bytes.Buffer
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("error should contain %q, got %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatalf("read config.yaml: %v", err)
			}
			if !strings.Contains(string(data), tt.wantInYAML) {
				t.Fatalf("config.yaml missing %q, got:\n%s", tt.wantInYAML, data)
			}
		})
	}
}

func TestInit_RunIdleTimeoutFlagOverridesPersistedDefault(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantInYAML  string
		wantErr     bool
		errContains string
	}{
		{
			name:       "default persists 3600",
			args:       []string{"--build-tools", "generic"},
			wantInYAML: "run_idle_timeout: 3600",
		},
		{
			name:       "explicit 600 persists 600",
			args:       []string{"--build-tools", "generic", "--run-idle-timeout", "600"},
			wantInYAML: "run_idle_timeout: 600",
		},
		{
			name:       "explicit 0 persists 0",
			args:       []string{"--build-tools", "generic", "--run-idle-timeout", "0"},
			wantInYAML: "run_idle_timeout: 0",
		},
		{
			name:       "sentinel -1 persists 3600",
			args:       []string{"--build-tools", "generic", "--run-idle-timeout", "-1"},
			wantInYAML: "run_idle_timeout: 3600",
		},
		{
			name:        "below sentinel rejected",
			args:        []string{"--build-tools", "generic", "--run-idle-timeout", "-2"},
			wantErr:     true,
			errContains: "run_idle_timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			var out bytes.Buffer
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("error should contain %q, got %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatalf("read config.yaml: %v", err)
			}
			if !strings.Contains(string(data), tt.wantInYAML) {
				t.Fatalf("config.yaml missing %q, got:\n%s", tt.wantInYAML, data)
			}
		})
	}
}

func TestInit_ReviewTimeoutFlagPersistsExplicitValue(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	var out bytes.Buffer
	cmd := newInitCommandForTest(t)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"--build-tools", "generic", "--review-timeout", "600"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(data), "review_timeout: 600") {
		t.Fatalf("config.yaml missing explicit review timeout, got:\n%s", data)
	}
}

func TestInit_ReviewTimeoutRejectsValuesBelowMinimum(t *testing.T) {
	for _, value := range []string{"239", "0", "-1"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			cmd := newInitCommandForTest(t)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs([]string{"--build-tools", "generic", "--review-timeout", value})

			err := cmd.Execute()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), "review_timeout") {
				t.Fatalf("expected review_timeout error, got %v", err)
			}
		})
	}
}

func TestInit_ModelSettingsForEveryBuiltInAgent(t *testing.T) {
	for agent := range config.BuiltInAgentPresets {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			installInitHostVersion(t, scaffold.DefaultBuiltInAgentVersion(agent))
			cmd := NewInitCmd(WithHostVersion(hermeticHostVersion), WithAssetAvailable(hermeticAssetAvailable), WithReleaseChecksums(hermeticReleaseChecksums), WithHostAgentOnPath(hermeticHostAgentOnPath))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs([]string{"--build-tools", "generic", "--agent", agent, "--model", "implementation-model", "--variant", "high", "--review-model", "review-model", "--review-variant", "  low  "})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DefaultAgent != agent || cfg.Variant != "high" {
				t.Fatalf("init lost shared variant: agent=%q variant=%q", cfg.DefaultAgent, cfg.Variant)
			}
			if cfg.DefaultModel != "implementation-model" || cfg.DefaultReviewModel != "review-model" || cfg.ReviewVariant != "low" {
				t.Fatalf("init lost independent model settings: model=%q review_model=%q review_variant=%q", cfg.DefaultModel, cfg.DefaultReviewModel, cfg.ReviewVariant)
			}
		})
	}
}

func TestInit_IndependentReviewSettings(t *testing.T) {
	for agent := range config.BuiltInAgentPresets {
		for _, setting := range []string{"defaults", "model", "variant"} {
			t.Run(agent+"/"+setting, func(t *testing.T) {
				t.Chdir(t.TempDir())
				installInitHostVersion(t, scaffold.DefaultBuiltInAgentVersion(agent))
				cmd := NewInitCmd(WithHostVersion(hermeticHostVersion), WithAssetAvailable(hermeticAssetAvailable), WithReleaseChecksums(hermeticReleaseChecksums), WithHostAgentOnPath(hermeticHostAgentOnPath))
				cmd.SetOut(&bytes.Buffer{})
				cmd.SetIn(strings.NewReader(""))
				args := []string{"--build-tools", "generic", "--agent", agent}
				wantModel, wantVariant := config.DefaultModelForAgent(agent), ""
				if setting == "model" {
					args = append(args, "--review-model", "custom-review")
					wantModel = "custom-review"
				}
				if setting == "variant" {
					args = append(args, "--review-variant", "  high  ")
					wantVariant = "high"
				}
				cmd.SetArgs(args)
				if err := cmd.Execute(); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load(filepath.Join(".sandman", "config.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				if cfg.DefaultModel != config.DefaultModelForAgent(agent) || cfg.Variant != "" || cfg.DefaultReviewModel != wantModel || cfg.ReviewVariant != wantVariant {
					t.Fatalf("unexpected model settings: implementation=%q/%q review=%q/%q", cfg.DefaultModel, cfg.Variant, cfg.DefaultReviewModel, cfg.ReviewVariant)
				}
			})
		}
	}
}

func TestInit_ReviewSettingsPreserveExistingConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	for i, input := range []string{"", "y\n"} {
		cmd := newInitCommandForTest(t)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetIn(strings.NewReader(input))
		model, variant, reviewModel, reviewVariant := "original", "high", "original-review", "low"
		if i == 1 {
			model, variant, reviewModel, reviewVariant = "replacement", "low", "replacement-review", "high"
		}
		cmd.SetArgs([]string{"--build-tools", "generic", "--model", model, "--variant", variant, "--review-model", reviewModel, "--review-variant", reviewVariant})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(filepath.Join(".sandman", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultModel != "original" || cfg.Variant != "high" || cfg.DefaultReviewModel != "original-review" || cfg.ReviewVariant != "low" {
		t.Fatalf("preserved config changed: implementation=%q/%q review=%q/%q", cfg.DefaultModel, cfg.Variant, cfg.DefaultReviewModel, cfg.ReviewVariant)
	}
}

// runInitInstallAgents runs `sandman init --build-tools generic` with args in a
// fresh directory and returns the directory, its stderr and the error.
func runInitInstallAgents(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	t.Chdir(dir)
	cmd := newInitCommandForTest(t)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(append([]string{"--build-tools", "generic"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func TestInit_InstallAgentsFlagIsRepeatableAndCommaSeparated(t *testing.T) {
	for name, args := range map[string][]string{
		"comma separated": {"--agent", "opencode", "--install-agents", "opencode,claude"},
		"repeated":        {"--agent", "opencode", "--install-agents", "opencode", "--install-agents", "claude"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			out, err := runInitInstallAgents(t, dir, args...)
			if err != nil {
				t.Fatalf("init: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			dockerfile := string(data)
			for _, want := range []string{
				"# sandman installed-agents: opencode, claude\n",
				"RUN npm install -g @opencode/cli@",
				"RUN npm install -g @anthropic-ai/claude-code@",
			} {
				if !strings.Contains(dockerfile, want) {
					t.Errorf("Dockerfile missing %q:\n%s", want, dockerfile)
				}
			}
			if strings.Contains(dockerfile, "default-agent") {
				t.Errorf("Dockerfile must not carry a default-agent header:\n%s", dockerfile)
			}
			if !strings.Contains(out, "Agents:") || !strings.Contains(out, "@anthropic-ai/claude-code@") {
				t.Errorf("init summary does not list both agents:\n%s", out)
			}
			cfg, err := config.Load(filepath.Join(dir, ".sandman", "config.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DefaultAgent != "opencode" {
				t.Errorf("--agent keeps meaning the default agent: agent = %q", cfg.DefaultAgent)
			}
		})
	}
}

func TestInit_InstallAgentsWithoutTheAgentWritesNothing(t *testing.T) {
	dir := t.TempDir()
	_, err := runInitInstallAgents(t, dir, "--agent", "opencode", "--install-agents", "claude")
	if err == nil || !strings.Contains(err.Error(), `agent "opencode"`) || !strings.Contains(err.Error(), "--install-agents") {
		t.Fatalf("error = %v, want the missing default agent named", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".sandman")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused init wrote .sandman: %v", statErr)
	}
}

func TestInitViaRoot_InstallsTheAgentsFoundOnTheHostPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	installInitHostVersion(t, "2.1.2")
	deps := newTestDeps(t)
	deps.HostAgentOnPath = func(binary string) bool { return binary == "claude" }
	rootCmd := NewRootCmd(deps)
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetIn(strings.NewReader(""))
	rootCmd.SetArgs([]string{"init", "--build-tools", "generic"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("init: %v\n%s", err, buf.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# sandman installed-agents: opencode, claude\n") {
		t.Fatalf("a host with claude on the PATH installs it too:\n%s", data)
	}
}
