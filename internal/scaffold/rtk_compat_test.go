package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScaffoldRTKOpenCodePin(t *testing.T) {
	for _, preset := range KnownBuildToolsPresets {
		t.Run(preset, func(t *testing.T) {
			dir := t.TempDir()
			if err := (&Scaffolder{}).Scaffold(dir, Options{BuildTools: preset}, &fakePrompter{confirm: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".sandman", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"# sandman rtk-version: v1.3.0",
				"https://github.com/rtk-ai/rtk/releases/download/v1.3.0/rtk-x86_64-unknown-linux-musl.tar.gz",
			} {
				if !strings.Contains(string(data), want) {
					t.Errorf("generated Dockerfile missing %q", want)
				}
			}
		})
	}
}

func TestScaffoldRTKUpgradePreservesConfig(t *testing.T) {
	dir := t.TempDir()
	s := &Scaffolder{}
	opts := Options{BuildTools: "generic", Agent: "opencode"}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, ".sandman", "config.yaml")
	dockerfilePath := filepath.Join(dir, ".sandman", "Dockerfile")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("# user customization\n")...)
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(string(dockerfile), "v1.3.0", "v0.42.0")
	if err := os.WriteFile(dockerfilePath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: false}); err == nil {
		t.Fatal("declined re-init succeeded")
	}
	unchanged, err := os.ReadFile(dockerfilePath)
	if err != nil || string(unchanged) != old {
		t.Fatalf("declined re-init changed Dockerfile: %v", err)
	}
	if err := s.Scaffold(dir, opts, &fakePrompter{confirm: true}); err != nil {
		t.Fatal(err)
	}
	gotConfig, err := os.ReadFile(configPath)
	if err != nil || string(gotConfig) != string(config) {
		t.Fatalf("re-init changed config: %v", err)
	}
	upgraded, err := os.ReadFile(dockerfilePath)
	if err != nil || string(upgraded) != string(dockerfile) {
		t.Fatalf("re-init did not regenerate Dockerfile: %v", err)
	}
	if err := ValidateDockerfileMetadata(dir, "generic", "opencode", nil); err != nil {
		t.Fatal(err)
	}
}
