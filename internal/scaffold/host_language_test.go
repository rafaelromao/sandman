package scaffold

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHostLanguagePrompterDoesNotTreatErrorsAsHostSelection(t *testing.T) {
	for _, tc := range []struct {
		err      error
		wantHost bool
	}{
		{io.EOF, true},
		{errors.New("selection failed"), false},
	} {
		p := &hostLanguagePrompter{Prompter: &fakePrompter{selectErr: tc.err}}
		_, _ = p.Select("choose", []string{"latest"})
		if p.selectedHost != tc.wantHost {
			t.Errorf("selection error %v: host selected = %v", tc.err, p.selectedHost)
		}
	}
}

func TestScaffoldHostLanguageVersion(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		if tool == "go" {
			return "1.25.7", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "go"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# sandman go-version: 1.25.7", "mise use -g --pin go@1.25.7"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("generated Dockerfile missing %q", want)
		}
	}
}

func TestScaffoldHostLanguageRespectsExplicitVersion(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		if tool == "go" {
			return "1.25.7", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "go", ToolVersion: "1.24"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "# sandman go-version: 1.25.7") {
		t.Fatal("host version overrode explicit selection")
	}
}

func TestScaffoldHostLanguageRespectsRepositoryHint(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/project\n\ngo 1.24\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		if tool == "go" {
			return "1.25.7", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "go"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "# sandman go-version: 1.25.7") {
		t.Fatal("host version overrode repository hint")
	}
}

func TestScaffoldHostLanguagePresets(t *testing.T) {
	for _, tc := range []struct{ preset, tool, metadata, version string }{
		{"node", "node", "node", "22.16.0"},
		{"dotnet", "dotnet", "dotnet", "8.0.416"},
		// Python and Ruby are absent on purpose: a host release cannot be assumed
		// installable by mise (TestScaffoldPythonAndRubyNeverFollowTheHost).
		{"rust", "rust", "rust", "1.95.0"},
	} {
		t.Run(tc.preset, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{HostVersion: func(tool string) (string, error) {
				if tool == tc.tool {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}}
			if err := s.Scaffold(dir, Options{BuildTools: tc.preset}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "# sandman "+tc.metadata+"-version: "+tc.version) {
				t.Errorf("generated Dockerfile does not use host %s version", tc.tool)
			}
		})
	}
}

// recordingPrompter remembers the choices every picker offered.
type recordingPrompter struct {
	fakePrompter
	offered [][]string
}

func (r *recordingPrompter) Select(msg string, options []string) (string, error) {
	r.offered = append(r.offered, append([]string(nil), options...))
	return r.fakePrompter.Select(msg, options)
}

// The host Elixir/OTP pair is validated before `host` is offered: a host whose
// OTP patch version is unreadable or does not match leaves one normal picker,
// and unattended init uses the bundled fallback.
func TestScaffoldHostElixirUnusablePairIsNeverOffered(t *testing.T) {
	for _, tc := range []struct {
		name   string
		erl    string
		erlErr error
	}{
		{"mismatched OTP patch", "28.2.0", nil},
		{"unreadable OTP patch", "", os.ErrNotExist},
	} {
		host := func(tool string) (string, error) {
			switch tool {
			case "elixir":
				return "1.20.5-otp-29", nil
			case "erlang":
				return tc.erl, tc.erlErr
			}
			return "", os.ErrNotExist
		}
		wantFallback := "# sandman elixir-version: " + BundledElixirVersion("latest")

		t.Run(tc.name+"/interactive", func(t *testing.T) {
			dir := t.TempDir()
			p := &recordingPrompter{fakePrompter: fakePrompter{confirm: true}}
			if err := (&Scaffolder{HostVersion: host}).Scaffold(dir, Options{BuildTools: "elixir"}, p); err != nil {
				t.Fatal(err)
			}
			if len(p.offered) != 1 {
				t.Fatalf("version picker shown %d times, want once: %v", len(p.offered), p.offered)
			}
			for _, choice := range p.offered[0] {
				if choice == "host" {
					t.Fatalf("unusable host pair was offered: %v", p.offered[0])
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), wantFallback) {
				t.Fatalf("Dockerfile missing %q:\n%s", wantFallback, data)
			}
		})

		t.Run(tc.name+"/unattended", func(t *testing.T) {
			dir := t.TempDir()
			if err := (&Scaffolder{HostVersion: host}).Scaffold(dir, Options{BuildTools: "elixir"}, nil); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), wantFallback) {
				t.Fatalf("unattended init must use the bundled fallback %q:\n%s", wantFallback, data)
			}
		})
	}
}

// A probe must return within its bound even when the tool leaves a helper
// holding its output pipe: `sandman init` runs these probes synchronously.
func TestHostProbesReturnWithinBoundWhenHelperHoldsOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tool   string
		script string
		probe  func(string) (string, error)
		want   string
	}{
		{"language", "node", "#!/bin/sh\nsleep 8 &\nprintf '%s\\n' v22.16.0\n", probeHostLanguageVersion, "22.16.0"},
		{"shared", "mise", "#!/bin/sh\nsleep 8 &\nprintf '%s\\n' '2026.12.21 linux-x64'\n", probeSharedToolVersion, "2026.12.21"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, tc.tool), []byte(tc.script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			start := time.Now()
			got, err := tc.probe(tc.tool)
			if elapsed := time.Since(start); elapsed > 4*time.Second {
				t.Fatalf("probe took %s while a helper held its output, want under 4s", elapsed)
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A tool that never answers must hit the probe deadline, not hang init.
func TestHostProbesGiveUpOnAToolThatNeverAnswers(t *testing.T) {
	previous := hostProbeTimeout
	hostProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { hostProbeTimeout = previous })
	for _, tc := range []struct {
		tool  string
		probe func(string) (string, error)
	}{
		{"node", probeHostLanguageVersion},
		{"mise", probeSharedToolVersion},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, tc.tool), []byte("#!/bin/sh\nsleep 30\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			start := time.Now()
			if got, err := tc.probe(tc.tool); err == nil {
				t.Fatalf("accepted a version %q from a tool that never answered", got)
			}
			if elapsed := time.Since(start); elapsed > 4*time.Second {
				t.Fatalf("probe took %s, want it bounded near %s", elapsed, hostProbeTimeout)
			}
		})
	}
}

// Node 25 and later no longer bundle corepack, so a host-selected newer Node
// must install it before `corepack enable`; bundled-corepack lines must not.
func TestScaffoldHostNodeProvidesCorepack(t *testing.T) {
	for _, tc := range []struct {
		version string
		install bool
	}{
		{"22.16.0", false},
		{"24.2.0", false},
		{"25.0.0", true},
		{"26.13.1", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{HostVersion: func(tool string) (string, error) {
				if tool == "node" {
					return tc.version, nil
				}
				return "", os.ErrNotExist
			}}
			if err := s.Scaffold(dir, Options{BuildTools: "node"}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			content := string(data)
			enable := strings.Index(content, "RUN corepack enable\n")
			// The install must be exact (ADR-0007), never a floating `corepack`.
			install := strings.Index(content, "RUN npm install -g corepack@"+DefaultCorepackVersion+" ")
			if enable < 0 {
				t.Fatalf("Dockerfile missing corepack enable:\n%s", content)
			}
			if tc.install && (install < 0 || install > enable) {
				t.Fatalf("node %s must install corepack before enabling it:\n%s", tc.version, content)
			}
			if !tc.install && install >= 0 {
				t.Fatalf("node %s bundles corepack but Dockerfile installs it:\n%s", tc.version, content)
			}
		})
	}
}

// mise's Java builds are vendor-specific, so exact patch releases are not
// reliably installable. The bundled LTS pin is recorded exactly but installed
// by its major version. This is the existing exception to ADR-0007's exact
// pins; a host Java is never selected (TestScaffoldHostJavaVersion).
func TestScaffoldJavaLTSInstallsByMajor(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(string) (string, error) { return "", os.ErrNotExist }}
	if err := s.Scaffold(dir, Options{BuildTools: "java", ToolVersion: "lts"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "RUN mise use -g --pin java@17\n") {
		t.Fatalf("LTS Java must install by major version:\n%s", data)
	}
	if strings.Contains(string(data), "java@17.0.10") {
		t.Fatalf("mise cannot install java@17.0.10:\n%s", data)
	}
}

func TestScaffoldHostJavaVersion(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		if tool == "java" {
			return "21.0.5", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "java"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	// ADR-0007: pins are exact. mise's Java builds are vendor-specific, so a
	// host Java cannot be installed exactly (`java@21` would resolve at image
	// build time to some other release), and Java keeps the bundled pin. The
	// bundled LTS pin is the one existing exception, covered by
	// TestScaffoldJavaLTSInstallsByMajor.
	bundled := BundledJavaVersion("latest")
	for _, want := range []string{"# sandman java-version: " + bundled + "\n", "mise use -g --pin java@" + bundled + "\n"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("generated Dockerfile missing %q", want)
		}
	}
	if strings.Contains(string(data), "java-version: 21\n") || strings.Contains(string(data), "java@21\n") {
		t.Errorf("host Java was pinned by major version:\n%s", data)
	}
}

func TestProbeHostJavaVersion(t *testing.T) {
	for _, tc := range []struct {
		name, output, want string
	}{
		{"openjdk", "openjdk 21.0.2 2024-01-16", "21.0.2"},
		{"quoted", `java "17.0.10" 2024-01-16`, "17.0.10"},
		{"nonportable", "openjdk 27.0.1.0.2 2026-10-21", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.output + "' >&2\n"
			if err := os.WriteFile(filepath.Join(bin, "java"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			got, err := probeHostLanguageVersion("java")
			if tc.want == "" && err == nil {
				t.Fatalf("accepted nonportable version %q", got)
			}
			if tc.want != "" && (err != nil || got != tc.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestScaffoldHostElixirOTPVersion(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{AssetAvailable: assetsConfirmed, HostVersion: func(tool string) (string, error) {
		if tool == "elixir" {
			return "1.20.5-otp-29", nil
		}
		if tool == "erlang" {
			return "29.1.2", nil
		}
		return "", os.ErrNotExist
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "elixir"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# sandman elixir-version: 1.20.5-otp-29", "# sandman erlang-version: 29.1.2", "mise use -g --pin elixir@1.20.5-otp-29", "mise use -g --pin erlang@29.1.2"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("generated Dockerfile missing %q", want)
		}
	}
}

func TestProbeHostElixirOTPVersion(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, compiled, want string
	}{
		{"matching", "29", "29", "1.20.5-otp-29"},
		{"mismatch", "28", "29", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\nprintf '%s\\n' 'Erlang/OTP " + tc.runtime + " [erts-17.1]' '' 'Elixir 1.20.5 (compiled with Erlang/OTP " + tc.compiled + ")'\n"
			if err := os.WriteFile(filepath.Join(bin, "elixir"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			got, err := probeHostLanguageVersion("elixir")
			if tc.want == "" && err == nil {
				t.Fatalf("accepted mismatched OTP: %q", got)
			}
			if tc.want != "" && (err != nil || got != tc.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestProbeHostErlangPatchVersion(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "erl"), []byte("#!/bin/sh\nprintf '%s\\n' 29.1.2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, err := probeHostLanguageVersion("erlang")
	if err != nil || got != "29.1.2" {
		t.Fatalf("got %q, %v; want 29.1.2", got, err)
	}
}

func TestScaffoldHostElixirFallsBackOnOTPMismatch(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{HostVersion: func(tool string) (string, error) {
		switch tool {
		case "elixir":
			return "1.20.5-otp-29", nil
		case "erlang":
			return "28.2.0", nil
		default:
			return "", os.ErrNotExist
		}
	}}
	if err := s.Scaffold(dir, Options{BuildTools: "elixir"}, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "# sandman elixir-version: 1.20.5-otp-29") {
		t.Fatal("selected host Elixir with mismatched OTP")
	}
}
