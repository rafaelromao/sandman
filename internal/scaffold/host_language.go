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

// resolveToolchainVersions resolves the toolchain version for a preset:
// explicit selector, then repository hint, then the host, then the bundled
// default.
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
	return v, err
}

// resolveElixirPair resolves Elixir together with the Erlang/OTP release it
// is installed with. A host selection pins the exact OTP release the host
// runs; its pair was validated before `host` was offered.
func (s *Scaffolder) resolveElixirPair(repoRoot, selector string, p Prompter) (elixir, erlang string, err error) {
	elixir, hostSelected, err := s.resolveLanguageWithHostSelection(elixirResolver, repoRoot, selector, p)
	if err != nil {
		return "", "", err
	}
	if hostSelected {
		erlang, err = s.hostElixirOTP(elixir)
		return elixir, erlang, err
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
	host, err := s.hostLanguageVersion(r.miseTool)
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
	if tool == "elixir" {
		// Validate the whole pair before it can be offered: Elixir is only
		// usable together with the exact OTP release it runs on.
		if _, err := s.hostElixirOTP(version); err != nil {
			return "", err
		}
	}
	return version, nil
}

// hostElixirOTP returns the host's exact OTP release for the OTP major version
// the given `X.Y.Z-otp-N` Elixir targets. It fails when that release cannot be
// read or is not an N release, so a mismatched host never reaches a picker.
func (s *Scaffolder) hostElixirOTP(elixirVersion string) (string, error) {
	pair := hostElixirVersionPattern.FindStringSubmatch(elixirVersion)
	if pair == nil {
		return "", fmt.Errorf("host elixir version %q does not name its OTP release", elixirVersion)
	}
	otp, err := s.hostLanguageVersion("erlang")
	if err != nil || !strings.HasPrefix(otp, pair[2]+".") {
		return "", fmt.Errorf("host Elixir %s requires a matching, readable OTP %s release", elixirVersion, pair[2])
	}
	return otp, nil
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
	out, err := probe.combinedOutput(languageProbeCommand(tool), "--version")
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
