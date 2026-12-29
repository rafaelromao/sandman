package scaffold

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/rafaelromao/sandman/internal/config"
)

const defaultBuildToolsPreset = "generic"

const goBuildToolsPreset = "go"

const dotnetBuildToolsPreset = "dotnet"

const nodeBuildToolsPreset = "node"

const pythonBuildToolsPreset = "python"

const elixirBuildToolsPreset = "elixir"

const rubyBuildToolsPreset = "ruby"

const rustBuildToolsPreset = "rust"

const javaBuildToolsPreset = "java"

// DefaultMISEVersion must read GitHub attestations with a retry and a second
// source. v2026.5.8 asked api.github.com only once, so one lost request failed
// the whole Python image build.
const DefaultMISEVersion = "v2026.11.16"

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
