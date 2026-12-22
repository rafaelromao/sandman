package scaffold

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

type hostLanguagePrompter struct {
	Prompter
	selectedHost bool
}

var defaultHostLanguageVersionProbe = probeHostLanguageVersion

var hostElixirVersionPattern = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)-otp-([0-9]+)$`)
var hostElixirRuntimePattern = regexp.MustCompile(`(?m)^Erlang/OTP ([0-9]+)(?:\s|$)`)
var hostElixirBuildPattern = regexp.MustCompile(`(?m)^Elixir ([0-9]+\.[0-9]+\.[0-9]+) \(compiled with Erlang/OTP ([0-9]+)\)\s*$`)

// toolchainVersions are the pinned versions of the one language toolchain a
// preset installs; only the selected preset's fields are set.
type toolchainVersions struct {
	goVersion, dotnetVersion, nodeVersion, pythonVersion, rubyVersion, rustVersion, javaVersion string
	elixirVersion, erlangVersion                                                                string
}

// renderableVersionPattern is the character set a resolved toolchain version
// may use. The version is written verbatim into the Dockerfile's metadata
// comments and `RUN` instructions, so whitespace, line breaks and shell syntax
// would change the recipe. Every real release identifier fits (1.26.3,
// 9.0.100-preview.7.24407.12, 1.18.4-otp-28, 21.0.2+13, nightly-2024-01-01).
var renderableVersionPattern = regexp.MustCompile(`^[0-9A-Za-z.+_-]+$`)

// validate refuses a resolved version the Dockerfile cannot carry verbatim.
// Only the selected preset's fields are set; empty fields are not rendered.
func (v toolchainVersions) validate() error {
	for _, field := range []struct{ label, version string }{
		{goResolver.label, v.goVersion},
		{dotnetResolver.label, v.dotnetVersion},
		{nodeResolver.label, v.nodeVersion},
		{pythonResolver.label, v.pythonVersion},
		{elixirResolver.label, v.elixirVersion},
		{"Erlang/OTP", v.erlangVersion},
		{rubyResolver.label, v.rubyVersion},
		{rustResolver.label, v.rustVersion},
		{javaResolver.label, v.javaVersion},
	} {
		if field.version != "" && !renderableVersionPattern.MatchString(field.version) {
			return fmt.Errorf("refuse %s version %q: a toolchain version may contain only letters, digits, '.', '+', '_' and '-'", field.label, field.version)
		}
	}
	return nil
}

// resolveToolchainVersions resolves the toolchain version for a preset:
// explicit selector, then repository hint, then the host, then the bundled
// default. Whatever the source, the result is checked here, where resolution
// ends and before init writes config.yaml or renders the Dockerfile.
func (s *Scaffolder) resolveToolchainVersions(preset, repoRoot, selector string, p Prompter) (toolchainVersions, error) {
	var v toolchainVersions
	var err error
	switch preset {
	case goBuildToolsPreset:
		v.goVersion, err = s.resolveGoVersion(repoRoot, selector, p)
	case dotnetBuildToolsPreset:
		v.dotnetVersion, err = s.resolveDotnetVersion(repoRoot, selector, p)
	case nodeBuildToolsPreset:
		v.nodeVersion, err = s.resolveNodeVersion(repoRoot, selector, p)
	case pythonBuildToolsPreset:
		v.pythonVersion, err = s.resolvePythonVersion(repoRoot, selector, p)
	case elixirBuildToolsPreset:
		v.elixirVersion, v.erlangVersion, err = s.resolveElixirPair(repoRoot, selector, p)
	case rubyBuildToolsPreset:
		v.rubyVersion, err = s.resolveRubyVersion(repoRoot, selector, p)
	case rustBuildToolsPreset:
		v.rustVersion, err = s.resolveRustVersion(repoRoot, selector, p)
	case javaBuildToolsPreset:
		v.javaVersion, err = s.resolveJavaVersion(repoRoot, selector, p)
	}
	if err != nil {
		return v, err
	}
	return v, v.validate()
}

// resolveElixirPair resolves Elixir together with the Erlang/OTP release it
// is installed with. The host pair is read and validated once, before `host`
// is offered, and that same pair is what a host selection pins: a host `erl`
// that answered once must still be usable after the user picks it.
func (s *Scaffolder) resolveElixirPair(repoRoot, selector string, p Prompter) (elixir, erlang string, err error) {
	var hostOTP string
	elixir, hostSelected, err := s.resolveLanguageWithHostCandidate(elixirResolver, repoRoot, selector, p, func() (string, error) {
		version, otp, err := s.hostElixirPair()
		hostOTP = otp
		return version, err
	})
	if err != nil {
		return "", "", err
	}
	if hostSelected {
		return elixir, hostOTP, nil
	}
	erlang, err = deriveErlangOTPFromElixir(elixir)
	return elixir, erlang, err
}

func (p *hostLanguagePrompter) Select(message string, choices []string) (string, error) {
	selected, err := p.Prompter.Select(message, append([]string{"host"}, choices...))
	if errors.Is(err, io.EOF) || (err == nil && (selected == "host" || selected == "")) {
		p.selectedHost = true
		return "latest", nil
	}
	return selected, err
}

func (s *Scaffolder) resolveLanguageWithHost(r versionResolver, root, selector string, p Prompter) (string, error) {
	version, _, err := s.resolveLanguageWithHostSelection(r, root, selector, p)
	return version, err
}

func (s *Scaffolder) resolveLanguageWithHostSelection(r versionResolver, root, selector string, p Prompter) (string, bool, error) {
	return s.resolveLanguageWithHostCandidate(r, root, selector, p, func() (string, error) {
		return s.hostLanguageVersion(r.miseTool)
	})
}

// resolveLanguageWithHostCandidate resolves a toolchain version: an explicit
// selector, then a repository hint, then the host, then the bundled default.
// candidate reads the host's version once, validated and ready to pin; it is
// not called when a selector or hint decides, and a failure means the host is
// not offered. The bool reports that the host version was chosen.
func (s *Scaffolder) resolveLanguageWithHostCandidate(r versionResolver, root, selector string, p Prompter, candidate func() (string, error)) (string, bool, error) {
	if strings.TrimSpace(selector) != "" {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	_, found, err := r.hintReader(root)
	if err != nil {
		return "", false, err
	}
	if found {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	host, err := candidate()
	if err != nil {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	if p == nil {
		return host, true, nil
	}
	wrapped := &hostLanguagePrompter{Prompter: p}
	resolved, err := resolveVersion(r, root, selector, wrapped)
	if err != nil {
		return "", false, err
	}
	if wrapped.selectedHost {
		return host, true, nil
	}
	return resolved, false, nil
}

// minHostLanguageVersion is the oldest host toolchain offered for pinning: the
// recipe generated for it must be able to build. Node before 18 is end of life
// and, before 14.19 and 16.9, ships no corepack, so `corepack enable` fails. Go
// before 1.18 cannot `go install` the gocyclo analyzer the recipe always adds.
// Rust before 1.31 has no rustfmt component, which the recipe always adds. .NET
// before 6.0 cannot create a project on the image. OTP before 27.2.2 cannot reach Hex.
var minHostLanguageVersion = map[string]string{"node": "18", "go": minGoVersionForGocyclo, "rust": minRustVersionForComponents, "dotnet": minDotnetVersionOnBookworm, "erlang": minOTPVersionForHex}

// hostLanguageVersion uses only unambiguous stable version strings. Project
// hints and explicit selectors take precedence at the call site.
func (s *Scaffolder) hostLanguageVersion(tool string) (string, error) {
	probe := s.HostVersion
	if probe == nil {
		probe = defaultHostLanguageVersionProbe
	}
	version, err := probe(tool)
	version = strings.TrimPrefix(version, "v")
	valid := sharedVersionPattern.MatchString(version)
	if tool == "elixir" {
		valid = hostElixirVersionPattern.MatchString(version)
	}
	if err != nil || !valid {
		return "", fmt.Errorf("host %s version unavailable", tool)
	}
	if min, ok := minHostLanguageVersion[tool]; ok && !versionAtLeast(version, min) {
		return "", fmt.Errorf("host %s %s is older than the supported %s", tool, version, min)
	}
	return version, nil
}

// hostElixirPair reads the host's Elixir (`X.Y.Z-otp-N`) and the exact OTP
// release it runs on, once, and returns both so the caller never has to probe
// again after selection. The pair is returned only when the image generated for
// it can be built: the OTP release matches the Elixir build, Elixir meets the
// bundled Credo's floor, and mise has a checksummed record for both precompiled
// builds. A matching major is not enough: mise refuses an OTP build record that
// has no checksum, and the Ubuntu 22.04 catalog has one only from OTP 27.2.1, so
// a distribution's Erlang is usually not installable. Anything unconfirmed
// returns an error, so an unusable pair is never offered and the bundled pair
// is kept.
func (s *Scaffolder) hostElixirPair() (elixir, otp string, err error) {
	elixir, err = s.hostLanguageVersion("elixir")
	if err != nil {
		return "", "", err
	}
	match := hostElixirVersionPattern.FindStringSubmatch(elixir)
	if !versionAtLeast(match[1], minElixirVersionForCredo) {
		return "", "", fmt.Errorf("host Elixir %s is older than the %s the bundled Credo supports", elixir, minElixirVersionForCredo)
	}
	otp, err = s.hostLanguageVersion("erlang")
	if err != nil || !strings.HasPrefix(otp, match[2]+".") {
		return "", "", fmt.Errorf("host Elixir %s requires a matching, readable OTP %s release", elixir, match[2])
	}
	if !s.assetAvailable(otpBuildURL(otp)) || !s.assetAvailable(elixirBuildURL(elixir)) {
		return "", "", fmt.Errorf("host Elixir %s on OTP %s has no checksummed precompiled build record", elixir, otp)
	}
	return elixir, otp, nil
}

// languageVersionParsers read the version a language toolchain prints. A
// parser returns "" when the output is not the shape it expects.
var languageVersionParsers = map[string]func(fields []string) string{
	"go": func(fields []string) string {
		if len(fields) >= 3 && fields[0] == "go" && fields[1] == "version" {
			return strings.TrimPrefix(fields[2], "go")
		}
		return ""
	},
	"node":   func(fields []string) string { return strings.TrimPrefix(onlyField(fields), "v") },
	"dotnet": func(fields []string) string { return onlyField(fields) },
	"python": namedVersionFold("python"),
	"ruby":   namedVersionFold("ruby"),
	"rust":   namedVersionFold("rustc"),
	// Read for detection only: Java, Python and Ruby are never pinned from the
	// host (ADR-0007; see resolveJavaVersion, resolvePythonVersion and
	// resolveRubyVersion).
	"java": func(fields []string) string {
		if len(fields) >= 2 && (fields[0] == "openjdk" || fields[0] == "java") {
			return strings.Trim(fields[1], `"`)
		}
		return ""
	},
}

// namedVersionFold parses `<name> <version>...`, ignoring the name's case.
func namedVersionFold(name string) func(fields []string) string {
	return func(fields []string) string {
		if len(fields) >= 2 && strings.EqualFold(fields[0], name) {
			return fields[1]
		}
		return ""
	}
}

// languageProbeArgs are the arguments that make a toolchain print its version.
// The go command has no `--version` flag.
func languageProbeArgs(tool string) []string {
	if tool == "go" {
		return []string{"version"}
	}
	return []string{"--version"}
}

// languageProbeCommand is the executable that reports a toolchain's version.
func languageProbeCommand(tool string) string {
	if tool == "rust" {
		return "rustc"
	}
	return tool
}

// probeHostLanguageVersion reads the version of a language toolchain from the
// copy installed on this host. Every command it runs shares one deadline and
// goes through the bounded host-probe boundary.
func probeHostLanguageVersion(tool string) (string, error) {
	probe := newHostProbe()
	switch tool {
	case "erlang":
		return probeHostOTPPatchVersion(probe)
	case "elixir":
		return probeHostElixirVersion(probe)
	}
	parse, ok := languageVersionParsers[tool]
	if !ok {
		return "", fmt.Errorf("unsupported host language %q", tool)
	}
	out, err := probe.combinedOutput(languageProbeCommand(tool), languageProbeArgs(tool)...)
	if err != nil {
		return "", err
	}
	if version := parse(strings.Fields(string(out))); sharedVersionPattern.MatchString(version) {
		return version, nil
	}
	return "", fmt.Errorf("host %s version unavailable", tool)
}

// probeHostOTPPatchVersion reads the exact OTP release (for example 29.1.2) the
// host's Erlang runs, which `erl -version` does not report.
func probeHostOTPPatchVersion(probe *hostProbe) (string, error) {
	const readOTPVersion = `case file:read_file(filename:join([code:root_dir(),"releases",erlang:system_info(otp_release),"OTP_VERSION"])) of {ok,V} -> io:put_chars(V); _ -> halt(1) end, halt().`
	out, err := probe.output("erl", "-noshell", "-eval", readOTPVersion)
	version := strings.TrimSpace(string(out))
	if err != nil || !sharedVersionPattern.MatchString(version) {
		return "", fmt.Errorf("host OTP patch version unavailable")
	}
	return version, nil
}

// probeHostElixirVersion reads `X.Y.Z-otp-N`, accepting Elixir only when the
// OTP it runs on is the one it was compiled with.
func probeHostElixirVersion(probe *hostProbe) (string, error) {
	out, err := probe.combinedOutput("elixir", "--version")
	if err != nil {
		return "", err
	}
	runtime := hostElixirRuntimePattern.FindStringSubmatch(string(out))
	build := hostElixirBuildPattern.FindStringSubmatch(string(out))
	if len(runtime) == 2 && len(build) == 3 && runtime[1] == build[2] {
		return build[1] + "-otp-" + runtime[1], nil
	}
	return "", fmt.Errorf("host elixir and OTP versions unavailable or mismatched")
}
