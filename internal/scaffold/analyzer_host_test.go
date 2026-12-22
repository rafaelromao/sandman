package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScaffold_AnalyzerHostVersions(t *testing.T) {
	cases := []struct {
		preset, toolVersion, tool, host, metadata, install string
	}{
		{"go", "latest", "gocognit", "1.2.2", "gocognit@v1.2.2", "gocognit@v1.2.2"},
		{"go", "latest", "gocyclo", "0.6.1", "gocyclo@v0.6.1", "gocyclo@v0.6.1"},
		{"dotnet", "8.0.100", "dotnet-crap", "0.1.2", "dotnet-crap@0.1.2", "Crap4DotNet --version 0.1.2"},
		{"node", "24.2.0", "eslint", "10.8.1", "eslint@10.8.1", "eslint@10.8.1"},
		{"python", "", "radon", "6.0.2", "radon@6.0.2", "radon==6.0.2"},
		{"elixir", "", "credo", "1.7.20", "credo@1.7.20", "credo 1.7.20 --force"},
		{"ruby", "", "flog", "4.9.5", "flog@4.9.5", "flog -v 4.9.5"},
		{"java", "", "pmd", "v7.27.1", "pmd@7.27.1", "pmd_releases%2F7.27.1/pmd-dist-7.27.1-bin.zip"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{ReleaseChecksums: releasesPublished, HostVersion: func(tool string) (string, error) {
				if tool == tc.tool {
					return tc.host, nil
				}
				return "", os.ErrNotExist
			}}
			if err := s.Scaffold(dir, Options{BuildTools: tc.preset, ToolVersion: tc.toolVersion}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{tc.metadata, tc.install} {
				if !strings.Contains(string(data), want) {
					t.Errorf("Dockerfile missing %q", want)
				}
			}
			if tc.tool == "pmd" && !strings.Contains(string(data), "/opt/pmd-bin-7.27.1/bin/pmd") {
				t.Error("PMD extracted path does not match selected version")
			}
		})
	}
}

func TestScaffold_AnalyzerHostCannotBypassFloor(t *testing.T) {
	for _, tc := range []struct{ preset, version, omitted string }{
		{"go", "prefix:1.20", "gocognit"},
		{"node", "18", "eslint"},
		{"dotnet", "7", "dotnet-crap"},
	} {
		t.Run(tc.preset, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{HostVersion: func(string) (string, error) { return "1.2.2", nil }}
			if err := s.Scaffold(dir, Options{BuildTools: tc.preset, ToolVersion: tc.version}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.ToLower(string(data)), tc.omitted) {
				t.Errorf("Dockerfile includes %q below toolchain floor", tc.omitted)
			}
		})
	}
}

func TestScaffold_AnalyzerHostFallback(t *testing.T) {
	for _, host := range []string{"", "7.28.0", "8.0.0", "7.27.2-rc1", "7.27.2;echo bad"} {
		t.Run(host, func(t *testing.T) {
			dir := t.TempDir()
			s := &Scaffolder{ReleaseChecksums: releasesPublished, HostVersion: func(string) (string, error) { return host, nil }}
			if err := s.Scaffold(dir, Options{BuildTools: "java"}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"# sandman analyzers: pmd@7.27.0", "pmd_releases%2F7.27.0/pmd-dist-7.27.0-bin.zip", "/opt/pmd-bin-7.27.0/bin/pmd"} {
				if !strings.Contains(string(data), want) {
					t.Errorf("Dockerfile missing %q", want)
				}
			}
		})
	}
}

func TestScaffold_AnalyzerDefaultHostProbe(t *testing.T) {
	for _, tc := range []struct{ preset, executable, output, metadata string }{
		{"node", "eslint", "v10.8.1", "eslint@10.8.1"},
		{"python", "radon", "radon 6.0.2", "radon@6.0.2"},
		{"ruby", "flog", "flog 4.9.5", "flog@4.9.5"},
		{"java", "pmd", "PMD 7.27.1", "pmd@7.27.1"},
	} {
		t.Run(tc.executable, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, tc.executable), []byte("#!/bin/sh\nprintf '%s\\n' '"+tc.output+"'\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			dir := t.TempDir()
			if err := (&Scaffolder{HostVersion: probeSharedToolVersion, ReleaseChecksums: releasesPublished}).Scaffold(dir, Options{BuildTools: tc.preset}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "# sandman analyzers: "+tc.metadata) {
				t.Errorf("Dockerfile missing %q", tc.metadata)
			}
		})
	}
}

func TestProbeGoAnalyzerModuleVersions(t *testing.T) {
	for _, tc := range []struct{ tool, module, version string }{
		{"gocognit", "github.com/uudashr/gocognit", "v1.2.2"},
		{"gocyclo", "github.com/fzipp/gocyclo", "v0.6.1"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, tc.tool), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
				t.Fatal(err)
			}
			output := "binary: go1.26.0\n\tmod\t" + tc.module + "\t" + tc.version + "\th1:fixture\n"
			script := "#!/bin/sh\n[ \"$1\" = version ] && [ \"$2\" = -m ] || exit 1\nprintf '%s' '" + output + "'\n"
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			got, err := probeSharedToolVersion(tc.tool)
			if err != nil || got != tc.version {
				t.Fatalf("got %q, %v; want %q", got, err, tc.version)
			}
		})
	}
}

func TestProbeOtherAnalyzerVersions(t *testing.T) {
	bin := t.TempDir()
	scripts := map[string]string{
		"dotnet-crap": "#!/bin/sh\nexit 1\n",
		"dotnet":      "#!/bin/sh\n[ \"$*\" = 'tool list --global' ] || exit 1\nprintf '%s\\n' 'Package Id Version Commands' 'crap4dotnet 0.1.2 dotnet-crap'\n",
		"credo":       "#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf '%s\\n' 'Credo 1.7.20'\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for tool, want := range map[string]string{"dotnet-crap": "0.1.2", "credo": "1.7.20"} {
		got, err := probeSharedToolVersion(tool)
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", tool, got, err, want)
		}
	}
}

func TestProbeGoAnalyzerRejectsWrongModule(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		"gocyclo": "#!/bin/sh\nexit 1\n",
		"go":      "#!/bin/sh\nprintf '%s\\n' 'mod github.com/example/unrelated v0.6.1 h1:fixture'\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if version, err := probeSharedToolVersion("gocyclo"); err == nil {
		t.Fatalf("accepted unrelated module version %q", version)
	}
}
