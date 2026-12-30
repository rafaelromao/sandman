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
	if err := (&Scaffolder{HostVersion: realHostVersion, AssetAvailable: assetsConfirmed, ReleaseChecksums: releasesPublished}).Scaffold(dir, opts, p); err != nil {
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
	if err := (&Scaffolder{HostVersion: host, AssetAvailable: assetsConfirmed, ReleaseChecksums: releasesPublished}).Scaffold(dir, opts, p); err != nil {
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

// The recipe installs Python from python-build-standalone builds that mise
// verifies by attestation: `python@3.10.2` and `python@3.12.1` fail to install.
// Mise compiles a Ruby that has no precompiled build, such as `ruby@3.1.0`,
// which takes minutes and uses the image's compiler and libraries. 3.12.3 and
// 3.1.2 are what Ubuntu 24.04 and Debian ship. Neither follows the host, so no
// host release can break the image.
func TestScaffoldPythonAndRubyNeverFollowTheHost(t *testing.T) {
	for _, tc := range []struct {
		preset, tool, host string
	}{
		{"python", "python", "3.12.3"},
		{"python", "python", "3.10.2"},
		{"ruby", "ruby", "3.1.2"},
		{"ruby", "ruby", "2.7.8"},
	} {
		t.Run(tc.preset+" "+tc.host, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == tc.tool {
					return tc.host, nil
				}
				return "", os.ErrNotExist
			}
			bundled := scaffoldedDockerfile2(t, func(string) (string, error) { return "", os.ErrNotExist }, Options{BuildTools: tc.preset}, nil)
			unattended := scaffoldedDockerfile2(t, host, Options{BuildTools: tc.preset}, nil)
			if strings.Contains(unattended, tc.host) {
				t.Fatalf("host %s %s reached the Dockerfile:\n%s", tc.tool, tc.host, unattended)
			}
			version := func(content string) string {
				for _, line := range strings.Split(content, "\n") {
					if strings.HasPrefix(line, "# sandman "+tc.tool+"-version:") {
						return line
					}
				}
				return ""
			}
			if version(unattended) == "" || version(unattended) != version(bundled) {
				t.Fatalf("%s pin = %q, want the bundled %q", tc.tool, version(unattended), version(bundled))
			}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			scaffoldedDockerfile2(t, host, Options{BuildTools: tc.preset}, p)
			for _, offer := range p.offered {
				for _, choice := range offer {
					if choice == "host" {
						t.Fatalf("host offered for %s: %v", tc.tool, p.offered)
					}
				}
			}
		})
	}
}

// ESLint declares `^20.19.0 || ^22.13.0 || >=24`, so Node 21, 23 and 22.0 to
// 22.12 fall between its ranges. Metadata and install must agree, and neither
// may advertise an ESLint the selected Node cannot run.
func TestNodeSupportsESLint(t *testing.T) {
	for version, want := range map[string]bool{
		"18.20.8": false, "20.18.0": false, "20.19.0": true, "20.20.1": true,
		"21.0.0": false, "21.7.3": false,
		"22.0.0": false, "22.12.0": false, "22.13.0": true, "22.20.0": true,
		"23.11.0": false, "24.0.0": true, "25.1.0": true, "26.13.1": true,
		"20": true, "21": false, "22": true, "23": false, "24": true, "18": false,
		"v22.13.0": true, "lts": false, "": false,
	} {
		if got := nodeSupportsESLint(version); got != want {
			t.Errorf("nodeSupportsESLint(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestScaffoldNodeAnalyzerFollowsTheNodeRange(t *testing.T) {
	for _, tc := range []struct {
		node   string
		eslint bool
	}{
		{"21.0.0", false}, {"23.11.0", false}, {"22.12.0", false}, {"20.18.0", false},
		{"22.13.0", true}, {"20.19.0", true}, {"24.2.0", true},
	} {
		t.Run(tc.node, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == "node" {
					return tc.node, nil
				}
				return "", os.ErrNotExist
			}
			content := scaffoldedDockerfile2(t, host, Options{BuildTools: "node"}, nil)
			if !strings.Contains(content, "# sandman node-version: "+tc.node+"\n") {
				t.Fatalf("host Node %s should still be pinned (only the analyzer changes):\n%s", tc.node, content)
			}
			inMetadata := strings.Contains(content, "# sandman analyzers: eslint@")
			inInstall := strings.Contains(content, "npm install -g eslint@")
			if inMetadata != tc.eslint || inInstall != tc.eslint {
				t.Fatalf("Node %s: ESLint metadata=%v install=%v, want both %v:\n%s", tc.node, inMetadata, inInstall, tc.eslint, content)
			}
			if !tc.eslint && !strings.Contains(content, "# sandman analyzers: manual") {
				t.Errorf("without ESLint the analyzers line must say manual:\n%s", content)
			}
		})
	}
}

// Rust before 1.31 has no rustfmt component, so the recipe's
// `rustup component add rustfmt clippy` fails the image build.
func TestScaffoldHostRustBelowTheComponentFloorIsNeverOffered(t *testing.T) {
	for _, tc := range []struct {
		version string
		offered bool
	}{
		{"1.28.0", false}, {"1.30.0", false}, {"1.31.0", true}, {"1.75.0", true}, {"1.95.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == "rust" {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			scaffoldedDockerfile2(t, host, Options{BuildTools: "rust"}, p)
			var sawHost bool
			for _, offer := range p.offered {
				for _, choice := range offer {
					sawHost = sawHost || choice == "host"
				}
			}
			if sawHost != tc.offered {
				t.Fatalf("host offered = %v, want %v (picker: %v)", sawHost, tc.offered, p.offered)
			}
			unattended := scaffoldedDockerfile2(t, host, Options{BuildTools: "rust"}, nil)
			if got := strings.Contains(unattended, "# sandman rust-version: "+tc.version+"\n"); got != tc.offered {
				t.Fatalf("unattended init pinned host Rust %s = %v, want %v", tc.version, got, tc.offered)
			}
		})
	}
}

// .NET Core 3.1 aborts at `dotnet --version` on Debian 12's ICU ("Couldn't find
// a valid ICU package installed on the system"), so mise's own post-install
// check fails the image build. .NET 5 passes that check but aborts at
// `dotnet new console` ("No usable version of libssl was found"), because the
// image has OpenSSL 3 and .NET 5 needs 1.x. 6.0.100 and later create and build
// a project.
func TestScaffoldHostDotnetBelowTheBookwormFloorIsNeverOffered(t *testing.T) {
	for _, tc := range []struct {
		version string
		offered bool
	}{
		{"2.1.818", false}, {"3.1.426", false}, {"5.0.100", false}, {"5.0.408", false},
		{"6.0.100", true}, {"6.0.428", true}, {"7.0.100", true}, {"8.0.404", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			host := func(tool string) (string, error) {
				if tool == "dotnet" {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			scaffoldedDockerfile2(t, host, Options{BuildTools: "dotnet"}, p)
			var sawHost bool
			for _, offer := range p.offered {
				for _, choice := range offer {
					sawHost = sawHost || choice == "host"
				}
			}
			if sawHost != tc.offered {
				t.Fatalf("host offered = %v, want %v (picker: %v)", sawHost, tc.offered, p.offered)
			}
			unattended := scaffoldedDockerfile2(t, host, Options{BuildTools: "dotnet"}, nil)
			if got := strings.Contains(unattended, "# sandman dotnet-version: "+tc.version+"\n"); got != tc.offered {
				t.Fatalf("unattended init pinned host SDK %s = %v, want %v", tc.version, got, tc.offered)
			}
		})
	}
}

// The mise a Dockerfile pins and the toolchain it installs are resolved against
// the same recipe, so no host pairing yields an image that cannot build.
func TestScaffoldDotnetResolvesHostMiseAndSDKTogether(t *testing.T) {
	hostWith := func(mise, dotnet string) func(string) (string, error) {
		return func(tool string) (string, error) {
			switch tool {
			case "mise":
				return mise, nil
			case "dotnet":
				return dotnet, nil
			}
			return "", os.ErrNotExist
		}
	}
	line := func(content, prefix string) string {
		for _, l := range strings.Split(content, "\n") {
			if strings.HasPrefix(l, prefix) {
				return l
			}
		}
		return ""
	}
	bundled := scaffoldedDockerfile2(t, hostWith("", ""), Options{BuildTools: "dotnet"}, nil)

	t.Run("older host mise with an explicit SDK keeps the bundled mise and the chosen SDK", func(t *testing.T) {
		// mise 2024.12.14 has no core dotnet backend: `mise use dotnet@<any SDK>`
		// fails with "asdf plugin dotnet is not installed".
		got := scaffoldedDockerfile2(t, hostWith("2024.12.14", "8.0.404"), Options{BuildTools: "dotnet", ToolVersion: "8.0"}, nil)
		for _, want := range []string{"# sandman mise-version: " + DefaultMISEVersion + "\n", miseInstallFor(DefaultMISEVersion), "# sandman dotnet-version: " + BundledDotnetVersion("8.0") + "\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("Dockerfile missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "2024.12.14") || strings.Contains(got, "dotnet-version: 8.0.404") {
			t.Errorf("the host mise or SDK displaced an explicit selection:\n%s", got)
		}
	})
	t.Run("an incompatible host SDK with no selector is not offered", func(t *testing.T) {
		host := hostWith("2024.12.14", "3.1.426")
		got := scaffoldedDockerfile2(t, host, Options{BuildTools: "dotnet"}, nil)
		if line(got, "# sandman dotnet-version:") != line(bundled, "# sandman dotnet-version:") || strings.Contains(got, "3.1.426") {
			t.Errorf("host SDK 3.1.426 reached the Dockerfile:\n%s", got)
		}
		if line(got, "# sandman mise-version:") != line(bundled, "# sandman mise-version:") {
			t.Errorf("older host mise reached the Dockerfile:\n%s", got)
		}
		p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
		scaffoldedDockerfile2(t, host, Options{BuildTools: "dotnet"}, p)
		for _, offer := range p.offered {
			for _, choice := range offer {
				if choice == "host" {
					t.Fatalf("host offered for an SDK that cannot run: %v", p.offered)
				}
			}
		}
	})
	t.Run("a compatible host mise and SDK keep both", func(t *testing.T) {
		got := scaffoldedDockerfile2(t, hostWith("2026.12.21", "8.0.404"), Options{BuildTools: "dotnet"}, nil)
		for _, want := range []string{"# sandman mise-version: v2026.12.21\n", miseInstallFor("v2026.12.21"), "# sandman dotnet-version: 8.0.404\n", "mise use -g --pin dotnet@8.0.404\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("Dockerfile missing %q:\n%s", want, got)
			}
		}
	})
}
