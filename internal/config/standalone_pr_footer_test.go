package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStandalonePRFooterConfig(t *testing.T) {
	load := func(t *testing.T, body string) (*Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return Load(path)
	}

	t.Run("defaults to off", func(t *testing.T) {
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.StandalonePRFooter != nil {
			t.Fatalf("EffectiveStandalonePRFooter() = %v for an unset key", *cfg.StandalonePRFooter)
		}
		if got := cfg.EffectiveStandalonePRFooter(); got != false {
			t.Fatalf("EffectiveStandalonePRFooter() = %v, want false", got)
		}
		if got, err := cfg.GetValue("standalone_pr_footer"); err != nil || got != "false" {
			t.Fatalf("GetValue(standalone_pr_footer) = %q, %v; want false", got, err)
		}
	})

	t.Run("loads true", func(t *testing.T) {
		cfg, err := load(t, "standalone_pr_footer: true\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveStandalonePRFooter(); got != true {
			t.Fatalf("EffectiveStandalonePRFooter() = %v, want true", got)
		}
	})

	t.Run("loads explicit false", func(t *testing.T) {
		cfg, err := load(t, "standalone_pr_footer: false\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.StandalonePRFooter == nil || *cfg.StandalonePRFooter != false {
			t.Fatalf("explicit false did not load as a set false value")
		}
		if got := cfg.EffectiveStandalonePRFooter(); got != false {
			t.Fatalf("EffectiveStandalonePRFooter() = %v, want false", got)
		}
	})

	t.Run("rejects a non-boolean value at load", func(t *testing.T) {
		_, err := load(t, "standalone_pr_footer: maybe\n")
		if err == nil {
			t.Fatal("Load accepted standalone_pr_footer: maybe")
		}
		if !strings.Contains(err.Error(), "standalone_pr_footer must be a boolean") {
			t.Fatalf("Load error %q does not carry the standalone_pr_footer rule", err)
		}
	})

	t.Run("SetValue refuses a non-boolean and keeps the old value", func(t *testing.T) {
		cfg, err := load(t, "standalone_pr_footer: true\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("standalone_pr_footer", "maybe"); err == nil {
			t.Fatal("SetValue accepted standalone_pr_footer=maybe")
		}
		if got := cfg.EffectiveStandalonePRFooter(); got != true {
			t.Fatalf("a refused SetValue changed the footer to %v", got)
		}
		if err := cfg.SetValue("standalone_pr_footer", "false"); err != nil {
			t.Fatalf("SetValue(standalone_pr_footer, false): %v", err)
		}
		if got := cfg.EffectiveStandalonePRFooter(); got != false {
			t.Fatalf("EffectiveStandalonePRFooter() = %v, want false", got)
		}
	})

	t.Run("an unset value is not saved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("parallel", "1"); err != nil {
			t.Fatalf("SetValue(parallel, 1): %v", err)
		}
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved config: %v", err)
		}
		if strings.Contains(string(data), "standalone_pr_footer") {
			t.Fatalf("Save wrote the unset standalone_pr_footer key: %s", data)
		}
	})

	t.Run("a set value survives save and load", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		cfg, err := load(t, "default_agent: opencode\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := cfg.SetValue("standalone_pr_footer", "true"); err != nil {
			t.Fatalf("SetValue(standalone_pr_footer, true): %v", err)
		}
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved config: %v", err)
		}
		if !strings.Contains(string(data), "standalone_pr_footer: true") {
			t.Fatalf("saved config lacks standalone_pr_footer: true: %s", data)
		}
		reloaded, err := Load(path)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		if got := reloaded.EffectiveStandalonePRFooter(); got != true {
			t.Fatalf("standalone_pr_footer did not survive Save and Load: %v", got)
		}
	})
}
