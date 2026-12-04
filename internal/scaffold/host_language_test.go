package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	if err := s.Scaffold(dir, Options{BuildTools: "go", ToolVersion: "1.24.0"}, &fakePrompter{confirm: true}); err != nil {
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
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/project\n\ngo 1.24.0\n"), 0600); err != nil {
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
		{"python", "python", "python", "3.12.9"},
		{"ruby", "ruby", "ruby", "3.3.8"},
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
