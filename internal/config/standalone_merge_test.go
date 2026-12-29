package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStandaloneMergeConfig(t *testing.T) {
	load := func(t *testing.T, body string) (*Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return Load(path)
	}

	t.Run("defaults to manual", func(t *testing.T) {
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "manual" {
			t.Fatalf("EffectiveStandaloneMerge() = %q, want manual", got)
		}
		if got, err := cfg.GetValue("standalone_merge"); err != nil || got != "manual" {
			t.Fatalf("GetValue(standalone_merge) = %q, %v; want manual", got, err)
		}
	})

	t.Run("loads auto", func(t *testing.T) {
		cfg, err := load(t, "standalone_merge: auto\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "auto" {
			t.Fatalf("EffectiveStandaloneMerge() = %q, want auto", got)
		}
	})

	t.Run("loads explicit manual", func(t *testing.T) {
		cfg, err := load(t, "standalone_merge: manual\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "manual" {
			t.Fatalf("EffectiveStandaloneMerge() = %q, want manual", got)
		}
	})

	t.Run("trims surrounding space", func(t *testing.T) {
		cfg, err := load(t, "standalone_merge: \" auto \"\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "auto" {
			t.Fatalf("EffectiveStandaloneMerge() = %q, want auto", got)
		}
	})

	t.Run("rejects a non-mode value at load", func(t *testing.T) {
		_, err := load(t, "standalone_merge: sometimes\n")
		if err == nil {
			t.Fatal("Load accepted standalone_merge: sometimes")
		}
		if !strings.Contains(err.Error(), "standalone_merge must be manual or auto") {
			t.Fatalf("Load error %q does not carry the standalone_merge rule", err)
		}
	})

	t.Run("SetValue refuses a non-mode and keeps the old value", func(t *testing.T) {
		cfg, err := load(t, "standalone_merge: auto\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("standalone_merge", "always"); err == nil {
			t.Fatal("SetValue accepted standalone_merge=always")
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "auto" {
			t.Fatalf("a refused SetValue changed the mode to %q", got)
		}
		if err := cfg.SetValue("standalone_merge", " manual "); err != nil {
			t.Fatalf("SetValue(standalone_merge, manual): %v", err)
		}
		if got := cfg.EffectiveStandaloneMerge(); got != "manual" {
			t.Fatalf("EffectiveStandaloneMerge() = %q, want manual", got)
		}
	})

	t.Run("an unset mode is not saved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved config: %v", err)
		}
		if strings.Contains(string(data), "standalone_merge") {
			t.Fatalf("Save wrote the unset standalone_merge key: %s", data)
		}
	})

	t.Run("a set mode survives save and load", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("standalone_merge", "auto"); err != nil {
			t.Fatalf("SetValue(standalone_merge, auto): %v", err)
		}
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved config: %v", err)
		}
		if !strings.Contains(string(data), "standalone_merge: auto") {
			t.Fatalf("saved config lacks standalone_merge: auto: %s", data)
		}
		reloaded, err := Load(path)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		if got := reloaded.EffectiveStandaloneMerge(); got != "auto" {
			t.Fatalf("standalone_merge did not survive Save and Load: %q", got)
		}
	})
}
