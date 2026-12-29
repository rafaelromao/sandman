package scaffold

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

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
