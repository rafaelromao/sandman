package scaffold

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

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

func (s *Scaffolder) resolveGoVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(goResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveDotnetVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(dotnetResolver, repoRoot, selector, p)
}

func (s *Scaffolder) resolveNodeVersion(repoRoot, selector string, p Prompter) (string, error) {
	return s.resolveLanguageWithHost(nodeResolver, repoRoot, selector, p)
}

// resolveRubyVersion never follows the host. Precompiled builds exist only for
// some releases, and often not for the one a distribution ships, such as 3.1.2.
// Even with `MISE_RUBY_COMPILE=false`, which the recipe sets, mise compiles a
// release that has none. That takes minutes and uses the image's compiler and
// libraries, so a host release cannot be assumed installable and Ruby keeps its
// bundled pins (see resolveJavaVersion).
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

// resolvePythonVersion never follows the host. mise installs Python from
// python-build-standalone builds and verifies each one's GitHub attestation, and
// builds from before attestations existed fail ("No GitHub artifact attestations
// found"): `python@3.10.2` and `python@3.12.1` do, and 3.12.3 is what Ubuntu 24.04
// ships. A host release cannot be assumed installable, so Python keeps its
// bundled pins (see resolveJavaVersion).
func (s *Scaffolder) resolvePythonVersion(repoRoot, selector string, p Prompter) (string, error) {
	return resolveVersion(pythonResolver, repoRoot, selector, p)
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
