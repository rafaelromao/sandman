package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests run the REAL probes against executable shims that print what the
// real tools print, captured from the tools themselves. The injected
// `Scaffolder.HostVersion` tests cannot catch a probe that runs the wrong
// command or misreads a tool's real output.

// installShim puts an executable script named name first on PATH.
func installShim(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// realHostVersion is what Scaffold probes in production, as one per-instance
// seam: language toolchains through probeHostLanguageVersion, every other tool
// through probeSharedToolVersion. The tests below inject it through
// Scaffolder.HostVersion, so they run the real probes against shims on PATH
// without swapping any package state.
func realHostVersion(tool string) (string, error) {
	if _, ok := languageVersionParsers[tool]; ok || tool == "elixir" || tool == "erlang" {
		return probeHostLanguageVersion(tool)
	}
	return probeSharedToolVersion(tool)
}

func scaffoldedDockerfile(t *testing.T, opts Options, p Prompter) string {
	t.Helper()
	dir := t.TempDir()
	if err := (&Scaffolder{HostVersion: realHostVersion, AssetAvailable: assetsConfirmed}).Scaffold(dir, opts, p); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// `go --version` is rejected by the go command; the version comes from
// `go version`.
func TestRealProbeReadsGoVersionFromTheVersionSubcommand(t *testing.T) {
	installShim(t, "go", `[ "$1" = version ] || { echo "flag provided but not defined: -version" >&2; exit 2; }
echo "go version go1.26.11 linux/amd64"
`)
	if got, err := probeHostLanguageVersion("go"); err != nil || got != "1.26.11" {
		t.Fatalf("got %q, %v; want 1.26.11", got, err)
	}

	content := scaffoldedDockerfile(t, Options{BuildTools: "go"}, nil)
	if !strings.Contains(content, "# sandman go-version: 1.26.11\n") {
		t.Fatalf("init did not follow the host Go:\n%s", content)
	}
}

// radon prints a bare version; PMD prints a banner, then `PMD <version> (...)`.
func TestRealProbeReadsAnalyzerVersionsInTheirRealShapes(t *testing.T) {
	for _, tc := range []struct{ tool, output, want string }{
		{"radon", "6.0.1\n", "6.0.1"},
		{"radon", "radon 6.0.1\n", "6.0.1"},
		{"pmd", "  ████      ████\n  ██  ████ █\n" +
			"PMD 7.27.0 (360072ec0489c04167501c310e42f0af5d3cfd7b, 2026-08-28T11:37:11Z)\n" +
			"Java version: 27.0.1.0.2, vendor: Eclipse Adoptium, runtime: /opt/java\n", "7.27.0"},
		{"eslint", "v10.8.0\n", "v10.8.0"},
	} {
		t.Run(tc.tool+"/"+strings.Fields(tc.output)[0], func(t *testing.T) {
			installShim(t, tc.tool, "cat <<'EOF'\n"+tc.output+"EOF\n")
			if got, err := probeSharedToolVersion(tc.tool); err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A banner line that merely mentions PMD must not be read as its version.
func TestRealProbeRejectsAPMDVersionThatIsNotItsVersionLine(t *testing.T) {
	installShim(t, "pmd", "echo 'Welcome to PMD tooling 9.9.9'\necho 'PMD is a source code analyzer'\n")
	if got, err := probeSharedToolVersion("pmd"); err == nil {
		t.Fatalf("accepted %q from output without a PMD version line", got)
	}
}

// The host Elixir/OTP pair is read once and carried through selection: a host
// whose `erl` answers only once must still be usable after the user picks it.
func TestRealProbeKeepsTheValidatedElixirPairThroughSelection(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "erl-calls")
	installShim(t, "elixir", "printf 'Erlang/OTP 29 [erts-17.1.1] [source]\\n\\nElixir 1.20.5 (compiled with Erlang/OTP 29)\\n'\n")
	installShim(t, "erl", "[ -e '"+counter+"' ] && exit 1\ntouch '"+counter+"'\nprintf '%s' 29.1.2\n")

	p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
	content := scaffoldedDockerfile(t, Options{BuildTools: "elixir"}, p)
	for _, want := range []string{"# sandman elixir-version: 1.20.5-otp-29\n", "# sandman erlang-version: 29.1.2\n", "mise use -g --pin erlang@29.1.2\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("Dockerfile missing %q:\n%s", want, content)
		}
	}
	if len(p.offered) != 1 || p.offered[0][0] != "host" {
		t.Fatalf("host pair should be offered once, first: %v", p.offered)
	}
}

// Corepack ships with Node from 14.19 and 16.9 on, but a host older than the
// supported lines must not be offered: its recipe could not build.
func TestScaffoldHostNodeBelowTheSupportedLinesIsNeverOffered(t *testing.T) {
	for _, tc := range []struct {
		version string
		offered bool
	}{
		{"14.18.3", false},
		{"16.8.0", false},
		{"18.20.8", true},
		{"24.2.0", true},
		{"26.13.1", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == "node" {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			content := scaffoldedDockerfile2(t, host, Options{BuildTools: "node"}, p)
			var sawHost bool
			for _, offer := range p.offered {
				for _, choice := range offer {
					sawHost = sawHost || choice == "host"
				}
			}
			if sawHost != tc.offered {
				t.Fatalf("host offered = %v, want %v (picker: %v)", sawHost, tc.offered, p.offered)
			}
			if !tc.offered && strings.Contains(content, "node-version: "+tc.version) {
				t.Fatalf("unusable host Node %s was pinned:\n%s", tc.version, content)
			}
			// Unattended init follows the same rule.
			unattended := scaffoldedDockerfile2(t, host, Options{BuildTools: "node"}, nil)
			if got := strings.Contains(unattended, "node-version: "+tc.version+"\n"); got != tc.offered {
				t.Fatalf("unattended init pinned host Node %s = %v, want %v", tc.version, got, tc.offered)
			}
		})
	}
}

func scaffoldedDockerfile2(t *testing.T, host func(string) (string, error), opts Options, p Prompter) string {
	t.Helper()
	dir := t.TempDir()
	if err := (&Scaffolder{HostVersion: host, AssetAvailable: assetsConfirmed}).Scaffold(dir, opts, p); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The recipe installs gocyclo with `go install <module>@<version>` (Go 1.16+),
// and gocyclo v0.6.0 itself needs Go 1.18. A host Go older than that must not
// be offered: its image could not build.
func TestScaffoldHostGoBelowTheRecipeFloorIsNeverOffered(t *testing.T) {
	for _, tc := range []struct {
		version string
		offered bool
	}{
		{"1.15.15", false},
		{"1.17.13", false},
		{"1.18.0", true},
		{"1.24.4", true},
		{"1.26.11", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == "go" {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			scaffoldedDockerfile2(t, host, Options{BuildTools: "go"}, p)
			var sawHost bool
			for _, offer := range p.offered {
				for _, choice := range offer {
					sawHost = sawHost || choice == "host"
				}
			}
			if sawHost != tc.offered {
				t.Fatalf("host offered = %v, want %v (picker: %v)", sawHost, tc.offered, p.offered)
			}
			unattended := scaffoldedDockerfile2(t, host, Options{BuildTools: "go"}, nil)
			if got := strings.Contains(unattended, "go-version: "+tc.version+"\n"); got != tc.offered {
				t.Fatalf("unattended init pinned host Go %s = %v, want %v", tc.version, got, tc.offered)
			}
		})
	}
}
