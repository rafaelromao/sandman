package scaffold

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/rafaelromao/sandman/internal/agentquota"
	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/opencode"
	"github.com/rafaelromao/sandman/internal/paths"
	"github.com/rafaelromao/sandman/internal/prompt"
)

// probeOpencodeVersion is a package-level seam for the opencode
// host-version probe. Production wires it to opencode.VersionProbe,
// which shells `opencode --version` at init time; tests override it
// to assert the opencode host-pinning behavior without depending on
// the user's actual installed opencode.
var probeOpencodeVersion = opencode.VersionProbe

var sharedVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

var defaultHostVersionProbe = probeSharedToolVersion

// defaultHostAgentOnPath is the production PATH lookup behind
// Scaffolder.HostAgentOnPath. Tests replace it so ordinary runs never depend
// on the CLIs installed on the machine.
var defaultHostAgentOnPath = func(binary string) bool {
	_, err := exec.LookPath(binary)
	return err == nil
}

func (s *Scaffolder) hostAgentOnPath(binary string) bool {
	if s.HostAgentOnPath != nil {
		return s.HostAgentOnPath(binary)
	}
	return defaultHostAgentOnPath(binary)
}

func (s *Scaffolder) hostSharedVersion(tool, fallback string) string {
	probe := s.HostVersion
	if probe == nil {
		probe = defaultHostVersionProbe
	}
	version, err := probe(tool)
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if err != nil || !sharedVersionPattern.MatchString(version) {
		return fallback
	}
	if tool == "rtk" && !versionAtLeast(version, "1.3.0") {
		return fallback
	}
	// Every preset recipe installs its toolchain with mise, and the bundled mise
	// is the release they were validated with. An older host mise can lack a
	// backend a recipe uses: mise 2024.12.14 has no core dotnet backend, so
	// `mise use -g --pin dotnet@<any SDK>` fails with "asdf plugin dotnet is not
	// installed", whichever SDK was selected. A newer one is accepted.
	if tool == "mise" && !versionAtLeast(version, strings.TrimPrefix(fallback, "v")) {
		return fallback
	}
	return "v" + version
}

const defaultBuildToolsPreset = "generic"

const goBuildToolsPreset = "go"

const dotnetBuildToolsPreset = "dotnet"

const nodeBuildToolsPreset = "node"

const pythonBuildToolsPreset = "python"

const elixirBuildToolsPreset = "elixir"

const rubyBuildToolsPreset = "ruby"

const rustBuildToolsPreset = "rust"

const javaBuildToolsPreset = "java"

const DefaultMISEVersion = "v2026.5.8"

const DefaultRTKVersion = "v1.3.0"

// DefaultCorepackVersion is installed with npm on Node releases that no longer
// bundle corepack, so the pin stays exact (ADR-0007).
const DefaultCorepackVersion = "0.36.0"

const DefaultGocognitVersion = "v1.2.1"

const DefaultGocycloVersion = "v0.6.0"

const DefaultRadonVersion = "6.0.1"

const DefaultESLintVersion = "10.8.0"

const DefaultCredoVersion = "1.7.19"

// minElixirVersionForCredo is the oldest Elixir the bundled Credo supports: its
// hex.pm release declares `elixir: ">= 1.13.0"`. A host Elixir below it would
// build an image whose Credo install fails. Raise it with DefaultCredoVersion.
const minElixirVersionForCredo = "1.13.0"

const DefaultFlogVersion = "4.9.4"

const DefaultPMDVersion = "7.27.0"

const DefaultCrap4DotnetVersion = "0.1.1"

// Analyzer version floors. Analyzers are only provisioned when the resolved
// toolchain version clears the floor; below it the metadata line and install
// command both omit the analyzer and the reviewer falls back to manual
// assessment.
const (
	minGoVersionForGocognit       = "1.24.0"
	minDotnetVersionForDotnetCrap = "8.0"
	// First .NET SDK line that works on the image (Debian 12: ICU 72, OpenSSL
	// 3). .NET Core 3.1 aborts at `dotnet --version` ("Couldn't find a valid
	// ICU package installed on the system"), and .NET 5 passes that but aborts
	// at `dotnet new console` ("No usable version of libssl was found") because
	// it needs OpenSSL 1.x. 6.0.100, the first release of its line, and later
	// create, build and run a project.
	minDotnetVersionOnBookworm = "6.0"
	// First Erlang/OTP release whose TLS client accepts the certificate
	// builds.hex.pm serves, so `mix local.hex` works. OTP 27.2.1 fails it
	// (`unsupported_certificate`); 27.2.2 through 29.1.2 pass. mise's build
	// catalog has a checksummed record from 27.2.1, so the catalog alone does
	// not exclude it.
	minOTPVersionForHex = "27.2.2"
	// First stable Rust whose toolchain ships both components the Rust recipe
	// adds with `rustup component add rustfmt clippy`: 1.28 to 1.30 fail with
	// "toolchain does not contain component 'rustfmt'" (checked with rustup).
	minRustVersionForComponents = "1.31.0"
	// The Go recipe always installs gocyclo with `go install <module>@<version>`
	// (Go 1.16+), and gocyclo v0.6.0 itself declares Go 1.18.
	minGoVersionForGocyclo = "1.18"
	// First Node release that no longer ships corepack.
	minNodeVersionWithoutCorepack = "25"
)

// DefaultNodeLTSVersion returns the Node.js LTS version from the bundled version catalog.
// This is used by e2e tests to assert the resolved version matches the catalog pin
// without hardcoding a version literal in the test.
func DefaultNodeLTSVersion() string {
	return bundledNodeVersionCatalog["lts"]
}

// Options configures the scaffolding behavior.
type Options struct {
	BuildTools  string // --build-tools override
	ToolVersion string // --tool-version override
	Agent       string // --agent override
	// InstallAgents is the --install-agents set: the built-in agents the image
	// installs. Empty derives the set from the existing Dockerfile header, the
	// host PATH and the configured agents. An explicit set must contain the
	// agent and the review agent.
	InstallAgents   []string
	Model           string // --model override
	Variant         string // --variant override
	ReviewModel     string // --review-model override
	ReviewVariant   string // --review-variant override
	Parallel        int    // --parallel override (-1 = use config default)
	ParallelReviews int    // --parallel-reviews override (-1 = use config default)
	ReviewCommand   string // --review-command override
	// BaseBranch is the --base-branch override. Empty uses the repository's
	// default branch (origin/HEAD), then main, for a new config and keeps a
	// preserved config's value.
	BaseBranch     string
	Retries        *int // --retries override; nil = use config.DefaultRetries
	RunIdleTimeout *int // --run-idle-timeout override; nil = use config.DefaultRunIdleTimeout
	ReviewTimeout  *int // --review-timeout override; nil = use config.DefaultReviewTimeout
	// CACerts holds the --ca-cert values: PEM paths, CACertAuto, or
	// CACertNone. Empty keeps the trusted certificates already in
	// .sandman/certs/.
	CACerts []string
	// OfferStatusLabels asks whether to enable the opt-in `status_labels`
	// setting. The scaffolder calls it at most once, after every other prompt,
	// and only when the config does not already set the key (a preserved
	// config that answers it either way is never re-asked). A true answer
	// writes `status_labels: true`; false, an error, or a nil function writes
	// nothing, so the default stays off.
	OfferStatusLabels func() (bool, error)
	Writer            io.Writer
	DiagnosticWriter  io.Writer
	// WarningWriter receives one-line warnings init always shows, such as an
	// unsupported host agent. Nil drops them.
	WarningWriter io.Writer
}

// BuildToolsPreset describes a scaffold-time recipe for the container image.
type BuildToolsPreset struct {
	Name           string
	BaseImage      string // tag, kept in the Dockerfile as a comment
	BaseDigest     string // digest the image is built from
	SharedPackages []string
	ExtraPackages  []string
	MiseVersion    string
	RTKVersion     string
}

// Prompter asks the user for confirmation or selection interactively.
type Prompter interface {
	Confirm(msg string) (bool, error)
	Select(msg string, options []string) (string, error)
}

// KnownAgents is the sorted list of built-in agent preset keys.
var KnownAgents = func() []string {
	agents := make([]string, 0, len(config.BuiltInAgentPresets))
	for name := range config.BuiltInAgentPresets {
		agents = append(agents, name)
	}
	sort.Strings(agents)
	return agents
}()

// sharedPackages is the baseline apt package set installed for every
// BuildToolsPreset. All entries of builtInBuildToolsPresets reference this
// slice; do not mutate it in place or the change will leak across presets.
var sharedPackages = []string{
	"bash",
	"build-essential",
	"ca-certificates",
	"curl",
	"file",
	"fontconfig",
	"fonts-liberation",
	"gh",
	"git",
	"jq",
	"nodejs",
	"npm",
	"openssh-client",
	"python3",
	"python3-pip",
	"ripgrep",
	"unzip",
	"xz-utils",
	"yq",
}

var builtInBuildToolsPresets = map[string]BuildToolsPreset{
	defaultBuildToolsPreset: {
		Name:           defaultBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	goBuildToolsPreset: {
		Name:           goBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	dotnetBuildToolsPreset: {
		Name:           dotnetBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	nodeBuildToolsPreset: {
		Name:           nodeBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	pythonBuildToolsPreset: {
		Name:           pythonBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	elixirBuildToolsPreset: {
		Name:           elixirBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		ExtraPackages:  []string{"libncurses-dev"},
		MiseVersion:    DefaultMISEVersion,
	},
	rubyBuildToolsPreset: {
		Name:           rubyBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		ExtraPackages:  []string{"libffi-dev", "libssl-dev", "libyaml-dev", "zlib1g-dev"},
		MiseVersion:    DefaultMISEVersion,
	},
	rustBuildToolsPreset: {
		Name:           rustBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
	javaBuildToolsPreset: {
		Name:           javaBuildToolsPreset,
		BaseImage:      bookwormSlimTag,
		BaseDigest:     bookwormSlimDigest,
		SharedPackages: sharedPackages,
		MiseVersion:    DefaultMISEVersion,
	},
}

// DefaultBuiltInAgentVersion returns the latest bundled version pin for a built-in agent.
func DefaultBuiltInAgentVersion(agent string) string {
	versions := builtInAgentVersionCatalog[agent]
	if len(versions) == 0 {
		return ""
	}
	return versions[0]
}

var KnownBuildToolsPresets = func() []string {
	presets := make([]string, 0, len(builtInBuildToolsPresets))
	for name := range builtInBuildToolsPresets {
		presets = append(presets, name)
	}
	sort.Strings(presets)
	return presets
}()

var builtInAgentVersionCatalog = map[string][]string{
	"opencode": {"2.5.1"},
	// 2.1.277 is the floor: the first Claude Code release that reads
	// AGENTS.md natively.
	"claude": {"2.1.348"},
}

// agentInstaller holds the per-agent facts the scaffold needs to install a
// built-in agent preset into a generated Dockerfile. The scaffold package
// cannot depend on the run loop, so per-agent data lives in this registry
// instead of behind the batch package's agent strategy seam.
type agentInstaller struct {
	// binary is the executable the agent installs, which `init` looks for on
	// the host PATH to decide which agents the image installs.
	binary string
	// packageName is the npm package that provides the agent CLI.
	packageName string
	// probeHostVersion returns the agent version installed on the host, or
	// is nil when init always pins the catalog head.
	probeHostVersion func() (string, error)
	validateVersion  func(string) error
	// retiredHostWarning returns a one-line warning when the host version
	// belongs to a generation the preset no longer supports. init then pins
	// the catalog version instead of the host's.
	retiredHostWarning func(hostVersion string) string
	hostTool           string
	minHostVersion     string
	hostMajor          string
	parseHostVersion   func([]string) (string, error)
}

// InstallCommand renders the Dockerfile instruction that installs version.
func (i agentInstaller) InstallCommand(version string) string {
	return fmt.Sprintf("RUN npm install -g %s@%s\n", i.packageName, version)
}

// InstallName is the package name shown in the init summary.
func (i agentInstaller) InstallName() string {
	return i.packageName
}

// ProbeHostVersion returns the host-installed agent version when the agent
// has a probe and the probe succeeds.
func (i agentInstaller) ProbeHostVersion() (string, bool) {
	if i.probeHostVersion == nil {
		return "", false
	}
	version, err := i.probeHostVersion()
	if err != nil || version == "" {
		return "", false
	}
	return version, true
}

// agentInstallers maps each built-in agent preset to its installer.
var agentInstallers = map[string]agentInstaller{
	"opencode": {
		binary:      "opencode",
		packageName: "@opencode/cli",
		// Late-bound so tests can replace probeOpencodeVersion.
		probeHostVersion: func() (string, error) { return probeOpencodeVersion() },
		validateVersion: func(version string) error {
			if !strings.HasPrefix(version, "2.") {
				return fmt.Errorf("unsupported OpenCode version %q: the opencode preset requires OpenCode V2; install @opencode/cli@%s and retry init", version, DefaultBuiltInAgentVersion("opencode"))
			}
			return nil
		},
		retiredHostWarning: func(hostVersion string) string {
			if !strings.HasPrefix(hostVersion, "1.") {
				return ""
			}
			return fmt.Sprintf("warning: host OpenCode is v1 (%s), which is no longer supported; the image pins @opencode/cli@%s, and worktree runs need OpenCode v2 on the host", hostVersion, DefaultBuiltInAgentVersion("opencode"))
		},
	},

	"claude": {
		binary:         "claude",
		packageName:    "@anthropic-ai/claude-code",
		hostTool:       "claude",
		minHostVersion: "2.1.277",
		hostMajor:      "2.",
		parseHostVersion: func(fields []string) (string, error) {
			if len(fields) < 3 || fields[1] != "(Claude" || fields[2] != "Code)" {
				return "", fmt.Errorf("unrecognized claude version")
			}
			return fields[0], nil
		},
	},
}

var bundledGoVersionCatalog = map[string]string{
	"latest":      "1.27.5",
	"1.27":        "1.27.5",
	"1.26":        "1.26.12",
	"1.25":        "1.25.14",
	"1.24":        "1.24.13",
	"prefix:1.20": "1.20.14",
}

func BundledGoVersionLatest() string {
	return bundledGoVersionCatalog["latest"]
}

var bundledNodeVersionCatalog = map[string]string{
	"latest": "24.2.0",
	"lts":    "22.16.0",
	"24":     "24.2.0",
	"22":     "22.16.0",
	"20":     "20.19.0",
	"18":     "18.20.8",
}

var bundledPythonVersionCatalog = map[string]string{
	"latest": "3.13.3",
	"3.14":   "3.14.3",
	"3.13":   "3.13.3",
	"3.12":   "3.12.9",
	"3.11":   "3.11.11",
	"3.10":   "3.10.16",
	"3.9":    "3.9.21",
}

func BundledPythonVersion(selector string) string {
	if v, ok := bundledPythonVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

func DefaultPythonLTSVersion() string {
	latest := BundledPythonVersion("latest")
	if latest == "" {
		return ""
	}
	parts := strings.Split(latest, ".")
	if len(parts) < 2 {
		return ""
	}
	major := parts[0]
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return ""
	}
	minor--
	if minor < 0 {
		return ""
	}
	ltsSelector := fmt.Sprintf("%s.%d", major, minor)
	return BundledPythonVersion(ltsSelector)
}

var bundledDotnetVersionCatalog = map[string]string{
	"latest": "10.0.100",
	"lts":    "8.0.416",
	"10":     "10.0.100",
	"10.0":   "10.0.100",
	"9":      "9.0.203",
	"9.0":    "9.0.203",
	"8":      "8.0.416",
	"8.0":    "8.0.416",
	"7":      "7.0.410",
	"7.0":    "7.0.410",
	"6":      "6.0.428",
	"6.0":    "6.0.428",
}

func BundledDotnetVersion(selector string) string {
	if v, ok := bundledDotnetVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

func BundledRustVersion(selector string) string {
	if v, ok := bundledRustVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

func BundledJavaVersion(selector string) string {
	if v, ok := bundledJavaVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

var bundledElixirVersionCatalog = map[string]string{
	"latest": "1.20.2-otp-29",
	"lts":    "1.18.4-otp-28",
	"1.20":   "1.20.2-otp-29",
	"1.19":   "1.19.5-otp-28",
	"1.18":   "1.18.4-otp-28",
	"1.17":   "1.17.3-otp-27",
	"1.16":   "1.16.3-otp-26",
	"1.15":   "1.15.8-otp-26",
}

func BundledElixirVersion(selector string) string {
	if v, ok := bundledElixirVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

var bundledRubyVersionCatalog = map[string]string{
	"latest": "3.4.5",
	"lts":    "3.3.8",
	"3.4":    "3.4.5",
	"3.3":    "3.3.8",
	"3.2":    "3.2.8",
	"3.1":    "3.1.7",
}

func BundledRubyVersion(selector string) string {
	if v, ok := bundledRubyVersionCatalog[strings.ToLower(selector)]; ok {
		return v
	}
	return ""
}

var bundledRustVersionCatalog = map[string]string{
	"latest":  "1.96.1",
	"lts":     "1.95.0",
	"stable":  "1.96.1",
	"beta":    "1.96.1",
	"nightly": "1.96.1",
	"1.96":    "1.96.1",
	"1.96.1":  "1.96.1",
	"1.96.0":  "1.96.0",
	"1.95":    "1.95.0",
	"1.95.0":  "1.95.0",
	"1.94":    "1.94.0",
	"1.94.0":  "1.94.0",
}

var bundledJavaVersionCatalog = map[string]string{
	"latest":  "21.0.2",
	"lts":     "17.0.10",
	"21":      "21.0.2",
	"21.0":    "21.0.2",
	"21.0.2":  "21.0.2",
	"17":      "17.0.10",
	"17.0":    "17.0.10",
	"17.0.10": "17.0.10",
	"11":      "11.0.22",
	"11.0":    "11.0.22",
	"11.0.22": "11.0.22",
	"8":       "8.0.412",
	"8.0":     "8.0.412",
	"8.0.412": "8.0.412",
}

// bundledElixirOTPMap pairs each cataloged Elixir major.minor with the
// Erlang/OTP release that ships with it. deriveErlangOTPFromElixir uses
// it as the offline fallback when the resolved Elixir version lacks the
// `-otp-<NN>` suffix (e.g. user-supplied `~> 1.18` or older non-tagged
// versions).
var bundledElixirOTPMap = map[string]string{
	"1.20": "29",
	"1.19": "28",
	"1.18": "28",
	"1.17": "27",
	"1.16": "26",
	"1.15": "26",
}

const bundledElixirDefaultOTP = "29"

// nodeVersionSelectorPattern finds the version inside a Node selector such as
// ">=20" or "^22.1.0"; nodeVersionPattern accepts only a whole version.
var nodeVersionSelectorPattern = regexp.MustCompile(`\d+(?:\.\d+){0,2}`)

var nodeVersionPattern = regexp.MustCompile(`^\d+(?:\.\d+){0,2}$`)

// rustVersionSelectorPattern accepts a whole rustup toolchain name,
// <channel>[-<date>][-<host>]: the channel is stable, beta, nightly or a
// version with an optional beta prerelease (1.77, 1.77.0, 1.78.0-beta.2), the
// date is YYYY-MM-DD and the host is a full or partial target triple
// (x86_64-unknown-linux-gnu, msvc).
var rustVersionSelectorPattern = regexp.MustCompile(`^(?:stable|beta|nightly|\d+(?:\.\d+){0,2}(?:-beta(?:\.\d+)?)?)(?:-\d{4}-\d{2}-\d{2})?(?:-[0-9A-Za-z_]+)*$`)

var javaVersionSelectorPattern = regexp.MustCompile(`^\d+(\.\d+){0,2}(\+\d+)?$`)

var elixirVersionPattern = regexp.MustCompile(`(\d+)\.(\d+)`)

// Scaffolder creates the .sandman/ directory and its files.
//
// Gitignore and GitOps are optional collaborators that issue #2148 routes
// through. Zero values select the production defaults
// (NewDefaultGitignoreRuleWriter, NewDefaultGitOps). Tests can substitute
// fakes to assert behavior without touching disk or invoking a real git
// binary.
//
// HooksDir overrides the directory where Scaffold installs per-repo git
// hooks (e.g. pre-commit). Production zero-value wiring derives it from
// GitOps (when GitOps confirms the repo). Tests inject a tmp directory
// to assert hook content without an actual git worktree.
type Scaffolder struct {
	Gitignore GitignoreRuleWriter
	GitOps    GitOps
	HooksDir  string
	// TLSTrust is the host trust seam for `--ca-cert auto`; the zero value
	// probes the real download hosts with the host's trust store.
	TLSTrust TLSTrust
	// HostVersion returns a validated host tool version. Nil uses host probes.
	HostVersion func(tool string) (string, error)
	// HostAgentOnPath reports whether a built-in agent's CLI is on the host
	// PATH, which `init` without --install-agents installs into the image.
	// Nil looks the binary up on the real PATH.
	HostAgentOnPath func(binary string) bool
	// AssetAvailable reports whether a release asset exists at a URL. A host
	// Elixir/OTP pair is used only when the builds the Dockerfile would install
	// for it are confirmed; an error or false keeps the bundled pin. Nil asks
	// the real server with one bounded request.
	AssetAvailable func(url string) (bool, error)
	// ReleaseChecksums returns the SHA-256 checksum GitHub publishes for each of
	// the given files of one release. A host mise, RTK or PMD is used only when
	// every file the Dockerfile downloads for it has one; an error keeps the
	// bundled pin. Nil asks GitHub with one bounded request.
	ReleaseChecksums func(urls []string) ([]string, error)
}

// resolveGitignore returns the configured GitignoreRuleWriter, falling
// back to the production default.
func (s *Scaffolder) resolveGitignore() GitignoreRuleWriter {
	if s.Gitignore != nil {
		return s.Gitignore
	}
	return NewDefaultGitignoreRuleWriter()
}

// resolveGitOps returns the configured GitOps, falling back to the
// production default.
func (s *Scaffolder) resolveGitOps() GitOps {
	if s.GitOps != nil {
		return s.GitOps
	}
	return NewDefaultGitOps()
}

// resolveHooksDir returns the configured HooksDir, falling back to the
// production default of `<repoRoot>/.git/hooks`.
func (s *Scaffolder) resolveHooksDir(repoRoot string) string {
	if s.HooksDir != "" {
		return s.HooksDir
	}
	return filepath.Join(repoRoot, ".git", "hooks")
}

// Scaffold writes config.yaml, Dockerfile, and prompt.md into .sandman/.
func (s *Scaffolder) Scaffold(repoRoot string, opts Options, p Prompter) error {
	layout := paths.NewLayout(&config.Config{}, repoRoot)
	sandmanDir := layout.SandmanDir
	preserveConfig := false
	var preserved *config.Config
	configPath := layout.ConfigPath()
	if _, err := os.Stat(configPath); err == nil {
		if existing, err := config.Load(configPath); err == nil {
			preserveConfig = true
			preserved = existing
		} else if !errors.Is(err, config.ErrBreakingContract) {
			return fmt.Errorf("load config.yaml: %w", err)
		} else {
			ok, err := p.Confirm("Existing config.yaml is incompatible with the current config contract. Replace it?")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("init cancelled")
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat config.yaml: %w", err)
	}

	if info, err := os.Stat(sandmanDir); err == nil && info.IsDir() {
		ok, err := p.Confirm("Directory .sandman/ already exists. Overwrite?")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("init cancelled")
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("stat .sandman: %w", err)
	}

	// Resolve trusted CA certificates before the first write so invalid
	// input leaves an existing scaffold untouched.
	caCerts, err := s.resolveCACerts(sandmanDir, opts.CACerts)
	if err != nil {
		return err
	}

	defaultAgent, err := s.resolveDefaultAgent(opts, preserved)
	if err != nil {
		return err
	}
	reviewAgent := resolveReviewAgent(defaultAgent, preserved)
	installedAgents, err := s.resolveInstalledAgents(opts, defaultAgent, reviewAgent, layout.DockerfilePath())
	if err != nil {
		return err
	}
	if err := validateInitAgentModels(defaultAgent, reviewAgent, opts, preserved, installedAgents); err != nil {
		return err
	}
	installs := make([]agentInstall, 0, len(installedAgents))
	for _, agent := range installedAgents {
		install, err := s.resolveAgentInstall(agent, opts.WarningWriter)
		if err != nil {
			return err
		}
		installs = append(installs, install)
	}

	if err := os.MkdirAll(sandmanDir, 0755); err != nil {
		return fmt.Errorf("create .sandman: %w", err)
	}
	if caCerts.replace {
		if err := writeCACertDir(caCertsDir(sandmanDir), caCerts.certs); err != nil {
			return err
		}
	}

	preset, err := s.resolveBuildToolsPreset(repoRoot, opts, p)
	if err != nil {
		return err
	}
	preset.MiseVersion = s.hostSharedVersion("mise", DefaultMISEVersion)
	preset.RTKVersion = s.hostSharedVersion("rtk", DefaultRTKVersion)

	toolchain, err := s.resolveToolchainVersions(preset.Name, repoRoot, opts.ToolVersion, p)
	if err != nil {
		return err
	}
	goVersion, dotnetVersion, nodeVersion := toolchain.goVersion, toolchain.dotnetVersion, toolchain.nodeVersion
	pythonVersion, elixirVersion, erlangVersion := toolchain.pythonVersion, toolchain.elixirVersion, toolchain.erlangVersion
	rubyVersion, rustVersion, javaVersion := toolchain.rubyVersion, toolchain.rustVersion, toolchain.javaVersion

	parallel := config.DefaultParallel
	if opts.Parallel > 0 {
		parallel = opts.Parallel
	}
	reviewParallel := config.DefaultReviewParallel
	if opts.ParallelReviews > 0 {
		reviewParallel = opts.ParallelReviews
	}
	model := opts.Model
	if model == "" {
		model = config.DefaultModelForAgent(defaultAgent)
	}
	reviewModel := opts.ReviewModel
	if reviewModel == "" {
		reviewModel = config.DefaultModelForAgent(defaultAgent)
	}

	retries, err := resolveRetries(opts.Retries)
	if err != nil {
		return err
	}
	runIdleTimeout, err := resolveRunIdleTimeout(opts.RunIdleTimeout)
	if err != nil {
		return err
	}
	reviewTimeout, err := resolveReviewTimeout(opts.ReviewTimeout)
	if err != nil {
		return err
	}
	// Review runs default to the same agent as implementation runs, with that
	// agent's own default model.
	cfg := &config.Config{
		DefaultAgent:          defaultAgent,
		DefaultModel:          model,
		Variant:               strings.TrimSpace(opts.Variant),
		DefaultReviewAgent:    defaultAgent,
		DefaultReviewModel:    reviewModel,
		ReviewVariant:         strings.TrimSpace(opts.ReviewVariant),
		BuildTools:            preset.Name,
		ReviewCommand:         effectiveReviewCommand(opts.ReviewCommand),
		DefaultParallel:       parallel,
		DefaultReviewParallel: reviewParallel,
		StartDelay:            config.DefaultStartDelay,
		RunIdleTimeout:        runIdleTimeout,
		ReviewTimeout:         reviewTimeout,
		Retries:               retries,
		ContainerCapacity:     config.DefaultContainerCapacity,
		MaxContainers:         config.DefaultMaxContainers,
		WorktreeDir:           config.DefaultWorktreeDir,
		Sandbox:               config.DefaultSandbox,
		Git: config.GitConfig{
			BaseBranch: s.resolveBaseBranch(repoRoot, opts),
		},
	}

	// The opt-in is the last question init asks, so scripted answers to the
	// earlier prompts keep their meaning.
	enableStatusLabels := wantsStatusLabels(opts, preserved)
	if enableStatusLabels && !preserveConfig {
		enabled := true
		cfg.StatusLabels = &enabled
	}

	configUpdate := ""
	if !preserveConfig {
		if err := config.Save(configPath, cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	} else {
		if opts.Agent != "" {
			configUpdate, err = switchPreservedAgent(configPath, preserved, defaultAgent, opts.Model)
			if err != nil {
				return err
			}
		}
		var baseUpdate string
		baseUpdate, err = setPreservedBaseBranch(configPath, preserved, opts.BaseBranch)
		if err != nil {
			return err
		}
		configUpdate += baseUpdate
		if enableStatusLabels {
			var statusLabelsUpdate string
			statusLabelsUpdate, err = enablePreservedStatusLabels(configPath, preserved)
			if err != nil {
				return err
			}
			configUpdate += statusLabelsUpdate
		}
	}

	dockerfile := s.renderBuildToolsDockerfile(preset, installs, goVersion, dotnetVersion, nodeVersion, pythonVersion, elixirVersion, erlangVersion, rubyVersion, rustVersion, javaVersion, caCertFingerprints(caCerts.certs))
	dockerfilePath := layout.DockerfilePath()
	if err := atomicfs.WriteAtomic(dockerfilePath, []byte(dockerfile), 0644); err != nil {
		return fmt.Errorf("write Dockerfile: %w", err)
	}

	promptPath := layout.PromptPath()
	if err := atomicfs.WriteAtomic(promptPath, []byte(prompt.DefaultPrompt()), 0644); err != nil {
		return fmt.Errorf("write prompt.md: %w", err)
	}

	if err := s.materializeReviewPrompts(layout); err != nil {
		return err
	}
	if err := writeIfMissing(layout.AgentQuotaPath(), []byte(agentquota.DefaultMarkdown())); err != nil {
		return fmt.Errorf("write agent-quota.md: %w", err)
	}

	if err := s.resolveGitignore().EnsureRule(repoRoot, ".sandman/"); err != nil {
		return fmt.Errorf("ensure .sandman/ in .gitignore: %w", err)
	}

	if err := installPreCommitHook(s.resolveHooksDir(repoRoot), opts.DiagnosticWriter); err != nil {
		return fmt.Errorf("install pre-commit hook: %w", err)
	}

	gitOps := s.resolveGitOps()
	if gitOps.IsRepo(repoRoot) {
		if err := gitOps.Untrack(repoRoot, layout.SandmanDir); err != nil {
			return fmt.Errorf("untrack .sandman/ from index: %w", err)
		}
	}

	scaffoldedFiles := []string{
		".sandman/config.yaml",
		".sandman/Dockerfile",
		".sandman/prompt.md",
		".sandman/reviews/review-prompt.md",
		".sandman/reviews/quality-rules.md",
		".sandman/agent-quota.md",
	}
	if len(caCerts.certs) > 0 {
		scaffoldedFiles = append(scaffoldedFiles, ".sandman/certs/")
	}
	summary := s.formatInitSummary(
		preset.Name,
		installs,
		goVersion,
		dotnetVersion,
		nodeVersion,
		pythonVersion,
		elixirVersion,
		erlangVersion,
		rubyVersion,
		rustVersion,
		javaVersion,
		scaffoldedFiles,
		"~/.agents/skills/sandman/",
	)
	w := opts.Writer
	if w == nil {
		w = io.Discard
	}
	fmt.Fprint(w, caCerts.report+configUpdate+summary)
	// Generated review prompts were upgraded above; a customization that
	// lacks the review contract would make every review launch fail.
	if body, err := os.ReadFile(layout.ReviewPromptPath()); err == nil {
		if missing := prompt.ReviewPromptGaps(string(body)); len(missing) > 0 {
			fmt.Fprintf(w, "\nWarning: %v\n", &prompt.IncompatibleReviewPromptError{Path: layout.ReviewPromptPath(), Missing: missing})
		}
	}

	return nil
}

// materializeReviewPrompts writes the static PR review prompt and the
// quality rules to .sandman/reviews/. Both files are materialised at init
// time (not on first daemon use) so the user can edit them before any
// review runs. Existing files are left untouched to respect user edits,
// except for the exact prior generated review prompt which is upgraded.
func (s *Scaffolder) materializeReviewPrompts(layout paths.Layout) error {
	reviewsDir := layout.ReviewsDir()
	if err := os.MkdirAll(reviewsDir, 0755); err != nil {
		return fmt.Errorf("create reviews dir: %w", err)
	}
	if err := writeReviewPrompt(layout.ReviewPromptPath()); err != nil {
		return err
	}
	if err := writeIfMissing(layout.QualityRulesPath(), []byte(prompt.DefaultQualityRules())); err != nil {
		return err
	}
	return nil
}

func writeReviewPrompt(path string) error {
	return writeReviewPromptIfLegacy(path, prompt.IsLegacyDefaultPRReviewPrompt)
}

func writeReviewPromptIfLegacy(path string, isLegacy func([]byte) bool) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || isLegacy(data) {
		return atomicfs.WriteAtomic(path, []byte(prompt.DefaultPRReviewPrompt()), 0644)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

// writeIfMissing writes data to path via a temp file + rename only if no
// file already exists at path. If the file exists, the existing content
// is preserved so user edits survive re-inits.
func writeIfMissing(path string, data []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	return atomicfs.WriteAtomic(path, data, 0644)
}

func effectiveReviewCommand(value string) string {
	if strings.TrimSpace(value) == "" {
		return config.DefaultReviewCommand
	}
	return value
}

func resolveRetries(override *int) (int, error) {
	if override == nil {
		return config.DefaultRetries, nil
	}
	if *override < 0 {
		return 0, fmt.Errorf("retries must be 0 or greater")
	}
	return *override, nil
}

func resolveRunIdleTimeout(override *int) (int, error) {
	if override == nil {
		return config.DefaultRunIdleTimeout, nil
	}
	if *override < 0 {
		return 0, fmt.Errorf("run_idle_timeout must be 0 or greater")
	}
	return *override, nil
}

func resolveReviewTimeout(override *int) (int, error) {
	if override == nil {
		return config.DefaultReviewTimeout, nil
	}
	if err := config.ValidateReviewTimeout(*override); err != nil {
		return 0, err
	}
	return *override, nil
}

// resolveDefaultAgent returns the agent init installs and records as the
// default: the --agent flag, else the preserved config's built-in default
// agent (so a re-init keeps the Dockerfile in step with config.yaml), else
// OpenCode for new projects. The deprecated opencode-v2 name selects opencode.
func (s *Scaffolder) resolveDefaultAgent(opts Options, preserved *config.Config) (string, error) {
	opts.Agent = config.CanonicalAgentName(opts.Agent)
	if opts.Agent == "" {
		if preserved != nil {
			if _, ok := config.BuiltInAgentPresets[preserved.DefaultAgent]; ok {
				return preserved.DefaultAgent, nil
			}
		}
		return config.DefaultAgent, nil
	}
	if _, ok := config.BuiltInAgentPresets[opts.Agent]; !ok {
		return "", fmt.Errorf("unknown default agent: %q (supported: %s)", opts.Agent, strings.Join(KnownAgents, ", "))
	}
	return opts.Agent, nil
}

// resolveReviewAgent returns the agent init configures for reviews: the
// preserved config's review agent when it differs from the default agent,
// otherwise the default agent, which review runs follow.
func resolveReviewAgent(defaultAgent string, preserved *config.Config) string {
	if preserved == nil {
		return defaultAgent
	}
	review := config.CanonicalAgentName(strings.TrimSpace(preserved.DefaultReviewAgent))
	if _, ok := config.BuiltInAgentPresets[review]; !ok || review == config.CanonicalAgentName(strings.TrimSpace(preserved.DefaultAgent)) {
		return defaultAgent
	}
	return review
}

// resolveInstalledAgents returns the agents the image installs, in Dockerfile
// order. An explicit --install-agents set is used as given and must contain the
// agent and the review agent. Without it the set is the existing Dockerfile's
// installed-agents header, then the agent and the review agent, then the
// built-in agent CLIs found on the host PATH, so re-running init never drops an
// installed agent.
func (s *Scaffolder) resolveInstalledAgents(opts Options, agent, reviewAgent, dockerfilePath string) ([]string, error) {
	var set []string
	add := func(name string) {
		name = config.CanonicalAgentName(strings.TrimSpace(name))
		if _, ok := config.BuiltInAgentPresets[name]; ok && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(opts.InstallAgents) > 0 {
		for _, name := range opts.InstallAgents {
			name = config.CanonicalAgentName(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			if _, ok := config.BuiltInAgentPresets[name]; !ok {
				return nil, fmt.Errorf("unknown agent %q in --install-agents (supported: %s)", name, strings.Join(KnownAgents, ", "))
			}
			add(name)
		}
		for _, need := range []struct{ key, name string }{{"agent", agent}, {"review_agent", reviewAgent}} {
			if !slices.Contains(set, need.name) {
				return nil, fmt.Errorf("--install-agents %s does not include %s %q; add it, for example --install-agents %s",
					strings.Join(set, ","), need.key, need.name, strings.Join(append(slices.Clone(set), need.name), ","))
			}
		}
		return set, nil
	}
	if meta, found, err := readDockerfileMetadata(dockerfilePath); err == nil && found {
		for _, name := range meta.InstalledAgents {
			add(name)
		}
	}
	add(agent)
	add(reviewAgent)
	for _, name := range KnownAgents {
		if installer := agentInstallers[name]; installer.binary != "" && s.hostAgentOnPath(installer.binary) {
			add(name)
		}
	}
	return set, nil
}

// agentInstall is one agent the image installs and the version it pins.
type agentInstall struct {
	name    string
	version string
}

func installNames(installs []agentInstall) []string {
	names := make([]string, 0, len(installs))
	for _, install := range installs {
		names = append(names, install.name)
	}
	return names
}

// resolveAgentInstall chooses the version an installed agent pins: the host's
// when its installer follows host versions, else the catalog head, and
// validates it. A retired host generation warns and pins the catalog version.
func (s *Scaffolder) resolveAgentInstall(agent string, warnings io.Writer) (agentInstall, error) {
	version := resolveAgentVersion(agent)
	installer := agentInstallers[agent]
	if warn := installer.retiredHostWarning; warn != nil {
		if warning := warn(version); warning != "" {
			if warnings != nil {
				fmt.Fprintln(warnings, warning)
			}
			version = DefaultBuiltInAgentVersion(agent)
		}
	}
	if installer.hostTool != "" {
		hostVersion := strings.TrimPrefix(s.hostSharedVersion(installer.hostTool, "v"+version), "v")
		if strings.HasPrefix(hostVersion, installer.hostMajor) && versionAtLeast(hostVersion, installer.minHostVersion) {
			version = hostVersion
		}
	}
	if validate := installer.validateVersion; validate != nil {
		if err := validate(version); err != nil {
			return agentInstall{}, err
		}
	}
	return agentInstall{name: agent, version: version}, nil
}

// validateInitAgentModels refuses a --model or --review-model its agent may not
// run, before init writes anything: an owned-provider model needs its owner
// among the installed agents (config.ValidateInstalled). On a re-init the
// agent resolves through the preserved config, so its tuning applies.
func validateInitAgentModels(agent, reviewAgent string, opts Options, preserved *config.Config, installed []string) error {
	set := config.EnforceInstalledAgents(installed)
	resolve := func(name string) config.Agent {
		resolved := config.BuiltInAgentPresets[name].Agent(name)
		if preserved != nil {
			if fromConfig, err := preserved.ResolveAgentProvider(name); err == nil {
				resolved = fromConfig
			}
		}
		return resolved
	}
	for _, check := range []struct {
		keys  config.AgentModelKeys
		agent string
		model string
	}{
		{config.AgentModelKeys{Agent: "--agent", Model: "--model"}, agent, opts.Model},
		{config.AgentModelKeys{Agent: "review_agent", Model: "--review-model"}, reviewAgent, opts.ReviewModel},
	} {
		if err := config.ValidateInstalled(check.keys, check.agent, resolve(check.agent), check.model, set); err != nil {
			return err
		}
	}
	return nil
}

// resolveBaseBranch picks the base branch a new config records: the
// --base-branch value, then the repository's default branch, then main.
func (s *Scaffolder) resolveBaseBranch(repoRoot string, opts Options) string {
	if base := strings.TrimSpace(opts.BaseBranch); base != "" {
		return base
	}
	if base := strings.TrimSpace(s.resolveGitOps().DefaultBranch(repoRoot)); base != "" {
		return base
	}
	return "main"
}

// setPreservedBaseBranch applies an explicit `init --base-branch` to a
// preserved config.yaml. Without the flag the preserved value is kept. It
// returns a one-line description of the change, or "" when nothing changed.
func setPreservedBaseBranch(configPath string, cfg *config.Config, base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" || base == strings.TrimSpace(cfg.Git.BaseBranch) {
		return "", nil
	}
	if err := cfg.SetValue("git.base_branch", base); err != nil {
		return "", fmt.Errorf("update config git.base_branch: %w", err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: git.base_branch=" + base + "\n", nil
}

// wantsStatusLabels reports whether init should write `status_labels: true`.
// It asks only when someone can answer and the config does not already set the
// key; a failed or declined answer keeps the default (off), because the opt-in
// must never fail an init.
func wantsStatusLabels(opts Options, preserved *config.Config) bool {
	if opts.OfferStatusLabels == nil {
		return false
	}
	if preserved != nil && preserved.StatusLabels != nil {
		return false
	}
	enable, err := opts.OfferStatusLabels()
	return err == nil && enable
}

// enablePreservedStatusLabels records an opt-in in a preserved config.yaml and
// returns a one-line description of the change.
func enablePreservedStatusLabels(configPath string, cfg *config.Config) (string, error) {
	if err := cfg.SetValue("status_labels", "true"); err != nil {
		return "", fmt.Errorf("update config status_labels: %w", err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: status_labels=true\n", nil
}

// switchPreservedAgent applies an explicit `init --agent` to a preserved
// config.yaml: the default agent becomes agent, and the model becomes the
// --model value or the agent's preset default. A review agent that followed
// the previous default agent moves with it and gets the new agent's default
// review model; a separately chosen review agent is kept. It returns a
// one-line description of the change, or "" when nothing changed.
func switchPreservedAgent(configPath string, cfg *config.Config, agent, model string) (string, error) {
	previous := strings.TrimSpace(cfg.DefaultAgent)
	model = strings.TrimSpace(model)
	if previous == agent && model == "" {
		return "", nil
	}
	if model == "" {
		model = config.DefaultModelForAgent(agent)
	}
	updates := [][2]string{{"agent", agent}, {"model", model}}
	if review := strings.TrimSpace(cfg.DefaultReviewAgent); previous != agent && (review == "" || review == previous) {
		updates = append(updates, [2]string{"review_agent", agent}, [2]string{"review_model", config.DefaultModelForAgent(agent)})
	}
	var changed []string
	for _, update := range updates {
		if err := cfg.SetValue(update[0], update[1]); err != nil {
			return "", fmt.Errorf("update config %s: %w", update[0], err)
		}
		changed = append(changed, update[0]+"="+update[1])
	}
	if err := config.Save(configPath, cfg); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	return "Updated .sandman/config.yaml: " + strings.Join(changed, ", ") + "\n", nil
}

func (s *Scaffolder) resolveBuildToolsPreset(repoRoot string, opts Options, p Prompter) (BuildToolsPreset, error) {
	name := strings.ToLower(strings.TrimSpace(opts.BuildTools))
	if name == "" {
		if hasDotnetRepoHint(repoRoot) {
			name = dotnetBuildToolsPreset
		} else if hasGoRepoHint(repoRoot) {
			name = goBuildToolsPreset
		} else if hasNodeRepoHint(repoRoot) {
			name = nodeBuildToolsPreset
		} else if hasPythonRepoHint(repoRoot) {
			name = pythonBuildToolsPreset
		} else if hasElixirRepoHint(repoRoot) {
			name = elixirBuildToolsPreset
		} else if hasRubyRepoHint(repoRoot) {
			name = rubyBuildToolsPreset
		} else if hasRustRepoHint(repoRoot) {
			name = rustBuildToolsPreset
		} else if hasJavaRepoHint(repoRoot) {
			name = javaBuildToolsPreset
		} else if p != nil {
			selected, err := p.Select("Choose a build tools preset:", KnownBuildToolsPresets)
			if err == nil {
				name = strings.ToLower(strings.TrimSpace(selected))
			}
			if name == "" {
				name = defaultBuildToolsPreset
			}
		} else {
			name = defaultBuildToolsPreset
		}
	}
	preset, ok := builtInBuildToolsPresets[name]
	if !ok {
		return BuildToolsPreset{}, fmt.Errorf("unknown build-tools preset: %q (supported: %s)", opts.BuildTools, strings.Join(KnownBuildToolsPresets, ", "))
	}
	return preset, nil
}

func hasGoRepoHint(repoRoot string) bool {
	_, found, err := readGoVersionHint(repoRoot)
	return err == nil && found
}

func hasDotnetRepoHint(repoRoot string) bool {
	if _, found, err := readDotnetVersionHint(repoRoot); err == nil && found {
		return true
	}
	match := false
	_ = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		name := d.Name()
		switch {
		case name == "global.json", name == "Directory.Build.props", name == "Directory.Build.targets", name == "Directory.Packages.props":
			match = true
			return fs.SkipAll
		case strings.HasSuffix(strings.ToLower(name), ".csproj"), strings.HasSuffix(strings.ToLower(name), ".fsproj"), strings.HasSuffix(strings.ToLower(name), ".vbproj"), strings.HasSuffix(strings.ToLower(name), ".sln"), strings.HasSuffix(strings.ToLower(name), ".slnx"):
			match = true
			return fs.SkipAll
		default:
			return nil
		}
	})
	return match
}

func hasNodeRepoHint(repoRoot string) bool {
	if _, err := os.Stat(filepath.Join(repoRoot, "package.json")); err == nil {
		return true
	}
	for _, rel := range []string{"package-lock.json", "pnpm-lock.yaml", "yarn.lock", "bun.lockb", ".node-version", ".nvmrc"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	if _, found, err := readNodeVersionHint(repoRoot); err == nil && found {
		return true
	}
	return false
}

func hasPythonRepoHint(repoRoot string) bool {
	for _, rel := range []string{"pyproject.toml", "setup.py", "setup.cfg", "Pipfile", ".python-version"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	return false
}

func hasRubyRepoHint(repoRoot string) bool {
	for _, rel := range []string{"Gemfile", ".ruby-version"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	if _, found, err := readRubyVersionHint(repoRoot); err == nil && found {
		return true
	}
	match := false
	_ = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(strings.ToLower(name), ".gemspec") {
			match = true
			return fs.SkipAll
		}
		return nil
	})
	return match
}

func hasRustRepoHint(repoRoot string) bool {
	for _, rel := range []string{"Cargo.toml", "Cargo.lock", "rust-toolchain", "rust-toolchain.toml", ".rust-version", ".tool-versions"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	if _, found, err := readRustVersionHint(repoRoot); err == nil && found {
		return true
	}
	return false
}

func hasJavaRepoHint(repoRoot string) bool {
	for _, rel := range []string{"pom.xml", "build.gradle", "build.gradle.kts"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	return false
}

func readJavaVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".tool-versions", "pom.xml", "build.gradle", "build.gradle.kts"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Java version hint from %s: %w", rel, err)
		}
		if version, ok := parseJavaVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseJavaVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "java" {
				return fields[1], true
			}
		}
	case "pom.xml":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			for _, key := range []string{"<java.version>", "<maven.compiler.source>", "<maven.compiler.target>"} {
				if strings.Contains(line, key) {
					if v := extractXMLTagValue(line, key); v != "" {
						return v, true
					}
				}
			}
		}
	case "build.gradle", "build.gradle.kts":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			for _, key := range []string{"sourceCompatibility", "targetCompatibility", "jvmTarget"} {
				if idx := strings.Index(line, key); idx >= 0 {
					rest := line[idx+len(key):]
					if v := extractJavaDSLValue(rest); v != "" {
						return v, true
					}
				}
			}
		}
	}
	return "", false
}

func extractXMLTagValue(line, key string) string {
	idx := strings.Index(line, key)
	if idx < 0 {
		return ""
	}
	rest := line[idx+len(key):]
	rest = strings.TrimSpace(rest)
	endIdx := strings.Index(rest, "</")
	if endIdx < 0 {
		endIdx = strings.Index(rest, "/>")
		if endIdx < 0 {
			return ""
		}
	}
	value := strings.TrimSpace(rest[:endIdx])
	value = strings.Trim(value, "'\"")
	return value
}

func extractJavaDSLValue(rest string) string {
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "=") {
		return ""
	}
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "="))
	if rest == "" {
		return ""
	}
	first := rest[0]
	if first == '"' || first == '\'' {
		close := strings.IndexRune(rest[1:], rune(first))
		if close < 0 {
			return ""
		}
		return rest[1 : 1+close]
	}
	// Match `JavaVersion.VERSION_<n>` (e.g. `JavaVersion.VERSION_21`) and
	// return the trailing integer. The quoted-string branch above handles
	// `JavaVersion.toVersion("21")`-style expressions.
	if m := regexp.MustCompile(`JavaVersion\.VERSION_(\d+)`).FindStringSubmatch(rest); len(m) == 2 {
		return m[1]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	if strings.Contains(fields[0], ".") {
		parts := strings.Split(fields[0], ".")
		last := parts[len(parts)-1]
		if _, err := strconv.Atoi(last); err == nil {
			return last
		}
	}
	return ""
}

func readRubyVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".ruby-version", ".tool-versions", "Gemfile"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Ruby version hint from %s: %w", rel, err)
		}
		if version, ok := parseRubyVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseRubyVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".ruby-version":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "ruby-")
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "ruby" {
				return fields[1], true
			}
		}
	case "Gemfile":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "ruby ") {
				re := regexp.MustCompile(`ruby\s+["']([0-9]+(?:\.[0-9]+){0,2})["']`)
				if m := re.FindStringSubmatch(line); len(m) == 2 {
					return m[1], true
				}
			}
		}
	}
	return "", false
}

func readRustVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{"rust-toolchain.toml", "rust-toolchain", ".rust-version", ".tool-versions", "Cargo.toml"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Rust version hint from %s: %w", rel, err)
		}
		if version, ok := parseRustVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseRustVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".rust-version":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "rust" {
				return fields[1], true
			}
		}
	case "rust-toolchain", "rust-toolchain.toml":
		if version := parseRustToolchainVersion(data); version != "" {
			return version, true
		}
	case "Cargo.toml":
		if version := parseRustCargoVersion(data); version != "" {
			return version, true
		}
	}
	return "", false
}

func parseRustToolchainVersion(data []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			continue
		}
		if strings.Contains(line, "channel") {
			if _, value, ok := strings.Cut(line, "="); ok {
				value = strings.TrimSpace(value)
				value = strings.Trim(value, "\"'")
				if value != "" {
					return value
				}
			}
			continue
		}
		return strings.TrimPrefix(line, "rust-")
	}
	return ""
}

func parseRustCargoVersion(data []byte) string {
	if match := regexp.MustCompile(`(?m)^\s*rust-version\s*=\s*["']([^"']+)["']\s*$`).FindStringSubmatch(string(data)); len(match) == 2 {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func hasElixirRepoHint(repoRoot string) bool {
	for _, rel := range []string{"mix.exs", ".formatter.exs", ".elixir_version"} {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
			return true
		}
	}
	if _, found, err := readElixirVersionHint(repoRoot); err == nil && found {
		return true
	}
	return false
}

func readElixirVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".elixir_version", ".tool-versions", "mix.exs"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Elixir version hint from %s: %w", rel, err)
		}
		if version, ok := parseElixirVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseElixirVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".elixir_version":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "elixir" {
				return fields[1], true
			}
		}
	case "mix.exs":
		inProject := false
		depth := 0
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !inProject {
				if strings.HasPrefix(line, "def project") {
					inProject = true
					depth = strings.Count(line, "[") - strings.Count(line, "]")
					if strings.Contains(line, "elixir:") || strings.Contains(line, "elixir :") {
						if value := elixirMixProjectValue(line); value != "" {
							return value, true
						}
					}
					if depth <= 0 {
						continue
					}
				} else {
					continue
				}
			}
			if strings.Contains(line, "elixir:") || strings.Contains(line, "elixir :") {
				value := elixirMixProjectValue(line)
				if value != "" {
					return value, true
				}
			}
			depth += strings.Count(line, "[") - strings.Count(line, "]")
			if depth <= 0 {
				inProject = false
				depth = 0
			}
		}
	}
	return "", false
}

func elixirMixProjectValue(line string) string {
	for _, sep := range []string{"elixir:", "elixir :"} {
		idx := strings.Index(line, sep)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len(sep):])
		rest = strings.TrimRight(rest, ",]")
		rest = strings.TrimSpace(rest)
		rest = strings.Trim(rest, "\"'")
		if rest == "" {
			return ""
		}
		if c := rest[0]; c == '"' || c == '\'' {
			return ""
		}
		return rest
	}
	return ""
}

func (s *Scaffolder) resolveGoVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(goResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveDotnetVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(dotnetResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveNodeVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(nodeResolver, repoRoot, selector, p)
}

// resolveRubyVersion never follows the host. The recipe installs Ruby with
// `MISE_RUBY_COMPILE=false`: mise takes a precompiled build when there is one
// and compiles the release otherwise. Precompiled builds exist only for some
// releases, not for older ones that a distribution ships, such as 3.1.2.
// Compiling takes minutes, and whether a release compiles depends on the image.
// A host release cannot be assumed installable, so Ruby keeps its bundled pins
// (see resolveJavaVersion).
func (s *Scaffolder) resolveRubyVersion(repoRoot, selector string, p Prompter) (string, error) {
	return resolveVersion(rubyResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveRustVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(rustResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveJavaVersion(repoRoot, selector string, p Prompter) (string, error) {
	if strings.ToLower(strings.TrimSpace(selector)) == "lts" {
		if v := BundledJavaVersion("lts"); v != "" {
			return v, nil
		}
	}
	// Java is deliberately not matched to the host. mise's Java builds are
	// vendor-specific, so a host release cannot be installed exactly: a pin
	// such as `java@21` resolves at image build time to whatever mise lists,
	// which would break ADR-0007's exact-pin rule for every host-selected
	// Java. The bundled pins stay. The one existing exception is the bundled
	// LTS pin, which is recorded exactly but installed by its major version
	// (see renderJavaInstallCommand).
	return resolveVersion(javaResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveElixirVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(elixirResolver, repoRoot, selector, p)
}

// versionResolver parameterises the shared tool-resolution algorithm with
// the inputs that differ across the four built-in tool resolvers (go, dotnet,
// node, python).
//
//   - ltsFromLatest, when non-nil, computes the lts selector from the latest
//     resolved version (Go and Python); when nil, "lts" is passed through to
//     mise (.NET and Node).
//   - passThroughValid, when non-nil, lets resolveMiseVersion return the
//     (already-normalised) selector as-is when both mise and the bundled
//     catalog miss (.NET and Node); when nil, the selector errors out (Go
//     and Python).
//   - requiresExactPin, when true, makes resolveMiseVersion discard any
//     mise result that does not pin a full major.minor.patch version
//     (e.g. "1.95" shorthand echoed back as "1.95" rather than the
//     resolved patch). This guarantees that the scaffolded Dockerfile
//     records an exact pin. Only the Rust preset opts in today.
type versionResolver struct {
	label            string
	miseTool         string
	hintReader       func(repoRoot string) (string, bool, error)
	normalize        func(selector string) string
	catalog          map[string]string
	ltsFromLatest    func(latestVersion string) (string, error)
	passThroughValid func(selector string) bool
	requiresExactPin bool
}

// goResolver is the versionResolver configuration for Go. The ltsFromLatest
// hook goes one minor back from the latest resolved version; the Go-specific
// quirk is that for Go 1.20 and older, the prefix is "prefix:MAJOR.MINOR"
// (a Go module-version pseudo-constraint that matches the latest patch of
// that minor).
var goResolver = versionResolver{
	label:      "Go",
	miseTool:   "go",
	hintReader: readGoVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if len(selector) > 2 && strings.HasPrefix(strings.ToLower(selector), "go") && selector[2] >= '0' && selector[2] <= '9' {
			return selector[2:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledGoVersionCatalog,
	ltsFromLatest: func(version string) (string, error) {
		version = strings.TrimSpace(version)
		parts := strings.Split(version, ".")
		if len(parts) < 2 {
			return "", fmt.Errorf("unexpected Go version %q", version)
		}

		major, err := strconv.Atoi(parts[0])
		if err != nil {
			return "", fmt.Errorf("parse Go major version %q: %w", version, err)
		}
		minor, err := strconv.Atoi(parts[1])
		if err != nil {
			return "", fmt.Errorf("parse Go minor version %q: %w", version, err)
		}
		if minor == 0 {
			return "", fmt.Errorf("unexpected Go version %q", version)
		}
		minor--

		prefix := fmt.Sprintf("%d.%d", major, minor)
		if major == 1 && minor <= 20 {
			return "prefix:" + prefix, nil
		}
		return prefix, nil
	},
}

// dotnetResolver is the versionResolver configuration for .NET. The
// passThroughValid hook returns the (already-normalised) selector as-is
// for any non-empty, non-"latest", non-"lts" selector that misses both
// mise and the bundled catalog.
var dotnetResolver = versionResolver{
	label:      ".NET SDK",
	miseTool:   "dotnet",
	hintReader: readDotnetVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if len(selector) > 6 && strings.HasPrefix(strings.ToLower(selector), "dotnet") && selector[6] >= '0' && selector[6] <= '9' {
			return selector[6:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledDotnetVersionCatalog,
	passThroughValid: func(selector string) bool {
		return selector != "" && !strings.EqualFold(selector, "latest") && !strings.EqualFold(selector, "lts")
	},
}

// nodeResolver is the versionResolver configuration for Node. The
// passThroughValid hook returns the (already-normalised) selector as-is
// when it is a whole version (nodeVersionPattern, `^\d+(?:\.\d+){0,2}$`).
var nodeResolver = versionResolver{
	label:      "Node",
	miseTool:   "node",
	hintReader: readNodeVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if selector == "" {
			return ""
		}
		lower := strings.ToLower(selector)
		switch {
		case lower == "repo", lower == "latest", lower == "lts":
			return lower
		case strings.HasPrefix(lower, "lts/"):
			return "lts"
		}
		if len(selector) > 1 && strings.HasPrefix(lower, "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		if version := nodeVersionSelectorPattern.FindString(selector); version != "" {
			return version
		}
		return selector
	},
	catalog: bundledNodeVersionCatalog,
	passThroughValid: func(selector string) bool {
		return nodeVersionPattern.MatchString(selector)
	},
}

// pythonResolver is the versionResolver configuration for Python. The
// ltsFromLatest hook computes the lts selector by going one minor back
// from the latest resolved version.
var pythonResolver = versionResolver{
	label:      "Python",
	miseTool:   "python",
	hintReader: readPythonVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if len(selector) > 6 && strings.HasPrefix(strings.ToLower(selector), "python") && selector[6] >= '0' && selector[6] <= '9' {
			return selector[6:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledPythonVersionCatalog,
	ltsFromLatest: func(version string) (string, error) {
		version = strings.TrimSpace(version)
		parts := strings.Split(version, ".")
		if len(parts) < 2 {
			return "", fmt.Errorf("unexpected Python version %q", version)
		}

		major, err := strconv.Atoi(parts[0])
		if err != nil {
			return "", fmt.Errorf("parse Python major version %q: %w", version, err)
		}
		minor, err := strconv.Atoi(parts[1])
		if err != nil {
			return "", fmt.Errorf("parse Python minor version %q: %w", version, err)
		}
		if minor == 0 {
			return "", fmt.Errorf("unexpected Python version %q", version)
		}
		minor--

		return fmt.Sprintf("%d.%d", major, minor), nil
	},
}

// elixirResolver is the versionResolver configuration for Elixir. The
// normalize hook accepts mise-style selectors ("1.18", "v1.18", "~> 1.18")
// and the bare Elixir version form ("1.18.4"). We deliberately do not pass
// range selectors through when the bundled catalog misses: scaffolded
// Dockerfiles must pin an exact version or fail.
var elixirResolver = versionResolver{
	label:      "Elixir",
	miseTool:   "elixir",
	hintReader: readElixirVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if strings.HasPrefix(selector, "~>") {
			selector = strings.TrimSpace(strings.TrimPrefix(selector, "~>"))
		}
		if len(selector) > 6 && strings.HasPrefix(strings.ToLower(selector), "elixir") && selector[6] >= '0' && selector[6] <= '9' {
			return selector[6:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledElixirVersionCatalog,
	passThroughValid: func(selector string) bool {
		selector = strings.TrimSpace(selector)
		if selector == "" || strings.EqualFold(selector, "latest") || strings.EqualFold(selector, "lts") {
			return false
		}
		if strings.HasPrefix(selector, "~>") {
			return false
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			selector = selector[1:]
		}
		parts := strings.Split(selector, "-")
		versionParts := strings.Split(parts[0], ".")
		if len(versionParts) != 3 {
			return false
		}
		for _, part := range versionParts {
			if part == "" {
				return false
			}
			for _, r := range part {
				if r < '0' || r > '9' {
					return false
				}
			}
		}
		return true
	},
}

// rubyResolver is the versionResolver configuration for Ruby. The
// ltsFromLatest hook computes the lts selector by going one minor back
// from the latest resolved version.
var rubyResolver = versionResolver{
	label:      "Ruby",
	miseTool:   "ruby",
	hintReader: readRubyVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if len(selector) > 4 && strings.HasPrefix(strings.ToLower(selector), "ruby") && selector[4] >= '0' && selector[4] <= '9' {
			return selector[4:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledRubyVersionCatalog,
	ltsFromLatest: func(version string) (string, error) {
		version = strings.TrimSpace(version)
		parts := strings.Split(version, ".")
		if len(parts) < 2 {
			return "", fmt.Errorf("unexpected Ruby version %q", version)
		}

		major, err := strconv.Atoi(parts[0])
		if err != nil {
			return "", fmt.Errorf("parse Ruby major version %q: %w", version, err)
		}
		minor, err := strconv.Atoi(parts[1])
		if err != nil {
			return "", fmt.Errorf("parse Ruby minor version %q: %w", version, err)
		}
		if minor == 0 {
			return "", fmt.Errorf("unexpected Ruby version %q", version)
		}
		minor--

		return fmt.Sprintf("%d.%d", major, minor), nil
	},
	passThroughValid: func(selector string) bool {
		selector = strings.TrimSpace(selector)
		if selector == "" || strings.EqualFold(selector, "latest") || strings.EqualFold(selector, "lts") {
			return false
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			selector = selector[1:]
		}
		parts := strings.Split(selector, ".")
		if len(parts) < 2 || len(parts) > 3 {
			return false
		}
		for _, part := range parts {
			if part == "" {
				return false
			}
			for _, r := range part {
				if r < '0' || r > '9' {
					return false
				}
			}
		}
		return true
	},
}

// rustResolver is the versionResolver configuration for Rust. The normalize
// hook accepts mise-style selectors ("1.77", "v1.77", "rust1.77") and the
// repo hint forms supported by readRustVersionHint. requiresExactPin is
// enabled so the scaffolded Dockerfile always records a full
// major.minor.patch version rather than a shorthand the mise shim
// echoed back unresolved.
var rustResolver = versionResolver{
	label:            "Rust",
	miseTool:         "rust",
	hintReader:       readRustVersionHint,
	requiresExactPin: true,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		if len(selector) > 4 && strings.HasPrefix(strings.ToLower(selector), "rust") && selector[4] >= '0' && selector[4] <= '9' {
			return selector[4:]
		}
		if len(selector) > 1 && strings.HasPrefix(strings.ToLower(selector), "v") && selector[1] >= '0' && selector[1] <= '9' {
			return selector[1:]
		}
		return selector
	},
	catalog: bundledRustVersionCatalog,
	passThroughValid: func(selector string) bool {
		// A name with no digit (stable-msvc) never passed through: the bare
		// channels resolve through the bundled catalog.
		return rustVersionSelectorPattern.MatchString(selector) && strings.ContainsAny(selector, "0123456789")
	},
}

// javaResolver is the versionResolver configuration for Java. The ltsFromLatest
// hook goes one major back from the latest resolved version, mirroring Ruby's
// pattern. Java LTS releases are every 3 years (8, 11, 17, 21), so for the
// current `latest=21` the lts selector resolves to 17. The normalize hook
// strips common JDK identifier prefixes ("java", "jdk", "openjdk") so users
// can pass `jdk21` or `openjdk-21` and still hit the catalog.
var javaResolver = versionResolver{
	label:      "Java",
	miseTool:   "java",
	hintReader: readJavaVersionHint,
	normalize: func(selector string) string {
		selector = strings.TrimSpace(selector)
		lower := strings.ToLower(selector)
		if strings.HasPrefix(lower, "openjdk-") {
			return selector[len("openjdk-"):]
		}
		if strings.HasPrefix(lower, "jdk") && len(selector) > 3 && selector[3] >= '0' && selector[3] <= '9' {
			return selector[3:]
		}
		if strings.HasPrefix(lower, "java") && len(selector) > 4 && selector[4] >= '0' && selector[4] <= '9' {
			return selector[4:]
		}
		return selector
	},
	catalog: bundledJavaVersionCatalog,
	ltsFromLatest: func(version string) (string, error) {
		version = strings.TrimSpace(version)
		parts := strings.Split(version, ".")
		if len(parts) == 0 {
			return "", fmt.Errorf("unexpected Java version %q", version)
		}
		major, err := strconv.Atoi(parts[0])
		if err != nil {
			return "", fmt.Errorf("parse Java major version %q: %w", version, err)
		}
		if major <= 1 {
			return "", fmt.Errorf("unexpected Java major version %q", version)
		}
		// Java LTS releases land every 3 majors (8, 11, 17, 21, ...).
		// Walk back at most 6 majors to find an LTS that the bundled catalog
		// actually has a pin for; if none found in that window, fall back to
		// the lowest cataloged major.
		for offset := 1; offset <= 6; offset++ {
			candidate := major - offset
			if candidate < 1 {
				break
			}
			key := fmt.Sprintf("%d", candidate)
			if _, ok := bundledJavaVersionCatalog[key]; ok {
				return key, nil
			}
		}
		return "", fmt.Errorf("no Java LTS version found in bundled catalog for latest=%q", version)
	},
	passThroughValid: func(selector string) bool {
		selector = strings.TrimSpace(selector)
		if selector == "" {
			return false
		}
		return javaVersionSelectorPattern.MatchString(selector)
	},
}

// resolveVersion resolves a version for a single tool, reading the repo hint,
// determining the choice via Prompter or default, and dispatching to the
// mise-backed resolution path.
func resolveVersion(r versionResolver, repoRoot, selector string, p Prompter) (string, error) {
	hint, found, err := r.hintReader(repoRoot)
	if err != nil {
		return "", err
	}

	choice := strings.TrimSpace(selector)
	if choice == "repo" && !found {
		choice = ""
	}
	if choice == "" {
		if found {
			if p != nil {
				selected, err := p.Select(fmt.Sprintf("Choose a %s version (repo: %s):", r.label, hint), []string{"repo", "latest", "lts"})
				if err == nil {
					choice = r.normalize(selected)
				}
			}
			if choice == "" {
				choice = "repo"
			}
		} else {
			if p != nil {
				selected, err := p.Select(fmt.Sprintf("Choose a %s version:", r.label), []string{"latest", "lts"})
				if err == nil {
					choice = r.normalize(selected)
				}
			}
			if choice == "" {
				choice = "latest"
			}
		}
	}

	resolved, err := resolveMiseVersionChoice(r, choice, hint, found)
	if err != nil {
		return "", fmt.Errorf("resolve %s version: %w", r.miseTool, err)
	}
	return resolved, nil
}

// resolveMiseVersionChoice normalizes the choice and dispatches to
// resolveMiseVersion. The "lts" branch either resolves "latest" first and then
// the ltsFromLatest-computed selector, or passes "lts" through to mise.
func resolveMiseVersionChoice(r versionResolver, choice, hint string, hintFound bool) (string, error) {
	choice = r.normalize(choice)
	if choice == "" {
		return "", fmt.Errorf("empty version selector")
	}

	switch strings.ToLower(choice) {
	case "repo":
		if !hintFound {
			return "", fmt.Errorf("no repo %s version hint found", r.label)
		}
		return resolveMiseVersion(r, r.normalize(hint))
	case "latest":
		return resolveMiseVersion(r, "latest")
	case "lts":
		if r.ltsFromLatest == nil {
			return resolveMiseVersion(r, "lts")
		}
		latest, err := resolveMiseVersion(r, "latest")
		if err != nil {
			return "", err
		}
		prefix, err := r.ltsFromLatest(latest)
		if err != nil {
			return "", err
		}
		return resolveMiseVersion(r, prefix)
	}

	return resolveMiseVersion(r, choice)
}

// resolveMiseVersion calls `mise latest <miseTool>[@selector]` and falls back
// to the resolver's bundled catalog for "", "latest", "lts", and the exact
// selector. When the resolver's passThroughValid hook accepts the selector
// (.NET and Node), the selector is returned as-is. Selectors that are neither
// in the catalog nor recognised by mise and not accepted by the hook return
// an error.
func resolveMiseVersion(r versionResolver, selector string) (string, error) {
	selector = r.normalize(selector)
	if version, ok := r.catalog[selector]; ok {
		return version, nil
	}
	if selector == "" || strings.EqualFold(selector, "latest") {
		if version, ok := r.catalog["latest"]; ok {
			return version, nil
		}
	}
	if strings.EqualFold(selector, "lts") {
		if version, ok := r.catalog["lts"]; ok {
			return version, nil
		}
	}

	args := []string{"latest"}
	switch strings.ToLower(selector) {
	case "", "latest":
		args = append(args, r.miseTool)
	case "lts":
		args = append(args, r.miseTool+"@lts")
	default:
		args = append(args, r.miseTool+"@"+selector)
	}

	cmd := exec.Command("mise", args...)
	out, err := cmd.Output()
	if err == nil {
		version := strings.TrimSpace(string(out))
		if version != "" {
			if r.requiresExactPin && version == selector {
				parts := strings.Split(version, ".")
				if len(parts) < 3 {
					version = ""
				}
			}
			if version != "" {
				return version, nil
			}
		}
	}

	if r.passThroughValid != nil && r.passThroughValid(selector) {
		return selector, nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve %s version %q: %w", r.miseTool, selector, err)
	}
	return "", fmt.Errorf("resolve %s version %q: mise returned empty output and no bundled fallback", r.miseTool, selector)
}

func readGoVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".go-version", "go.mod", "go.work", ".tool-versions"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Go version hint from %s: %w", rel, err)
		}
		if version, ok := parseGoVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseGoVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".go-version":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "go" {
				return fields[1], true
			}
		}
	default:
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "go ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					return fields[1], true
				}
			}
		}
	}
	return "", false
}

func (s *Scaffolder) resolveAgentVersion(agent, selector string, p Prompter) (string, error) {
	versions, ok := builtInAgentVersionCatalog[agent]
	if !ok || len(versions) == 0 {
		return "", fmt.Errorf("unknown built-in agent version catalog for %q", agent)
	}

	choice := strings.TrimSpace(selector)
	if choice == "repo" {
		choice = ""
	}
	if choice == "" && p != nil {
		selected, err := p.Select("Choose a built-in agent version:", append([]string{"latest", "lts"}, versions...))
		if err == nil {
			choice = strings.TrimSpace(selected)
		}
	}
	if choice == "" {
		choice = "latest"
	}

	resolved, err := resolveVersionChoice(choice, versions)
	if err != nil {
		return "", fmt.Errorf("resolve tool version: %w", err)
	}
	return resolved, nil
}

func resolveVersionChoice(choice string, versions []string) (string, error) {
	choice = strings.TrimSpace(strings.TrimPrefix(strings.ToLower(choice), "v"))
	if choice == "" {
		return "", fmt.Errorf("empty version selector")
	}

	switch choice {
	case "latest":
		return versions[0], nil
	case "lts":
		if len(versions) > 1 {
			return versions[1], nil
		}
		return versions[0], nil
	}

	parts := strings.Split(choice, ".")
	if len(parts) > 3 {
		return "", fmt.Errorf("unsupported version selector %q", choice)
	}
	if len(parts) == 3 {
		return choice, nil
	}

	prefix := choice + "."
	for _, version := range versions {
		if strings.HasPrefix(version, prefix) {
			return version, nil
		}
	}

	return "", fmt.Errorf("no version matching %q", choice)
}

// resolveAgentVersion returns the agent version that sandman init should
// pin in the new .sandman/Dockerfile. An agent whose installer has a host
// probe pins the host version when the probe succeeds (OpenCode, so the
// host and sandbox agree); otherwise init pins the catalog head.
func resolveAgentVersion(agent string) string {
	if installer, ok := agentInstallers[agent]; ok {
		if version, ok := installer.ProbeHostVersion(); ok {
			return version
		}
	}
	return DefaultBuiltInAgentVersion(agent)
}

func (s *Scaffolder) renderBuildToolsDockerfile(preset BuildToolsPreset, installs []agentInstall, goVersion, dotnetVersion, nodeVersion, pythonVersion, elixirVersion, erlangVersion, rubyVersion, rustVersion, javaVersion string, caFingerprints []string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "# sandman build-tools: %s\n", preset.Name)
	fmt.Fprintf(&out, "# sandman installed-agents: %s\n", strings.Join(installNames(installs), ", "))
	if preset.Name == goBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman go-version: %s\n", goVersion)
	}
	if preset.Name == dotnetBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman dotnet-version: %s\n", dotnetVersion)
	}
	if preset.Name == nodeBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman node-version: %s\n", nodeVersion)
	}
	if preset.Name == pythonBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman python-version: %s\n", pythonVersion)
	}
	if preset.Name == elixirBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman elixir-version: %s\n", elixirVersion)
		fmt.Fprintf(&out, "# sandman erlang-version: %s\n", erlangVersion)
	}
	if preset.Name == rubyBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman ruby-version: %s\n", rubyVersion)
	}
	if preset.Name == rustBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman rust-version: %s\n", rustVersion)
	}
	if preset.Name == javaBuildToolsPreset {
		fmt.Fprintf(&out, "# sandman java-version: %s\n", javaVersion)
	}
	mise := s.pinRelease(miseRelease, preset.MiseVersion)
	fmt.Fprintf(&out, "# sandman mise-version: %s\n", mise.version)
	rtkVersion := preset.RTKVersion
	if rtkVersion == "" {
		rtkVersion = DefaultRTKVersion
	}
	rtk := s.pinRelease(rtkRelease, rtkVersion)
	fmt.Fprintf(&out, "# sandman rtk-version: %s\n", rtk.version)
	analyzers := analyzerList(preset.Name, goVersion, nodeVersion, dotnetVersion, rustVersion)
	metadata := renderAnalyzerMetadataLine(preset.Name, goVersion, nodeVersion, dotnetVersion, rustVersion)
	install := renderAnalyzerInstallCommands(preset.Name, goVersion, nodeVersion, dotnetVersion)
	for _, analyzer := range analyzers {
		name, fallback, ok := strings.Cut(analyzer, "@")
		if !ok || name == "clippy" {
			continue
		}
		version := s.hostAnalyzerVersion(name, fallback)
		if name == "pmd" {
			// A checksum belongs to one version, so this step is rendered for the
			// pinned release rather than edited.
			pmd := s.pinRelease(pmdRelease, version)
			version = pmd.version
			install = renderPMDInstall(version, pmd.files.amd64, imageDirs)
		} else {
			install = strings.ReplaceAll(install, fallback, version)
		}
		metadata = strings.ReplaceAll(metadata, analyzer, name+"@"+version)
	}
	fmt.Fprintf(&out, "%s\n", metadata)
	out.WriteString(renderCACertMetadataLine(caFingerprints))
	out.WriteString(renderBaseImage(preset.BaseImage, preset.BaseDigest))
	aptPackages := append([]string{}, preset.SharedPackages...)
	aptPackages = append(aptPackages, preset.ExtraPackages...)
	fmt.Fprintf(&out, "RUN apt-get update && apt-get install -y --no-install-recommends %s && rm -rf /var/lib/apt/lists/*\n", strings.Join(aptPackages, " "))
	out.WriteString(renderCACertInstall(caFingerprints))
	out.WriteString(renderMiseInstall(mise.files, imageDirs))
	out.WriteString("ENV MISE_GLOBAL_CONFIG_FILE=\"/etc/mise/config.toml\"\n")
	out.WriteString("ENV MISE_CONFIG_DIR=\"/etc/mise\"\n")
	out.WriteString("ENV MISE_DATA_DIR=\"/usr/local/share/mise\"\n")
	out.WriteString("ENV MISE_STATE_DIR=\"/usr/local/share/mise/state\"\n")
	out.WriteString("ENV MISE_CACHE_DIR=\"/usr/local/share/mise/cache\"\n")
	out.WriteString("ENV PATH=\"/usr/local/share/mise/shims:/usr/local/share/mise/bin:$PATH\"\n")
	out.WriteString("WORKDIR /app\n")
	if preset.Name == goBuildToolsPreset {
		out.WriteString("ENV GOPATH=\"/.local/share/go\"\n")
		out.WriteString("ENV GOMODCACHE=\"/.cache/go/pkg/mod\"\n")
		out.WriteString(renderGoInstallCommand(goVersion))
	}
	if preset.Name == dotnetBuildToolsPreset {
		out.WriteString(renderDotnetInstallCommand(dotnetVersion))
	}
	if preset.Name == nodeBuildToolsPreset {
		out.WriteString(renderNodeInstallCommand(nodeVersion))
	}
	if preset.Name == pythonBuildToolsPreset {
		out.WriteString(renderPythonInstallCommand(pythonVersion))
	}
	if preset.Name == elixirBuildToolsPreset {
		out.WriteString(renderElixirInstallCommand(elixirVersion, erlangVersion))
	}
	if preset.Name == rubyBuildToolsPreset {
		out.WriteString(renderRubyInstallCommand(rubyVersion))
	}
	if preset.Name == rustBuildToolsPreset {
		out.WriteString(renderRustInstallCommand(rustVersion))
	}
	if preset.Name == javaBuildToolsPreset {
		out.WriteString(renderJavaInstallCommand(javaVersion))
	}
	out.WriteString(install)
	for _, install := range installs {
		out.WriteString(renderAgentInstallCommand(install.name, install.version))
	}
	out.WriteString(renderRTKInstall(rtk.files, imageDirs))
	return out.String()
}

// hostAnalyzerVersion accepts only patch releases on the bundled compatibility
// line; other versions may require a newer language runtime or change CLI behavior.
func (s *Scaffolder) hostAnalyzerVersion(tool, fallback string) string {
	probe := s.HostVersion
	if probe == nil {
		probe = defaultHostVersionProbe
	}
	version, err := probe(tool)
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	base := strings.TrimPrefix(fallback, "v")
	if err != nil || !sharedVersionPattern.MatchString(version) {
		return fallback
	}
	parts := strings.Split(version, ".")
	baseParts := strings.Split(base, ".")
	if parts[0] != baseParts[0] || parts[1] != baseParts[1] {
		return fallback
	}
	if strings.HasPrefix(fallback, "v") {
		return "v" + version
	}
	return version
}

// resolvePythonVersion never follows the host. mise installs Python from
// python-build-standalone builds and verifies each one's GitHub attestation, and
// builds from before attestations existed fail ("No GitHub artifact attestations
// found"): `python@3.10.2` and `python@3.12.1` do, and 3.12.3 is what Ubuntu 24.04
// ships. A host release cannot be assumed installable, so Python keeps its
// bundled pins (see resolveJavaVersion).
func (s *Scaffolder) resolvePythonVersion(repoRoot, selector string, p Prompter) (string, error) {
	return resolveVersion(pythonResolver, repoRoot, selector, p)
}

func readNodeVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".node-version", ".nvmrc", ".tool-versions", "package.json"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Node version hint from %s: %w", rel, err)
		}
		if version, ok := parseNodeVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func readDotnetVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{"global.json", "Directory.Build.props", "Directory.Build.targets", "Directory.Packages.props"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read .NET version hint from %s: %w", rel, err)
		}
		if version, ok := parseDotnetVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parseDotnetVersionHint(name string, data []byte) (string, bool) {
	if name == "global.json" {
		type globalJSON struct {
			SDK struct {
				Version string `json:"version"`
			} `json:"sdk"`
		}
		var doc globalJSON
		if err := json.Unmarshal(data, &doc); err == nil {
			if version := strings.TrimSpace(doc.SDK.Version); version != "" {
				return version, true
			}
		}
	}
	return "", false
}

func parseNodeVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".node-version", ".nvmrc":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && (fields[0] == "node" || fields[0] == "nodejs") {
				return fields[1], true
			}
		}
	case "package.json":
		type packageJSON struct {
			Engines struct {
				Node string `json:"node"`
			} `json:"engines"`
			Volta struct {
				Node string `json:"node"`
			} `json:"volta"`
		}
		var pkg packageJSON
		if err := json.Unmarshal(data, &pkg); err == nil {
			if version := strings.TrimSpace(pkg.Volta.Node); version != "" {
				return version, true
			}
			if version := strings.TrimSpace(pkg.Engines.Node); version != "" {
				return version, true
			}
		}
	}
	return "", false
}

func readPythonVersionHint(repoRoot string) (string, bool, error) {
	for _, rel := range []string{".python-version", "pyproject.toml", ".tool-versions", "setup.cfg", "setup.py"} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read Python version hint from %s: %w", rel, err)
		}
		if version, ok := parsePythonVersionHint(rel, data); ok {
			return version, true, nil
		}
	}
	return "", false, nil
}

func parsePythonVersionHint(name string, data []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	switch name {
	case ".python-version":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			return line, true
		}
	case ".tool-versions":
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "python" {
				return fields[1], true
			}
		}
	default:
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			lowerLine := strings.ToLower(line)
			if strings.Contains(lowerLine, "requires-python") || strings.Contains(lowerLine, "python_requires") {
				parts := strings.SplitN(line, "=", 2)
				if len(parts) >= 2 {
					value := strings.TrimSpace(parts[1])
					value = strings.Trim(value, "\"' ")
					for _, c := range []string{",", ">", "<", "=", "!"} {
						value = strings.ReplaceAll(value, c, " ")
					}
					fields := strings.Fields(value)
					for _, f := range fields {
						f = strings.TrimSpace(f)
						if f != "" && f[0] >= '0' && f[0] <= '9' {
							return f, true
						}
					}
				}
			}
		}
	}
	return "", false
}

// versionAtLeast reports whether the resolved version string is equal to or
// greater than the minimum version. It compares numeric dot-separated
// segments left to right, tolerating missing trailing segments on either side
// and a leading "v" prefix on the resolved version.
func versionAtLeast(resolved, min string) bool {
	resolved = strings.TrimPrefix(strings.TrimSpace(resolved), "v")
	min = strings.TrimPrefix(strings.TrimSpace(min), "v")
	resolvedParts := strings.Split(resolved, ".")
	minParts := strings.Split(min, ".")
	for i := 0; i < len(resolvedParts) || i < len(minParts); i++ {
		var a, b int
		if i < len(resolvedParts) {
			a, _ = strconv.Atoi(nonNumericSuffix(resolvedParts[i]))
		}
		if i < len(minParts) {
			b, _ = strconv.Atoi(nonNumericSuffix(minParts[i]))
		}
		if a != b {
			return a > b
		}
	}
	return true
}

func nonNumericSuffix(s string) string {
	for i, r := range s {
		if r < '0' || r > '9' {
			return s[:i]
		}
	}
	return s
}

// renderAnalyzerMetadataLine derives the metadata line from the canonical
// analyzer list returned by analyzerList, deterministically derived from the
// resolved toolchain versions so gated analyzers only appear when they would
// actually be installed.
func renderAnalyzerMetadataLine(preset, goVersion, nodeVersion, dotnetVersion, rustVersion string) string {
	analyzers := analyzerList(preset, goVersion, nodeVersion, dotnetVersion, rustVersion)
	if len(analyzers) == 0 {
		return "# sandman analyzers: manual"
	}
	return "# sandman analyzers: " + strings.Join(analyzers, ",")
}

// nodeSupportsESLint reports whether the bundled ESLint runs on a Node release.
// ESLint declares `engines.node: ^20.19.0 || ^22.13.0 || >=24`, which is not a
// single minimum: Node 21, 23 and 22.0 to 22.12 fall between its ranges, and
// ESLint crashes there (`util.styleText is not a function`). The metadata line
// and the install command both ask this one predicate. Raise it with
// DefaultESLintVersion.
func nodeSupportsESLint(nodeVersion string) bool {
	nodeVersion = strings.TrimPrefix(strings.TrimSpace(nodeVersion), "v")
	major, err := strconv.Atoi(strings.SplitN(nodeVersion, ".", 2)[0])
	if err != nil {
		return false
	}
	// A bare major resolves to its newest release, which clears the minor floor.
	exact := strings.Contains(nodeVersion, ".")
	switch {
	case major == 20:
		return !exact || versionAtLeast(nodeVersion, "20.19")
	case major == 22:
		return !exact || versionAtLeast(nodeVersion, "22.13")
	default:
		return major >= 24
	}
}

func analyzerList(preset, goVersion, nodeVersion, dotnetVersion, rustVersion string) []string {
	switch preset {
	case goBuildToolsPreset:
		var out []string
		if versionAtLeast(goVersion, minGoVersionForGocognit) {
			out = append(out, "gocognit@"+DefaultGocognitVersion)
		}
		out = append(out, "gocyclo@"+DefaultGocycloVersion)
		return out
	case dotnetBuildToolsPreset:
		if !versionAtLeast(dotnetVersion, minDotnetVersionForDotnetCrap) {
			return nil
		}
		return []string{"dotnet-crap@" + DefaultCrap4DotnetVersion}
	case nodeBuildToolsPreset:
		if !nodeSupportsESLint(nodeVersion) {
			return nil
		}
		return []string{"eslint@" + DefaultESLintVersion}
	case pythonBuildToolsPreset:
		return []string{"radon@" + DefaultRadonVersion}
	case elixirBuildToolsPreset:
		return []string{"credo@" + DefaultCredoVersion}
	case rubyBuildToolsPreset:
		return []string{"flog@" + DefaultFlogVersion}
	case rustBuildToolsPreset:
		return []string{"clippy@" + rustVersion}
	case javaBuildToolsPreset:
		return []string{"pmd@" + DefaultPMDVersion}
	default:
		return nil
	}
}

func renderAnalyzerInstallCommands(preset, goVersion, nodeVersion, dotnetVersion string) string {
	switch preset {
	case goBuildToolsPreset:
		var out strings.Builder
		out.WriteString("ENV PATH=\"/.local/share/go/bin:$PATH\"\n")
		if versionAtLeast(goVersion, minGoVersionForGocognit) {
			out.WriteString("RUN go install github.com/uudashr/gocognit/cmd/gocognit@" + DefaultGocognitVersion + "\n")
		}
		out.WriteString("RUN go install github.com/fzipp/gocyclo/cmd/gocyclo@" + DefaultGocycloVersion + "\n")
		return out.String()
	case dotnetBuildToolsPreset:
		if !versionAtLeast(dotnetVersion, minDotnetVersionForDotnetCrap) {
			return ""
		}
		return "RUN dotnet tool install -g Crap4DotNet --version " + DefaultCrap4DotnetVersion + "\n" +
			"ENV PATH=\"/root/.dotnet/tools:$PATH\"\n"
	case nodeBuildToolsPreset:
		if !nodeSupportsESLint(nodeVersion) {
			return ""
		}
		return "RUN npm install -g eslint@" + DefaultESLintVersion + "\n"
	case pythonBuildToolsPreset:
		return "RUN pip3 install radon==" + DefaultRadonVersion + "\n" +
			"RUN ln -sf \"$(dirname \"$(mise which python3)\")/radon\" /usr/local/bin/radon\n"
	case elixirBuildToolsPreset:
		return "RUN mix escript.install hex credo " + DefaultCredoVersion + " --force\n" +
			"ENV PATH=\"/root/.mix/escripts:$PATH\"\n"
	case rubyBuildToolsPreset:
		return "RUN gem install flog -v " + DefaultFlogVersion + "\n" +
			"RUN ln -sf \"$(dirname \"$(mise which ruby)\")/flog\" /usr/local/bin/flog\n"
	case rustBuildToolsPreset:
		return ""
	default:
		return ""
	}
}

func renderGoInstallCommand(version string) string {
	return fmt.Sprintf("RUN mise use -g --pin go@%s\n", version)
}

func renderDotnetInstallCommand(version string) string {
	return fmt.Sprintf("RUN mise use -g --pin dotnet@%s\n", version)
}

func renderNodeInstallCommand(version string) string {
	var out strings.Builder
	out.WriteString(fmt.Sprintf("RUN mise use -g --pin node@%s\n", version))
	// Node 25 removed the bundled corepack; install an exact release so the
	// shim exists and the pin stays reproducible (ADR-0007).
	if versionAtLeast(version, minNodeVersionWithoutCorepack) {
		out.WriteString(fmt.Sprintf("RUN npm install -g corepack@%s && mise reshim\n", DefaultCorepackVersion))
	}
	out.WriteString("RUN corepack enable\n")
	return out.String()
}

func renderPythonInstallCommand(version string) string {
	var out strings.Builder
	out.WriteString(fmt.Sprintf(`RUN --mount=type=secret,id=github_token if [ -s /run/secrets/github_token ]; then export GITHUB_TOKEN="$(cat /run/secrets/github_token)"; export MISE_GITHUB_TOKEN="$GITHUB_TOKEN"; fi; mise use -g --pin python@%s
`, version))
	out.WriteString("RUN pip3 install uv==" + DefaultUVVersion + "\n")
	out.WriteString("RUN ln -sf \"$(dirname \"$(mise which python3)\")/uv\" /usr/local/bin/uv\n")
	return out.String()
}

// deriveErlangOTPFromElixir returns the matching Erlang/OTP major release
// for the given Elixir version. When the version string includes the
// `-otp-<NN>` suffix (mise's canonical Elixir version form), the OTP is
// extracted from there. Otherwise the bundled Elixir-OTP table is
// consulted by major.minor prefix, falling back to the catalog default.
func deriveErlangOTPFromElixir(version string) (string, error) {
	version = strings.TrimSpace(version)
	if version == "" {
		return bundledElixirDefaultOTP, nil
	}
	if idx := strings.Index(version, "-otp-"); idx >= 0 {
		otp := strings.TrimSpace(version[idx+len("-otp-"):])
		if otp != "" {
			otp = strings.TrimFunc(otp, func(r rune) bool {
				return r < '0' || r > '9'
			})
			if otp != "" {
				return otp, nil
			}
		}
	}
	if match := elixirVersionPattern.FindStringSubmatch(version); len(match) == 3 {
		key := match[1] + "." + match[2]
		if otp, ok := bundledElixirOTPMap[key]; ok {
			return otp, nil
		}
	}
	return bundledElixirDefaultOTP, nil
}

// renderElixirInstallCommand returns the Dockerfile RUN lines for pinning
// erlang + elixir via mise and installing the mainstream companion
// tooling (hex, rebar3). The elixir line uses the full pinned string
// (which keeps the `-otp-<NN>` suffix so the mise shim is unambiguous).
// Debian 12 can run the Ubuntu 22 build because its glibc is newer. Avoiding a
// source build also keeps Erlang installation reliable on virtual CPUs.
func renderElixirInstallCommand(elixirVersion, otpVersion string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "RUN ImageOS=ubuntu22 MISE_ERLANG_COMPILE=false mise use -g --pin erlang@%s\n", otpVersion)
	fmt.Fprintf(&out, "RUN mise use -g --pin elixir@%s\n", elixirVersion)
	out.WriteString("RUN mix local.hex --force\n")
	out.WriteString("RUN mix local.rebar --force\n")
	return out.String()
}

func renderRubyInstallCommand(version string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "RUN MISE_RUBY_COMPILE=false mise use -g --pin ruby@%s\n", version)
	out.WriteString("RUN gem install bundler -v " + bundlerVersionForRuby(version) + "\n")
	return out.String()
}

func renderRustInstallCommand(version string) string {
	var out strings.Builder
	out.WriteString("ENV RUSTUP_HOME=\"/usr/local/rustup\"\n")
	out.WriteString("ENV CARGO_HOME=\"/usr/local/cargo\"\n")
	out.WriteString("ENV PATH=\"/usr/local/cargo/bin:$PATH\"\n")
	out.WriteString(fmt.Sprintf("RUN mise use -g --pin rust@%s\n", version))
	out.WriteString("RUN rustup component add rustfmt clippy && chmod -R a+rx /usr/local/cargo /usr/local/rustup && chmod a+rwx /usr/local/cargo\n")
	out.WriteString("RUN rustc --version && cargo --version && rustfmt --version && cargo clippy --version\n")
	return out.String()
}

func renderJavaInstallCommand(version string) string {
	installVersion := version
	if ltsPin := bundledJavaVersionCatalog["lts"]; strings.HasPrefix(version, ltsPin) {
		installVersion = strings.Split(ltsPin, ".")[0]
	}
	return fmt.Sprintf("RUN mise use -g --pin java@%s\n", installVersion)
}

func renderAgentInstallCommand(agent, version string) string {
	installer, ok := agentInstallers[agent]
	if !ok {
		return ""
	}
	return installer.InstallCommand(version)
}

func agentInstallName(agent string) string {
	installer, ok := agentInstallers[agent]
	if !ok {
		return agent
	}
	return installer.InstallName()
}

func (s *Scaffolder) formatInitSummary(presetName string, installs []agentInstall, goVersion, dotnetVersion, nodeVersion, pythonVersion, elixirVersion, erlangVersion, rubyVersion, rustVersion, javaVersion string, scaffoldedFiles []string, skillFolderPath string) string {
	var b strings.Builder
	b.WriteString("Scaffold complete.\n\n")
	b.WriteString(fmt.Sprintf("  Preset:   %s\n", presetName))
	b.WriteString("  Toolchain:\n")
	if goVersion != "" {
		b.WriteString(fmt.Sprintf("    go:      %s\n", goVersion))
	}
	if dotnetVersion != "" {
		b.WriteString(fmt.Sprintf("    dotnet:  %s\n", dotnetVersion))
	}
	if nodeVersion != "" {
		b.WriteString(fmt.Sprintf("    node:    %s\n", nodeVersion))
	}
	if pythonVersion != "" {
		b.WriteString(fmt.Sprintf("    python:  %s\n", pythonVersion))
	}
	if elixirVersion != "" {
		b.WriteString(fmt.Sprintf("    elixir:  %s\n", elixirVersion))
	}
	if erlangVersion != "" {
		b.WriteString(fmt.Sprintf("    erlang:  %s\n", erlangVersion))
	}
	if rubyVersion != "" {
		b.WriteString(fmt.Sprintf("    ruby:    %s\n", rubyVersion))
	}
	if rustVersion != "" {
		b.WriteString(fmt.Sprintf("    rust:    %s\n", rustVersion))
	}
	if javaVersion != "" {
		b.WriteString(fmt.Sprintf("    java:    %s\n", javaVersion))
	}
	packages := make([]string, 0, len(installs))
	for _, install := range installs {
		packages = append(packages, fmt.Sprintf("%s@%s", agentInstallName(install.name), install.version))
	}
	label := "Agent:   "
	if len(installs) > 1 {
		label = "Agents:  "
	}
	b.WriteString(fmt.Sprintf("  %s %s\n", label, strings.Join(packages, ", ")))
	b.WriteString(fmt.Sprintf("  Files:    %s\n", strings.Join(scaffoldedFiles, ", ")))
	b.WriteString(fmt.Sprintf("  Skills:   %s\n", skillFolderPath))
	b.WriteString("\n")
	b.WriteString("WARNING: .sandman/Dockerfile is a minimal BuildToolsPreset.\n")
	b.WriteString("Before starting work with Sandman, review and extend it with the\n")
	b.WriteString("project-specific tools, runtimes, and system packages needed.\n")
	return b.String()
}

// ValidateDockerfileMetadata fails when scaffold metadata drift is detected.
// Metadata-free Dockerfiles are treated as opaque custom files.
// tool-version and mise-version are intentionally not validated here because
// runtime config has no canonical pinned value to compare against.
//
// requiredAgents names the built-in agent presets the run needs inside the
// image; the installed-agents header, the only record of what the image
// installs, must contain each of them, so a run whose agent is missing from the
// image fails before any container starts. A `# sandman default-agent:` header
// written by an earlier Sandman is ignored.
func ValidateDockerfileMetadata(repoRoot, expectedBuildTools string, requiredAgents []string) error {
	if strings.TrimSpace(expectedBuildTools) == "" {
		expectedBuildTools = defaultBuildToolsPreset
	}
	layout := paths.NewLayout(&config.Config{}, repoRoot)
	dockerfilePath := layout.DockerfilePath()
	if err := rejectRetiredOpenCodeInstall(dockerfilePath); err != nil {
		return err
	}
	meta, found, err := readDockerfileMetadata(dockerfilePath)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if meta.BuildToolsPreset != expectedBuildTools {
		return fmt.Errorf("scaffold metadata drift: Dockerfile build-tools %q does not match expected %q", meta.BuildToolsPreset, expectedBuildTools)
	}
	for _, agent := range requiredAgents {
		agent = config.CanonicalAgentName(strings.TrimSpace(agent))
		if agent == "" || slices.Contains(meta.InstalledAgents, agent) {
			continue
		}
		return fmt.Errorf("scaffold metadata drift: Dockerfile installed-agents %v does not include agent %q; re-run `sandman init --install-agents %s`",
			meta.InstalledAgents, agent, strings.Join(append(slices.Clone(meta.InstalledAgents), agent), ","))
	}
	return validateCACertMetadata(layout.SandmanDir, meta.CACerts)
}

// retiredOpenCodePackage is the npm package of OpenCode v1, which Sandman no
// longer supports. A Dockerfile that installs it is a stale image from before
// the opencode preset ran OpenCode v2.
const retiredOpenCodePackage = "opencode-ai"

// rejectRetiredOpenCodeInstall fails container preflight when the Dockerfile
// installs OpenCode v1, whether or not it carries scaffold metadata, so the
// operator re-initializes before any container starts. A missing Dockerfile is
// not an error here; the caller decides whether one is required.
func rejectRetiredOpenCodeInstall(dockerfilePath string) error {
	data, err := os.ReadFile(dockerfilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read Dockerfile: %w", err)
	}
	if line, found := retiredOpenCodeInstallLine(string(data)); found {
		return fmt.Errorf("OpenCode v1 is no longer supported; re-run `sandman init` (.sandman/Dockerfile line %d installs %s)", line, retiredOpenCodePackage)
	}
	return nil
}

// retiredOpenCodeInstallLine returns the first line of a Dockerfile
// instruction that installs the retired OpenCode v1 package. Comment lines,
// including those inside a continued instruction, are ignored, and a
// continued instruction is read as one.
func retiredOpenCodeInstallLine(dockerfile string) (int, bool) {
	var instruction strings.Builder
	first := 0
	for number, raw := range strings.Split(dockerfile, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.HasPrefix(line, "#") || (line == "" && instruction.Len() == 0) {
			continue
		}
		if instruction.Len() == 0 {
			first = number + 1
		}
		continued := strings.HasSuffix(line, "\\")
		instruction.WriteString(" " + strings.TrimSuffix(line, "\\"))
		if continued {
			continue
		}
		if installsRetiredOpenCode(instruction.String()) {
			return first, true
		}
		instruction.Reset()
	}
	if instruction.Len() > 0 && installsRetiredOpenCode(instruction.String()) {
		return first, true
	}
	return 0, false
}

// installsRetiredOpenCode reports whether a RUN instruction hands the retired
// package to a JavaScript package manager's install command.
func installsRetiredOpenCode(instruction string) bool {
	words := strings.FieldsFunc(instruction, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()\"'`", r)
	})
	if len(words) == 0 || !strings.EqualFold(words[0], "RUN") {
		return false
	}
	var packageManager, install, retired bool
	for _, word := range words[1:] {
		if strings.HasPrefix(word, "#") {
			break
		}
		switch word {
		case "npm", "pnpm", "yarn", "bun":
			packageManager = true
		case "install", "i", "add":
			install = true
		}
		if word == retiredOpenCodePackage || strings.HasPrefix(word, retiredOpenCodePackage+"@") {
			retired = true
		}
	}
	return packageManager && install && retired
}

type dockerfileMetadata struct {
	BuildToolsPreset string
	InstalledAgents  []string
	GoVersion        string
	NodeVersion      string
	PythonVersion    string
	ElixirVersion    string
	ErlangVersion    string
	RubyVersion      string
	RustVersion      string
	JavaVersion      string
	ToolVersion      string
	MiseVersion      string
	RtkVersion       string
	Analyzers        string
	CACerts          []string
}

func readDockerfileMetadata(path string) (dockerfileMetadata, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return dockerfileMetadata{}, false, nil
		}
		return dockerfileMetadata{}, false, fmt.Errorf("read Dockerfile metadata: %w", err)
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	meta := dockerfileMetadata{}
	found := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			if found {
				break
			}
			continue
		}
		if !strings.HasPrefix(line, "#") {
			if found {
				break
			}
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(line, "#"))
		if !strings.HasPrefix(strings.ToLower(text), "sandman ") {
			if found {
				break
			}
			continue
		}
		found = true
		kv := strings.TrimSpace(text[len("sandman "):])
		key, value, ok := strings.Cut(kv, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(strings.ToLower(key)) {
		case "build-tools":
			meta.BuildToolsPreset = strings.TrimSpace(value)
		case "installed-agents":
			parts := strings.Split(strings.TrimSpace(value), ",")
			meta.InstalledAgents = meta.InstalledAgents[:0]
			for _, part := range parts {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					meta.InstalledAgents = append(meta.InstalledAgents, config.CanonicalAgentName(trimmed))
				}
			}
		case "tool-version":
			meta.ToolVersion = strings.TrimSpace(value)
		case "go-version":
			meta.GoVersion = strings.TrimSpace(value)
		case "node-version":
			meta.NodeVersion = strings.TrimSpace(value)
		case "python-version":
			meta.PythonVersion = strings.TrimSpace(value)
		case "elixir-version":
			meta.ElixirVersion = strings.TrimSpace(value)
		case "erlang-version":
			meta.ErlangVersion = strings.TrimSpace(value)
		case "ruby-version":
			meta.RubyVersion = strings.TrimSpace(value)
		case "rust-version":
			meta.RustVersion = strings.TrimSpace(value)
		case "java-version":
			meta.JavaVersion = strings.TrimSpace(value)
		case "mise-version":
			meta.MiseVersion = strings.TrimSpace(value)
		case "rtk-version":
			meta.RtkVersion = strings.TrimSpace(value)
		case "analyzers":
			meta.Analyzers = strings.TrimSpace(value)
		case "ca-certs":
			meta.CACerts = nil
			for _, part := range strings.Split(value, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					meta.CACerts = append(meta.CACerts, trimmed)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return dockerfileMetadata{}, false, fmt.Errorf("scan Dockerfile metadata: %w", err)
	}
	return meta, found, nil
}

// InstalledAgentsFor returns the agents the repository's sandbox image
// installs, read from the `# sandman installed-agents:` header of
// .sandman/Dockerfile. See InstalledAgentsAt.
func InstalledAgentsFor(repoRoot, sandboxMode string) config.InstalledAgents {
	if strings.TrimSpace(repoRoot) == "" {
		return config.InstalledAgents{}
	}
	return InstalledAgentsAt(paths.NewLayout(&config.Config{}, repoRoot).DockerfilePath(), sandboxMode)
}

// InstalledAgentsAt returns the agents the Dockerfile at dockerfilePath
// installs. The result is unenforced, so nothing is refused, in worktree
// sandbox mode (host tools and credentials are the user's responsibility),
// for a missing or unreadable Dockerfile, and for a Dockerfile without Sandman
// header lines, which is an opaque custom file.
func InstalledAgentsAt(dockerfilePath, sandboxMode string) config.InstalledAgents {
	if strings.TrimSpace(sandboxMode) == "worktree" {
		return config.InstalledAgents{}
	}
	meta, found, err := readDockerfileMetadata(dockerfilePath)
	if err != nil || !found {
		return config.InstalledAgents{}
	}
	return config.EnforceInstalledAgents(meta.InstalledAgents)
}
