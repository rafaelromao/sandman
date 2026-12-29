package scaffold

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/paths"
)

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
