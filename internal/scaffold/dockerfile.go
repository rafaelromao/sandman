package scaffold

import (
	"fmt"
	"strconv"
	"strings"
)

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
